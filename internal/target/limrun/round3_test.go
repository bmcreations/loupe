package limrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// recordingCLI notes every argv it sees and answers from reply.
type recordingCLI struct {
	mu    sync.Mutex
	calls [][]string
	reply func(args []string) ([]byte, error)
}

func (r *recordingCLI) run(_ context.Context, _ []string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, slices.Clone(args))
	r.mu.Unlock()
	if r.reply != nil {
		return r.reply(args)
	}
	return []byte(`{}`), nil
}

func (r *recordingCLI) find(verb string) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out [][]string
	for _, c := range r.calls {
		if len(c) >= 2 && c[1] == verb {
			out = append(out, c)
		}
	}
	return out
}

func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Finding 7a: `lim android create` connects and daemonises a tunnel of its own
// by default. loupe owns the one tunnel, so create must say --no-connect, and
// exactly one tunnel may be started for the session.
func TestAndroidCreateIsNoConnectWithOneManagedTunnel(t *testing.T) {
	var creates [][]string
	var cmu sync.Mutex
	var tunnels atomic.Int32
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_one1"}`), nil }}
	p := newLimProvider(t, Config{
		RunCLI: func(ctx context.Context, env []string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "android" && args[1] == "create" {
				cmu.Lock()
				creates = append(creates, slices.Clone(args))
				cmu.Unlock()
			}
			return cli.run(ctx, env, args...)
		},
		StartTunnel: func(ctx context.Context, env []string, id string) (string, func() error, error) {
			tunnels.Add(1)
			return loopbackTunnel(nil)(ctx, env, id)
		},
	})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })

	cmu.Lock()
	defer cmu.Unlock()
	if len(creates) != 1 {
		t.Fatalf("create ran %d times: %v", len(creates), creates)
	}
	if !slices.Contains(creates[0], "--no-connect") || slices.Contains(creates[0], "--connect") {
		t.Fatalf("android create %v must carry --no-connect (the CLI connects and daemonises by default)", creates[0])
	}
	if n := tunnels.Load(); n != 1 {
		t.Fatalf("%d managed tunnels started, want exactly 1", n)
	}
}

func iosFixture(t *testing.T, run cliFunc) *IOSTarget {
	t.Helper()
	tgt := newTestIOSTarget(nil)
	tgt.runCLI = strictRun(t, run)
	return tgt
}

// Finding 7b: `ios tap` takes integer points. A pixel coordinate that does not
// divide by the scale must be rounded, never sent as a decimal.
func TestIOSTapCLIFallbackSendsIntegerPoints(t *testing.T) {
	rec := &recordingCLI{}
	tgt := iosFixture(t, rec.run)
	tgt.width, tgt.height = 1179, 2556 // 3 px per point
	tgt.ptWidth, tgt.ptHeight = 393, 852
	tgt.ptProbed = true

	for _, c := range []struct{ x, y, wx, wy int }{
		{301, 602, 100, 201}, // 100.33, 200.67
		{302, 604, 101, 201}, // 100.67, 201.33
		{1, 1, 0, 0},         // 0.33
		{0, 0, 0, 0},
		{1179, 2556, 393, 852},
	} {
		if err := tgt.Tap(context.Background(), c.x, c.y); err != nil {
			t.Fatalf("Tap(%d,%d): %v", c.x, c.y, err)
		}
		taps := rec.find("tap")
		got := taps[len(taps)-1]
		if got[2] != strconv.Itoa(c.wx) || got[3] != strconv.Itoa(c.wy) {
			t.Fatalf("Tap(%d,%d) sent %v, want integer points %d %d", c.x, c.y, got[2:4], c.wx, c.wy)
		}
	}
}

// Finding 7c: launch-app streams the app's logs until it exits unless
// --detach is given, so a launch would hang. The strict grammar refuses it
// without --detach as well.
func TestIOSLaunchIsDetached(t *testing.T) {
	rec := &recordingCLI{reply: func([]string) ([]byte, error) { return []byte(`{"pid":42}`), nil }}
	tgt := iosFixture(t, rec.run)
	res, err := tgt.Launch(context.Background(), "com.example.app", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.PID != 42 {
		t.Fatalf("pid = %d", res.PID)
	}
	calls := rec.find("launch-app")
	if len(calls) != 1 || !slices.Contains(calls[0], "--detach") {
		t.Fatalf("launch-app calls = %v, want one with --detach", calls)
	}
}

// Finding 8: when the stream's size and the accessibility tree disagree about
// orientation the returned tree must still be one consistent space: header,
// bounds, centres, and the inverse (pixel -> point) tap conversion. Both
// rotation directions.
func TestIOSInspectAcrossRotation(t *testing.T) {
	type tc struct {
		name         string
		cachedW      int // stream/create-response size held before the rotation
		cachedH      int
		ptW, ptH     float64 // point size learned before the rotation
		treeW, treeH int     // accessibility tree after the rotation, in points
		child        [4]int  // x, y, w, h in points
		shotW, shotH int     // full-resolution screenshot after the rotation
		wantW, wantH int
		wantBounds   [4]int
		wantCenter   [2]int
		wantTapX     int
		wantTapY     int
	}
	for _, c := range []tc{
		{
			name: "portrait to landscape", cachedW: 1179, cachedH: 2556, ptW: 393, ptH: 852,
			treeW: 852, treeH: 393, child: [4]int{300, 100, 60, 30}, shotW: 2556, shotH: 1179,
			wantW: 2556, wantH: 1179, wantBounds: [4]int{900, 300, 1080, 390}, wantCenter: [2]int{990, 345},
			wantTapX: 330, wantTapY: 115,
		},
		{
			name: "landscape to portrait", cachedW: 2556, cachedH: 1179, ptW: 852, ptH: 393,
			treeW: 393, treeH: 852, child: [4]int{100, 300, 30, 60}, shotW: 1179, shotH: 2556,
			wantW: 1179, wantH: 2556, wantBounds: [4]int{300, 900, 390, 1080}, wantCenter: [2]int{345, 990},
			wantTapX: 115, wantTapY: 330,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &recordingCLI{reply: func(args []string) ([]byte, error) {
				switch args[1] {
				case "ax":
					return []byte(fmt.Sprintf(`{"width":%d,"height":%d,"root":{"type":"XCUIElementTypeApplication",
						"frame":{"x":0,"y":0,"width":%d,"height":%d},
						"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
							"frame":{"x":%d,"y":%d,"width":%d,"height":%d}}]}}`,
						c.treeW, c.treeH, c.treeW, c.treeH, c.child[0], c.child[1], c.child[2], c.child[3])), nil
				case "screenshot":
					if err := os.WriteFile(args[2], pngOf(t, c.shotW, c.shotH), 0o600); err != nil {
						return nil, err
					}
					return nil, nil
				case "tap":
					return []byte(`{}`), nil
				}
				return nil, fmt.Errorf("unexpected %v", args)
			}}
			tgt := iosFixture(t, rec.run)
			tgt.width, tgt.height = c.cachedW, c.cachedH
			tgt.ptWidth, tgt.ptHeight = c.ptW, c.ptH
			tgt.ptProbed = true

			ui, err := tgt.Inspect(context.Background())
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}
			if ui.Width != c.wantW || ui.Height != c.wantH {
				t.Fatalf("header = %dx%d, want %dx%d", ui.Width, ui.Height, c.wantW, c.wantH)
			}
			if w, h, err := tgt.ScreenSize(context.Background()); err != nil || w != ui.Width || h != ui.Height {
				t.Fatalf("ScreenSize = %dx%d (%v), tree header = %dx%d: they must be one space", w, h, err, ui.Width, ui.Height)
			}
			btn := ui.Root.Children[0]
			if btn.Bounds != c.wantBounds || btn.Center != c.wantCenter {
				t.Fatalf("button bounds %v centre %v, want %v %v", btn.Bounds, btn.Center, c.wantBounds, c.wantCenter)
			}
			// The root must span the header in the same space.
			if ui.Root.Bounds[2] != ui.Width || ui.Root.Bounds[3] != ui.Height {
				t.Fatalf("root bounds %v do not fill the %dx%d header", ui.Root.Bounds, ui.Width, ui.Height)
			}
			// Tapping the reported centre lands on the same point as the tree.
			if err := tgt.Tap(context.Background(), btn.Center[0], btn.Center[1]); err != nil {
				t.Fatal(err)
			}
			taps := rec.find("tap")
			got := taps[len(taps)-1]
			if got[2] != strconv.Itoa(c.wantTapX) || got[3] != strconv.Itoa(c.wantTapY) {
				t.Fatalf("tap at centre %v sent %v, want %d %d", btn.Center, got[2:4], c.wantTapX, c.wantTapY)
			}
		})
	}
}

// When even a fresh screenshot cannot be reconciled with the tree (the device
// is mid-rotation) the tree is refused rather than returned in a space the
// viewer does not use.
func TestIOSInspectRefusesUnreconcilableOrientation(t *testing.T) {
	for _, landscapeTree := range []bool{true, false} {
		tw, th, sw, sh := 393, 852, 2556, 1179 // portrait tree, landscape screen
		if landscapeTree {
			tw, th, sw, sh = 852, 393, 1179, 2556
		}
		rec := &recordingCLI{reply: func(args []string) ([]byte, error) {
			switch args[1] {
			case "ax":
				return []byte(fmt.Sprintf(`{"width":%d,"height":%d,"root":{"type":"XCUIElementTypeApplication",
					"frame":{"x":0,"y":0,"width":%d,"height":%d}}}`, tw, th, tw, th)), nil
			case "screenshot":
				return nil, os.WriteFile(args[2], pngOf(t, sw, sh), 0o600)
			}
			return nil, fmt.Errorf("unexpected %v", args)
		}}
		tgt := iosFixture(t, rec.run)
		tgt.width, tgt.height = sw, sh
		tgt.ptWidth, tgt.ptHeight = float64(tw), float64(th)
		tgt.ptProbed = true
		if ui, err := tgt.Inspect(context.Background()); err == nil {
			t.Fatalf("landscapeTree=%v: Inspect returned %dx%d, want a retryable error", landscapeTree, ui.Width, ui.Height)
		} else if !strings.Contains(err.Error(), "orientation") {
			t.Fatalf("landscapeTree=%v: error = %v", landscapeTree, err)
		}
	}
}

// Finding 9b: a state file written by an earlier process names an adb target
// that is not registered here and whose port may belong to another device by
// now. Releasing the orphan must never unregister it.
func TestOrphanReleaseNeverUnregistersSavedTarget(t *testing.T) {
	statePath := t.TempDir() + "/limrun.json"
	if err := cloud.SaveJSON(statePath, []*persistedItem{
		{Key: "k1", SessionID: "and_orph1", Platform: "android", Target: "localhost:5601", State: cloud.StateActive},
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var unregistered []string
	cli := &limCLI{}
	_ = newLimProvider(t, Config{
		StatePath: statePath, RunCLI: cli.run, StartTunnel: loopbackTunnel(nil),
		Unregister: func(id, _ string) { mu.Lock(); unregistered = append(unregistered, id); mu.Unlock() },
	})
	waitFor(t, "orphan deleted", func() bool { return slices.Contains(cli.deletes(), "android:and_orph1") })
	mu.Lock()
	defer mu.Unlock()
	if len(unregistered) != 0 {
		t.Fatalf("orphan release unregistered %v", unregistered)
	}
}

// Finding 9b: a release that keeps failing detaches the local target once, on
// the first attempt. A retry minutes later must not unregister whatever adb
// has put on that port since.
func TestReleaseRetryUnregistersTargetOnce(t *testing.T) {
	var mu sync.Mutex
	delErr := errors.New("upstream 500")
	clk := newTestClock()
	var unreg atomic.Int32
	var unregIDs []string
	cli := &limCLI{
		create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_once1"}`), nil },
		del: func(string, string) error {
			mu.Lock()
			defer mu.Unlock()
			return delErr
		},
	}
	p := newLimProvider(t, Config{
		RunCLI: whoamiCLI(cli), StartTunnel: loopbackTunnel(nil), Now: clk.Now,
		Unregister: func(id, _ string) {
			unreg.Add(1)
			mu.Lock()
			unregIDs = append(unregIDs, id)
			mu.Unlock()
		},
	})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })

	_, _ = p.Stop(context.Background(), resp.Key)
	if n := len(cli.deletes()); n != 1 {
		t.Fatalf("deletes after Stop = %d", n)
	}
	if n := unreg.Load(); n != 1 {
		t.Fatalf("unregistered %d times on the first attempt (%v), want 1", n, unregIDs)
	}
	p.mu.Lock()
	for _, it := range p.items {
		if it.Key == resp.Key && it.Target != "" {
			p.mu.Unlock()
			t.Fatalf("target %q still on the record after the first release attempt", it.Target)
		}
	}
	p.mu.Unlock()

	for i := 0; i < 2; i++ {
		clk.Advance(2 * maxBackoff)
		before := len(cli.deletes())
		p.tick(context.Background())
		waitFor(t, "retry delete", func() bool { return len(cli.deletes()) > before })
		waitFor(t, "release settled", func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.stopping) == 0
		})
	}
	if n := unreg.Load(); n != 1 {
		t.Fatalf("unregistered %d times across retries (%v), want 1", n, unregIDs)
	}
}

// Finding 8, with a stream open: a downscaled stream's size is the space the
// viewer addresses. The refresh must not overwrite it with a native-size
// screenshot; the tree is refused until the stream reports the rotation, and
// then returned in the stream's space.
func TestIOSInspectWithOpenStreamKeepsStreamSpace(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(393, 852))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.width, tgt.height = 590, 1278 // half native, portrait
	tgt.ptWidth, tgt.ptHeight = 393, 852
	tgt.ptProbed = true
	var shots atomic.Int32
	tgt.runCLI = strictRun(t, func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch args[1] {
		case "ax":
			return []byte(`{"width":852,"height":393,"root":{"type":"XCUIElementTypeApplication",
				"frame":{"x":0,"y":0,"width":852,"height":393},
				"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
					"frame":{"x":300,"y":100,"width":60,"height":30}}]}}`), nil
		case "screenshot":
			shots.Add(1)
			return nil, os.WriteFile(args[2], pngOf(t, 2556, 1179), 0o600)
		}
		return nil, fmt.Errorf("unexpected %v", args)
	})
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := tgt.Inspect(context.Background()); err == nil || !strings.Contains(err.Error(), "orientation") {
		t.Fatalf("Inspect before the stream reports the rotation = %v, want the retryable orientation error", err)
	}
	if n := shots.Load(); n != 0 {
		t.Fatalf("%d screenshot(s) taken with a stream open", n)
	}
	if w, h, err := tgt.ScreenSize(context.Background()); err != nil || w != 590 || h != 1278 {
		t.Fatalf("ScreenSize = %dx%d (%v), want the stream's 590x1278", w, h, err)
	}
	if err := tgt.Tap(context.Background(), 100, 100); err != nil {
		t.Fatal(err)
	}
	taps := actionsOf(t, conn, "tap")
	if len(taps) != 1 || taps[0]["screenWidth"] != float64(590) || taps[0]["screenHeight"] != float64(1278) {
		t.Fatalf("stream tap = %v, want the stream's 590x1278 space", taps)
	}

	// The stream reports the rotated frame, half native: now the tree fits.
	tgt.setDimensions(1278, 590, 0)
	ui, err := tgt.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect after the stream rotated: %v", err)
	}
	if ui.Width != 1278 || ui.Height != 590 {
		t.Fatalf("header = %dx%d, want the stream's 1278x590", ui.Width, ui.Height)
	}
	if b := ui.Root.Children[0].Bounds; b[2] > ui.Width || b[3] > ui.Height {
		t.Fatalf("button bounds %v fall outside the %dx%d header", b, ui.Width, ui.Height)
	}
}
