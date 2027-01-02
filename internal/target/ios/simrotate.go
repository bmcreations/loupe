package ios

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

var _ target.Rotator = (*Simulator)(nil)

// simOrientations maps Rotator's quarter-turn count (Android's
// Surface.ROTATION_*: counter-clockwise from natural) to CoreDevice's
// DeviceOrientation names. Landscape left is the device turned
// counter-clockwise, so 1 is landscapeLeft and 3 is landscapeRight.
var simOrientations = [4]string{"portrait", "landscapeLeft", "portraitUpsideDown", "landscapeRight"}

func simOrientationName(to int) (string, error) {
	if to < 0 || to > 3 {
		return "", fmt.Errorf("rotation %d out of range [0,3]", to)
	}
	return simOrientations[to], nil
}

// simRotationFromName is the reverse. faceUp, faceDown and unknown (a fresh
// simulator reports unknown) are not turns, so they read as portrait.
func simRotationFromName(name string) int {
	for i, n := range simOrientations {
		if n == name {
			return i
		}
	}
	return 0
}

// simOrientOpenBudget is added to an `orient` command's budget. simcap opens
// CoreDevice's orientation-control capability on the first `orient` a helper
// gets and waits up to 10s for it (orientation.swift), before the call's own
// 5s. With only simInputBudget, the first Rotate after loupe or the helper
// started failed with "no reply in 5s" while the open was still going. A var
// so tests can shrink it.
var simOrientOpenBudget = 10 * time.Second

// Rotate implements Rotator through simcap's `orient set`, which calls
// CoreDevice's orientation-control capability, the one Device Hub's rotate
// buttons use. The video surface does not change size: the content is drawn
// turned inside the same portrait framebuffer (see docs/ios.md).
func (s *Simulator) Rotate(ctx context.Context, to int) error {
	name, err := simOrientationName(to)
	if err != nil {
		return err
	}
	if err := s.requireBooted(); err != nil {
		return err
	}
	_, err = s.input().do(ctx, simOrientOpenBudget, "orient set %s", name)
	return err
}

// Rotation implements Rotator through `orient get`, whose reply is
// "NAME locked|unlocked".
func (s *Simulator) Rotation(ctx context.Context) (int, error) {
	if err := s.requireBooted(); err != nil {
		return 0, err
	}
	// TV and Watch surfaces are already upright. Only a phone or tablet
	// needs its orientation mapped from CoreDevice.
	if form := s.Info().Form; form == target.GroupTV || form == target.GroupWear {
		return 0, nil
	}
	out, err := s.input().do(ctx, simOrientOpenBudget, "orient get")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return 0, fmt.Errorf("orient get: empty reply")
	}
	return simRotationFromName(f[0]), nil
}

// simContentRotation turns a Rotator quarter-turn count (counter-clockwise)
// into DeviceFrame.ContentRotation (clockwise): a simulator turned
// counter-clockwise has its content drawn turned clockwise inside the
// portrait picture, so the client turns the picture back the other way.
func simContentRotation(to int) int {
	return ((4-to)%4 + 4) % 4
}

// contentRotation is the frame's ContentRotation, read from `orient get`.
// A shut-down simulator, or one whose simcap cannot answer, reads as upright:
// a frame drawn upright is what every client got before simulators turned.
// This starts the input process on a single-panel simulator too; any Rotate
// would have.
func (s *Simulator) contentRotation(ctx context.Context) int {
	if s.requireBooted() != nil {
		return 0
	}
	// A CoreDevice lookup can hang (see framePanel), and an upright frame is
	// better than none.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	to, err := s.Rotation(ctx)
	if err != nil {
		return 0
	}
	return simContentRotation(to)
}

// simcap gives the application the framebuffer's size, but its descendants
// are in the app's coordinates. A left turn draws the app clockwise in the
// framebuffer. Rotate both edges of each rectangle, then derive its centre.
func turnAXFrame(n *target.Node, w, h, to int) {
	b := n.Bounds
	if b == [4]int{} {
		return
	}
	switch to {
	case 1:
		b = [4]int{w - b[3], b[0], w - b[1], b[2]}
	case 3:
		b = [4]int{b[1], h - b[2], b[3], h - b[0]}
	default:
		return
	}
	n.Bounds = b
	n.Center = [2]int{(b[0] + b[2]) / 2, (b[1] + b[3]) / 2}
}

// A turned device can still show a portrait-only app or the Home Screen.
// Confirm the turn with a hit outside the element's original bounds before
// applying it to the tree. simcap also tested occlusion at the unturned
// centres, so restore elements that answer at their actual centres.
func (s *Simulator) alignLandscapeTree(ctx context.Context, ui *target.UI, to int) {
	// Work on the descendants only. The root already spans the framebuffer.
	nodes := append([]*target.Node(nil), ui.Root.Children...)
	for i := 0; i < len(nodes); i++ {
		nodes = append(nodes, nodes[i].Children...)
	}

	confirmed := false
	visible := make(map[*target.Node]bool)
	budget := fillMaxProbes
	for _, n := range nodes {
		if confirmed && !n.Occluded {
			continue
		}
		turned := *n
		turnAXFrame(&turned, ui.Width, ui.Height, to)
		if !onScreen(&turned, ui) {
			continue
		}
		x, y := turned.Center[0], turned.Center[1]
		hit, err := s.hitAt(ctx, x, y, ui)
		if err != nil {
			break
		}
		if hit != nil && keyOf(hit) == keyOf(n) {
			visible[n] = true
			// Where the two rectangles overlap, a hit proves visibility
			// once we know the orientation, but cannot tell us the turn.
			b := n.Bounds
			if x < b[0] || x >= b[2] || y < b[1] || y >= b[3] {
				confirmed = true
			}
		}
		budget--
		if budget == 0 {
			break
		}
	}
	if !confirmed {
		return
	}
	ui.Rotation = to
	for _, n := range nodes {
		turnAXFrame(n, ui.Width, ui.Height, to)
		n.Occluded = !onScreen(n, ui) || (n.Occluded && !visible[n])
	}
}
