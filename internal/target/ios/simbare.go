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
		_ = fillScreenByHit(ui, func(x, y int) (*target.Node, error) { return s.hitAt(ctx, x, y, ui.Scale) })
	}
}

// fillScreenByHit adds what answers below the status bar to the root, from the
// top down. Each row is tried at its middle, then at either side, where a
// short line of text can sit.
func fillScreenByHit(ui *target.UI, hit func(x, y int) (*target.Node, error)) error {
	seen := map[nodeKey]bool{keyOf(ui.Root): true}
	step := max(1, int(bareStepPt*ui.Scale))
	budget := bareMaxProbes
	for y := int(barePt * ui.Scale); y < ui.Height; y += step {
		for _, x := range []int{ui.Width / 2, ui.Width / 4, ui.Width * 3 / 4} {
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
			// A container can hold more at its sides, a text or a button not.
			if n.Text != "" || n.Value != "" {
				break
			}
		}
	}
	return nil
}
