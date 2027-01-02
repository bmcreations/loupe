package ios

import (
	"context"

	"github.com/bmcreations/loupe/internal/target"
)

// Some system screens run in a process of their own that the tree does not
// reach: the root is SpringBoard's, named by a space, with the status bar's
// items and nothing else. The contacts prompt's second screen, "How do you
// want to share contacts?", is one on iOS 27.2, and so is the contact picker
// it opens. Hit tests answer with their elements.

const (
	// barePt is the height of the status bar, in points: the Dynamic Island's
	// ends at 51 on a 402pt wide simulator.
	barePt = 60
	// bareStepPt is the spacing of rows of probes, in points: under the 27pt
	// of one line of the contacts screen's title.
	bareStepPt = 24
	// bareMaxProbes caps the hit tests, at about 5ms each. The contacts
	// screen takes about 65.
	bareMaxProbes = 200
)

// bareScreen reports whether a tree shows neither an app nor anything of the
// system's below the status bar. It is also what the simulator gives for about
// 0.3 s while a prompt animates out.
func bareScreen(ui *target.UI) bool {
	if ui == nil || ui.Root == nil || ui.Root.Text != " " || ui.Scale <= 0 {
		return false
	}
	for _, n := range ui.Root.Children {
		if n.Bounds[3] > int(barePt*ui.Scale) {
			return false
		}
	}
	return true
}

func (s *Simulator) fillScreen(ctx context.Context, ui *target.UI) {
	if s.canHit(ctx) {
		_ = fillScreenByHit(ui, func(x, y int) (*target.Node, error) { return s.hitAt(ctx, x, y, ui) })
	}
}

// fillScreenByHit adds what answers below the status bar to the root, from the
// top down. Each row is tried at its middle, then at either side, where a
// short line of text can sit, unless the text or button just found reaches it.
func fillScreenByHit(ui *target.UI, hit func(x, y int) (*target.Node, error)) error {
	ui.Probed = true
	seen := map[nodeKey]bool{keyOf(ui.Root): true}
	step := max(1, int(bareStepPt*ui.Scale))
	budget := bareMaxProbes
	for y := int(barePt * ui.Scale); y < ui.Height; y += step {
		var last *target.Node
		for _, x := range []int{ui.Width / 2, ui.Width / 4, ui.Width * 3 / 4} {
			if last != nil && x >= last.Bounds[0] && x < last.Bounds[2] {
				continue
			}
			if budget--; budget < 0 {
				return nil
			}
			n, err := hit(x, y)
			if err != nil {
				return err
			}
			if n == nil {
				continue
			}
			if k := keyOf(n); !seen[k] && onScreen(n, ui) {
				seen[k] = true
				ui.Root.Children = append(ui.Root.Children, n)
			}
			// Anything else can be a container with more at its sides.
			if n.Class == "StaticText" || n.Class == "Button" {
				last = n
			}
		}
	}
	return nil
}

// tvOS and watchOS can name the app yet give no children, even for Settings.
// Probe in screen fractions so 4K and 1080p use the same budget. Include the
// top row (navigation) and both edges. Skip only known leaf interiors, since
// an empty group may span the whole screen. A partial read stays marked Probed.
func fillAppleGrid(ui *target.UI, form string, hit func(x, y int) (*target.Node, error)) error {
	ui.Probed = true
	cols, rows := 22, 20
	if form == target.GroupWear {
		cols, rows = 8, 13
	}
	seen := map[nodeKey]bool{keyOf(ui.Root): true}
	for row := 0; row < rows; row++ {
		y := (2*row + 1) * ui.Height / (2 * rows)
	points:
		for col := 0; col < cols; col++ {
			x := (2*col + 1) * ui.Width / (2 * cols)
			for _, n := range ui.Root.Children {
				if b := n.Bounds; (n.Class == "Button" || n.Class == "StaticText") && x >= b[0] && x < b[2] && y >= b[1] && y < b[3] {
					continue points
				}
			}
			n, err := hit(x, y)
			if err != nil {
				return err
			}
			if n == nil || !onScreen(n, ui) || seen[keyOf(n)] {
				continue
			}
			seen[keyOf(n)] = true
			ui.Root.Children = append(ui.Root.Children, n)
		}
	}
	return nil
}
