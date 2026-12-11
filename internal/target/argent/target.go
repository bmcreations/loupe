package argent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Lease describes one acquired Argent Cloud remote iOS simulator slot.
type Lease struct {
	LeaseID   string    `json:"leaseId"`
	UDID      string    `json:"udid,omitempty"`
	Model     string    `json:"model,omitempty"`
	OSVersion string    `json:"osVersion,omitempty"`
	ViewerURL string    `json:"viewerUrl,omitempty"`
	StreamURL string    `json:"streamUrl,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	Scale     float64   `json:"scale,omitempty"`
}

// Target is one leased Argent Cloud iOS simulator exposed as a loupe target.
type Target struct {
	lease      Lease
	runCLI     func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error)
	apiKey     func() string
	dialStream StreamDialer
	trace      func(map[string]any)
	now        func() time.Time

	mu      sync.Mutex
	streams []*argentStream
	// closed is set once the lease is released: no stream opens after that.
	closed bool
}

var (
	_ target.Target        = (*Target)(nil)
	_ target.Describer     = (*Target)(nil)
	_ target.Actuator      = (*Target)(nil)
	_ target.ScreenSizer   = (*Target)(nil)
	_ target.Screenshotter = (*Target)(nil)
	_ target.Inspector     = (*Target)(nil)
	_ target.AppInstaller  = (*Target)(nil)
	_ target.Launcher      = (*Target)(nil)
	_ target.URLOpener     = (*Target)(nil)
	_ target.Terminator    = (*Target)(nil)
)

// ID implements target.Target.
func (t *Target) ID() string { return ProviderID + ":" + t.lease.LeaseID }

// Kind implements target.Target.
func (t *Target) Kind() target.Kind { return target.KindCloud }

// Label implements target.Target.
func (t *Target) Label() string {
	if t.lease.Model != "" {
		return "Argent " + t.lease.Model
	}
	return "Argent iOS"
}

// Lease returns a snapshot of the underlying Argent Cloud lease metadata.
func (t *Target) Lease() Lease { return t.lease }

// Describe implements target.Describer.
func (t *Target) Describe(_ context.Context) (target.Description, error) {
	return target.Description{
		Form:      inferForm(t.lease.Model, ""),
		OS:        "ios",
		OSVersion: t.lease.OSVersion,
		Transport: "cloud",
	}, nil
}

// Open implements target.Target, opening a live H.264 ViewerStream to the
// remote Argent Cloud iOS simulator.
//
// Open never closes a stream opened earlier. An adaptive-bitrate relaunch
// opens the next stream while the current one still feeds viewers, and the
// session closes the old one itself once the swap is committed; closing it
// here would end the session's frame pump before there is anything to swap
// to. Input follows the newest stream, so it moves over on its own.
func (t *Target) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	dial := t.dialStream
	if dial == nil {
		dial = DialWebSocketStream
	}
	var key string
	if t.apiKey != nil {
		key = t.apiKey()
	}
	vs, err := dial(ctx, StreamConfig{
		LeaseID:   t.lease.LeaseID,
		UDID:      t.lease.UDID,
		StreamURL: t.lease.StreamURL,
		ViewerURL: t.lease.ViewerURL,
		APIKey:    key,
		Name:      t.Label(),
		Options:   opts,
		Width:     t.lease.Width,
		Height:    t.lease.Height,
	})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = vs.Close()
		return nil, errors.New("argent: device was released")
	}
	// Registered under the same hold as the closed check, before the reader
	// starts, so a reader that exits at once still finds itself in the list.
	st := newArgentStream(vs, t, t.Label(), t.lease.Width, t.lease.Height, t.now)
	t.streams = append(t.streams, st)
	t.mu.Unlock()
	return st, nil
}

func (t *Target) forgetStream(st *argentStream) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, s := range t.streams {
		if s == st {
			t.streams = slices.Delete(t.streams, i, i+1)
			return
		}
	}
}

func (t *Target) liveStream() *argentStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := len(t.streams); n > 0 {
		return t.streams[n-1]
	}
	return nil
}

func (t *Target) closeAllStreams() {
	t.mu.Lock()
	t.closed = true
	list := append([]*argentStream(nil), t.streams...)
	t.mu.Unlock()
	for _, st := range list {
		_ = st.Close()
	}
}

func (t *Target) requireUDID() (string, error) {
	if !ValidUDID(t.lease.UDID) {
		return "", fmt.Errorf("argent: invalid simulator UDID %q", t.lease.UDID)
	}
	return t.lease.UDID, nil
}

func (t *Target) currentAPIKey() string {
	if t.apiKey != nil {
		return t.apiKey()
	}
	return ""
}

// ScreenSize implements target.ScreenSizer. It reports the active stream's
// dimensions when streaming, else the lease's reported dimensions, falling back
// to reading PNG header dimensions from Screenshot.
func (t *Target) ScreenSize(ctx context.Context) (int, int, error) {
	if st := t.liveStream(); st != nil {
		if m := st.Meta(); m.Width > 0 && m.Height > 0 {
			return m.Width, m.Height, nil
		}
	}
	if t.lease.Width > 0 && t.lease.Height > 0 {
		return t.lease.Width, t.lease.Height, nil
	}
	raw, err := t.Screenshot(ctx)
	if err != nil {
		return 0, 0, err
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return 0, 0, fmt.Errorf("argent screen size: decode png: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, errors.New("argent screen size: empty dimensions")
	}
	return cfg.Width, cfg.Height, nil
}

// Tap implements target.Actuator.
func (t *Target) Tap(ctx context.Context, x, y int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if st := t.liveStream(); st != nil {
		tx, ty := clamp32(x), clamp32(y)
		if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: tx, Y: ty, Pressure: 1}); err != nil {
			return err
		}
		return st.Touch(target.Touch{Action: target.TouchUp, PointerID: 1, X: tx, Y: ty})
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil, "cloud", "input", "tap", udid, strconv.Itoa(x), strconv.Itoa(y))
	if err != nil {
		return cliError("cloud input tap", stderr, err, t.currentAPIKey())
	}
	return nil
}

// Swipe implements target.Actuator.
func (t *Target) Swipe(ctx context.Context, x1, y1, x2, y2, ms int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ms <= 0 {
		ms = 300
	}
	if st := t.liveStream(); st != nil {
		// Intermediate moves are spread over ms, about one per 16ms, so a
		// scroll or a fling sees the gesture speed that was asked for.
		steps := min(max(ms/16, 4), 30)
		interval := time.Duration(ms) * time.Millisecond / time.Duration(steps)
		cancel := func() {
			_ = st.Touch(target.Touch{Action: target.TouchCancel, PointerID: 1, X: clamp32(x2), Y: clamp32(y2)})
		}
		if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: clamp32(x1), Y: clamp32(y1), Pressure: 1}); err != nil {
			return err
		}
		for i := 1; i <= steps; i++ {
			if err := sleepCtx(ctx, interval); err != nil {
				cancel()
				return err
			}
			frac := float64(i) / float64(steps)
			mx := int(math.Round(float64(x1) + frac*float64(x2-x1)))
			my := int(math.Round(float64(y1) + frac*float64(y2-y1)))
			if err := st.Touch(target.Touch{Action: target.TouchMove, PointerID: 1, X: clamp32(mx), Y: clamp32(my), Pressure: 1}); err != nil {
				return err
			}
		}
		return st.Touch(target.Touch{Action: target.TouchUp, PointerID: 1, X: clamp32(x2), Y: clamp32(y2)})
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil,
		"cloud", "input", "swipe", udid,
		strconv.Itoa(x1), strconv.Itoa(y1),
		strconv.Itoa(x2), strconv.Itoa(y2),
		"--duration", strconv.Itoa(ms),
	)
	if err != nil {
		return cliError("cloud input swipe", stderr, err, t.currentAPIKey())
	}
	return nil
}

// sleepCtx waits d or until ctx is done, whichever comes first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-tm.C:
		return nil
	}
}

// TypeText implements target.Actuator. Typed text is never placed in CLI argv
// or traced; headless CLI fallback passes it via ARGENT_INPUT_TEXT in env.
func (t *Target) TypeText(ctx context.Context, s string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	if st := t.liveStream(); st != nil {
		return st.Text(s)
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, []string{envInputText + "=" + s}, "cloud", "input", "text", udid, "--text-env", envInputText)
	if err != nil {
		return cliError("cloud input text", stderr, err, t.currentAPIKey(), s)
	}
	return nil
}

// PressKey implements target.Actuator.
func (t *Target) PressKey(ctx context.Context, keycode int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if st := t.liveStream(); st != nil {
		kc := clamp32(keycode)
		if err := st.Key(target.Key{Action: target.KeyDown, Keycode: kc}); err != nil {
			return err
		}
		return st.Key(target.Key{Action: target.KeyUp, Keycode: kc})
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil, "cloud", "input", "key", udid, strconv.Itoa(keycode))
	if err != nil {
		return cliError("cloud input key", stderr, err, t.currentAPIKey())
	}
	return nil
}

// Screenshot implements target.Screenshotter via
// `argent cloud simctl io <udid> screenshot -`.
func (t *Target) Screenshot(ctx context.Context) ([]byte, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	out, stderr, err := t.runCLI(ctx, nil, "cloud", "simctl", "io", udid, "screenshot", "-")
	if err != nil {
		return nil, cliError("cloud simctl io screenshot", stderr, err, t.currentAPIKey())
	}
	if !bytes.HasPrefix(out, target.PNGMagic) {
		return nil, fmt.Errorf("argent cloud simctl io screenshot: output is not PNG (%d bytes)", len(out))
	}
	return out, nil
}

// Inspect implements target.Inspector by fetching the remote iOS simulator's
// accessibility tree JSON and converting it into a *target.UI in device pixels.
func (t *Target) Inspect(ctx context.Context) (*target.UI, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	out, stderr, err := t.runCLI(ctx, nil, "cloud", "accessibility", udid, "--json")
	if err != nil {
		return nil, cliError("cloud accessibility", stderr, err, t.currentAPIKey())
	}
	var screenW, screenH int
	if st := t.liveStream(); st != nil {
		m := st.Meta()
		screenW, screenH = m.Width, m.Height
	}
	if screenW <= 0 || screenH <= 0 {
		screenW, screenH = t.lease.Width, t.lease.Height
	}
	return ParseAccessibilityTree(out, screenW, screenH)
}

// InstallApp implements target.AppInstaller via
// `argent cloud simctl install <udid> <path>`.
func (t *Target) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	if !ValidPath(archive) {
		return nil, fmt.Errorf("argent simctl install: invalid archive path")
	}
	out, stderr, err := t.runCLI(ctx, nil, "cloud", "simctl", "install", udid, archive)
	text := strings.TrimSpace(redactSecrets(string(out), t.currentAPIKey()))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("argent simctl install: %w", ctx.Err())
		}
		errOut := strings.TrimSpace(redactSecrets(string(stderr), t.currentAPIKey()))
		if errOut == "" {
			errOut = text
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || errOut != "" {
			return nil, &target.InstallError{
				Code:   "simctlInstall",
				Reason: firstUsefulLine(errOut),
				Output: errOut,
			}
		}
		return nil, cliError("cloud simctl install", stderr, err, t.currentAPIKey())
	}
	var meta struct {
		BundleID string `json:"bundleId"`
		Bundle   string `json:"bundle_id"`
	}
	bundleID := ""
	if json.Unmarshal(out, &meta) == nil {
		if meta.BundleID != "" {
			bundleID = meta.BundleID
		} else {
			bundleID = meta.Bundle
		}
	}
	return &target.AppInstallResult{BundleID: bundleID, Output: text}, nil
}

// CheckLaunch implements target.Launcher.
func (t *Target) CheckLaunch(app, activity string) error {
	if !ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	if activity != "" {
		return fmt.Errorf("%w: an iOS app has no activity", target.ErrBadLaunchName)
	}
	return nil
}

// Launch implements target.Launcher via
// `argent cloud simctl launch <udid> <bundleID>`.
func (t *Target) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	out, stderr, err := t.runCLI(ctx, nil, "cloud", "simctl", "launch", udid, app)
	if err != nil {
		combined := strings.ToLower(string(stderr) + " " + string(out))
		if strings.Contains(combined, "not installed") ||
			strings.Contains(combined, "found nothing to launch") ||
			strings.Contains(combined, "fbsopenapplicationerrordomain") {
			return nil, fmt.Errorf("%w: %s", target.ErrAppNotInstalled, app)
		}
		return nil, cliError("cloud simctl launch", stderr, err, t.currentAPIKey())
	}
	return &target.LaunchResult{PID: parseSimctlLaunchPID(string(out), app)}, nil
}

// CheckURL implements target.URLOpener.
func (t *Target) CheckURL(u string) error { return target.CheckURL(u) }

// OpenURL implements target.URLOpener via
// `argent cloud simctl openurl <udid> <url>`.
func (t *Target) OpenURL(ctx context.Context, u string) (*target.LaunchResult, error) {
	if err := target.CheckURL(u); err != nil {
		return nil, err
	}
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	_, stderr, err := t.runCLI(ctx, nil, "cloud", "simctl", "openurl", udid, u)
	if err != nil {
		var exitErr *exec.ExitError
		lower := strings.ToLower(string(stderr))
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 115) ||
			strings.Contains(lower, "lsapplicationworkspaceerrordomain") ||
			strings.Contains(lower, "no application") {
			return nil, fmt.Errorf("%w: %s", target.ErrNoURLHandler, target.RedactURL(u))
		}
		return nil, target.RedactErr(cliError("cloud simctl openurl", stderr, err, t.currentAPIKey()), u)
	}
	return &target.LaunchResult{}, nil
}

// Terminate implements target.Terminator via
// `argent cloud simctl terminate <udid> <bundleID>`.
func (t *Target) Terminate(ctx context.Context, app string) error {
	if !ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil, "cloud", "simctl", "terminate", udid, app)
	if err != nil {
		return cliError("cloud simctl terminate", stderr, err, t.currentAPIKey())
	}
	return nil
}

// parseSimctlLaunchPID parses `<bundleID>: <pid>` printed by `simctl launch`.
func parseSimctlLaunchPID(out, app string) int {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, app+":"); ok {
			if pid, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && pid > 0 {
				return pid
			}
		}
		// Also accept JSON {"pid": 1234} if the CLI wraps simctl output.
		if strings.HasPrefix(line, "{") {
			var doc struct {
				PID int `json:"pid"`
			}
			if json.Unmarshal([]byte(line), &doc) == nil && doc.PID > 0 {
				return doc.PID
			}
		}
	}
	return 0
}

func firstUsefulLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "An error was encountered") && i+1 < len(lines) {
			return strings.TrimSpace(lines[i+1])
		}
	}
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return ""
}

func clamp32(v int) int32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

// Accessibility tree JSON parsing.
//
// Supports both simcap/AXPTranslator-style nodes (role/subrole/label/value/id
// with frame: [x,y,w,h]) and XCTest/idb-style nodes (AXRole/type/AXLabel/title/
// AXUniqueId/AXValue with frame: {"x":..,"y":..,"width":..,"height":..}),
// whether delivered as a single root object or an array of root elements.

type rawAXFrame struct {
	X, Y, W, H float64
	Valid      bool
}

func (f *rawAXFrame) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	if b[0] == '[' {
		var arr []float64
		if err := json.Unmarshal(b, &arr); err != nil {
			return err
		}
		if len(arr) == 4 {
			f.X, f.Y, f.W, f.H, f.Valid = arr[0], arr[1], arr[2], arr[3], true
		}
		return nil
	}
	if b[0] == '{' {
		var obj struct {
			X      float64 `json:"x"`
			Y      float64 `json:"y"`
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
			W      float64 `json:"w"`
			H      float64 `json:"h"`
		}
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		w, h := obj.Width, obj.Height
		if w == 0 {
			w = obj.W
		}
		if h == 0 {
			h = obj.H
		}
		f.X, f.Y, f.W, f.H, f.Valid = obj.X, obj.Y, w, h, true
		return nil
	}
	return nil
}

type rawAXNode struct {
	Role       string       `json:"role"`
	AXRole     string       `json:"AXRole"`
	Type       string       `json:"type"`
	Subrole    string       `json:"subrole"`
	AXSubrole  string       `json:"AXSubrole"`
	Label      string       `json:"label"`
	AXLabel    string       `json:"AXLabel"`
	Title      string       `json:"title"`
	Value      any          `json:"value"`
	AXValue    any          `json:"AXValue"`
	ID         string       `json:"id"`
	AXUniqueID string       `json:"AXUniqueId"`
	Identifier string       `json:"identifier"`
	Frame      rawAXFrame   `json:"frame"`
	AXFrame    rawAXFrame   `json:"AXFrame"`
	Enabled    *bool        `json:"enabled"`
	AXEnabled  *bool        `json:"AXEnabled"`
	Focused    bool         `json:"focused"`
	Disabled   bool         `json:"disabled"`
	Selected   bool         `json:"selected"`
	Occluded   bool         `json:"occluded"`
	Children   []*rawAXNode `json:"children"`
}

var axClickableRoles = map[string]bool{
	"AXButton": true, "Button": true,
	"AXLink": true, "Link": true,
	"AXCell": true, "Cell": true,
	"AXTextField": true, "TextField": true,
	"AXSecureTextField": true, "SecureTextField": true,
	"AXTextArea": true, "TextArea": true,
	"AXCheckBox": true, "CheckBox": true,
	"AXSwitch": true, "Switch": true,
	"AXRadioButton": true, "RadioButton": true,
	"AXPopUpButton": true, "PopUpButton": true,
	"AXMenuItem": true, "MenuItem": true,
	"AXTab": true, "Tab": true,
	"AXSlider": true, "Slider": true,
	"AXIncrementor": true, "Incrementor": true,
	"AXSegmentedControl": true, "SegmentedControl": true,
}

// ParseAccessibilityTree converts iOS accessibility tree JSON into loupe's
// *target.UI in device pixels. If screenW and screenH are non-zero, coordinates
// in points are scaled by round(screenW / root.Width).
func ParseAccessibilityTree(raw []byte, screenW, screenH int) (*target.UI, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("parse accessibility tree: empty input")
	}

	var root *rawAXNode
	switch trimmed[0] {
	case '[':
		var list []*rawAXNode
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("parse accessibility tree: %w", err)
		}
		if len(list) == 0 {
			return nil, errors.New("parse accessibility tree: empty element list")
		}
		if len(list) == 1 {
			root = list[0]
		} else {
			root = &rawAXNode{
				Role:     "AXApplication",
				Frame:    unionAXFrames(list),
				Children: list,
			}
		}
	case '{':
		// Support optional {"tree": ...} or {"root": ...} wrapper as well as a
		// bare root node object.
		var env struct {
			Tree *rawAXNode `json:"tree"`
			Root *rawAXNode `json:"root"`
		}
		if err := json.Unmarshal(trimmed, &env); err == nil && (env.Tree != nil || env.Root != nil) {
			if env.Tree != nil {
				root = env.Tree
			} else {
				root = env.Root
			}
		} else {
			var node rawAXNode
			if err := json.Unmarshal(trimmed, &node); err != nil {
				return nil, fmt.Errorf("parse accessibility tree: %w", err)
			}
			root = &node
		}
	default:
		return nil, errors.New("parse accessibility tree: expected JSON object or array")
	}

	rf := pickFrame(root)
	if !rf.Valid || rf.W <= 0 || rf.H <= 0 {
		return nil, errors.New("parse accessibility tree: root element has no valid frame")
	}

	scale := 1.0
	if screenW > 0 {
		scale = math.Round(float64(screenW) / rf.W)
		if scale < 1 {
			scale = 1
		}
	}
	w, h := screenW, screenH
	if w <= 0 {
		w = int(math.Round(rf.W * scale))
	}
	if h <= 0 {
		h = int(math.Round(rf.H * scale))
	}

	return &target.UI{
		Width:  w,
		Height: h,
		Root:   convertAXNode(root, scale),
		Scale:  scale,
	}, nil
}

func pickFrame(n *rawAXNode) rawAXFrame {
	if n.Frame.Valid {
		return n.Frame
	}
	return n.AXFrame
}

func unionAXFrames(nodes []*rawAXNode) rawAXFrame {
	var maxX, maxY float64
	valid := false
	for _, n := range nodes {
		f := pickFrame(n)
		if !f.Valid {
			continue
		}
		valid = true
		if f.X+f.W > maxX {
			maxX = f.X + f.W
		}
		if f.Y+f.H > maxY {
			maxY = f.Y + f.H
		}
	}
	return rawAXFrame{X: 0, Y: 0, W: maxX, H: maxY, Valid: valid}
}

func convertAXNode(a *rawAXNode, scale float64) *target.Node {
	role := firstNonEmpty(a.Role, a.AXRole, a.Type)
	subrole := firstNonEmpty(a.Subrole, a.AXSubrole)
	label := firstNonEmpty(a.Label, a.AXLabel, a.Title)
	id := firstNonEmpty(a.ID, a.AXUniqueID, a.Identifier)
	val := stringifyAXValue(a.Value)
	if val == "" {
		val = stringifyAXValue(a.AXValue)
	}

	disabled := a.Disabled
	if a.Enabled != nil && !*a.Enabled {
		disabled = true
	}
	if a.AXEnabled != nil && !*a.AXEnabled {
		disabled = true
	}

	checkable := role == "AXCheckBox" || role == "CheckBox" ||
		role == "AXSwitch" || role == "Switch" ||
		subrole == "AXSwitch"
	password := role == "AXSecureTextField" || role == "SecureTextField" ||
		subrole == "AXSecureTextField"
	scrollable := role == "AXScrollArea" || role == "ScrollView" ||
		role == "AXTable" || role == "Table" ||
		role == "AXCollectionView" || role == "CollectionView"

	n := &target.Node{
		Class:      strings.TrimPrefix(role, "AX"),
		ID:         id,
		Text:       label,
		Value:      val,
		Clickable:  axClickableRoles[role],
		Scrollable: scrollable,
		Checkable:  checkable,
		Selected:   a.Selected,
		Focused:    a.Focused,
		Password:   password,
		Disabled:   disabled,
		Occluded:   a.Occluded,
	}
	if n.Checkable {
		n.Checked = val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "on")
	}
	if f := pickFrame(a); f.Valid {
		x1 := int(math.Round(f.X * scale))
		y1 := int(math.Round(f.Y * scale))
		x2 := int(math.Round((f.X + f.W) * scale))
		y2 := int(math.Round((f.Y + f.H) * scale))
		n.Bounds = [4]int{x1, y1, x2, y2}
		n.Center = [2]int{(x1 + x2) / 2, (y1 + y2) / 2}
	}
	for _, c := range a.Children {
		if c != nil {
			n.Children = append(n.Children, convertAXNode(c, scale))
		}
	}
	return n
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func stringifyAXValue(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(x)
	}
}
