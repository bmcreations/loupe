package limrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// Fix 1: the LIMRUN_API_KEY alias is passed to the child as LIM_API_KEY.
func TestAliasKeyReachesChildAsLimAPIKey(t *testing.T) {
	t.Setenv("LIM_API_KEY", "")
	t.Setenv("LIMRUN_API_KEY", "lim_alias_value")
	p := newLimProvider(t, Config{})
	env := p.cliEnv()
	if got := extractEnvValue(env, "LIM_API_KEY"); got != "lim_alias_value" {
		t.Fatalf("child LIM_API_KEY = %q, env = %v", got, env)
	}
}

// Fix 2: *.limrun.com and *.limrun.app are allowed, lookalikes are not, and
// status.apiUrl and consoleUrl are parsed and validated.
func TestLimrunHostsAndConsoleURLs(t *testing.T) {
	for _, u := range []string{
		"https://console.limrun.com/instances/x",
		"https://limrun.com/x",
		"https://eu.api.limrun.app/v1",
		"https://limrun.app/",
	} {
		if !limrunURLAllowed(u) {
			t.Errorf("limrunURLAllowed(%q) = false", u)
		}
	}
	for _, u := range []string{
		"http://console.limrun.com/x",
		"https://limrun.app.evil.example/",
		"https://evil-limrun.app/",
		"javascript:alert(1)",
		"",
	} {
		if limrunURLAllowed(u) {
			t.Errorf("limrunURLAllowed(%q) = true", u)
		}
	}

	var info limInstanceInfo
	raw := `{"metadata":{"id":"and_1"},"status":{"apiUrl":"https://api.limrun.app/v1","consoleUrl":"https://console.limrun.com/i/and_1"}}`
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatal(err)
	}
	if got := info.signalingURL(); got != "wss://api.limrun.app/v1/signaling" {
		t.Fatalf("signalingURL = %q", got)
	}
	if got := info.viewerURL(); got != "https://console.limrun.com/i/and_1" {
		t.Fatalf("viewerURL = %q, want the status console URL", got)
	}

	info = limInstanceInfo{}
	raw = `{"id":"and_2","consoleUrl":"https://app.limrun.com/i/and_2","status":{"apiUrl":"https://evil.example/v1"}}`
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatal(err)
	}
	if got := info.viewerURL(); got != "https://app.limrun.com/i/and_2" {
		t.Fatalf("viewerURL = %q, want the top-level console URL", got)
	}
	// A foreign apiUrl still yields a URL; it is the dial that refuses to
	// send a token there (TestSignalingDialHostRules).
	if got := info.signalingURL(); got != "wss://evil.example/v1/signaling" {
		t.Fatalf("signalingURL = %q", got)
	}

	info = limInstanceInfo{ViewerURL: "https://evil.example/x", Status: limStatus{ConsoleURL: "https://evil.example/y"}}
	if got := info.viewerURL(); got != "" {
		t.Fatalf("viewerURL = %q, want foreign hosts dropped", got)
	}
}

func newTestIOSTarget(dial func(context.Context, string, string) (IOSConn, error)) *IOSTarget {
	return &IOSTarget{
		instanceID: "ios_rt",
		endpoint:   "wss://ios-rt.limrun.app/signaling",
		token:      "tok_rt",
		dial:       dial,
		now:        time.Now,
	}
}

// actionsOf is every action of the given type across all performActions
// frames, in order.
func actionsOf(t *testing.T, c *mockIOSConn, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range c.writtenJSON(t) {
		if m["type"] != "performActions" {
			continue
		}
		acts, _ := m["actions"].([]any)
		for _, a := range acts {
			if am, ok := a.(map[string]any); ok && am["type"] == typ {
				out = append(out, am)
			}
		}
	}
	return out
}

func portraitInfo(w, h int) map[string]any {
	return map[string]any{
		"screenWidth": w, "screenHeight": h,
		"displayWidth": w, "displayHeight": h, "orientation": "portrait",
	}
}

func near(a, b float64) bool { return math.Abs(a-b) <= 0.02 }

// Taps pass through in pixels with the pixel space attached; swipes and
// stream touches are converted to points. 1179x2556 px over 393x852 pt is 3
// on both axes.
func TestIOSInputConvertsPixelsToPointsWithReportedScale(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(393, 852))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.width, tgt.height = 1179, 2556
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	waitFor(t, "point size learned", func() bool {
		tgt.mu.Lock()
		defer tgt.mu.Unlock()
		return tgt.havePointsLocked()
	})

	if err := tgt.Tap(context.Background(), 300, 600); err != nil {
		t.Fatal(err)
	}
	if err := tgt.Swipe(context.Background(), 30, 60, 300, 600, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.Touch(target.Touch{Action: target.TouchDown, X: 600, Y: 900}); err != nil {
		t.Fatal(err)
	}
	if err := st.Scroll(target.Scroll{X: 300, Y: 300, VScroll: -1}); err != nil {
		t.Fatal(err)
	}

	tap := actionsOf(t, conn, "tap")
	if len(tap) != 1 || tap[0]["x"] != float64(300) || tap[0]["y"] != float64(600) || tap[0]["screenWidth"] != float64(1179) || tap[0]["screenHeight"] != float64(2556) {
		t.Fatalf("tap = %v, want pixels (300,600) in a 1179x2556 space", tap)
	}
	down, up := actionsOf(t, conn, "touchDown"), actionsOf(t, conn, "touchUp")
	if len(down) != 2 || len(up) != 1 {
		t.Fatalf("touchDown=%v touchUp=%v, want the swipe's and the viewer's down, and the swipe's up", down, up)
	}
	if down[0]["x"] != float64(10) || down[0]["y"] != float64(20) || up[0]["x"] != float64(100) || up[0]["y"] != float64(200) {
		t.Fatalf("swipe = %v ... %v, want points (10,20) to (100,200)", down[0], up[0])
	}
	if down[1]["x"] != float64(200) || down[1]["y"] != float64(300) {
		t.Fatalf("touchDown = %v, want points (200,300)", down[1])
	}
	scroll := actionsOf(t, conn, "scroll")
	if len(scroll) != 1 {
		t.Fatalf("scroll = %v", scroll)
	}
	if c, _ := scroll[0]["coordinate"].([]any); len(c) != 2 || c[0] != float64(100) || c[1] != float64(100) {
		t.Fatalf("scroll coordinate = %v, want points (100,100)", scroll[0]["coordinate"])
	}
}

// With no point size from the stream, Inspect learns it from the accessibility
// root, and from then on input is converted.
func TestIOSScaleDerivedFromAccessibilityRoot(t *testing.T) {
	conn := newMockIOSConn()
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.width, tgt.height = 1179, 2556
	tgt.ptProbed = true // keep Open's background probe out of the pass-through check
	tgt.runCLI = func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return []byte(`{"width":393,"height":852,"root":{"type":"XCUIElementTypeApplication",
			"frame":{"x":0,"y":0,"width":393,"height":852},
			"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
				"frame":{"x":10,"y":100,"width":100,"height":50}}]}}`), nil
	}
	conn.replyFn = sdkReplier(nil)
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Nothing is known yet: a swipe's coordinates pass through.
	if err := tgt.Swipe(context.Background(), 300, 600, 300, 600, 0); err != nil {
		t.Fatal(err)
	}
	ui, err := tgt.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ui.Width != 1179 || ui.Height != 2556 {
		t.Fatalf("ui size = %dx%d, want 1179x2556", ui.Width, ui.Height)
	}
	btn := ui.Root.Children[0]
	if btn.Bounds != [4]int{30, 300, 330, 450} || btn.Center != [2]int{180, 375} {
		t.Fatalf("button bounds = %v center = %v, want pixel bounds", btn.Bounds, btn.Center)
	}
	if ui.Scale != 3 {
		t.Fatalf("ui scale = %v, want 3", ui.Scale)
	}
	if err := tgt.Swipe(context.Background(), 300, 600, 300, 600, 0); err != nil {
		t.Fatal(err)
	}
	downs := actionsOf(t, conn, "touchDown")
	if len(downs) != 2 || downs[0]["x"] != float64(300) || downs[1]["x"] != float64(100) || downs[1]["y"] != float64(200) {
		t.Fatalf("touchDowns = %v, want pass-through then (100,200)", downs)
	}
}

// A stream downscaled by MaxSize is smaller than native. /api/ui and
// /api/input stay in native pixels (the space Screenshot --size full is in),
// and a viewer's stream pixels are converted as a fraction of the stream's own
// frame.
func TestIOSDownscaledStreamKeepsNativeSpace(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(393, 852))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.width, tgt.height, tgt.scale = 1179, 2556, 3 // 393x852 pt screen
	tgt.ptProbed = true
	tgt.runCLI = func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return []byte(`{"width":393,"height":852,"scale":3,"root":{"type":"XCUIElementTypeApplication",
			"frame":{"x":0,"y":0,"width":393,"height":852},
			"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
				"frame":{"x":293,"y":752,"width":100,"height":100}}]}}`), nil
	}
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The stream's SPS reports half native.
	st.(*iosStream).updateDimensions(590, 1278, 0)

	ui, err := tgt.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ui.Width != 1179 || ui.Height != 2556 {
		t.Fatalf("ui size = %dx%d, want native 1179x2556", ui.Width, ui.Height)
	}
	b := ui.Root.Children[0].Bounds
	if b != [4]int{879, 2256, 1179, 2556} {
		t.Fatalf("button bounds %v, want native [879 2256 1179 2556]", b)
	}
	if w, h, err := tgt.ScreenSize(context.Background()); err != nil || w != 1179 || h != 2556 {
		t.Fatalf("ScreenSize = (%d,%d,%v), want native 1179x2556", w, h, err)
	}

	// A viewer touch at the button's centre in the stream's 590x1278 frame, and
	// a swipe at the centre /api/ui reports in native pixels, both hit the
	// button's centre in points: (343, 802).
	if err := st.Touch(target.Touch{Action: target.TouchDown, X: 515, Y: 1203}); err != nil {
		t.Fatal(err)
	}
	c := ui.Root.Children[0].Center
	if err := tgt.Swipe(context.Background(), c[0], c[1], c[0], c[1], 0); err != nil {
		t.Fatal(err)
	}
	downs := actionsOf(t, conn, "touchDown")
	if len(downs) != 2 {
		t.Fatalf("touchDowns = %v", downs)
	}
	for _, m := range downs {
		x, y := m["x"].(float64), m["y"].(float64)
		if x < 342 || x > 344 || y < 801 || y > 803 {
			t.Fatalf("point (%v,%v), want about (343,802)", x, y)
		}
	}
}

// REGRESSION: the stream's aspect is not the screen's, so width and height
// scale by different factors. One factor (taken from either side) puts the
// far edge of the other axis off by tens of pixels.
func TestIOSNonUniformAspectScalesAxesSeparately(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(400, 800))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	// 400x800 pt shown as 600x1000 px: sx = 1.5, sy = 1.25.
	tgt.width, tgt.height = 600, 1000
	tgt.ptProbed = true
	tgt.runCLI = func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return []byte(`{"width":400,"height":800,"root":{"type":"XCUIElementTypeApplication",
			"frame":{"x":0,"y":0,"width":400,"height":800},
			"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
				"frame":{"x":200,"y":400,"width":200,"height":400}}]}}`), nil
	}
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ui, err := tgt.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sx, sy := tgt.scales()
	if sx != 1.5 || sy != 1.25 {
		t.Fatalf("scales = (%v, %v), want (1.5, 1.25)", sx, sy)
	}
	btn := ui.Root.Children[0]
	// x 200..400 pt is 300..600 px; y 400..800 pt is 500..1000 px.
	if btn.Bounds != [4]int{300, 500, 600, 1000} {
		t.Fatalf("bounds = %v, want [300 500 600 1000] (one factor would give [300 600 600 1200] or [250 500 500 1000])", btn.Bounds)
	}
	if ui.Width != 600 || ui.Height != 1000 {
		t.Fatalf("header = %dx%d, want 600x1000", ui.Width, ui.Height)
	}
	// The bottom-right corner in pixels goes back to the screen's corner.
	if err := st.Touch(target.Touch{Action: target.TouchDown, X: 600, Y: 1000}); err != nil {
		t.Fatal(err)
	}
	downs := actionsOf(t, conn, "touchDown")
	if len(downs) != 1 || !near(downs[0]["x"].(float64), 400) || !near(downs[0]["y"].(float64), 800) {
		t.Fatalf("touchDown = %v, want (400,800)", downs)
	}
}

// A rotated device reports its points the other way round from a stream
// still sized for portrait (or the reverse). The factors must pair width with
// width, not 0.5 and 2.
func TestIOSOrientationMismatchSwapsPointAxes(t *testing.T) {
	tgt := newTestIOSTarget(nil)
	tgt.width, tgt.height = 2556, 1179   // landscape stream
	tgt.ptWidth, tgt.ptHeight = 393, 852 // portrait points, read before the rotation
	sx, sy := tgt.scales()
	if !near(sx, 2556.0/852.0) || !near(sy, 1179.0/393.0) {
		t.Fatalf("scales = (%v, %v), want (3, 3)", sx, sy)
	}
	// Matching orientation is left alone.
	tgt.ptWidth, tgt.ptHeight = 852, 393
	sx, sy = tgt.scales()
	if !near(sx, 3) || !near(sy, 3) {
		t.Fatalf("scales = (%v, %v), want (3, 3)", sx, sy)
	}
	// Nothing known: pass through.
	bare := newTestIOSTarget(nil)
	if sx, sy := bare.scales(); sx != 1 || sy != 1 {
		t.Fatalf("scales with nothing known = (%v, %v)", sx, sy)
	}
	// An absurd ratio is not trusted; the reported scale stands.
	odd := newTestIOSTarget(nil)
	odd.width, odd.height, odd.scale = 100, 100, 2
	odd.ptWidth, odd.ptHeight = 1000, 1000
	if sx, sy := odd.scales(); sx != 2 || sy != 2 {
		t.Fatalf("scales with an absurd ratio = (%v, %v), want the reported 2", sx, sy)
	}
}

// Fix 4: a Start, SignIn or SignOut during a credential change is refused.
func TestAccountChangeExcludesStartAndOtherChanges(t *testing.T) {
	t.Setenv("LIM_API_KEY", "")
	t.Setenv("LIMRUN_API_KEY", "")
	creds, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "creds.json"))
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_busy1"}`), nil }}
	p := newLimProvider(t, Config{
		Creds:       creds,
		StartTunnel: loopbackTunnel(nil),
		RunCLI: func(ctx context.Context, env []string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "whoami" {
				once.Do(func() { close(entered) })
				<-release
				return []byte(`{"authenticated":true,"email":"dev@example.test"}`), nil
			}
			return cli.run(ctx, env, args...)
		},
	})

	done := make(chan error, 1)
	go func() {
		_, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "lim_new_key"})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("SignIn never reached whoami")
	}

	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"}); !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("Start during SignIn = %v, want ErrBusy", err)
	}
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "lim_other"}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("second SignIn = %v, want ErrConflict", err)
	}
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut during SignIn = %v, want ErrConflict", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start after SignIn = %v", err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
	if _, err := p.Stop(context.Background(), resp.Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func writeFakeLim(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake lim")
	}
	path := filepath.Join(t.TempDir(), "lim")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func openTunnelWithTimeout(t *testing.T, p *Provider) (string, func() error, error) {
	t.Helper()
	type res struct {
		serial string
		closeF func() error
		err    error
	}
	ch := make(chan res, 1)
	go func() {
		s, c, err := p.openADBTunnel(context.Background(), "and_tun1")
		ch <- res{s, c, err}
	}()
	select {
	case r := <-ch:
		return r.serial, r.closeF, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("openADBTunnel hung")
		return "", nil, nil
	}
}

// Fix 5: a line over 64 KiB neither hangs the startup nor hides the serial.
func TestADBTunnelSurvivesOversizedOutputLine(t *testing.T) {
	long := `head -c 200000 /dev/zero | tr '\0' x; echo`
	t.Run("serial after the long line", func(t *testing.T) {
		bin := writeFakeLim(t, long+"\n"+`echo '{"serial":"127.0.0.1:5601"}'`+"\n"+`exec sleep 30`)
		p := newLimProvider(t, Config{FindCLI: func() string { return bin }})
		serial, closeFn, err := openTunnelWithTimeout(t, p)
		if err != nil {
			t.Fatalf("openADBTunnel: %v", err)
		}
		defer closeFn()
		if serial != "127.0.0.1:5601" {
			t.Fatalf("serial = %q", serial)
		}
	})
	t.Run("no serial then exit", func(t *testing.T) {
		bin := writeFakeLim(t, long)
		p := newLimProvider(t, Config{FindCLI: func() string { return bin }})
		if _, _, err := openTunnelWithTimeout(t, p); err == nil {
			t.Fatal("want an error when the tunnel never reports a serial")
		}
	})
	t.Run("long line then a child that keeps writing", func(t *testing.T) {
		bin := writeFakeLim(t, long+"\n"+`while :; do echo noise; done`)
		p := newLimProvider(t, Config{FindCLI: func() string { return bin }})
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, c, err := p.openADBTunnel(ctx, "and_tun1")
			if c != nil {
				_ = c()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("want an error for a tunnel that never reports a serial")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("openADBTunnel hung on a chatty child")
		}
	})
}

func TestScanTunnelOutput(t *testing.T) {
	huge := strings.Repeat("x", 3*maxTunnelLine)
	var got []string
	err := scanTunnelOutput(strings.NewReader(huge+"\n{\"serial\":\"127.0.0.1:5601\"}\n{\"serial\":\"127.0.0.1:5602\"}\n"), func(s string) { got = append(got, s) })
	if err != nil || !slices.Equal(got, []string{"127.0.0.1:5601"}) {
		t.Fatalf("got %v, err %v; want the first serial once", got, err)
	}
	got = nil
	if err := scanTunnelOutput(strings.NewReader(huge), func(s string) { got = append(got, s) }); err != nil || got != nil {
		t.Fatalf("huge line only: got %v, err %v", got, err)
	}
	boom := errors.New("boom")
	if err := scanTunnelOutput(io.MultiReader(strings.NewReader("x\n"), errReader{boom}), func(string) {}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the reader error", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// Fix 6: Open leaves the previous stream open; the session closes it.
func TestOpenDoesNotClosePreviousStream(t *testing.T) {
	conns := []*mockIOSConn{newMockIOSConn(), newMockIOSConn()}
	var mu sync.Mutex
	n := 0
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) {
		mu.Lock()
		defer mu.Unlock()
		c := conns[n]
		n++
		return c, nil
	})
	s1, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	conns[0].mu.Lock()
	closed := conns[0].closed
	conns[0].mu.Unlock()
	if closed {
		t.Fatal("second Open closed the first stream's connection")
	}
	select {
	case _, ok := <-s1.Frames():
		if !ok {
			t.Fatal("first stream's frames were closed by the second Open")
		}
	default:
	}
	if got := tgt.activeStream(); got != s2 {
		t.Fatalf("active stream = %v, want the newest", got)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	if got := tgt.activeStream(); got != s2 {
		t.Fatal("closing the old stream detached the new one")
	}
}

// Fix 7: SPS and PPS that arrive as separate messages reach the consumer as
// one [SPS][PPS] Config frame ahead of the IDR.
func TestSeparateSPSAndPPSEmitOneConfigBeforeIDR(t *testing.T) {
	conn := newMockIOSConn()
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sc := []byte{0, 0, 0, 1}
	sps := mustHex(t, "6742c0298d681e0227e59080808083c2211a80")
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	delta := []byte{0x41, 0x9a, 0x22, 0x11}
	conn.pushBinary(append(append([]byte(nil), sc...), sps...))
	conn.pushBinary(append(append([]byte(nil), sc...), pps...))
	conn.pushBinary(append(append([]byte(nil), sc...), idr...))
	conn.pushBinary(append(append([]byte(nil), sc...), delta...))

	next := func() target.Frame {
		t.Helper()
		select {
		case f := <-st.Frames():
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for a frame")
			return target.Frame{}
		}
	}
	cfg := next()
	wantCfg := slices.Concat(sc, sps, sc, pps)
	if !cfg.Config || cfg.Key || !bytes.Equal(cfg.Data, wantCfg) {
		t.Fatalf("first frame = {Config:%v Key:%v len:%d}, want one combined [SPS][PPS] config", cfg.Config, cfg.Key, len(cfg.Data))
	}
	key := next()
	if key.Config || !key.Key || !bytes.Equal(key.Data, slices.Concat(sc, idr)) {
		t.Fatalf("second frame = {Config:%v Key:%v}, want the IDR", key.Config, key.Key)
	}
	if d := next(); d.Config || d.Key || !bytes.Equal(d.Data, slices.Concat(sc, delta)) {
		t.Fatalf("third frame = {Config:%v Key:%v}, want the delta slice untouched", d.Config, d.Key)
	}
	select {
	case f := <-st.Frames():
		t.Fatalf("unexpected extra frame: Config=%v Key=%v", f.Config, f.Key)
	case <-time.After(100 * time.Millisecond):
	}
}

// Fix 8: a valid id with a malformed optional field is still persisted and
// the instance is released.
func TestCreateWithMalformedOptionalFieldReleasesInstance(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun.json")
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) {
		return []byte(`{"metadata":{"id":"and_okid1"},"status":{"state":"ready"},"width":"not-a-number","expires_at":["x"]}`), nil
	}}
	p := newLimProvider(t, Config{RunCLI: cli.run, StartTunnel: loopbackTunnel(nil), StatePath: statePath})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "phone", OSVersion: "15"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "failed", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
	if got := cli.deletes(); !slices.Equal(got, []string{"android:and_okid1"}) {
		t.Fatalf("deletes = %v, want the created instance released", got)
	}
	if id := extractInstanceID([]byte(`{"id":"and_okid1","width":"x"}`)); id != "and_okid1" {
		t.Fatalf("extractInstanceID = %q", id)
	}
	if id := extractInstanceID([]byte(`{"metadata":{"id":"and_n1"},"id":7,"status":"ready"}`)); id != "and_n1" {
		t.Fatalf("extractInstanceID nested = %q", id)
	}
}

// Fix 9: a Stop that lands between Active and the registration leaves
// nothing registered.
func TestStopDuringIOSRegistrationLeavesNothingRegistered(t *testing.T) {
	var mu sync.Mutex
	var events []string
	entered := make(chan struct{})
	release := make(chan struct{})
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) {
		return []byte(`{"metadata":{"id":"ios_race1"},"status":{"state":"ready","token":"tok_r","apiUrl":"https://ios-race1.limrun.app"}}`), nil
	}}
	p := newLimProvider(t, Config{
		RunCLI: cli.run,
		Register: func(tgt target.Target) {
			close(entered)
			<-release
			mu.Lock()
			events = append(events, "register:"+tgt.ID())
			mu.Unlock()
		},
		Unregister: func(id, _ string) {
			mu.Lock()
			events = append(events, "unregister:"+id)
			mu.Unlock()
		},
	})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iphone", OSVersion: "18"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("register never called")
	}
	if _, err := p.Stop(context.Background(), resp.Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	close(release)

	waitFor(t, "late unregister", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 3
	})
	mu.Lock()
	defer mu.Unlock()
	if last := events[len(events)-1]; last != "unregister:limrun:ios_race1" {
		t.Fatalf("events = %v, want the last to be the unregister", events)
	}
}

// Fix 10: a remote close detaches the dead stream, and only that stream.
func TestRemoteEOFDetachesStream(t *testing.T) {
	conns := []*mockIOSConn{newMockIOSConn(), newMockIOSConn()}
	n := 0
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) {
		c := conns[n]
		n++
		return c, nil
	})
	s1, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	conns[0].inbound <- mockWSFrame{err: io.EOF}
	waitFor(t, "dead stream detached", func() bool { return tgt.activeStream() == nil })
	for range s1.Frames() {
	}

	s2, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if tgt.activeStream() != s2 {
		t.Fatal("new stream not attached")
	}
	// A stale detach must not drop the newer stream.
	tgt.forgetStream(s1.(*iosStream))
	if tgt.activeStream() != s2 {
		t.Fatal("forgetting the old stream detached the new one")
	}
	// A broken stream fails an input without blocking on its reader.
	conns[1].inbound <- mockWSFrame{err: io.EOF}
	waitFor(t, "second stream detached", func() bool { return tgt.activeStream() == nil })
}

// Fix 11: adopted rows follow successful listings only. The listing is
// `lim android list --json --all`: without --all the CLI shows only ready
// instances, so a creating one would look gone, and with it every row.
func TestAdoptedRowsReconcileAgainstListings(t *testing.T) {
	var mu sync.Mutex
	item := func(id, state string) string {
		return `{"metadata":{"id":"` + id + `"},"status":{"state":"` + state + `"}}`
	}
	android := `[` + item("and_adopt1", "ready") + `,` + item("and_adopt2", "ready") + `]`
	androidErr := error(nil)
	var listArgs [][]string
	p := newLimProvider(t, Config{RunCLI: func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(args) >= 2 && args[1] == "list" {
			listArgs = append(listArgs, append([]string(nil), args...))
			if args[0] == "android" {
				if androidErr != nil {
					return nil, androidErr
				}
				return []byte(android), nil
			}
			return []byte(`[]`), nil
		}
		return nil, errors.New("unexpected cli")
	}})
	adopted := func() []string {
		ss, _ := p.Sessions(context.Background(), false)
		var ids []string
		for _, s := range ss {
			if s.Adopted {
				ids = append(ids, s.SessionID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	set := func(list string, err error) {
		mu.Lock()
		android, androidErr = list, err
		mu.Unlock()
	}

	p.syncAdopted(context.Background())
	if got := adopted(); !slices.Equal(got, []string{"and_adopt1", "and_adopt2"}) {
		t.Fatalf("adopted = %v", got)
	}
	mu.Lock()
	for _, a := range listArgs {
		if !slices.Equal(a[1:], []string{"list", "--json", "--all"}) {
			t.Fatalf("list argv = %v, want [<platform> list --json --all]", a)
		}
	}
	mu.Unlock()

	// Listing failures and shapes that are not a listing leave the rows alone.
	set("", errors.New("network down"))
	p.syncAdopted(context.Background())
	set(`{"error":"unauthorized"}`, nil)
	p.syncAdopted(context.Background())
	set(`not json`, nil)
	p.syncAdopted(context.Background())
	if got := adopted(); len(got) != 2 {
		t.Fatalf("adopted after bad listings = %v, want both kept", got)
	}

	// A successful listing without one instance drops its row.
	set(`{"instances":[`+item("and_adopt2", "ready")+`]}`, nil)
	p.syncAdopted(context.Background())
	if got := adopted(); !slices.Equal(got, []string{"and_adopt2"}) {
		t.Fatalf("adopted = %v, want only and_adopt2", got)
	}

	// An instance that is still being created, or already going away, is
	// not adopted: only a ready one is usable.
	set(`[`+item("and_adopt2", "ready")+`,`+item("and_new3", "creating")+`,`+item("and_old4", "terminated")+`]`, nil)
	p.syncAdopted(context.Background())
	if got := adopted(); !slices.Equal(got, []string{"and_adopt2"}) {
		t.Fatalf("adopted = %v, want only the ready one", got)
	}

	set(`[]`, nil)
	p.syncAdopted(context.Background())
	if got := adopted(); len(got) != 0 {
		t.Fatalf("adopted = %v, want none after an empty listing", got)
	}
}

// Before the first picture arrives there is no stream size.
// With points and the ax tree's scale known but no pixel size, the centre
// Inspect reports, fed back to Tap, Swipe and a viewer Touch, must reach the
// same point on every path.
func TestIOSInputAgreesWithInspectWhenNoStreamSizeIsKnown(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(nil) // no deviceInfo: points come from the ax tree only
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	tgt.runCLI = func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return []byte(`{"width":393,"height":852,"scale":3,"root":{"type":"XCUIElementTypeApplication",
			"frame":{"x":0,"y":0,"width":393,"height":852},
			"children":[{"type":"XCUIElementTypeButton","label":"Go","enabled":true,
				"frame":{"x":100,"y":200,"width":100,"height":50}}]}}`), nil
	}
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ui, err := tgt.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tgt.mu.Lock()
	w, h := tgt.width, tgt.height
	tgt.mu.Unlock()
	if w != 0 || h != 0 {
		t.Fatalf("stream size = %dx%d, this test is about it being unknown", w, h)
	}
	c := ui.Root.Children[0].Center // the button's centre is (150,225) pt, so (450,675) px at scale 3
	if c != [2]int{450, 675} {
		t.Fatalf("centre = %v, want [450 675]", c)
	}
	if err := tgt.Tap(context.Background(), c[0], c[1]); err != nil {
		t.Fatal(err)
	}
	if err := tgt.Swipe(context.Background(), c[0], c[1], c[0], c[1], 0); err != nil {
		t.Fatal(err)
	}
	if err := st.Touch(target.Touch{Action: target.TouchDown, X: int32(c[0]), Y: int32(c[1])}); err != nil {
		t.Fatal(err)
	}
	tap := actionsOf(t, conn, "tap")
	downs := actionsOf(t, conn, "touchDown")
	if len(tap) != 1 || len(downs) != 2 {
		t.Fatalf("tap=%v touchDown=%v", tap, downs)
	}
	if _, named := tap[0]["screenWidth"]; named {
		t.Fatalf("tap names a pixel space with no stream size: %v", tap[0])
	}
	for _, a := range append(tap, downs...) {
		x, _ := a["x"].(float64)
		y, _ := a["y"].(float64)
		if !near(x, 150) || !near(y, 225) {
			t.Fatalf("%v = (%v,%v), want (150,225): input and Inspect disagree", a["type"], x, y)
		}
	}
}
