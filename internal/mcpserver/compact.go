package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// shortClass maps verbose platform class/AX role names to short, unambiguous
// tokens. Matching only uses text, desc and id, never class.
var shortClass = map[string]string{
	// iOS (AX prefix already stripped by simui.go)
	"StaticText":       "Text",
	"Heading":          "Head",
	"TextField":        "Input",
	"TextArea":         "Input",
	"Button":           "Btn",
	"Image":            "Img",
	"CheckBox":         "Check",
	"RadioButton":      "Radio",
	"PopUpButton":      "Popup",
	"ScrollArea":       "Scroll",
	"SegmentedControl": "Segment",
	"NavigationBar":    "NavBar",
	"TabGroup":         "Tabs",
	// Android
	"TextView":             "Text",
	"EditText":             "Input",
	"ImageButton":          "ImgBtn",
	"ImageView":            "Img",
	"RecyclerView":         "List",
	"ScrollView":           "Scroll",
	"HorizontalScrollView": "HScroll",
	"ViewGroup":            "Group",
	"SwitchCompat":         "Switch",
	"ToggleButton":         "Toggle",
	"CompoundButton":       "Check",
}

// implicitClickable lists classes that are inherently interactive, so their
// lines always carry @x,y and omit the redundant "click" flag.
var implicitClickable = map[string]bool{
	"Button":           true,
	"Link":             true,
	"Cell":             true,
	"TextField":        true,
	"TextArea":         true,
	"CheckBox":         true,
	"Switch":           true,
	"RadioButton":      true,
	"PopUpButton":      true,
	"MenuItem":         true,
	"Tab":              true,
	"Slider":           true,
	"Incrementor":      true,
	"SegmentedControl": true,
	"EditText":         true,
	"ImageButton":      true,
	"SwitchCompat":     true,
	"ToggleButton":     true,
	"CompoundButton":   true,
}

// implicitCheckable lists classes that are inherently checkable, so they omit
// the redundant "checkable" flag when unchecked (and still show "checked").
var implicitCheckable = map[string]bool{
	"CheckBox":       true,
	"Switch":         true,
	"SwitchCompat":   true,
	"ToggleButton":   true,
	"CompoundButton": true,
	"RadioButton":    true,
}

func shortRole(class string) string {
	if class == "" {
		return "Node"
	}
	if s, ok := shortClass[class]; ok {
		return s
	}
	return class
}

func isInteractive(n *target.Node) bool {
	return n.Clickable || n.Scrollable || n.Checkable || implicitClickable[n.Class]
}

// compactScreen turns /api/ui's JSON into one line per node an agent could
// tap, match or read. Layout containers that carry nothing but an id (and the
// root Application wrapper when it has children) are dropped and their
// children lifted to their parent's depth; an id-only leaf stays, because it
// may be the only handle a field or icon has.
//
// Anything that fails to parse comes back as it was, so a server change in
// the JSON never costs the agent the screen.
func compactScreen(b []byte) string {
	var s struct {
		Width    int            `json:"width"`
		Height   int            `json:"height"`
		Rotation int            `json:"rotation"`
		Nodes    []*target.Node `json:"nodes"`
		Probed   bool           `json:"probed"`
		// ComposeError is why compose=1 named nothing.
		ComposeError string              `json:"composeError"`
		Prompt       *httpapi.PromptInfo `json:"prompt"`
	}
	if err := json.Unmarshal(b, &s); err != nil || s.Nodes == nil {
		return string(b)
	}
	var w strings.Builder
	fmt.Fprintf(&w, "%dx%d", s.Width, s.Height)
	if s.Rotation != 0 {
		fmt.Fprintf(&w, " rot=%d", s.Rotation)
	}
	if s.Probed {
		w.WriteString(" partial (hit tests)")
	}
	pkg := commonIDPrefix(s.Nodes)
	if pkg != "" {
		fmt.Fprintf(&w, " pkg=%s", strings.TrimSuffix(pkg, ":id/"))
	}
	w.WriteByte('\n')
	if s.ComposeError != "" {
		fmt.Fprintf(&w, "compose: no composables named: %s\n", s.ComposeError)
	}
	if s.Prompt != nil {
		w.WriteString(compactPrompt(s.Prompt) + "\n")
	}
	writeChildren(&w, s.Nodes, 0, pkg)
	return strings.TrimSuffix(w.String(), "\n")
}

// compactPrompt is a permission prompt on one line, with what answer_prompt
// needs: its id and its choices.
func compactPrompt(p *httpapi.PromptInfo) string {
	line := "prompt " + p.ID + " " + p.Permission
	if p.App != "" {
		line += " for " + p.App
	}
	if p.AnsweredBy != "" && p.AnsweredBy != httpapi.PromptAnsweredByAgent {
		line += " answeredBy=" + p.AnsweredBy
	}
	return line + ": " + strings.Join(p.Choices, " | ")
}

// commonIDPrefix is the "package:id/" most of the tree's ids share, so each
// line can drop it. match already takes a bare name, matching it against
// the end of the resource-id.
func commonIDPrefix(nodes []*target.Node) string {
	count := map[string]int{}
	var walk func([]*target.Node)
	walk = func(ns []*target.Node) {
		for _, n := range ns {
			if i := strings.Index(n.ID, ":id/"); i > 0 {
				count[n.ID[:i+len(":id/")]]++
			}
			walk(n.Children)
		}
	}
	walk(nodes)
	best, most := "", 0
	for p, c := range count {
		if c > most || (c == most && p < best) {
			best, most = p, c
		}
	}
	return best
}

func keepCompact(n *target.Node) bool {
	if n.Class == "Application" && len(n.Children) > 0 {
		return false
	}
	if n.Text != "" || n.Desc != "" || n.Value != "" || n.Clickable || n.Scrollable || n.Checkable {
		return true
	}
	return n.ID != "" && len(n.Children) == 0
}

var keyboardKeyIDs = map[string]bool{
	"shift": true, "delete": true, "more": true, "space": true,
	"dictation": true, "nextKeyboard": true,
}

var keyboardReturnIDs = map[string]bool{
	"Return": true, "Search": true, "Done": true, "Go": true, "Send": true,
	"Next": true, "Join": true, "Route": true, "Continue": true,
}

func isKeyboardKey(n *target.Node) bool {
	if n.Class != "Button" || len(n.Children) > 0 {
		return false
	}
	if keyboardKeyIDs[n.ID] || keyboardReturnIDs[n.ID] {
		return true
	}
	return n.ID == "" && len([]rune(n.Text)) == 1
}

func hasFlatKeyboard(ns []*target.Node) (*target.Node, bool) {
	var hasDelete, hasSpace bool
	var singleChar int
	var retKey *target.Node
	for _, n := range ns {
		if n.Class != "Button" || len(n.Children) > 0 {
			continue
		}
		switch {
		case n.ID == "delete":
			hasDelete = true
		case n.ID == "space":
			hasSpace = true
		case keyboardReturnIDs[n.ID]:
			retKey = n
		case n.ID == "" && len([]rune(n.Text)) == 1:
			singleChar++
		}
	}
	return retKey, hasDelete && hasSpace && singleChar >= 10
}

func writeChildren(w *strings.Builder, ns []*target.Node, depth int, pkg string) {
	retKey, flatKB := hasFlatKeyboard(ns)
	emittedKB := false
	for _, c := range ns {
		if flatKB && isKeyboardKey(c) {
			if !emittedKB {
				emittedKB = true
				if depth > 0 {
					w.WriteString(strings.Repeat(" ", depth))
				}
				if retKey != nil {
					fmt.Fprintf(w, "Keyboard #%s @%d,%d\n", retKey.ID, retKey.Center[0], retKey.Center[1])
				} else {
					w.WriteString("Keyboard\n")
				}
			}
			continue
		}
		writeCompact(w, c, depth, pkg)
	}
}

func writeCompact(w *strings.Builder, n *target.Node, depth int, pkg string) {
	if n.Class == "Keyboard" {
		if depth > 0 {
			w.WriteString(strings.Repeat(" ", depth))
		}
		w.WriteString("Keyboard\n")
		return
	}
	next := depth
	if keepCompact(n) {
		if depth > 0 {
			w.WriteString(strings.Repeat(" ", depth))
		}
		w.WriteString(compactLine(n, pkg))
		w.WriteByte('\n')
		next = depth + 1
	}
	writeChildren(w, n.Children, next, pkg)
}

func compactLine(n *target.Node, pkg string) string {
	parts := []string{shortRole(n.Class)}
	if n.Text != "" {
		parts = append(parts, fmt.Sprintf("%q", n.Text))
	}
	if n.Desc != "" && n.Desc != n.Text {
		parts = append(parts, "d="+fmt.Sprintf("%q", n.Desc))
	}
	if n.Value != "" && n.Value != n.Text && !(n.Checkable && (n.Value == "0" || n.Value == "1")) {
		parts = append(parts, "="+fmt.Sprintf("%q", n.Value))
	}
	if n.ID != "" {
		id := n.ID
		if pkg != "" {
			id = strings.TrimPrefix(id, pkg)
		}
		parts = append(parts, "#"+id)
	}
	if n.Composable != "" {
		c := "compose=" + n.Composable
		if n.Source != "" {
			c += "(" + n.Source + ")"
		}
		parts = append(parts, c)
	}
	if isInteractive(n) {
		parts = append(parts, fmt.Sprintf("@%d,%d", n.Center[0], n.Center[1]))
	}
	flag := func(on bool, name string) {
		if on {
			parts = append(parts, name)
		}
	}
	flag(n.Clickable && !implicitClickable[n.Class], "click")
	if n.Scrollable {
		dirs := ""
		if n.ScrollBackward != nil && *n.ScrollBackward {
			dirs += "back"
		}
		if n.ScrollForward != nil && *n.ScrollForward {
			if dirs != "" {
				dirs += ","
			}
			dirs += "fwd"
		}
		if dirs == "" {
			parts = append(parts, "scroll")
		} else {
			parts = append(parts, "scroll:"+dirs)
		}
	}
	flag(n.Checkable && !n.Checked && !implicitCheckable[n.Class], "checkable")
	flag(n.Checked, "checked")
	flag(n.Selected, "selected")
	flag(n.Focused, "focused")
	flag(n.Password, "pw")
	flag(n.Disabled, "disabled")
	flag(n.Occluded, "occluded")
	return strings.Join(parts, " ")
}

// compactMatched summarizes a matched node for terse action acknowledgments.
func compactMatched(n *target.Node) string {
	if n.ID != "" {
		id := n.ID
		if i := strings.Index(id, ":id/"); i > 0 {
			id = id[i+len(":id/"):]
		}
		return "#" + id
	}
	if n.Text != "" {
		return fmt.Sprintf("%q", n.Text)
	}
	if n.Desc != "" {
		return "d=" + fmt.Sprintf("%q", n.Desc)
	}
	return fmt.Sprintf("@%d,%d", n.Center[0], n.Center[1])
}

// compactInputResult turns a successful /api/input JSON response into a terse
// acknowledgment ("ok", "ok #id", "ok swipes=3 atEdge"). launch keeps its full
// JSON so callers can read pid, relaunched, and extension load details.
func compactInputResult(action string, b json.RawMessage) string {
	if action == "launch" {
		return string(b)
	}
	var resp httpapi.InputResponse
	if err := json.Unmarshal(b, &resp); err != nil || !resp.OK {
		return string(b)
	}
	var parts []string
	parts = append(parts, "ok")
	if action == "scroll" {
		parts = append(parts, fmt.Sprintf("swipes=%d", resp.Swipes))
		if resp.AtEdge {
			parts = append(parts, "atEdge")
		}
	}
	if resp.Matched != nil {
		parts = append(parts, compactMatched(resp.Matched))
	}
	if resp.Prompt != nil {
		parts = append(parts, "next "+compactPrompt(resp.Prompt))
	}
	return strings.Join(parts, " ")
}

// compactSequenceNote extracts only non-obvious metadata (launch pid/relaunch
// or scroll atEdge) from a successful /api/sequence response. Ordinary steps
// return "" so the appended screen stands alone without a JSON wrapper.
func compactSequenceNote(b json.RawMessage) string {
	var resp httpapi.SequenceResponse
	if err := json.Unmarshal(b, &resp); err != nil || !resp.OK {
		return string(b)
	}
	var notes []string
	for _, st := range resp.Steps {
		if len(st.Body) == 0 {
			continue
		}
		var in httpapi.InputResponse
		if err := json.Unmarshal(st.Body, &in); err != nil {
			continue
		}
		if in.PID > 0 {
			notes = append(notes, fmt.Sprintf("pid=%d", in.PID))
		}
		if in.Relaunched {
			notes = append(notes, "relaunched")
		}
		if in.AtEdge {
			notes = append(notes, "atEdge")
		}
		if in.Ready != nil {
			notes = append(notes, "ready")
		}
	}
	if len(notes) == 0 {
		return ""
	}
	return "ok " + strings.Join(notes, " ")
}
