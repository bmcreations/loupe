package limrun

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

const rampTree = `{"width":393,"height":852,"scale":3,"root":{"type":"XCUIElementTypeApplication",
	"frame":{"x":0,"y":0,"width":393,"height":852},
	"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
		"frame":{"x":100,"y":200,"width":100,"height":50}}]}}`

// The live instance's picture ramps 300x654 -> 450x978 -> 602x1310 -> 640x1398
// while it settles. /api/ui bounds, /api/input targets and ScreenSize are in
// native device pixels and must not move with it; only a viewer's stream
// coordinates follow the stream, as a fraction of its own frame.
func TestIOSStreamResolutionRampDoesNotMoveNativeSpace(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(393, 852))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	var shots atomic.Int32
	tgt.runCLI = strictRun(t, func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch args[1] {
		case "ax":
			return []byte(rampTree), nil
		case "screenshot":
			shots.Add(1)
			return nil, os.WriteFile(args[2], pngOf(t, 1179, 2556), 0o600)
		}
		return nil, fmt.Errorf("unexpected %v", args)
	})
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	is := st.(*iosStream)
	waitFor(t, "points learned", func() bool {
		tgt.mu.Lock()
		defer tgt.mu.Unlock()
		return tgt.havePointsLocked()
	})

	type snapshot struct {
		w, h          int
		uiW, uiH      int
		bounds        [4]int
		center        [2]int
		tapW, tapH    float64
		tapX, tapY    float64
		swipeDown     map[string]any
		touchX        float64
		touchY        float64
		scrollCoord   any
		nTaps, nSwipe int
	}
	take := func(step string, mw, mh int) snapshot {
		t.Helper()
		var s snapshot
		var err error
		if s.w, s.h, err = tgt.ScreenSize(context.Background()); err != nil {
			t.Fatalf("%s: ScreenSize: %v", step, err)
		}
		ui, err := tgt.Inspect(context.Background())
		if err != nil {
			t.Fatalf("%s: Inspect: %v", step, err)
		}
		s.uiW, s.uiH = ui.Width, ui.Height
		b := ui.Root.Children[0]
		s.bounds, s.center = b.Bounds, b.Center
		if err := tgt.Tap(context.Background(), b.Center[0], b.Center[1]); err != nil {
			t.Fatalf("%s: Tap: %v", step, err)
		}
		if err := tgt.Swipe(context.Background(), b.Center[0], b.Center[1], b.Center[0], b.Center[1]+300, 0); err != nil {
			t.Fatalf("%s: Swipe: %v", step, err)
		}
		taps := actionsOf(t, conn, "tap")
		tap := taps[len(taps)-1]
		s.tapW, s.tapH = tap["screenWidth"].(float64), tap["screenHeight"].(float64)
		s.tapX, s.tapY = tap["x"].(float64), tap["y"].(float64)
		downs := actionsOf(t, conn, "touchDown")
		s.swipeDown = downs[len(downs)-1]
		s.nTaps, s.nSwipe = len(taps), len(downs)

		// A viewer touch at the middle of the stream's own frame.
		if err := st.Touch(target.Touch{Action: target.TouchDown, X: int32(mw / 2), Y: int32(mh / 2)}); err != nil {
			t.Fatalf("%s: Touch: %v", step, err)
		}
		downs = actionsOf(t, conn, "touchDown")
		last := downs[len(downs)-1]
		s.touchX, s.touchY = last["x"].(float64), last["y"].(float64)
		// Lift, so the next step's touch is a new finger rather than a
		// second one the stream ignores.
		if err := st.Touch(target.Touch{Action: target.TouchUp, X: int32(mw / 2), Y: int32(mh / 2)}); err != nil {
			t.Fatalf("%s: Touch up: %v", step, err)
		}
		return s
	}

	// The picture ramps; each step is a new SPS.
	is.updateDimensions(300, 654, 0)
	base := take("300x654", 300, 654)
	if base.w != 1179 || base.h != 2556 || base.uiW != 1179 || base.uiH != 2556 {
		t.Fatalf("native space = %dx%d (ui %dx%d), want 1179x2556", base.w, base.h, base.uiW, base.uiH)
	}
	if base.bounds != [4]int{300, 600, 600, 750} {
		t.Fatalf("bounds = %v, want native [300 600 600 750]", base.bounds)
	}
	if base.tapW != 1179 || base.tapH != 2556 || base.tapX != 450 || base.tapY != 675 {
		t.Fatalf("tap = %v x %v at (%v,%v), want native 1179x2556 at (450,675)", base.tapW, base.tapH, base.tapX, base.tapY)
	}
	// Middle of the frame is the middle of the screen at any ramp step.
	if !near(base.touchX, 196.5) || !near(base.touchY, 426) {
		t.Fatalf("viewer touch = (%v,%v), want (196.5,426)", base.touchX, base.touchY)
	}

	for _, sz := range [][2]int{{450, 978}, {602, 1310}, {640, 1398}} {
		is.updateDimensions(sz[0], sz[1], 0)
		got := take(fmt.Sprintf("%dx%d", sz[0], sz[1]), sz[0], sz[1])
		got.nTaps, got.nSwipe = base.nTaps, base.nSwipe // counters differ by construction
		if !reflect.DeepEqual(got, base) {
			t.Fatalf("ramp to %dx%d moved the native space:\n got  %+v\n base %+v", sz[0], sz[1], got, base)
		}
	}
	if n := shots.Load(); n > 1 {
		t.Fatalf("%d screenshots, want the native size read once", n)
	}

	// The same through the CLI fallback, which has no stream to follow.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	rec := &recordingCLI{reply: func(args []string) ([]byte, error) { return []byte(`{}`), nil }}
	tgt.runCLI = strictRun(t, rec.run)
	if err := tgt.Tap(context.Background(), 450, 675); err != nil {
		t.Fatal(err)
	}
	got := rec.find("tap")
	if len(got) != 1 || got[0][2] != "150" || got[0][3] != "225" {
		t.Fatalf("CLI tap = %v, want points 150 225", got)
	}
}
