//go:build darwin && arm64

package iosapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

type gate struct {
	*testing.T
	app    Prepared
	sealed preparedCopy // app, as Prepare left it
	dir    string
	run    *Instance
}

func newGate(t *testing.T) *gate {
	t.Helper()
	return gateFor(t, theFixture(t).app)
}

func gateFor(t *testing.T, fixture string) *gate {
	t.Helper()
	// Where Loupe keeps instances, so inside the home folder the app must not
	// otherwise reach.
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(cache, "gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	app, err := Prepare(t.Context(), fixture, filepath.Join(dir, "app"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Remove() })
	sealed, err := seal(app)
	if err != nil {
		t.Fatal(err)
	}
	return &gate{T: t, app: app, sealed: sealed, dir: dir}
}

func (g *gate) launch(data, screen string, env ...string) *gate {
	g.Helper()
	// Ends the app before it has a window if a hook that hides it is missing.
	env = append([]string{"LOUPE_IOSAPP_STRICT=1"}, env...)
	// Not the test's context: that ends before cleanup does.
	run, err := Launch(context.Background(), Options{App: g.app, Data: filepath.Join(g.dir, data), Args: []string{"-screen", screen}, Env: env})
	if err != nil {
		g.Fatal(err)
	}
	g.Cleanup(run.Close)
	if info, err := run.Info(g.Context()); err != nil || !info.Hidden {
		run.Close()
		g.Fatalf("the app shows on the Mac: %+v, %v", info, err)
	}
	return &gate{T: g.T, app: g.app, dir: g.dir, run: run}
}

// contained fails unless the app has its window, every hook is in place and
// nothing of it shows on the Mac. Without the hooks a menu would open there.
func contained(info Info) error {
	if !info.Ready || !info.Hidden || len(info.SkippedHooks) > 0 {
		return fmt.Errorf("the app is not contained: %+v", info)
	}
	return nil
}

func TestContained(t *testing.T) {
	for _, c := range []struct {
		info Info
		want bool
	}{
		{Info{Ready: true, Hidden: true}, true},
		{Info{Ready: true}, false}, // also what a helper that does not say sends
		{Info{Hidden: true}, false},
		{Info{Ready: true, Hidden: true, SkippedHooks: []string{"menus"}}, false},
		{Info{Ready: true, Hidden: true, SkippedHooks: []string{"windowOrder"}}, false},
	} {
		if err := contained(c.info); (err == nil) != c.want {
			t.Errorf("%+v: %v", c.info, err)
		}
	}
}

// menu presses an element that can open a menu, or is in one, but only in an app
// that is contained at that moment.
func (g *gate) menu(name string, press func(x, y int)) {
	g.Helper()
	x, y := g.find(name).point()
	info, err := g.run.Info(g.Context())
	if err == nil {
		err = contained(info)
	}
	if err != nil {
		g.Fatalf("%s is not pressed: %v", name, err)
	}
	press(x, y)
}

func (g *gate) tap(x, y int) {
	g.Helper()
	g.do("tap %d %d", x, y)
}

func (g *gate) do(format string, args ...any) []byte {
	g.Helper()
	ctx, cancel := context.WithTimeout(g.Context(), 30*time.Second) // an app that hangs
	defer cancel()
	b, err := g.run.Do(ctx, fmt.Sprintf(format, args...))
	if err != nil {
		g.Fatalf(format+": %v", append(args, err)...)
	}
	return b
}

type element struct {
	ID, Text, Value string
	Traits          []string
	Bounds          [4]int
	Tap             [2]int
}

func (e element) point() (int, int) { return e.Tap[0], e.Tap[1] }

func (g *gate) tree() []element {
	g.Helper()
	var all []element
	if err := json.Unmarshal(g.do("ui"), &all); err != nil {
		g.Fatal(err)
	}
	return all
}

// find waits for an element with the given id or text.
func (g *gate) find(name string) element {
	g.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		for _, e := range g.tree() {
			if e.ID == name || e.Text == name {
				return e
			}
		}
	}
	g.Fatalf("no %q on screen", name)
	return element{}
}

func (g *gate) expect(id, want string) {
	g.Helper()
	var got string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if got = g.find(id).Text; got == want {
			// A second firing would come late.
			time.Sleep(300 * time.Millisecond)
			if got = g.find(id).Text; got == want {
				return
			}
		}
	}
	g.Errorf("%s is %q, want %q", id, got, want)
}

// lines reads a probe screen's "<probe>=<result>" texts once it is done.
func (g *gate) lines() map[string]string {
	g.Helper()
	g.find("done")
	results := map[string]string{}
	for _, e := range g.tree() {
		g.Log(e.Text)
		name, result, _ := strings.Cut(e.Text, "=")
		results[name] = result
	}
	return results
}

// Loupe names an element's role from its traits, in the words an iPhone uses.
func TestGateTraits(t *testing.T) {
	g := newGate(t)
	controls, field := g.launch("controls", "controls"), g.launch("field", "field")
	for _, c := range []struct {
		on       *gate
		id, want string
	}{{controls, "button", "Button"}, {controls, "row1", "Button"}, {controls, "picker", "Button"}, {controls, "toggle", "Toggle Button"}, {controls, "counts", "Static Text"}, {field, "name", "Text Field"}, {field, "echo", "Static Text"}} {
		e := c.on.find(c.id)
		if !slices.Contains(e.Traits, c.want) {
			t.Errorf("%s has the traits %q, want %q", c.id, e.Traits, c.want)
		}
		if x, y := e.point(); x < e.Bounds[0] || x > e.Bounds[2] || y < e.Bounds[1] || y > e.Bounds[3] {
			t.Errorf("%s takes taps at %d,%d, outside %v", c.id, x, y, e.Bounds)
		}
	}
}

func TestGateTaps(t *testing.T) {
	g := newGate(t).launch("data", "controls")
	count := map[string]int{}
	counts := func() string {
		s := []string{}
		for _, k := range []string{"button", "toggle", "picker", "gesture", "row"} {
			s = append(s, fmt.Sprintf("%s=%d", k, count[k]))
		}
		return strings.Join(s, " ")
	}
	touch := func(x, y int) {
		g.do("touch down %d %d %d", x, y, 3)
		time.Sleep(60 * time.Millisecond)
		g.do("touch up %d %d %d", x, y, 3)
	}
	for _, round := range []struct {
		name, choice string
		press        func(x, y int)
	}{{"tap", "Dark", g.tap}, {"touch", "Light", touch}} {
		name, press := round.name, round.press
		for _, id := range []string{"button", "toggle", "gesture", "row1"} {
			press(g.find(id).point())
			count[strings.TrimSuffix(id, "1")]++
			t.Log(name, id, counts())
			g.expect("counts", counts())
		}
		g.menu("picker", press)
		g.menu(round.choice, press)
		count["picker"]++
		g.expect("counts", counts())
	}
	// The reach of a finger outside a control: about 15 pt, as on iOS.
	b := g.find("button")
	x, _ := b.point()
	g.tap(x, b.Bounds[3]+30)
	count["button"]++
	g.expect("counts", counts())
	g.tap(x, b.Bounds[3]+70)
	g.expect("counts", counts())
}

// An item the app loads later is not a UIAction, and must not end the app.
func TestGateDeferredMenu(t *testing.T) {
	g := newGate(t).launch("data", "menu")
	g.menu("menu", g.tap)
	g.menu("Ready", g.tap)
	g.expect("menu", "Chose ready")
}

func TestGateDragDoesNotFire(t *testing.T) {
	g := newGate(t).launch("data", "drag")
	before := g.find("card3")
	x, y := before.point()
	g.do("swipe %d %d %d %d 300", x, y, x, y-600)
	time.Sleep(time.Second)
	if after := g.find("card3"); after.Bounds[1] >= before.Bounds[1]-300 {
		t.Errorf("card3 went from %d to %d: the drag did not scroll", before.Bounds[1], after.Bounds[1])
	}
	g.expect("fired", "fired=0")
}

// A sheet, and the clear window UIKit adds for text input, sit over the app.
func TestGateOverlays(t *testing.T) {
	g := newGate(t)
	sheet := g.launch("sheet", "sheet")
	x, y := sheet.find("Done").point()
	sheet.do("tap %d %d", x, y)
	sheet.find("Open sheet")

	field := g.launch("field", "field")
	x, y = field.find("name").point()
	field.do("tap %d %d", x, y)
	field.do(`text "wörld"`)
	field.expect("echo", "Echo: wörld")
	shot, err := png.Decode(bytes.NewReader(field.do("screenshot")))
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _, _ := shot.At(600, 2000).RGBA(); r == 0 {
		t.Error("the screenshot is black behind the text input window")
	}
}

func TestGateSize(t *testing.T) {
	g := newGate(t).launch("data", "list")
	info, err := g.run.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 402 || info.Height != 874 {
		t.Errorf("the window is %gx%g pt, want 402x874", info.Width, info.Height)
	}
	shot, err := png.DecodeConfig(bytes.NewReader(g.do("screenshot")))
	if err != nil || shot.Width != 1206 || shot.Height != 2622 {
		t.Errorf("the screenshot is %dx%d px (%v), want 1206x2622", shot.Width, shot.Height, err)
	}
	if len(info.SkippedHooks) > 0 {
		t.Errorf("hooks skipped on this macOS: %v", info.SkippedHooks)
	}
}

// strays lists what the fixture could have left outside its data folder, by the
// names the system gives an app's files.
func strays(t *testing.T) []string {
	t.Helper()
	library := filepath.Join(userHome, "Library")
	paths := []string{
		filepath.Join(userHome, ".loupe-fixture-load-probe"), filepath.Join(userHome, ".loupe-fixture-probe"),
		filepath.Join(library, "Preferences", fixtureID+".plist"), filepath.Join(library, "Saved Application State", fixtureID+".savedState"),
	}
	for _, folder := range []string{"Caches", "HTTPStorages", "Application Support", "WebKit", "Logs"} {
		paths = append(paths, filepath.Join(library, folder, fixtureID))
	}
	for _, name := range []string{"DARWIN_USER_TEMP_DIR", "DARWIN_USER_CACHE_DIR"} {
		b, err := exec.Command("getconf", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, filepath.Join(strings.TrimSpace(string(b)), fixtureID))
	}
	var found []string
	for _, path := range paths {
		if info, err := os.Lstat(path); err == nil {
			found = append(found, fmt.Sprint(path, ", changed ", info.ModTime()))
		}
	}
	return found
}

func TestGateIsolation(t *testing.T) {
	g := newGate(t)
	before := strays(t)
	// Stand in for the user's home and the Mac's temp folder, both of them in
	// folders the app must not reach.
	home, err := makeHome()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	write(t, filepath.Join(home, ".zshrc"), "secret")
	write(t, filepath.Join(home, "Library/Preferences/own.plist"), "secret")
	shared, err := os.MkdirTemp("/private/tmp", "loupe-gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })

	// A link in place of a group's folder must not lead the app out.
	groups, outside := filepath.Join(g.dir, "probes", "Library/Group Containers"), filepath.Join(g.dir, "outside")
	for _, dir := range []string{groups, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(groups, "group.link")); err != nil {
		t.Fatal(err)
	}

	probes := g.launch("probes", "probes", "FIXTURE_REAL_HOME="+home, "FIXTURE_TMP="+shared)
	results := probes.lines()
	// Errors that mean "refused", not "nothing there".
	for name, want := range map[string]string{
		"load tcp":  `^1 write=1$`, // EPERM, before the app's own code ran
		"request":   `^failed -100[1349]$`,
		"localhost": `^failed 1$`, "dnssocket": `^failed 1$`, "dns": `^failed `, "background": `^failed `,
		"keychainAdd": `^failed -25291$`, "keychainRead": `^failed -25291$`, "keychainAny": `^failed -25291$`,
		"readHome": `^failed 1$`, "readFile": `^failed 1$`, "readPreferences": `^failed 1$`, "writeHome": `^failed 1$`, "writeTmp": `^failed 1$`,
		"group":      "^" + regexp.QuoteMeta(filepath.Join(groups, "group."+fixtureID)) + "$",
		"writeGroup": `^ok$`, "badGroups": `^none$`, "linkedGroup": `^nil$`,
		"exec": `^failed 1$`, "signal": `^failed 1$`,
		"ownFiles":   `^ok$`,
		"homeFolder": regexp.QuoteMeta(filepath.Join(g.dir, "probes")), "tempFolder": regexp.QuoteMeta(filepath.Join(g.dir, "probes", "tmp")),
	} {
		if !regexp.MustCompile(want).MatchString(results[name]) {
			t.Errorf("%s=%s, want %s", name, results[name], want)
		}
	}
	if b, err := os.ReadFile(filepath.Join(groups, "group."+fixtureID, "own.txt")); string(b) != "own" {
		t.Errorf("the group's file holds %q: %v", b, err)
	}
	if left, err := os.ReadDir(outside); err != nil || len(left) > 0 {
		t.Errorf("the linked group's folder holds %v: %v", left, err)
	}
	probes.run.Close()
	for dir, want := range map[string]int{home: 2, shared: 0} { // .zshrc and Library
		if left, err := os.ReadDir(dir); err != nil || len(left) != want {
			t.Errorf("%s holds %v: %v", dir, left, err)
		}
	}

	// Two instances of one app keep their own preferences, also across a
	// relaunch.
	for _, name := range []string{"one", "two"} {
		run := g.launch(name, "controls", "FIXTURE_PREFERENCE="+name)
		x, y := run.find("save").point()
		run.do("tap %d %d", x, y)
		run.expect("saved", "saved="+name)
		run.run.Close()
	}
	one, two := g.launch("one", "controls"), g.launch("two", "controls")
	one.expect("saved", "saved=one")
	two.expect("saved", "saved=two")
	one.run.Close()
	two.run.Close()

	for _, path := range strays(t) {
		if !slices.Contains(before, path) {
			t.Errorf("left outside the data folder: %s", path)
		}
	}
}

// TestGateSigning runs the fixture as Xcode signs it: a development identity,
// an app group and a profile. A Mac with no identity skips it.
func TestGateSigning(t *testing.T) {
	identity := os.Getenv("LOUPE_IOSAPP_IDENTITY")
	if identity == "" || os.Getenv(gatesEnv) == "" {
		t.Skip("run make headless-ios-gates with LOUPE_IOSAPP_IDENTITY set to a code signing identity")
	}
	dir := t.TempDir()
	app, rights := filepath.Join(dir, "Signed.app"), filepath.Join(dir, "rights.plist")
	if err := os.CopyFS(app, os.DirFS(theFixture(t).app)); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(app, "embedded.mobileprovision"), []byte("profile"), 0o644)
	os.WriteFile(rights, []byte(`<plist version="1.0"><dict><key>com.apple.security.application-groups</key><array><string>group.`+fixtureID+`</string></array></dict></plist>`), 0o644)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a Mac that asks for a password
	defer cancel()
	sign := exec.CommandContext(ctx, "codesign", "-f", "--deep", "-s", identity, "--entitlements", rights, app)
	sign.Env = append(os.Environ(), "HOME="+userHome) // where the keychains are
	if err := sign.Run(); err != nil {
		t.Fatalf("codesign: %v", err) // its words can name the identity
	}
	g := gateFor(t, app)
	if _, err := os.Stat(filepath.Join(g.app.App, "embedded.mobileprovision")); err == nil {
		t.Error("the copy still has its profile")
	}
	if out, _ := exec.Command("codesign", "-d", "--entitlements", "-", g.app.App).CombinedOutput(); bytes.Contains(out, []byte("application-groups")) {
		t.Errorf("the copy still has its entitlements: %s", out)
	}
	g.launch("signed", "probes").find("done")
}

// The app must still run on a macOS that has changed something a hook needs. The
// helper only reports a hook that hides the app as skipped, and launch checks that
// nothing shows.
func TestGateMissingHooks(t *testing.T) {
	g := newGate(t)
	for _, name := range []string{"windowAlpha", "windowOrder", "idiom", "sheets", "layoutScale", "menus", "editMenus", "safeArea", "screenScale", "nativeScale", "displayBacking", "windowBacking",
		"UIDynamicSystemColor", "UIDynamicCatalogSystemColor", "UIMacSystemColor", "swiftUIColors"} {
		t.Run(name, func(t *testing.T) {
			run := (&gate{T: t, app: g.app, dir: g.dir}).launch(name, "list", "LOUPE_IOSAPP_SKIP="+name)
			info, err := run.run.Info(t.Context())
			if err != nil || !slices.Equal(info.SkippedHooks, []string{name}) {
				t.Errorf("skipped %v, %v", info.SkippedHooks, err)
			}
		})
	}
}

// Without the hook that moves a group's folder the app would use the real one, so
// it must not run. The sandbox is whole, and the screen uses no group.
func TestGateGroupHookFailsClosed(t *testing.T) {
	g := newGate(t)
	run, err := Launch(t.Context(), Options{App: g.app, Data: filepath.Join(g.dir, "data"), Args: []string{"-screen", "list"}, Env: []string{"LOUPE_IOSAPP_SKIP=appGroup"}})
	if err == nil {
		run.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "The isolation check failed (app group)") {
		t.Errorf("the app ran without the hook: %v", err)
	}
}

// Loupe can die without a word; its apps must not outlive it.
func TestGateEndsWithLoupe(t *testing.T) {
	g := newGate(t).launch("data", "list")
	g.run.hold.Close()
	select {
	case <-g.run.done:
	case <-time.After(2 * time.Second):
		t.Error("the app is still running 2 s after its connection closed")
	}
}

// TestGateStreamCost measures what a frame costs, and holds the helper's
// frame cap to the rule it was set by: a frame lasts at least 1.25 times as
// long as one instance needs to draw and encode it.
func TestGateStreamCost(t *testing.T) {
	g := newGate(t)
	type times struct{ Frames, Mean float64 }
	measure := func(render, scale string, n int) (capture, encode times) {
		skip := map[string]string{"sharp": "", "native": "screenScale,nativeScale,displayBacking,windowBacking"}[render]
		var runs []*gate
		for i := range n {
			run := g.launch(fmt.Sprintf("cost%d", i), "anim", "LOUPE_IOSAPP_SKIP="+skip)
			defer run.run.Close()
			run.do("streamscale %s", scale)
			conn, err := run.run.Dial(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintln(conn, "stream 80 h264 8000 bars")
			in := bufio.NewReader(conn)
			if line, err := in.ReadString('\n'); line != "ok stream h264\n" {
				t.Fatalf("instance %d answered %q (%v)", i, line, err)
			}
			go io.Copy(io.Discard, in)
			runs = append(runs, run)
		}
		time.Sleep(time.Second)
		for _, run := range runs {
			run.do("stats")
		}
		time.Sleep(5 * time.Second)
		for i, run := range runs {
			var s struct{ Capture, Encode times }
			if err := json.Unmarshal(run.do("stats"), &s); err != nil {
				t.Fatal(err)
			}
			if s.Capture.Frames == 0 || s.Encode.Frames == 0 {
				t.Errorf("%s x%s n=%d: instance %d drew %g frames and encoded %g", render, scale, n, i, s.Capture.Frames, s.Encode.Frames)
			}
			if i == 0 {
				capture, encode = s.Capture, s.Encode
			}
		}
		t.Logf("%-6s x%s n=%d: %4.1f fps, main thread blocked %4.1f ms, encode %4.1f ms, total %4.1f ms",
			render, scale, n, encode.Frames/5, capture.Mean, encode.Mean, capture.Mean+encode.Mean)
		return capture, encode
	}
	for _, render := range []string{"sharp", "native"} {
		for _, scale := range []string{"2", "3"} {
			for _, n := range []int{1, 4, 8} {
				capture, encode := measure(render, scale, n)
				isDefault := render == "sharp" && scale == "3" && n == 1
				if cost := capture.Mean + encode.Mean; isDefault && cost*1.25 > 1000.0/60 {
					t.Errorf("a frame costs %.1f ms, too long for the default of 60 a second", cost)
				}
			}
		}
	}
}
