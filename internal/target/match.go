package target

import (
	"errors"
	"fmt"
	"strings"
)

// Match picks a node out of the view hierarchy by what it says rather than
// where it is, so a caller can tap "Sign in" without reading coordinates off
// /api/ui first. Every field set must hold for a node to match.
type Match struct {
	// ID is a resource-id on Android or an accessibility identifier on iOS.
	// A bare Android name ("send") matches any package's ":id/send".
	ID string `json:"id,omitempty"`
	// Text is the node's text. When no node a tap can reach has matching
	// text, it is tried against the content-desc of nodes that have no text:
	// Flutter and React Native put a control's label there on Android, where
	// iOS reports it as text. TextOnly turns that fallback off.
	Text string `json:"text,omitempty"`
	// TextOnly compares Text with node text only, never with a content-desc.
	// It is how a wait tells the screen it is waiting for from an icon on the
	// screen it left that carries the same label as its description. Without
	// Text it does nothing.
	TextOnly bool   `json:"textOnly,omitempty"`
	Desc     string `json:"desc,omitempty"`
	// Contains matches Text and Desc as case-insensitive substrings instead
	// of exactly. ID always matches exactly.
	Contains bool `json:"contains,omitempty"`
	// Index picks one of several matches, in tree order, counting from 0.
	// Without it more than one match is ErrAmbiguousMatch.
	Index *int `json:"index,omitempty"`
	// WaitMs keeps dumping the hierarchy until the node appears, up to this
	// long. Zero looks once.
	WaitMs int `json:"waitMs,omitempty"`
}

// MaxMatchWaitMs bounds Match.WaitMs.
const MaxMatchWaitMs = 20_000

// ErrNoMatch is a Match no on-screen node satisfies.
var ErrNoMatch = errors.New("no node matches")

// ErrAmbiguousMatch is a Match with no Index that more than one node
// satisfies.
var ErrAmbiguousMatch = errors.New("more than one node matches")

// Empty reports whether m names nothing to match on.
func (m Match) Empty() bool {
	return m.ID == "" && m.Text == "" && m.Desc == ""
}

// String is m as a caller wrote it, for errors and traces.
func (m Match) String() string {
	var parts []string
	if m.ID != "" {
		parts = append(parts, fmt.Sprintf("id=%q", m.ID))
	}
	if m.Text != "" {
		parts = append(parts, fmt.Sprintf("text=%q", m.Text))
	}
	if m.Desc != "" {
		parts = append(parts, fmt.Sprintf("desc=%q", m.Desc))
	}
	if m.TextOnly {
		parts = append(parts, "textOnly")
	}
	if m.Contains {
		parts = append(parts, "contains")
	}
	if m.Index != nil {
		parts = append(parts, fmt.Sprintf("index=%d", *m.Index))
	}
	return strings.Join(parts, " ")
}

// FindNodes returns every node under root that m matches, in tree order.
//
// Nodes with no area and nodes simcap marked occluded are left out: a tap at
// their center would land on something else. Uiautomator often stacks a
// Compose node and its host at one rectangle with the same label, so a
// match with the bounds of one already found is the same target and is
// dropped rather than making the match ambiguous.
//
// Text is read from content-desc only when no node a tap can reach matches
// on its text, so a selector that found a node by its text finds the same
// one whatever icons on the screen carry that label as a description.
func FindNodes(root *Node, m Match) []*Node {
	found, _ := FindNodesVia(root, m)
	return found
}

// FindNodesVia is FindNodes, and reports whether the nodes it found matched
// Text with their content-desc. A caller that polls across dumps, or looks in
// one part of the screen, can then weigh those below a node that has the
// text, which a later dump or another part may still show.
func FindNodesVia(root *Node, m Match) (found []*Node, textInDesc bool) {
	if root == nil || m.Empty() {
		return nil, false
	}
	if found = m.find(root, false); len(found) > 0 || m.Text == "" || m.TextOnly {
		return found, false
	}
	found = m.find(root, true)
	return found, len(found) > 0
}

// find walks root for m. With textInDesc, Text is compared with the
// content-desc of nodes whose text is empty, and nodes with text never match.
func (m Match) find(root *Node, textInDesc bool) []*Node {
	var out []*Node
	seen := map[[4]int]bool{}
	var walk func(n *Node)
	walk = func(n *Node) {
		b := n.Bounds
		if m.matches(n, textInDesc) && b[2] > b[0] && b[3] > b[1] && !n.Occluded && !seen[b] {
			seen[b] = true
			out = append(out, n)
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	return out
}

// Pick resolves m against root to the one node it names.
func Pick(root *Node, m Match) (*Node, []*Node, error) {
	n, found, _, err := PickVia(root, m)
	return n, found, err
}

// PickVia is Pick, and reports textInDesc as FindNodesVia does.
func PickVia(root *Node, m Match) (n *Node, found []*Node, textInDesc bool, err error) {
	found, textInDesc = FindNodesVia(root, m)
	switch {
	case len(found) == 0:
		return nil, nil, false, fmt.Errorf("%w: %s", ErrNoMatch, m)
	case m.Index != nil:
		if *m.Index < 0 || *m.Index >= len(found) {
			return nil, found, textInDesc, fmt.Errorf("%w: %s; %d match", ErrNoMatch, m, len(found))
		}
		return found[*m.Index], found, textInDesc, nil
	case len(found) > 1:
		return nil, found, textInDesc, fmt.Errorf("%w: %s matches %d nodes; pass index", ErrAmbiguousMatch, m, len(found))
	}
	return found[0], found, textInDesc, nil
}

func (m Match) matches(n *Node, textInDesc bool) bool {
	if m.ID != "" && n.ID != m.ID && !strings.HasSuffix(n.ID, ":id/"+m.ID) {
		return false
	}
	text := n.Text
	if textInDesc {
		if n.Text != "" {
			return false
		}
		text = n.Desc
	}
	if m.Text != "" && !m.label(text, m.Text) {
		return false
	}
	if m.Desc != "" && !m.label(n.Desc, m.Desc) {
		return false
	}
	return true
}

func (m Match) label(have, want string) bool {
	if m.Contains {
		return strings.Contains(strings.ToLower(have), strings.ToLower(want))
	}
	return have == want
}

// Holds reports whether (x, y) is inside n's bounds, its right and bottom
// edges excluded.
func (n *Node) Holds(x, y int) bool {
	b := n.Bounds
	return x >= b[0] && x < b[2] && y >= b[1] && y < b[3]
}

// NodeAt is the node a tap at (x, y) would reach under root, as near as the
// tree can say: the deepest that holds the point and has an id, text or
// desc that is more than whitespace (an iOS app's root has text " "), or
// the deepest of any kind when none has one. Of siblings that
// overlap it takes the last in tree order, which is drawn on top. Nodes with
// no area and nodes simcap marked occluded are passed over. It is nil when
// nothing under root holds the point.
func NodeAt(root *Node, x, y int) *Node {
	p := PathAt(root, x, y)
	if len(p) == 0 {
		return nil
	}
	return p[len(p)-1]
}

// PathAt is the node NodeAt picks and the nodes that contain it, root
// first. It is nil when nothing under root holds the point.
func PathAt(root *Node, x, y int) []*Node {
	var stack, anyPath, namedPath []*Node
	var walk func(n *Node)
	walk = func(n *Node) {
		b := n.Bounds
		if b[2] <= b[0] || b[3] <= b[1] || n.Occluded || !n.Holds(x, y) {
			return
		}
		stack = append(stack, n)
		anyPath = append(anyPath[:0], stack...)
		if strings.TrimSpace(n.ID+n.Text+n.Desc) != "" {
			namedPath = append(namedPath[:0], stack...)
		}
		for _, c := range n.Children {
			walk(c)
		}
		stack = stack[:len(stack)-1]
	}
	if root != nil {
		walk(root)
	}
	if namedPath != nil {
		return namedPath
	}
	return anyPath
}

// Reaches reports whether a tap at (x, y) under root reaches a node m names:
// the node NodeAt picks or one that contains it. Root itself never counts,
// since it holds every point and an iOS app's root carries the app's name.
// Text falls back to content-desc as FindNodes does, on the nodes on that
// path. It also returns the node NodeAt picks, nil when nothing holds the
// point.
func (m Match) Reaches(root *Node, x, y int) (bool, *Node) {
	path := PathAt(root, x, y)
	if len(path) == 0 {
		return false, nil
	}
	at := path[len(path)-1]
	return m.Names(path[1:]...), at
}

// Names reports whether m names any of ns, looking at each node alone. Text
// falls back to content-desc as FindNodes does.
func (m Match) Names(ns ...*Node) bool {
	return m.matchesAny(ns, false) || (m.Text != "" && !m.TextOnly && m.matchesAny(ns, true))
}

func (m Match) matchesAny(ns []*Node, textInDesc bool) bool {
	for _, n := range ns {
		if m.matches(n, textInDesc) {
			return true
		}
	}
	return false
}

// Leaf is n without its children, for a response that names one node.
func (n *Node) Leaf() *Node {
	c := *n
	c.Children = nil
	return &c
}
