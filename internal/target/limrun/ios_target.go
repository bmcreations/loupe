package limrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// IOSTarget is a Limrun cloud iOS simulator delivered over Limrun's multiplexed
// WebSocket protocol and `lim ios` CLI commands.
type IOSTarget struct {
	instanceID string
	model      string
	osVersion  string
	endpoint   string
	token      string

	runCLI func(ctx context.Context, env []string, args ...string) ([]byte, error)
	envFn  func() []string
	dial   func(ctx context.Context, endpoint, token string) (IOSConn, error)
	now    func() time.Time
	trace  func(map[string]any)

	mu     sync.Mutex
	width  int
	height int
	scale  float64
	stream *iosStream
}

var (
	_ target.Target        = (*IOSTarget)(nil)
	_ target.Describer     = (*IOSTarget)(nil)
	_ target.Actuator      = (*IOSTarget)(nil)
	_ target.ScreenSizer   = (*IOSTarget)(nil)
	_ target.Screenshotter = (*IOSTarget)(nil)
	_ target.Inspector     = (*IOSTarget)(nil)
	_ target.AppInstaller  = (*IOSTarget)(nil)
	_ target.Launcher      = (*IOSTarget)(nil)
)

// ID returns "limrun:<instanceID>".
func (t *IOSTarget) ID() string { return "limrun:" + t.instanceID }

// Kind returns target.KindCloud.
func (t *IOSTarget) Kind() target.Kind { return target.KindCloud }

// Label returns a human-readable name for the simulator.
func (t *IOSTarget) Label() string {
	if strings.TrimSpace(t.model) == "" {
		return "Limrun iOS"
	}
	return "Limrun " + strings.TrimSpace(t.model)
}

// Open dials the multiplexed WebSocket stream, negotiates stream options, and
// returns a live target.Stream.
func (t *IOSTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	dial := t.dial
	if dial == nil {
		dial = DialWSConn
	}
	conn, err := dial(ctx, t.endpoint, t.token)
	if err != nil {
		return nil, err
	}

	codec := opts.VideoCodec
	if codec == "" {
		codec = "h264"
	}
	startMsg, _ := json.Marshal(wsStreamStartMsg{
		Type:    "stream.start",
		Codec:   codec,
		MaxSize: opts.MaxSize,
		MaxFPS:  opts.MaxFPS,
		BitRate: opts.BitRate,
	})
	if err := conn.Write(ctx, WSMessageText, startMsg); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("limrun: start iOS stream: %s", redactSecrets(err.Error(), t.token))
	}

	t.mu.Lock()
	meta := target.Meta{
		Codec:  codec,
		Width:  t.width,
		Height: t.height,
		Name:   t.Label(),
	}
	prev := t.stream
	s := newIOSStream(conn, t, meta, t.token, t.now)
	t.stream = s
	t.mu.Unlock()

	if prev != nil {
		_ = prev.Close()
	}
	return s, nil
}

func (t *IOSTarget) activeStream() *iosStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stream
}

func (t *IOSTarget) forgetStream(s *iosStream) {
	t.mu.Lock()
	if t.stream == s {
		t.stream = nil
	}
	t.mu.Unlock()
}

func (t *IOSTarget) closeStream() {
	if s := t.activeStream(); s != nil {
		_ = s.Close()
	}
}

func (t *IOSTarget) setDimensions(w, h int, scale float64) {
	t.mu.Lock()
	if w > 0 && h > 0 {
		t.width = w
		t.height = h
	}
	if scale > 0 {
		t.scale = scale
	}
	t.mu.Unlock()
}

// Describe reports the iOS simulator metadata.
func (t *IOSTarget) Describe(context.Context) (target.Description, error) {
	form := "phone"
	if strings.Contains(strings.ToLower(t.model), "ipad") {
		form = "tablet"
	}
	return target.Description{
		Form:      form,
		OS:        "ios",
		OSVersion: t.osVersion,
		Transport: "cloud",
	}, nil
}

// ScreenSize returns the simulator's screen dimensions in device pixels.
func (t *IOSTarget) ScreenSize(ctx context.Context) (int, int, error) {
	t.mu.Lock()
	w, h := t.width, t.height
	t.mu.Unlock()
	if w > 0 && h > 0 {
		return w, h, nil
	}
	if t.runCLI != nil {
		out, err := t.execCLI(ctx, "ios", "info", t.instanceID, "--json")
		if err == nil {
			var info limInstanceInfo
			if json.Unmarshal(out, &info) == nil {
				iw, ih := info.dimensions()
				if iw > 0 && ih > 0 {
					t.setDimensions(iw, ih, info.Scale)
					return iw, ih, nil
				}
			}
		}
	}
	return 0, 0, errors.New("limrun: iOS screen size not known yet")
}

// Tap injects a tap at device coordinates (x, y).
func (t *IOSTarget) Tap(ctx context.Context, x, y int) error {
	if s := t.activeStream(); s != nil {
		return s.tap(x, y)
	}
	if t.runCLI != nil {
		_, err := t.execCLI(ctx, "ios", "tap", t.instanceID, "--x", strconv.Itoa(x), "--y", strconv.Itoa(y))
		return err
	}
	return t.sendOneShot(ctx, wsTapMsg{Type: "tap", X: x, Y: y})
}

// Swipe drags from (x1, y1) to (x2, y2) over ms milliseconds.
func (t *IOSTarget) Swipe(ctx context.Context, x1, y1, x2, y2 int, ms int) error {
	if s := t.activeStream(); s != nil {
		return s.swipe(x1, y1, x2, y2, ms)
	}
	if t.runCLI != nil {
		args := []string{
			"ios", "swipe", t.instanceID,
			"--x1", strconv.Itoa(x1), "--y1", strconv.Itoa(y1),
			"--x2", strconv.Itoa(x2), "--y2", strconv.Itoa(y2),
		}
		if ms > 0 {
			args = append(args, "--duration", strconv.Itoa(ms))
		}
		_, err := t.execCLI(ctx, args...)
		return err
	}
	return t.sendOneShot(ctx, wsSwipeMsg{Type: "swipe", X1: x1, Y1: y1, X2: x2, Y2: y2, DurationMs: ms})
}

// TypeText types text into the currently focused field on the simulator.
func (t *IOSTarget) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if s := t.activeStream(); s != nil {
		return s.Text(text)
	}
	if t.runCLI != nil {
		env := append(t.cliEnv(), "LIMRUN_INPUT_TEXT="+text)
		_, err := t.runCLI(ctx, env, "ios", "type", t.instanceID, "--text-env", "LIMRUN_INPUT_TEXT")
		return redactTextError(err, text)
	}
	return redactTextError(t.sendOneShot(ctx, wsTextMsg{Type: "text", Text: text}), text)
}

// PressKey presses a hardware or navigation key on the simulator.
func (t *IOSTarget) PressKey(ctx context.Context, keycode int) error {
	name, ok := iosKeyName(keycode)
	if !ok {
		return fmt.Errorf("limrun: keycode %d not supported on iOS: %w", keycode, target.ErrNoControl)
	}
	if s := t.activeStream(); s != nil {
		return s.pressKey(keycode)
	}
	if t.runCLI != nil {
		_, err := t.execCLI(ctx, "ios", "key", t.instanceID, name)
		return err
	}
	if err := t.sendOneShot(ctx, wsKeyMsg{Type: "key", Action: "down", Key: name, Keycode: int32(keycode)}); err != nil {
		return err
	}
	return t.sendOneShot(ctx, wsKeyMsg{Type: "key", Action: "up", Key: name, Keycode: int32(keycode)})
}

func (t *IOSTarget) sendOneShot(ctx context.Context, v any) error {
	dial := t.dial
	if dial == nil {
		dial = DialWSConn
	}
	conn, err := dial(ctx, t.endpoint, t.token)
	if err != nil {
		return err
	}
	defer conn.Close()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, WSMessageText, b); err != nil {
		return fmt.Errorf("limrun: send control message: %s", redactSecrets(err.Error(), t.token))
	}
	return nil
}

// Screenshot captures a PNG screenshot from the Limrun iOS simulator.
func (t *IOSTarget) Screenshot(ctx context.Context) ([]byte, error) {
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for screenshot")
	}
	dir, err := os.MkdirTemp("", "loupe-limrun-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	outPath := filepath.Join(dir, "screen.png")

	stdout, err := t.execCLI(ctx, "ios", "screenshot", t.instanceID, "--out", outPath)
	if err != nil {
		return nil, err
	}
	if b, rerr := os.ReadFile(outPath); rerr == nil && len(b) > 0 {
		return asPNG(b)
	}
	if len(stdout) > 0 {
		if bytes.HasPrefix(stdout, target.PNGMagic) {
			return stdout, nil
		}
		var resp struct {
			Data  string `json:"data"`
			PNG   string `json:"png"`
			Image string `json:"image"`
		}
		if json.Unmarshal(stdout, &resp) == nil {
			b64 := firstNonEmpty(resp.PNG, resp.Data, resp.Image)
			if b64 != "" {
				dec, derr := base64.StdEncoding.DecodeString(b64)
				if derr != nil {
					return nil, fmt.Errorf("limrun ios screenshot: decode base64: %w", derr)
				}
				return asPNG(dec)
			}
		}
		return asPNG(stdout)
	}
	return nil, errors.New("limrun ios screenshot: empty output")
}

func asPNG(b []byte) ([]byte, error) {
	if bytes.HasPrefix(b, target.PNGMagic) {
		return b, nil
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("limrun ios screenshot: not an image (%d bytes)", len(b))
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Inspect returns the simulator's current accessibility tree as *target.UI.
func (t *IOSTarget) Inspect(ctx context.Context) (*target.UI, error) {
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for inspect")
	}
	out, err := t.execCLI(ctx, "ios", "accessibility", t.instanceID, "--json")
	if err != nil {
		return nil, err
	}
	ui, err := parseIOSHierarchy(out)
	if err != nil {
		return nil, fmt.Errorf("limrun ios accessibility: %w", err)
	}
	t.mu.Lock()
	sw, sh, sc := t.width, t.height, t.scale
	t.mu.Unlock()
	if ui.Width == 0 && sw > 0 {
		ui.Width = sw
	}
	if ui.Height == 0 && sh > 0 {
		ui.Height = sh
	}
	if ui.Scale == 0 && sc > 0 {
		ui.Scale = sc
	}
	return ui, nil
}

// InstallApp installs an iOS .ipa or zipped .app archive onto the simulator.
func (t *IOSTarget) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	if strings.TrimSpace(archive) == "" {
		return nil, errors.New("limrun ios install: archive path is required")
	}
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for install")
	}
	out, err := t.execCLI(ctx, "ios", "install", t.instanceID, archive, "--json")
	if err != nil {
		msg := err.Error()
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "invalid") || strings.Contains(lower, "refused") || strings.Contains(lower, "signature") {
			return nil, &target.InstallError{Code: "INSTALL_FAILED", Reason: msg, Output: t.sanitizeOutput(string(out))}
		}
		return nil, err
	}
	var resp struct {
		BundleID    string `json:"bundleId"`
		BundleIDAlt string `json:"bundle_id"`
		Output      string `json:"output"`
	}
	if json.Unmarshal(out, &resp) == nil {
		return &target.AppInstallResult{
			BundleID: firstNonEmpty(resp.BundleID, resp.BundleIDAlt),
			Output:   t.sanitizeOutput(firstNonEmpty(resp.Output, strings.TrimSpace(string(out)))),
		}, nil
	}
	return &target.AppInstallResult{Output: t.sanitizeOutput(strings.TrimSpace(string(out)))}, nil
}

// CheckLaunch validates an iOS bundle ID and rejects non-empty Android activities.
func (t *IOSTarget) CheckLaunch(app, activity string) error {
	if !ios.ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	if activity != "" {
		return fmt.Errorf("%w: an iOS app has no activity", target.ErrBadLaunchName)
	}
	return nil
}

// Launch opens an installed app by its bundle ID.
func (t *IOSTarget) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for launch")
	}
	out, err := t.execCLI(ctx, "ios", "launch", t.instanceID, app, "--json")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not installed") {
			return nil, fmt.Errorf("%w: %v", target.ErrAppNotInstalled, err)
		}
		return nil, err
	}
	var resp struct {
		PID int `json:"pid"`
	}
	_ = json.Unmarshal(out, &resp)
	return &target.LaunchResult{PID: resp.PID}, nil
}

func (t *IOSTarget) cliEnv() []string {
	if t.envFn != nil {
		return t.envFn()
	}
	return nil
}

// sanitizeOutput bounds CLI output returned to API callers and redacts the
// stream token and the API key in every encoded form.
func (t *IOSTarget) sanitizeOutput(s string) string {
	secrets := []string{t.token}
	for _, kv := range t.cliEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok && (strings.HasPrefix(k, "LIM_") || strings.HasPrefix(k, "LIMRUN_")) {
			secrets = append(secrets, v)
		}
	}
	return cloud.Sanitize(s, secrets...)
}

func (t *IOSTarget) execCLI(ctx context.Context, args ...string) ([]byte, error) {
	return t.runCLI(ctx, t.cliEnv(), args...)
}

// parseIOSHierarchy parses Limrun's iOS accessibility JSON into *target.UI.
func parseIOSHierarchy(raw []byte) (*target.UI, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty hierarchy")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	var width, height int
	var scale float64
	if m, ok := v.(map[string]any); ok {
		width = int(math.Round(numOf(m["width"])))
		height = int(math.Round(numOf(m["height"])))
		scale = numOf(m["scale"])
		// Unwrap common container keys when the outer object wraps a nested
		// element object or array rather than being a leaf UI element itself.
		unwrapped := false
		for _, k := range []string{"root", "tree", "hierarchy", "elements", "value"} {
			if inner, exists := m[k]; exists && inner != nil {
				switch inner.(type) {
				case map[string]any, []any:
					v = inner
					unwrapped = true
				}
				if unwrapped {
					break
				}
			}
		}
	}

	root, err := parseIOSValue(v)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errors.New("empty hierarchy")
	}
	if width <= 0 {
		width = root.Bounds[2]
	}
	if height <= 0 {
		height = root.Bounds[3]
	}
	return &target.UI{
		Width:  width,
		Height: height,
		Scale:  scale,
		Root:   root,
	}, nil
}

const maxIOSDepth = 200

func parseIOSValue(v any) (*target.Node, error) {
	switch x := v.(type) {
	case []any:
		root := &target.Node{Class: "Application"}
		for _, elem := range x {
			m, ok := elem.(map[string]any)
			if !ok {
				return nil, errors.New("hierarchy list contains non-object element")
			}
			root.Children = append(root.Children, iosJSONNode(m, 1))
		}
		switch len(root.Children) {
		case 0:
			return nil, nil
		case 1:
			return root.Children[0], nil
		}
		for _, c := range root.Children {
			root.Bounds[2] = max(root.Bounds[2], c.Bounds[2])
			root.Bounds[3] = max(root.Bounds[3], c.Bounds[3])
		}
		root.Center = [2]int{root.Bounds[2] / 2, root.Bounds[3] / 2}
		return root, nil
	case map[string]any:
		return iosJSONNode(x, 0), nil
	default:
		return nil, errors.New("hierarchy must be a JSON object or array")
	}
}

func iosJSONNode(m map[string]any, depth int) *target.Node {
	get := func(k string) (string, bool) {
		v, ok := m[k]
		if !ok || v == nil {
			return "", false
		}
		switch x := v.(type) {
		case string:
			return x, true
		case bool:
			return strconv.FormatBool(x), true
		case json.Number:
			return x.String(), true
		}
		return "", false
	}

	rawClass := firstKey(get, "type", "elementType", "role", "AXRole", "class", "className")
	class := strings.TrimPrefix(rawClass, "XCUIElementType")
	class = strings.TrimPrefix(class, "AX")

	n := &target.Node{
		Class: class,
		ID:    firstKey(get, "AXUniqueId", "identifier", "accessibilityIdentifier", "rawIdentifier", "id"),
		Text:  strings.TrimSpace(firstKey(get, "AXLabel", "label", "title", "text")),
		Value: firstKey(get, "AXValue", "value"),
	}
	if desc := firstKey(get, "AXDescription", "description", "name"); desc != "" && desc != n.Text && desc != n.ID {
		n.Desc = desc
	}
	if v, ok := get("enabled"); ok && (v == "false" || v == "0") {
		n.Disabled = true
	}
	if v, ok := get("isEnabled"); ok && (v == "false" || v == "0") {
		n.Disabled = true
	}
	if v, ok := get("selected"); ok && v == "true" {
		n.Selected = true
	}
	if v, ok := get("focused"); ok && v == "true" {
		n.Focused = true
	}
	if v, ok := get("hasFocus"); ok && v == "true" {
		n.Focused = true
	}

	switch class {
	case "Button", "Cell", "Link", "Switch", "TextField", "SecureTextField", "SearchField",
		"TextView", "Tab", "MenuItem", "SegmentedControl", "Slider", "Stepper", "Key", "Toggle":
		n.Clickable = true
	case "ScrollView", "Table", "CollectionView", "WebView":
		n.Scrollable = true
	}
	if class == "SecureTextField" {
		n.Password = true
	}

	f, _ := frameOf(m)
	x0, y0 := int(math.Round(f[0])), int(math.Round(f[1]))
	x1, y1 := int(math.Round(f[0]+f[2])), int(math.Round(f[1]+f[3]))
	n.Bounds = [4]int{x0, y0, x1, y1}
	n.Center = [2]int{(x0 + x1) / 2, (y0 + y1) / 2}

	if depth >= maxIOSDepth {
		return n
	}
	for _, key := range []string{"children", "subelements", "elements"} {
		if kids, ok := m[key].([]any); ok {
			for _, k := range kids {
				if km, ok := k.(map[string]any); ok {
					n.Children = append(n.Children, iosJSONNode(km, depth+1))
				}
			}
			break
		}
	}
	return n
}

func firstKey(get func(string) (string, bool), keys ...string) string {
	for _, k := range keys {
		if v, ok := get(k); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func frameOf(m map[string]any) ([4]float64, bool) {
	for _, k := range []string{"frame", "rect", "bounds", "AXFrame"} {
		switch f := m[k].(type) {
		case map[string]any:
			w := numOf(f["width"])
			if w == 0 {
				w = numOf(f["w"])
			}
			h := numOf(f["height"])
			if h == 0 {
				h = numOf(f["h"])
			}
			return [4]float64{numOf(f["x"]), numOf(f["y"]), w, h}, true
		case string:
			// "{{x, y}, {w, h}}", NSStringFromCGRect.
			var r [4]float64
			s := strings.NewReplacer("{", " ", "}", " ", ",", " ").Replace(f)
			if fs := strings.Fields(s); len(fs) == 4 {
				for i, p := range fs {
					r[i], _ = strconv.ParseFloat(p, 64)
				}
				return r, true
			}
		}
	}
	if _, ok := m["width"]; ok {
		return [4]float64{numOf(m["x"]), numOf(m["y"]), numOf(m["width"]), numOf(m["height"])}, true
	}
	return [4]float64{}, false
}

func numOf(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}
