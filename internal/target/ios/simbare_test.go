package ios

import (
	"errors"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func bareUI(children ...*target.Node) *target.UI {
	return &target.UI{Width: 1206, Height: 2622, Scale: 3, Root: &target.Node{
		Class: "Application", Text: " ", Bounds: [4]int{0, 0, 1206, 2622}, Children: children,
	}}
}

func at(class, text string, x1, y1, x2, y2 int) *target.Node {
	return &target.Node{Class: class, Text: text, Bounds: [4]int{x1, y1, x2, y2}, Center: [2]int{(x1 + x2) / 2, (y1 + y2) / 2}}
}

func TestBareScreen(t *testing.T) {
	clock := at("StaticText", "10:47 PM", 155, 67, 289, 128)
	named := bareUI(clock)
	named.Root.Text = "Notes"
	for name, c := range map[string]struct {
		ui   *target.UI
		want bool
	}{
		"nothing at all":       {bareUI(), true},
		"only the status bar":  {bareUI(clock), true},
		"the Home Screen":      {bareUI(clock, at("Button", "Maps", 80, 260, 260, 480)), false},
		"a prompt in the tree": {bareUI(at("StaticText", "Allow?", 200, 1291, 1000, 1400)), false},
		"an app with no tree":  {named, false},
		"no tree":              {nil, false},
		"no scale to hit-test": {&target.UI{Root: &target.Node{Text: " "}}, false},
	} {
		if got := bareScreen(c.ui); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The positions are the contacts prompt's second screen on a 402pt simulator,
// with the button that floats over the picker's rows added.
func TestFillScreenByHit(t *testing.T) {
	elements := []*target.Node{ // front to back
		at("Button", "Later", 84, 2370, 1122, 2526),
		at("Button", "Select Contacts", 105, 2135, 1101, 2288),
		at("StaticText", "How do you want to share contacts?", 126, 1505, 743, 1668),
		at("StaticText", "Short", 126, 1400, 400, 1481),
		at("StaticText", "Hank M. Zakroff", 0, 2300, 1158, 2591),
		at("Group", "", 132, 428, 1074, 959),
		at("StaticText", "Left of centre", 126, 1100, 540, 1181),
		at("Group", "Card", 60, 1000, 1146, 1300),
	}
	hits := 0
	hit := func(x, y int) (*target.Node, error) {
		hits++
		for _, n := range elements {
			if b := n.Bounds; x >= b[0] && x < b[2] && y >= b[1] && y < b[3] {
				c := *n
				return &c, nil
			}
		}
		return nil, nil
	}
	ui := bareUI(at("StaticText", "10:47 PM", 155, 67, 289, 128))
	if err := fillScreenByHit(ui, hit); err != nil {
		t.Fatal(err)
	}
	if !ui.Probed {
		t.Error("the tree is not marked as found by hit tests")
	}
	got := map[string]int{}
	for _, n := range ui.Root.Children[1:] {
		got[n.Class+n.Text]++
	}
	for _, n := range elements {
		if got[n.Class+n.Text] != 1 {
			t.Errorf("%s %q added %d times", n.Class, n.Text, got[n.Class+n.Text])
		}
	}
	if len(got) != len(elements) || hits > bareMaxProbes {
		t.Errorf("%d elements from %d hits", len(got), hits)
	}

	ui = bareUI()
	if err := fillScreenByHit(ui, func(int, int) (*target.Node, error) { return nil, errors.New("gone") }); err == nil {
		t.Error("a failed hit test was not reported")
	}
}
