package revyl

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // a worker may answer a screenshot in JPEG
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// Screenshot runs `revyl device screenshot --out`, which writes the
// worker's image as it came. It is returned as PNG: loupe's screenshot
// callers expect one, and the worker's format is not documented.
func (t *Target) Screenshot(ctx context.Context) ([]byte, error) {
	dir, err := os.MkdirTemp("", "loupe-revyl-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "screen.png")
	if _, err := t.CLI.Run(ctx, nil, "device", "screenshot", "--session-id", t.Session.SessionID, "--out", out); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("revyl device screenshot: %w", err)
	}
	return asPNG(b)
}

// asPNG returns b if it is a PNG, and re-encodes any other image the
// standard library decodes.
func asPNG(b []byte) ([]byte, error) {
	if bytes.HasPrefix(b, target.PNGMagic) {
		return b, nil
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("revyl device screenshot: not an image (%d bytes)", len(b))
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Inspect reads `revyl device hierarchy --json`, which wraps the worker's
// own dump as a string: uiautomator XML on Android, and on iOS a tree
// whose shape Revyl does not document. On 2026-12-03, with CLI v0.2.116,
// an iOS session served a JSON list of elements with AXLabel, AXUniqueId,
// AXValue, type and a frame in points (testdata/revyl/hierarchy-ios.json).
// The reader also takes XCUITest's XML source and WebDriverAgent's field
// names, in case a worker serves those.
//
// Bounds come back in the space an agent's taps go to: stream pixels while
// a viewer has the device open (Tap's coordinates). With no stream they
// are Revyl's device units, points on iOS, which no tap can use until a
// viewer opens the device.
func (t *Target) Inspect(ctx context.Context) (*target.UI, error) {
	out, err := t.CLI.Run(ctx, nil, "device", "hierarchy", "--session-id", t.Session.SessionID, "--json")
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Hierarchy string `json:"hierarchy"`
	}
	if err := json.Unmarshal(out, &wrap); err != nil || strings.TrimSpace(wrap.Hierarchy) == "" {
		return nil, errors.New("revyl device hierarchy: no hierarchy in its answer")
	}
	raw := []byte(strings.TrimSpace(wrap.Hierarchy))
	var ui *target.UI
	if t.Session.Platform == "ios" {
		ui, err = parseIOSHierarchy(raw)
	} else {
		ui, err = target.ParseUI(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("revyl device hierarchy: %w", err)
	}
	sw, sh := t.Session.ScreenWidth, t.Session.ScreenHeight
	if sw <= 0 || sh <= 0 {
		sw, sh = ui.Width, ui.Height
	}
	if st := t.liveStream(); st != nil {
		if m := st.Meta(); m.Width > 0 && m.Height > 0 && sw > 0 && sh > 0 {
			toStream(ui, m, sw, sh)
			return ui, nil
		}
	}
	ui.Width, ui.Height = sw, sh
	return ui, nil
}

// toStream maps ui from a sw x sh device screen onto the stream's pixels:
// scaleTo the other way.
func toStream(ui *target.UI, m target.Meta, sw, sh int) {
	sw, sh = turnedTo(m, sw, sh)
	fx, fy := float64(m.Width)/float64(sw), float64(m.Height)/float64(sh)
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		if n == nil {
			return
		}
		n.Bounds = [4]int{
			int(math.Round(float64(n.Bounds[0]) * fx)), int(math.Round(float64(n.Bounds[1]) * fy)),
			int(math.Round(float64(n.Bounds[2]) * fx)), int(math.Round(float64(n.Bounds[3]) * fy)),
		}
		n.Center = [2]int{(n.Bounds[0] + n.Bounds[2]) / 2, (n.Bounds[1] + n.Bounds[3]) / 2}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(ui.Root)
	ui.Width, ui.Height = m.Width, m.Height
}

// parseIOSHierarchy reads an iOS dump: XML when it starts with "<", JSON
// otherwise. Width and Height are the root's size.
func parseIOSHierarchy(raw []byte) (*target.UI, error) {
	var root *target.Node
	var err error
	if bytes.HasPrefix(raw, []byte("<")) {
		root, err = parseXCUIXML(raw)
	} else {
		root, err = parseIOSJSON(raw)
	}
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errors.New("empty hierarchy")
	}
	return &target.UI{Width: root.Bounds[2], Height: root.Bounds[3], Root: root}, nil
}

// iosNode fills a node from an element's fields, by WebDriverAgent's
// names: type, name, label, value, rawIdentifier, enabled, the frame.
func iosNode(get func(string) (string, bool), x, y, w, h float64) *target.Node {
	str := func(k string) string { v, _ := get(k); return v }
	class := strings.TrimPrefix(firstOf(get, "type", "elementType", "class", "className"), "XCUIElementType")
	n := &target.Node{
		Class: class,
		ID:    firstOf(get, "rawIdentifier", "identifier", "accessibilityIdentifier", "AXUniqueId"),
		Text:  strings.TrimSpace(firstOf(get, "label", "text", "AXLabel")),
		Value: firstOf(get, "value", "AXValue"),
	}
	if name := str("name"); name != "" && name != n.Text && name != n.ID {
		n.Desc = name
	}
	if v, ok := get("enabled"); ok && v == "false" {
		n.Disabled = true
	}
	if v, ok := get("isEnabled"); ok && (v == "false" || v == "0") {
		n.Disabled = true
	}
	if v, ok := get("selected"); ok && v == "true" {
		n.Selected = true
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
	x0, y0 := int(math.Round(x)), int(math.Round(y))
	x1, y1 := int(math.Round(x+w)), int(math.Round(y+h))
	n.Bounds = [4]int{x0, y0, x1, y1}
	n.Center = [2]int{(x0 + x1) / 2, (y0 + y1) / 2}
	return n
}

// firstOf is the first of keys with a value that is not blank: Revyl's
// worker labels an unnamed element " ".
func firstOf(get func(string) (string, bool), keys ...string) string {
	for _, k := range keys {
		if v, ok := get(k); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// parseXCUIXML reads XCUITest's page source: one element per view, named
// for its type, its frame in x, y, width and height attributes.
func parseXCUIXML(raw []byte) (*target.Node, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var stack []*target.Node
	var root *target.Node
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch e := tok.(type) {
		case xml.StartElement:
			attrs := map[string]string{}
			for _, a := range e.Attr {
				attrs[a.Name.Local] = a.Value
			}
			if _, ok := attrs["type"]; !ok {
				attrs["type"] = e.Name.Local
			}
			num := func(k string) float64 { f, _ := strconv.ParseFloat(attrs[k], 64); return f }
			n := iosNode(func(k string) (string, bool) { v, ok := attrs[k]; return v, ok },
				num("x"), num("y"), num("width"), num("height"))
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				p.Children = append(p.Children, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) == 0 && root == nil {
				root = n
			}
		}
	}
	// AppiumAUT and similar wrappers carry no frame; the first framed
	// element below is the app.
	for root != nil && root.Bounds == [4]int{} && len(root.Children) == 1 {
		root = root.Children[0]
	}
	return root, nil
}

// parseIOSJSON reads a JSON tree: an element is an object with a frame
// ("rect" {x,y,width,height}, "frame" the same or "{{x, y}, {w, h}}") and
// children under "children". A {"value": tree} wrapper, WebDriverAgent's
// answer, is unwrapped. A list of elements, which is what Revyl's iOS
// worker serves, is its one element, or a frameless root over several.
func parseIOSJSON(raw []byte) (*target.Node, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if list, ok := v.([]any); ok {
		root := &target.Node{}
		for _, e := range list {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, errors.New("hierarchy list holds a non-object")
			}
			root.Children = append(root.Children, jsonNode(m, 1))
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
	}
	for {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("hierarchy is not a JSON object")
		}
		if _, framed := frameOf(m); framed {
			return jsonNode(m, 0), nil
		}
		inner, ok := m["value"].(map[string]any)
		if !ok {
			inner, ok = m["hierarchy"].(map[string]any)
		}
		if !ok {
			return jsonNode(m, 0), nil
		}
		v = inner
	}
}

const maxIOSDepth = 200

func jsonNode(m map[string]any, depth int) *target.Node {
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
	f, _ := frameOf(m)
	n := iosNode(get, f[0], f[1], f[2], f[3])
	if depth >= maxIOSDepth {
		return n
	}
	kids, _ := m["children"].([]any)
	for _, k := range kids {
		if km, ok := k.(map[string]any); ok {
			n.Children = append(n.Children, jsonNode(km, depth+1))
		}
	}
	return n
}

// frameOf reads an element's x, y, width and height.
func frameOf(m map[string]any) ([4]float64, bool) {
	for _, k := range []string{"rect", "frame", "bounds"} {
		switch f := m[k].(type) {
		case map[string]any:
			return [4]float64{numOf(f["x"]), numOf(f["y"]), numOf(f["width"]), numOf(f["height"])}, true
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
