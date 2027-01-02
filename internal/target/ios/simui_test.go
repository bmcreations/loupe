package ios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// testdata/ax-settings.json is simcap's `ui` output for the Settings root
// screen on an iPhone 17 simulator, iOS 27.0, whose framebuffer is 1206x2622.
func TestParseAXTreeScalesPointsToPixels(t *testing.T) {
	raw, err := os.ReadFile("testdata/ax-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	ui, err := parseAXTree(raw, 1206, 2622)
	if err != nil {
		t.Fatal(err)
	}
	if ui.Root.Class != "Application" || ui.Root.Text != "Settings" {
		t.Fatalf("root = %s %q", ui.Root.Class, ui.Root.Text)
	}
	if ui.Root.Bounds != [4]int{0, 0, 1206, 2622} {
		t.Errorf("root bounds = %v, want the whole framebuffer", ui.Root.Bounds)
	}

	general := find(ui.Root, func(n *target.Node) bool { return n.ID == "com.apple.settings.general" })
	if general == nil {
		t.Fatal("no General row")
	}
	// Frame [16,380.33,370,52] in points, at scale 3.
	if general.Bounds != [4]int{48, 1141, 1158, 1297} || general.Center != [2]int{603, 1219} {
		t.Errorf("General bounds %v center %v", general.Bounds, general.Center)
	}
	if !general.Clickable || general.Text != "General" || general.Class != "Button" {
		t.Errorf("General = %+v", general)
	}

	search := find(ui.Root, func(n *target.Node) bool { return n.Class == "TextField" })
	if search == nil || search.Value != "Search" || !search.Interesting() {
		t.Errorf("search field = %+v", search)
	}
}

// testdata/ax-safari-tv-search.json is simcap's `ui` output for Safari on
// tv.apple.com/search, iPhone 18 Pro simulator, iOS 27.2, 1206x2622. The page
// is a Group under the application beside Safari's toolbar: simcap finds it by
// hit test, since Safari's application never lists it. The page's main Group
// runs far below the screen and is marked occluded, which must not hide the
// links on screen inside it.
func TestParseAXTreeReachesSafariPage(t *testing.T) {
	raw, err := os.ReadFile("testdata/ax-safari-tv-search.json")
	if err != nil {
		t.Fatal(err)
	}
	ui, err := parseAXTree(raw, 1206, 2622)
	if err != nil {
		t.Fatal(err)
	}
	if back := find(ui.Root, func(n *target.Node) bool { return n.ID == "BackButton" }); back == nil {
		t.Error("Safari's toolbar is missing")
	}

	movies, _, err := target.Pick(ui.Root, target.Match{Text: "Movies"})
	if err != nil {
		t.Fatal(err)
	}
	// Frame [36,505,57,23] in points, at scale 3.
	if movies.Class != "Link" || !movies.Clickable || movies.Center != [2]int{193, 1549} {
		t.Errorf("Movies = %+v", movies)
	}

	// A heading the page also wraps in a wider heading of the same name
	// reaches the tree once.
	if _, _, err := target.Pick(ui.Root, target.Match{Text: "Search"}); err != nil {
		t.Errorf("Search heading: %v", err)
	}

	// Below the fold, so off the screen.
	if _, _, err := target.Pick(ui.Root, target.Match{Text: "Comedies"}); !errors.Is(err, target.ErrNoMatch) {
		t.Errorf("Comedies: err = %v, want noMatch", err)
	}

	// On the screen, but its centre is below the web area, between the page
	// and Safari's toolbar, where a tap does not reach it.
	if _, _, err := target.Pick(ui.Root, target.Match{Text: "Kids & Family"}); !errors.Is(err, target.ErrNoMatch) {
		t.Errorf("Kids & Family: err = %v, want noMatch", err)
	}

	// WebKit calls every node on the page focused, so simcap leaves the
	// flag off the page; a drop's field must not come from it.
	if f := target.FocusedAll(ui); len(f) > 0 {
		t.Errorf("focused = %d nodes, first %+v; want none", len(f), f[0])
	}
}

func TestParseAXTreeCarriesItsFlags(t *testing.T) {
	raw := []byte(`{"role":"AXApplication","frame":[0,0,402,874],"children":[
		{"role":"AXTextField","subrole":"AXSecureTextField","focused":true,"frame":[0,0,10,10]},
		{"role":"AXCheckBox","subrole":"AXSwitch","value":"1","frame":[0,0,10,10]},
		{"role":"AXButton","label":"Off","disabled":true,"occluded":true,"frame":[0,0,10,10]}]}`)
	ui, err := parseAXTree(raw, 1206, 2622)
	if err != nil {
		t.Fatal(err)
	}
	pw, sw, off := ui.Root.Children[0], ui.Root.Children[1], ui.Root.Children[2]
	if !pw.Password || !pw.Focused {
		t.Errorf("secure field = %+v", pw)
	}
	if !sw.Checkable || !sw.Checked {
		t.Errorf("switch = %+v", sw)
	}
	if !off.Disabled || !off.Occluded {
		t.Errorf("disabled button = %+v", off)
	}
}

func TestParseAXTreeRejectsARootWithoutAFrame(t *testing.T) {
	if _, err := parseAXTree([]byte(`{"role":"AXApplication"}`), 1206, 2622); err == nil {
		t.Fatal("want an error: nothing to derive the scale from")
	}
}

func TestPruneDropsOccludedNodesAndKeepsTheirChildren(t *testing.T) {
	root := &target.Node{Class: "Application", Text: "Settings", Children: []*target.Node{
		{Class: "Group", Occluded: true, Children: []*target.Node{
			{Class: "Button", Text: "General", Clickable: true, Occluded: true},
			{Class: "Button", Text: "Camera", Clickable: true},
		}},
	}}
	got := target.Prune(root)
	if len(got) != 1 || len(got[0].Children) != 1 || got[0].Children[0].Text != "Camera" {
		t.Fatalf("pruned = %+v", got[0].Children)
	}
}

// inspectingSim is a booted simulator whose input goes to the fake simcap,
// with no hit-test pass, and the directory the fake reads its ui-* files from.
func inspectingSim(t *testing.T) (*Simulator, string, string) {
	t.Helper()
	s, logPath, _ := inspectingSimWithProcs(t)
	return s, filepath.Dir(logPath), logPath
}

func inspectingSimWithProcs(t *testing.T) (*Simulator, string, *fakeProcs) {
	t.Helper()
	bin, logPath := fakeSimcap(t)
	p := newFakeProcs(t, twoSims()...)
	s := NewSimulator(SimInfo{UDID: udidA, State: "Booted"}, bin)
	t.Cleanup(s.input().close)
	no := false
	s.hitCap = &no
	return s, logPath, p
}

func uiRequests(t *testing.T, logPath string) int {
	t.Helper()
	n := 0
	for _, c := range commands(t, logPath) {
		if c == "ui" {
			n++
		}
	}
	return n
}

// shortFrontWait shortens the frontmost-app wait for one test.
func shortFrontWait(t *testing.T, wait, every time.Duration) {
	t.Helper()
	oldWait, oldEvery, oldBudget := axFrontWait, axFrontRetryEvery, axFrontDumpBudget
	axFrontWait, axFrontRetryEvery = wait, every
	t.Cleanup(func() {
		axFrontWait, axFrontRetryEvery, axFrontDumpBudget = oldWait, oldEvery, oldBudget
	})
}

// TestInspectWaitsForAFrontmostApp: simcap's ui finds no app in front for a
// moment after a launch (#224); the tree read waits for one.
func TestInspectWaitsForAFrontmostApp(t *testing.T) {
	shortFrontWait(t, 2*time.Second, 10*time.Millisecond)
	s, dir, logPath := inspectingSim(t)
	if err := os.WriteFile(filepath.Join(dir, "ui-refusals"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	ui, err := s.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect = %v, want the tree once an app is in front", err)
	}
	if ui.Root == nil || ui.Root.Text != "Settings" {
		t.Fatalf("root = %+v, want the Settings tree", ui.Root)
	}
	if n := uiRequests(t, logPath); n != 3 {
		t.Errorf("ui requests = %d, want 3 (two refusals, then the tree)", n)
	}
}

func TestInspectGivesUpWithoutAFrontmostApp(t *testing.T) {
	shortFrontWait(t, 200*time.Millisecond, 50*time.Millisecond)
	s, dir, _ := inspectingSim(t)
	if err := os.WriteFile(filepath.Join(dir, "ui-refusals"), []byte("1000"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Each refusal takes longer than one retry interval, as a loaded helper
	// can. Bounding the dump by the time left in the wait would cut it and
	// stop the helper.
	if err := os.WriteFile(filepath.Join(dir, "ui-delay"), []byte("0.15"), 0o644); err != nil {
		t.Fatal(err)
	}
	helper := startedHelper(t, s)
	_, err := s.Inspect(context.Background())
	if startedHelper(t, s) != helper {
		t.Error("a plain give-up stopped the input helper")
	}
	if !errors.Is(err, errAXNoFrontmost) || !errors.Is(err, target.ErrNoFrontmostApp) {
		t.Fatalf("Inspect = %v, want the no-frontmost sentinel", err)
	}
	if !strings.Contains(err.Error(), "retry in a few seconds") {
		t.Errorf("error %q does not say to retry", err)
	}
	if !strings.Contains(err.Error(), "If it keeps failing") {
		t.Errorf("error %q promises a retry always works", err)
	}
}

// startedHelper starts the simulator's input helper, if it is not running,
// and returns its process.
func startedHelper(t *testing.T, s *Simulator) *simInputProc {
	t.Helper()
	if _, _, err := s.ScreenSize(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.in.mu.Lock()
	defer s.in.mu.Unlock()
	return s.in.proc
}

// A read that starts inside the wait and answers slowly is cut off at the
// dump budget, not left to run for the helper's own timeout.
func TestInspectBoundsASlowReadByTheWait(t *testing.T) {
	const wait = 300 * time.Millisecond
	shortFrontWait(t, wait, 10*time.Millisecond)
	axFrontDumpBudget = wait
	s, dir, _ := inspectingSim(t)
	for name, v := range map[string]string{"ui-refusals": "2", "ui-sleep": "3"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	startedHelper(t, s)
	began := time.Now()
	_, err := s.Inspect(context.Background())
	took := time.Since(began)
	if !errors.Is(err, errAXNoFrontmost) || !strings.Contains(err.Error(), "retry in a few seconds") {
		t.Fatalf("Inspect = %v, want the no-frontmost give-up", err)
	}
	if took > wait+500*time.Millisecond {
		t.Errorf("Inspect took %v, past the %v wait", took, wait)
	}
}

func TestInspectStopsWaitingWithItsContext(t *testing.T) {
	const every = 20 * time.Millisecond
	shortFrontWait(t, 5*time.Second, every)
	s, dir, _ := inspectingSim(t)
	if err := os.WriteFile(filepath.Join(dir, "ui-refusals"), []byte("1000"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Start the helper first, so its process start is not charged to the
	// context below.
	if _, _, err := s.ScreenSize(context.Background()); err != nil {
		t.Fatal(err)
	}
	const budget = 150 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	began := time.Now()
	_, err := s.Inspect(ctx)
	took := time.Since(began)
	if !errors.Is(err, errAXNoFrontmost) {
		t.Fatalf("Inspect = %v, want the no-frontmost sentinel", err)
	}
	if took > budget+every+50*time.Millisecond {
		t.Errorf("Inspect took %v, past its context's %v plus one interval", took, budget)
	}
}

func TestInspectReturnsAnyOtherRefusalAtOnce(t *testing.T) {
	shortFrontWait(t, 2*time.Second, 10*time.Millisecond)
	s, dir, logPath := inspectingSim(t)
	if err := os.WriteFile(filepath.Join(dir, "ui-error"), []byte("no accessibility"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := s.Inspect(context.Background())
	if err == nil || errors.Is(err, errAXNoFrontmost) || !strings.Contains(err.Error(), "no accessibility") {
		t.Fatalf("Inspect = %v, want simcap's own refusal", err)
	}
	if n := uiRequests(t, logPath); n != 1 {
		t.Errorf("ui requests = %d, want 1", n)
	}
}

const startup = "com.apple.springboard.finishedstartup"

func TestAXStartupOncePerBoot(t *testing.T) {
	s, log, p := inspectingSimWithProcs(t)
	checks, sent := 0, 0
	simctl = func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") != "spawn "+udidA+" notifyutil -g "+startup {
			t.Fatalf("unexpected simctl %v", args)
		}
		checks++
		if uiRequests(t, log) != sent {
			t.Fatalf("ui sent before startup: %v", commands(t, log))
		}
		if checks%2 == 1 {
			return []byte(startup + " 0"), nil
		}
		return []byte(startup + " 101"), nil
	}
	for boot := 1; boot <= 2; boot++ {
		if boot == 2 {
			// An outside reboot entirely between listings, with the same helper.
			replaceRoot(p, udidA)
		}
		for range 2 {
			if _, err := s.Inspect(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		sent += 2
		if checks != 2*boot || uiRequests(t, log) != sent {
			t.Fatalf("boot %d: %d checks, commands %v", boot, checks, commands(t, log))
		}
	}
}

func TestAXStartupCancel(t *testing.T) {
	for _, cmd := range []string{"ui", "front", "hit 1 2"} {
		t.Run(cmd, func(t *testing.T) {
			s, _, log := inspectingSim(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			simctl = func(context.Context, ...string) ([]byte, error) {
				cancel()
				return []byte(startup + " 0"), nil
			}
			var err error
			if cmd == "ui" {
				_, err = s.Inspect(ctx)
			} else {
				_, err = s.input().do(ctx, 0, "%s", cmd)
			}
			got := strings.Join(commands(t, log), " ")
			if !errors.Is(err, errAXNoFrontmost) || got != "" && got != "size" {
				t.Fatalf("got %v, commands %v", err, commands(t, log))
			}
			rechecked := false
			simctl = func(context.Context, ...string) ([]byte, error) {
				rechecked = true
				return []byte(startup + " 101"), nil
			}
			if _, err := s.Inspect(t.Context()); err != nil || !rechecked {
				t.Fatalf("retry: %v, rechecked: %t", err, rechecked)
			}
		})
	}
}

func TestAXStartupFallback(t *testing.T) {
	for _, reason := range []string{"error", "timeout"} {
		t.Run(reason, func(t *testing.T) {
			// An error lets the read through at once, no answer only past the
			// limit.
			setAXStartup(t, time.Minute, time.Hour)
			if reason == "timeout" {
				setAXStartup(t, time.Minute, 200*time.Millisecond)
			}
			s, _, log := inspectingSim(t)
			checks := 0
			simctl = func(ctx context.Context, _ ...string) ([]byte, error) {
				checks++
				if reason == "error" {
					return nil, errors.New("no notifyutil")
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded startup check")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			for range 2 {
				if _, err := s.Inspect(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if checks != 1 || uiRequests(t, log) != 2 {
				t.Fatalf("%d checks, commands %v", checks, commands(t, log))
			}
		})
	}
}

func TestAXStartupConcurrent(t *testing.T) {
	s, _, log := inspectingSim(t)
	var checks atomic.Int32
	simctl = func(context.Context, ...string) ([]byte, error) {
		if checks.Add(1) == 1 {
			return []byte(startup + " 0"), nil
		}
		return []byte(startup + " 101"), nil
	}
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() { _, err := s.Inspect(t.Context()); errs <- err }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if checks.Load() != 2 || uiRequests(t, log) != 4 {
		t.Fatalf("%d checks, commands %v", checks.Load(), commands(t, log))
	}
}

func setAXStartup(t *testing.T, wait, limit time.Duration) {
	t.Helper()
	oldWait, oldLimit := axStartupWait, axStartupLimit
	axStartupWait, axStartupLimit = wait, limit
	t.Cleanup(func() { axStartupWait, axStartupLimit = oldWait, oldLimit })
}

func TestAXStartupStillStarting(t *testing.T) {
	setAXStartup(t, 200*time.Millisecond, time.Hour)
	shortFrontWait(t, time.Minute, time.Millisecond)
	s, _, log := inspectingSim(t)
	state := "0"
	simctl = func(context.Context, ...string) ([]byte, error) { return []byte(startup + " " + state), nil }
	for range 2 {
		// The wait for an app must not run after the one for SpringBoard.
		began := time.Now()
		_, err := s.Inspect(t.Context())
		if !errors.Is(err, errAXNoFrontmost) || !strings.Contains(err.Error(), "retry in a few seconds") || uiRequests(t, log) != 0 {
			t.Fatalf("got %v, commands %v", err, commands(t, log))
		}
		if took := time.Since(began); took > 20*time.Second {
			t.Fatalf("refused after %v", took)
		}
	}
	state = "101"
	if _, err := s.Inspect(t.Context()); err != nil || uiRequests(t, log) != 1 {
		t.Fatalf("once up: %v, commands %v", err, commands(t, log))
	}
}

// A Mac too busy to answer the check is likely still booting the simulator.
func TestAXStartupNoAnswer(t *testing.T) {
	setAXStartup(t, 200*time.Millisecond, time.Hour)
	shortFrontWait(t, time.Millisecond, time.Millisecond)
	s, _, log := inspectingSim(t)
	simctl = func(ctx context.Context, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if _, err := s.Inspect(t.Context()); !errors.Is(err, errAXNoFrontmost) || uiRequests(t, log) != 0 {
		t.Fatalf("got %v, commands %v", err, commands(t, log))
	}
}

// A runtime that never sets the flag still gets its tree.
func TestAXStartupLimit(t *testing.T) {
	setAXStartup(t, time.Minute, 200*time.Millisecond)
	s, _, log := inspectingSim(t)
	checks := 0
	simctl = func(context.Context, ...string) ([]byte, error) {
		checks++
		return []byte(startup + " 0"), nil
	}
	first := 0
	for range 2 {
		if _, err := s.Inspect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if first == 0 {
			first = checks
		}
	}
	if first == 0 || checks != first || uiRequests(t, log) != 2 {
		t.Fatalf("%d then %d checks, commands %v", first, checks, commands(t, log))
	}
}

// A caller whose deadline is shorter than the wait gets its read once the
// limit has passed, on a runtime that never sets the flag.
func TestAXStartupLimitShortDeadline(t *testing.T) {
	setAXStartup(t, time.Minute, time.Hour)
	s, _, log := inspectingSim(t)
	startedHelper(t, s)
	simctl = func(context.Context, ...string) ([]byte, error) { return []byte(startup + " 0"), nil }
	read := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, err := s.Inspect(ctx)
		return err
	}
	if err := read(); !errors.Is(err, errAXNoFrontmost) || uiRequests(t, log) != 0 {
		t.Fatalf("inside the limit: %v, commands %v", err, commands(t, log))
	}
	axStartupLimit = time.Millisecond
	if err := read(); err != nil || uiRequests(t, log) != 1 {
		t.Fatalf("past the limit: %v, commands %v", err, commands(t, log))
	}
}

// Without a root from ps the read is still refused, and the limit still ends.
func TestAXStartupNoRoot(t *testing.T) {
	setAXStartup(t, 200*time.Millisecond, time.Hour)
	s, _, log := inspectingSim(t)
	psTable = func(context.Context) ([]proc, error) { return nil, errors.New("ps failed") }
	simctl = func(context.Context, ...string) ([]byte, error) { return []byte(startup + " 0"), nil }
	if _, err := s.Inspect(t.Context()); !errors.Is(err, errAXNoFrontmost) || uiRequests(t, log) != 0 {
		t.Fatalf("inside the limit: %v, commands %v", err, commands(t, log))
	}
	since := s.input().axSince
	if _, err := s.Inspect(t.Context()); !errors.Is(err, errAXNoFrontmost) || !s.input().axSince.Equal(since) {
		t.Fatalf("second read: %v, limit counted from %v, want %v", err, s.input().axSince, since)
	}
	axStartupLimit = time.Millisecond
	if _, err := s.Inspect(t.Context()); err != nil || uiRequests(t, log) != 1 {
		t.Fatalf("past the limit: %v, commands %v", err, commands(t, log))
	}
}

// simcap reports a portrait application frame even when the app's elements
// are in landscape points. A hit takes a framebuffer point and returns the
// element in the same coordinates as the dump.
func TestInspectLandscapeTap(t *testing.T) {
	for _, tc := range []struct {
		name, orientation string
		rotation          int
		second            [2]int
		bounds            [4]int
		center            [2]int
	}{
		{"left", "landscapeLeft", 1, [2]int{645, 570}, [4]int{720, 60, 840, 1080}, [2]int{780, 570}},
		{"right", "landscapeRight", 3, [2]int{525, 1962}, [4]int{330, 1452, 450, 2472}, [2]int{390, 1962}},
		{"portraitOnly", "landscapeLeft", 0, [2]int{570, 525}, [4]int{60, 330, 1080, 450}, [2]int{570, 390}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir, logPath := inspectingSim(t)
			yes := true
			s.hitCap = &yes
			// simcap receives points, not the pixels sent to Tap.
			hit := func(center [2]int) string { return fmt.Sprintf("hit %d %d", center[0]/3, center[1]/3) }
			occluded := fmt.Sprint(tc.rotation != 0)
			about := `{"role":"AXButton","label":"About","frame":[20,110,340,40],"occluded":` + occluded + `}`
			// In landscape left this centre still lies inside its old bounds.
			second := `{"role":"AXButton","label":"Second","frame":[20,155,340,40],"occluded":` + occluded + `}`
			script := `#!/bin/sh
while read -r line; do
  echo "$line" >> "` + logPath + `"
  case "$line" in
    route) echo "ok hub" ;;
    size) echo "ok 1170 2532" ;;
    "orient get") echo "ok ` + tc.orientation + ` unlocked" ;;
    ui) echo 'ok {"role":"AXApplication","frame":[0,0,390,844],"children":[{"role":"AXGroup","children":[` + second + "," + about + `]}]}' ;;
    "` + hit(tc.center) + `") echo 'ok ` + about + `' ;;
    "` + hit(tc.second) + `") echo 'ok ` + second + `' ;;
    hit*) echo 'ok {}' ;;
    *) echo ok ;;
  esac
done
`
			if err := os.WriteFile(filepath.Join(dir, "simcap"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			ui, err := s.Inspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ui.Rotation != tc.rotation || ui.Width != 1170 || ui.Height != 2532 || ui.Root.Bounds != [4]int{0, 0, 1170, 2532} {
				t.Errorf("unexpected rotation or framebuffer: %+v", ui)
			}
			buttons := ui.Root.Children[0].Children
			if buttons[0].Center != tc.second || buttons[0].Occluded {
				t.Errorf("Second = %+v, want visible at %v", buttons[0], tc.second)
			}
			n := buttons[1]
			if n.Bounds != tc.bounds || n.Center != tc.center || n.Occluded {
				t.Errorf("About = %+v, want visible %v at %v", n, tc.bounds, tc.center)
			}
			if err := s.Tap(ctx, n.Center[0], n.Center[1]); err != nil {
				t.Fatal(err)
			}
			cmds := commands(t, logPath)
			if got, want := cmds[len(cmds)-1], fmt.Sprintf("tap_%d_%d", tc.center[0], tc.center[1]); got != want {
				t.Errorf("sent %s, want %s", got, want)
			}
		})
	}
}
