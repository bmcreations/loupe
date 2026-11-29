package target

import "testing"

func TestNodeAtTakesTheDeepestNamedNode(t *testing.T) {
	root := matchTree()
	if n := NodeAt(root, 300, 150); n == nil || n.Class != "TextView" || n.Text != "Sign in" {
		t.Fatalf("NodeAt(300,150) = %+v; want the Sign in TextView", n)
	}
	if n := NodeAt(root, 950, 2250); n == nil || n.ID != "com.acme:id/send" {
		t.Fatalf("NodeAt(950,2250) = %+v; want the send button", n)
	}
}

func TestNodeAtFallsBackToAnUnnamedNode(t *testing.T) {
	root := matchTree()
	if n := NodeAt(root, 800, 1200); n != root {
		t.Fatalf("NodeAt(800,1200) = %+v; want the root, the only node there", n)
	}
	if n := NodeAt(root, 2000, 1200); n != nil {
		t.Fatalf("NodeAt off the screen = %+v; want nil", n)
	}
}

func TestNodeAtTreatsAWhitespaceLabelAsUnnamed(t *testing.T) {
	app := &Node{Class: "Application", Text: " ", Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Class: "Other", Bounds: [4]int{0, 0, 100, 50}},
	}}
	if n := NodeAt(app, 50, 25); n == nil || n.Class != "Other" {
		t.Fatalf("NodeAt(50,25) = %+v; want the deeper unnamed node, not the app root", n)
	}
}

func TestNodeAtSkipsOccludedAndEmptyNodes(t *testing.T) {
	root := matchTree()
	if n := NodeAt(root, 100, 650); n == nil || n.Text == "Behind" {
		t.Fatalf("NodeAt(100,650) = %+v; want something other than the occluded button", n)
	}
	if n := NodeAt(root, 0, 550); n == nil || n.Text == "Hidden" {
		t.Fatalf("NodeAt(0,550) = %+v; want something other than the zero-width node", n)
	}
}

func TestNodeAtTakesTheLastOfOverlappingSiblings(t *testing.T) {
	root := &Node{Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Text: "under", Bounds: [4]int{0, 0, 100, 100}},
		{Text: "over", Bounds: [4]int{0, 0, 100, 100}},
	}}
	if n := NodeAt(root, 50, 50); n == nil || n.Text != "over" {
		t.Fatalf("NodeAt = %+v; want the sibling drawn on top", n)
	}
}

func TestHoldsExcludesTheFarEdges(t *testing.T) {
	n := &Node{Bounds: [4]int{10, 20, 30, 40}}
	for _, c := range []struct {
		x, y int
		want bool
	}{{10, 20, true}, {29, 39, true}, {30, 30, false}, {20, 40, false}, {9, 30, false}} {
		if got := n.Holds(c.x, c.y); got != c.want {
			t.Errorf("Holds(%d,%d) = %v; want %v", c.x, c.y, got, c.want)
		}
	}
}

func TestReachesSkipsARootNamedLikeTheTarget(t *testing.T) {
	// An iOS app's root carries the app's name and holds every point, so a
	// stale point inside the Settings app must not pass expect text Settings.
	app := &Node{Class: "Application", Text: "Settings", Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Class: "StaticText", Text: "No Action", Bounds: [4]int{0, 0, 100, 50}},
	}}
	ok, at := Match{Text: "Settings"}.Reaches(app, 50, 25)
	if ok {
		t.Fatal("Reaches = true; the app root named Settings should not count")
	}
	if at == nil || at.Text != "No Action" {
		t.Fatalf("at = %+v; want the No Action text", at)
	}
}

func TestReachesCountsAnAncestorOfTheNodeHit(t *testing.T) {
	root := &Node{Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Class: "Cell", Desc: "Wi-Fi", Bounds: [4]int{0, 0, 100, 50}, Children: []*Node{
			{Class: "StaticText", Text: "Wi-Fi", Bounds: [4]int{10, 10, 60, 40}},
			{Class: "StaticText", Text: "On", Bounds: [4]int{60, 10, 90, 40}},
		}},
	}}
	if ok, at := (Match{Desc: "Wi-Fi"}).Reaches(root, 70, 20); !ok {
		t.Fatalf("Reaches = false at the cell's On label (at %+v); want the cell to count", at)
	}
}

func TestReachesRefusesASiblingDrawnUnderAnother(t *testing.T) {
	root := &Node{Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Text: "under", Bounds: [4]int{0, 0, 100, 100}},
		{Text: "over", Bounds: [4]int{0, 0, 100, 100}},
	}}
	if ok, _ := (Match{Text: "under"}).Reaches(root, 50, 50); ok {
		t.Fatal("Reaches = true for the covered sibling; the tap lands on the one on top")
	}
	if ok, _ := (Match{Text: "over"}).Reaches(root, 50, 50); !ok {
		t.Fatal("Reaches = false for the sibling on top")
	}
}

func TestReachesFallsBackToDescOnThePath(t *testing.T) {
	root := &Node{Bounds: [4]int{0, 0, 100, 100}, Children: []*Node{
		{Class: "ImageButton", Desc: "Send", Bounds: [4]int{0, 0, 50, 50}},
	}}
	if ok, _ := (Match{Text: "Send"}).Reaches(root, 10, 10); !ok {
		t.Fatal("Reaches = false; text should fall back to the button's content-desc")
	}
	if ok, at := (Match{Text: "Send"}).Reaches(root, 80, 80); ok || at != root {
		t.Fatalf("Reaches off the button = %v, at %+v; want false at the root", ok, at)
	}
}
