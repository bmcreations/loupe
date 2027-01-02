package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// axNode is one element as simcap's `ui` command writes it (simcap's `ax.swift`):
// AXPTranslator's macOS rendering of the iOS accessibility tree, with the
// frame in points.
type axNode struct {
	Role     string    `json:"role"`
	Subrole  string    `json:"subrole"`
	Label    string    `json:"label"`
	Value    string    `json:"value"`
	ID       string    `json:"id"`
	Frame    []float64 `json:"frame"`
	Focused  bool      `json:"focused"`
	Disabled bool      `json:"disabled"`
	Occluded bool      `json:"occluded"`
	Children []*axNode `json:"children"`
}

// Roles an agent would tap. iOS marks tappability with the element's traits,
// and AXPTranslator surfaces those only as the role it picks, so the role is
// the whole signal.
var axClickable = map[string]bool{
	"AXButton": true, "AXLink": true, "AXCell": true, "AXTextField": true,
	"AXTextArea": true, "AXCheckBox": true, "AXRadioButton": true,
	"AXPopUpButton": true, "AXMenuItem": true, "AXTab": true, "AXSlider": true,
	"AXIncrementor": true, "AXSegmentedControl": true,
}

// Inspect implements Inspector through simcap's accessibility dump. It covers
// the frontmost application only, which is what is on screen; SpringBoard is
// the frontmost application on the Home Screen.
//
// Measured on an iPhone 17 simulator, iOS 27.0: about 75ms for the Settings
// root screen, and about 480ms for the first dump from a fresh input process.
func (s *Simulator) Inspect(ctx context.Context) (*target.UI, error) {
	if err := s.requireBooted(); err != nil {
		return nil, err
	}
	w, h, err := s.ScreenSize(ctx)
	if err != nil {
		return nil, err
	}
	ui, err := s.inspect(ctx, w, h)
	if errors.Is(err, errAXNoFrontmost) && !errors.Is(err, errAXStarting) {
		ui, err = s.waitForFrontmost(ctx, w, h)
	}
	if !errors.Is(err, errAXNoFrame) {
		return ui, err
	}
	// An empty root on a simulator whose apps have accessibility turned off
	// reads again once it is on.
	if changed, aerr := s.enableAppAccessibility(ctx); aerr != nil || !changed {
		return ui, err
	}
	return s.inspect(ctx, w, h)
}

// waitForFrontmost reads the tree again every axFrontRetryEvery while simcap
// finds no app in front (#224), for up to axFrontWait and never past ctx. Any
// other answer, the tree or another error, ends the wait. Each dump is bounded
// by axFrontDumpBudget, so a hung one ends there rather than at the helper's
// own timeout. The dump is not bounded by the time left in the wait: a dump
// slower than one retry interval still finishes, and a plain give-up keeps
// the helper. A cut-off stops the helper, so no read starts with less than
// one interval left.
func (s *Simulator) waitForFrontmost(ctx context.Context, w, h int) (*target.UI, error) {
	began := time.Now()
	giveUp := func() error {
		return fmt.Errorf("accessibility dump: %w after %s: an app is still launching or SpringBoard is restarting; retry in a few seconds. If it keeps failing, the simulator's accessibility may be broken (see docs/ios.md)",
			errAXNoFrontmost, time.Since(began).Round(100*time.Millisecond))
	}
	for {
		left := axFrontWait - time.Since(began)
		if left <= 0 {
			return nil, giveUp()
		}
		pause := time.NewTimer(min(axFrontRetryEvery, left))
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil, giveUp()
		case <-pause.C:
		}
		left = axFrontWait - time.Since(began)
		if left < axFrontRetryEvery {
			return nil, giveUp()
		}
		actx, cancel := context.WithTimeout(ctx, axFrontDumpBudget)
		ui, err := s.dumpTree(actx, w, h)
		cut := actx.Err() != nil
		cancel()
		if err == nil {
			s.fillBars(ctx, ui)
			return ui, nil
		}
		if !errors.Is(err, errAXNoFrontmost) && !cut {
			return nil, err
		}
	}
}

func (s *Simulator) inspect(ctx context.Context, w, h int) (*target.UI, error) {
	ui, err := s.dumpTree(ctx, w, h)
	if err != nil {
		return nil, err
	}
	s.fillBars(ctx, ui)
	return ui, nil
}

// dumpTree asks simcap for the tree and parses it.
func (s *Simulator) dumpTree(ctx context.Context, w, h int) (*target.UI, error) {
	out, err := s.input().do(ctx, 0, "ui")
	if err != nil {
		return nil, fmt.Errorf("accessibility dump: %w", err)
	}
	ui, err := parseAXTree([]byte(out), w, h)
	if err != nil {
		return nil, err
	}
	if len(ui.Root.Children) != 0 && s.canHit(ctx) {
		if to, err := s.Rotation(ctx); err == nil && (to == 1 || to == 3) {
			s.alignLandscapeTree(ctx, ui, to)
		}
	}
	return ui, nil
}

// fillBars fills in bars that list no children (simfill.go), or the whole
// screen when it lists nothing (simbare.go). A failed hit test keeps the tree
// as dumped, plus whatever was found before it.
func (s *Simulator) fillBars(ctx context.Context, ui *target.UI) {
	if ui != nil && ui.Root != nil && len(ui.Root.Children) == 0 && ui.Scale > 0 {
		form := s.Info().Form
		if form == target.GroupTV || form == target.GroupWear {
			if s.canHit(ctx) {
				_ = fillAppleGrid(ui, form, func(x, y int) (*target.Node, error) { return s.hitAt(ctx, x, y, ui) })
			}
			return
		}
	}
	if bareScreen(ui) {
		s.fillScreen(ctx, ui)
		return
	}
	if s.canHit(ctx) {
		_ = fillByHit(ui, func(x, y int) (*target.Node, error) { return s.hitAt(ctx, x, y, ui) })
	}
}

// parseAXTree turns simcap's tree into loupe's, in device pixels.
//
// The scale comes from the root: the application element spans the screen, so
// pixels over points is the display scale, 3 on an iPhone 17 (1206 over 402).
// It is rounded because every iOS display scale is a whole number and the
// frame's width is itself a rounded float.
func parseAXTree(raw []byte, width, height int) (*target.UI, error) {
	var root axNode
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("parse accessibility tree: %w", err)
	}
	if len(root.Frame) != 4 || root.Frame[2] <= 0 {
		return nil, fmt.Errorf("%w: %q", errAXNoFrame, root.Role)
	}
	scale := math.Round(float64(width) / root.Frame[2])
	if scale < 1 {
		scale = 1
	}
	return &target.UI{Width: width, Height: height, Root: axToNode(&root, scale), Scale: scale}, nil
}

func axToNode(a *axNode, scale float64) *target.Node {
	n := &target.Node{
		Class: strings.TrimPrefix(a.Role, "AX"),
		ID:    a.ID,
		// The label is what VoiceOver reads and, for a button or a cell, the
		// text drawn on it, so it is the closest thing to Android's text.
		Text: a.Label,
		// A text field's contents, or its placeholder when empty: the Settings
		// search field reads label "" and value "Search".
		Value:      a.Value,
		Clickable:  axClickable[a.Role],
		Scrollable: a.Role == "AXScrollArea",
		Checkable:  a.Role == "AXCheckBox" || a.Subrole == "AXSwitch",
		Focused:    a.Focused,
		Password:   a.Subrole == "AXSecureTextField",
		Disabled:   a.Disabled,
		Occluded:   a.Occluded,
	}
	if n.Checkable {
		// A switch reports its state as its value, "1" or "0".
		n.Checked = a.Value == "1"
	}
	if len(a.Frame) == 4 {
		x1 := int(math.Round(a.Frame[0] * scale))
		y1 := int(math.Round(a.Frame[1] * scale))
		x2 := int(math.Round((a.Frame[0] + a.Frame[2]) * scale))
		y2 := int(math.Round((a.Frame[1] + a.Frame[3]) * scale))
		n.Bounds = [4]int{x1, y1, x2, y2}
		n.Center = [2]int{(x1 + x2) / 2, (y1 + y2) / 2}
	}
	for _, c := range a.Children {
		n.Children = append(n.Children, axToNode(c, scale))
	}
	return n
}
