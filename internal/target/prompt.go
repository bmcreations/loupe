package target

import (
	"context"
	"errors"
	"strings"
)

// Prompt is a system permission prompt on screen: the operating system asking
// whether an app may use something, not an alert the app drew. Until it is
// answered the app behind it gets no input.
type Prompt struct {
	// ID names this appearance of the prompt. The HTTP server that owns the
	// target assigns it; a target leaves it empty.
	ID string
	// The owner sets AnsweredBy and, for a rule, the choice to recheck
	// before tapping. A peer carries only AnsweredBy.
	AnsweredBy, RuleChoice string
	// App is the asking app: its package on Android, and on iOS its name as
	// the prompt shows it, the only name the prompt carries.
	App string
	// Permission is loupe's name for what is asked, the same on both
	// platforms ("contacts", "location"), or PromptUnknown.
	Permission string
	// Message is the prompt's title as shown.
	Message string
	Choices []PromptChoice
}

// PromptChoice is one of a prompt's buttons.
type PromptChoice struct {
	// Name is what the button does ("allow", "deny", "allowOnce"), the same in
	// every language. A button loupe does not recognise is named by its label.
	Name   string
	Label  string
	Bounds [4]int
	Center [2]int
	// Node is the button as the tree had it, without its children. It is nil
	// for a peer target's prompt.
	Node *Node
}

// PromptUnknown is the Permission of a prompt whose text matched no permission.
const PromptUnknown = "unknown"

// ErrScreenBetween is FindPrompt finding neither a prompt nor an app: one is
// closing, or a system sheet is up that the tree does not cover.
var ErrScreenBetween = errors.New("the screen shows neither a prompt nor an app")

// Prompter is implemented by targets that can tell a system permission prompt
// from the app under it.
type Prompter interface {
	// PromptIn finds the prompt in a tree already read, or returns nil.
	PromptIn(ctx context.Context, ui *UI) *Prompt
	// FindPrompt looks at the screen now, by the cheapest check the target
	// has. A nil prompt and a nil error mean none is up. ErrScreenBetween
	// means the screen cannot be told yet.
	FindPrompt(ctx context.Context) (*Prompt, error)
}

// Choice finds a choice by name, or nil.
func (p *Prompt) Choice(name string) *PromptChoice {
	for i := range p.Choices {
		if p.Choices[i].Name == name {
			return &p.Choices[i]
		}
	}
	return nil
}

// ChoiceAt finds the choice whose button holds the point, or nil.
func (p *Prompt) ChoiceAt(x, y int) *PromptChoice {
	for i := range p.Choices {
		b := p.Choices[i].Bounds
		if x >= b[0] && x < b[2] && y >= b[1] && y < b[3] {
			return &p.Choices[i]
		}
	}
	return nil
}

// ChoiceNames lists the choices in the order they are drawn.
func (p *Prompt) ChoiceNames() []string {
	out := make([]string, len(p.Choices))
	for i := range p.Choices {
		out[i] = p.Choices[i].Name
	}
	return out
}

// Fingerprint is what the prompt shows, equal for two reads of the same one.
// It leaves out positions, which move while a prompt animates in, and App and
// Permission, which can take further reads that may fail. Two apps with one
// display name show the same prompt, so a caller telling prompts apart
// compares App too.
func (p *Prompt) Fingerprint() string {
	parts := []string{p.Message}
	for _, c := range p.Choices {
		parts = append(parts, c.Label)
	}
	return strings.Join(parts, "\x00")
}

// AddChoice appends a button. Names stay unique: a second button that would
// take a name already used is named by its label.
func (p *Prompt) AddChoice(name string, n *Node) {
	label := strings.TrimSpace(n.Text)
	if name == "" || p.Choice(name) != nil {
		name = label
	}
	if name == "" || p.Choice(name) != nil {
		return
	}
	p.Choices = append(p.Choices, PromptChoice{Name: name, Label: label, Bounds: n.Bounds, Center: n.Center, Node: n.Leaf()})
}

// PromptText is a prompt title as the system stores it, split around the
// app's name.
type PromptText struct {
	Before, After string
}

// ParsePromptText splits a title at its placeholder: %@ on iOS, %1$s on
// Android. ok is false for a title with no placeholder or more than one, and
// for one with too little text around it to identify anything.
func ParsePromptText(s string) (t PromptText, ok bool) {
	for _, bold := range []string{"<b>", "</b>"} {
		s = strings.ReplaceAll(s, bold, "")
	}
	for _, ph := range []string{"%1$@", "%1$s", "%s"} {
		s = strings.ReplaceAll(s, ph, "%@")
	}
	if strings.Count(s, "%@") != 1 {
		return t, false
	}
	t.Before, t.After, _ = strings.Cut(cleanPromptText(s), "%@")
	return t, t.Literal() >= 4
}

// Literal is how many characters of the title are its own, not the app's.
func (t PromptText) Literal() int {
	return len([]rune(t.Before)) + len([]rune(t.After))
}

// Match returns the app name when shown is this title.
func (t PromptText) Match(shown string) (app string, ok bool) {
	shown = cleanPromptText(shown)
	if len(shown) <= len(t.Before)+len(t.After) ||
		!strings.HasPrefix(shown, t.Before) || !strings.HasSuffix(shown, t.After) {
		return "", false
	}
	return shown[len(t.Before) : len(shown)-len(t.After)], true
}

// cleanPromptText drops what a title can gain or lose between the strings file
// and the accessibility tree: invisible direction marks, no-break spaces and
// spaces at the ends (Apple's own strings have a trailing one in places).
func cleanPromptText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == 0x200e || r == 0x200f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069):
			return -1
		case r == 0x00a0 || r == 0x202f:
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}
