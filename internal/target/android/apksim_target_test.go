//go:build !windows

package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// newTestAPKSim is an apksim target whose control connection is a fake
// server, with its process marked running unless stopped is set.
func newTestAPKSim(t *testing.T, reply func(n int, cmd string) string) (*APKSim, *ctlServer) {
	t.Helper()
	srv := newCtlServer(t, reply)
	ctl := NewApksimControl(srv.path, nil)
	t.Cleanup(func() { ctl.Close() })
	rt := NewApksimRuntime(ApksimRuntimeConfig{})
	a := NewAPKSim(rt, ApksimSimulator{Name: "pixel", Profile: "phone"})
	a.ctl = func() (*ApksimControl, error) { return ctl, nil }
	a.proc.mu.Lock()
	a.proc.run = &apksimRun{listening: true, port: 5600, packDir: "/packs/1"}
	a.proc.serial = "emulator-5600"
	a.proc.mu.Unlock()
	// A launch reads the process table for this simulator's engine. Without
	// this it would read the machine's own, where a real one may run.
	apksimEngineTable(t, a, func() ([]int, error) { return nil, nil })
	return a, srv
}

// apksimEngineTable makes the process table hold the pids engines returns
// as a's engines, and nothing else.
func apksimEngineTable(t *testing.T, a *APKSim, engines func() ([]int, error)) {
	t.Helper()
	old := apksimProcesses
	apksimProcesses = func(context.Context) ([]process, error) {
		pids, err := engines()
		if err != nil {
			return nil, err
		}
		var ps []process
		for _, pid := range pids {
			ps = append(ps, process{pid: pid, args: engineArgs(a.proc.engineConfig())})
		}
		return ps, nil
	}
	t.Cleanup(func() { apksimProcesses = old })
}

func okAll(_ int, _ string) string { return okReply("") }

func TestAPKSimIdentity(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	if a.ID() != "apksim:pixel" || a.Kind() != target.KindAPKSim || a.Label() != "pixel" || a.Profile() != "phone" {
		t.Fatalf("identity: %s %s %s %s", a.ID(), a.Kind(), a.Label(), a.Profile())
	}
	d, err := a.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := target.Description{Form: "phone", OS: "android", OSVersion: "17", APILevel: 37, Transport: "apksim"}
	if d != want {
		t.Fatalf("Describe = %+v, want %+v", d, want)
	}
	if a.Serial() != "emulator-5600" || a.BootsOnOpen() {
		t.Fatalf("running: serial %q bootsOnOpen %v", a.Serial(), a.BootsOnOpen())
	}
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if a.Serial() != "" || !a.BootsOnOpen() {
		t.Fatalf("stopped: serial %q bootsOnOpen %v", a.Serial(), a.BootsOnOpen())
	}
}

func TestAPKSimFormForEachProfile(t *testing.T) {
	rt := NewApksimRuntime(ApksimRuntimeConfig{})
	for id, form := range map[string]string{
		"phone": "phone", "phone-small": "phone", "foldable": "foldable",
		"tablet": "tablet", "tv": "tv", "wear": "wear",
	} {
		d, _ := NewAPKSim(rt, ApksimSimulator{Name: id, Profile: id}).Describe(context.Background())
		if d.Form != form {
			t.Errorf("profile %s: form %q, want %q", id, d.Form, form)
		}
	}
}

func TestAPKSimLimitations(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	fixed := []string{"android17Only", "noPlayServices", "noCamera", "noWindowBlur", "noUIAutomator", "singleApp", "fakedServices"}
	if got := a.Limitations(); !slices.Equal(got, fixed) {
		t.Fatalf("Limitations = %v, want %v", got, fixed)
	}
	a.rt.cfg.Video.MarkNoVideo("/packs/1", "no frames")
	if got := a.Limitations(); !slices.Equal(got, append(fixed, "noVideo")) {
		t.Fatalf("after a failed check: %v", got)
	}
	// The pack is remembered after the run ends.
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if got := a.Limitations(); !slices.Contains(got, "noVideo") {
		t.Fatalf("stopped: %v, want noVideo kept", got)
	}
}

func TestAPKSimBootStatus(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	a.proc.SyncSerial(DeviceInfo{Serial: "emulator-5600", State: "device"}, true)
	bs := a.BootStatus(context.Background())
	if bs.Target != "apksim:pixel" || bs.State != "up" || !bs.ProcessAlive || !bs.BootCompleted || bs.ADBState != "device" || bs.Serial != "emulator-5600" {
		t.Fatalf("running: %+v", bs)
	}

	a.proc.mu.Lock()
	a.proc.run.listening = false
	a.proc.stage = ApksimStageDownloadingPack
	a.proc.listed = false
	a.proc.mu.Unlock()
	bs = a.BootStatus(context.Background())
	if bs.State != "booting" || bs.Stage != "downloadingPack" || bs.BootCompleted || bs.ADBState != "absent" {
		t.Fatalf("booting: %+v", bs)
	}

	a.proc.mu.Lock()
	a.proc.run, a.proc.serial, a.proc.stage = nil, "", ""
	a.proc.lastErr = "engine exited: no pack"
	a.proc.mu.Unlock()
	bs = a.BootStatus(context.Background())
	if bs.State != "stopped" || bs.ProcessAlive || bs.LastError != "engine exited: no pack" || bs.ADBState != "" {
		t.Fatalf("stopped: %+v", bs)
	}
	if a.LastError() != "engine exited: no pack" {
		t.Fatalf("LastError = %q", a.LastError())
	}
}

func TestAPKSimAgentCommands(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	ctx := context.Background()
	if err := a.Tap(ctx, 10, 20); err != nil {
		t.Fatal(err)
	}
	if err := a.PressKey(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if err := a.TypeText(ctx, "hi \"there\"\nnext"); err != nil {
		t.Fatal(err)
	}
	if err := a.TypeText(ctx, ""); err != nil {
		t.Fatal(err)
	}
	want := []string{"input tap 10 20", "input key 4", `input text "hi \"there\"\nnext"`}
	if got := srv.commands(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestAPKSimTextCannotBreakTheLine(t *testing.T) {
	for _, s := range []string{"a\nping", "a\r\nping", "x y", "; rm -rf /", "$(id)"} {
		c := apksimTextCommand(s)
		if strings.ContainsAny(c, "\r\n") {
			t.Errorf("%q: command %q holds a line break", s, c)
		}
	}
}

func TestAPKSimSwipeIsDownMovesUp(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	if err := a.Swipe(context.Background(), 0, 0, 100, 200, 64); err != nil {
		t.Fatal(err)
	}
	got := srv.commands()
	want := []string{"input down 0 0", "input move 25 50", "input move 50 100", "input move 75 150", "input move 100 200", "input up 100 200"}
	if !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestAPKSimSwipeCancelledMidway(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, srv := newTestAPKSim(t, func(n int, cmd string) string {
		if n == 3 { // the second move: the caller gives up
			cancel()
		}
		return okReply("")
	})
	if err := a.Swipe(ctx, 0, 0, 100, 0, 1000); err == nil {
		t.Fatal("a cancelled swipe returned nil")
	}
	got := srv.commands()
	cancelled := slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "input cancel ") })
	if got[0] != "input down 0 0" || !cancelled || slices.Contains(got, "input up 100 0") {
		t.Fatalf("commands = %q, want a down, a cancel and no up", got)
	}
}

// A swipe whose context ends while its next move waits for the connection,
// held by another caller, still cancels the touch its down left held.
func TestAPKSimSwipeCancelledWhileQueued(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ctl atomic.Pointer[ApksimControl]
	uiDone := make(chan struct{})
	a, srv := newTestAPKSim(t, func(_ int, cmd string) string {
		switch cmd {
		case "input down 0 0":
			// Another caller takes the connection as soon as the down is
			// answered, and holds it past the swipe's first tick.
			go func() {
				defer close(uiDone)
				_, _ = ctl.Load().Do(context.Background(), "ui")
			}()
		case "ui":
			time.Sleep(60 * time.Millisecond) // the move is queued by now
			cancel()
			time.Sleep(40 * time.Millisecond)
		}
		return okReply("")
	})
	c, _ := a.ctl()
	ctl.Store(c)
	if err := a.Swipe(ctx, 0, 0, 100, 0, 1000); err == nil {
		t.Fatal("a cancelled swipe returned nil")
	}
	<-uiDone
	got := srv.commands()
	want := []string{"input down 0 0", "ui", "input cancel 0 0"}
	if !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestAPKSimScreenshot(t *testing.T) {
	png := string(target.PNGMagic) + "rest"
	a, _ := newTestAPKSim(t, func(_ int, cmd string) string {
		if cmd == "screenshot" {
			return okReply(png)
		}
		return okReply("")
	})
	b, err := a.Screenshot(context.Background())
	if err != nil || string(b) != png {
		t.Fatalf("Screenshot = %q, %v", b, err)
	}

	a2, _ := newTestAPKSim(t, func(int, string) string { return okReply("not a png") })
	if _, err := a2.Screenshot(context.Background()); err == nil {
		t.Fatal("a non-PNG payload passed")
	}
}

// apksimDumpSample has the shape ViewDumper writes: bounds as [l, t, r, b],
// a null resourceId, an "#0x" id and a hidden subtree.
const apksimDumpSample = `{"windows":[{"systemBarInsets":[0,0,0,0],"contentArea":[0,0,1080,2400],"root":
{"class":"com.android.internal.policy.DecorView","id":null,"resourceId":null,"bounds":[0,0,1080,2400],"visibility":"VISIBLE","shown":true,"text":null,"focused":false,"enabled":true,"clickable":false,"desc":null,"children":[
 {"class":"android.widget.Button","id":"ok","resourceId":"com.example:id/ok","bounds":[100,200,300,260],"visibility":"VISIBLE","shown":true,"text":"OK","focused":true,"enabled":true,"clickable":true,"desc":"confirm","children":[]},
 {"class":"android.widget.TextView","id":"#0x7f0a0001","resourceId":null,"bounds":[0,300,1080,400],"visibility":"VISIBLE","shown":true,"text":"Hello","focused":false,"enabled":false,"clickable":false,"desc":null,"children":[]},
 {"class":"android.widget.FrameLayout","id":"gone","resourceId":"com.example:id/gone","bounds":[0,0,10,10],"visibility":"GONE","shown":false,"text":null,"focused":false,"enabled":true,"clickable":true,"desc":null,"children":[
  {"class":"android.widget.Button","id":"inner","resourceId":"com.example:id/inner","bounds":[0,0,5,5],"shown":true,"text":"Hidden","enabled":true,"clickable":true,"children":[]}]}
]}}]}`

func TestAPKSimInspect(t *testing.T) {
	a, _ := newTestAPKSim(t, func(_ int, cmd string) string { return okReply(apksimDumpSample) })
	ui, err := a.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ui.Width != 1080 || ui.Height != 2400 {
		t.Fatalf("size %dx%d", ui.Width, ui.Height)
	}
	root := ui.Root
	if root.Class != "com.android.internal.policy.DecorView" || len(root.Children) != 2 {
		t.Fatalf("root %+v, %d children (want the hidden one left out)", root.Class, len(root.Children))
	}
	ok := root.Children[0]
	if ok.ID != "com.example:id/ok" || ok.Text != "OK" || ok.Desc != "confirm" || !ok.Clickable || !ok.Focused || ok.Disabled {
		t.Fatalf("button %+v", ok)
	}
	if ok.Bounds != [4]int{100, 200, 300, 260} || ok.Center != [2]int{200, 230} {
		t.Fatalf("button bounds %v center %v", ok.Bounds, ok.Center)
	}
	tv := root.Children[1]
	if tv.ID != "" || tv.Text != "Hello" || !tv.Disabled {
		t.Fatalf("text view %+v", tv)
	}
}

func TestParseApksimViewsWrapsSeveralWindows(t *testing.T) {
	out := `{"windows":[
		{"root":{"class":"A","bounds":[0,0,1080,2400],"shown":true,"children":[]}},
		{"root":{"class":"B","bounds":[0,2300,1080,2500],"shown":true,"children":[]}},
		{"root":null}]}`
	root, err := parseApksimViews([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Children) != 2 || root.Children[0].Class != "A" || root.Children[1].Class != "B" {
		t.Fatalf("root %+v", root)
	}
	if root.Bounds != [4]int{0, 0, 1080, 2500} {
		t.Fatalf("bounds %v", root.Bounds)
	}
	if _, err := parseApksimViews([]byte(`{"windows":[]}`)); err == nil {
		t.Fatal("no windows parsed")
	}
}

func TestWindowsForeground(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{"app drawn", `{"windows":[{"id":1,"activity":"com.example/.Main","shown":true,"drawsFinished":3}]}`, true},
		{"no activity", `{"windows":[{"id":1,"title":"StatusBar","shown":true,"drawsFinished":3}]}`, false},
		{"not drawn yet", `{"windows":[{"id":1,"activity":"com.example/.Main","shown":true,"drawsFinished":0}]}`, false},
		{"hidden", `{"windows":[{"id":1,"activity":"com.example/.Main","shown":false,"drawsFinished":3}]}`, false},
		{"garbage", `ERR nope`, false},
		{"empty", `{}`, false},
	} {
		if got := windowsForeground([]byte(tc.out)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// apksimAmStartWear is what `adb -s emulator-5556 shell am start -n
// <pkg>/<pkg>.android.MainActivity` printed on a wear apksim right after
// the first install, exit 0, before the engine had made control.sock.
const apksimAmStartWear = "Starting: Intent { cmp=dev.bmcreations.loupe.handset/.android.MainActivity }\n"

// withFakeADB points a's runtime at a fake adb that logs its argv to the
// returned file and answers `shell am start` with $FAKE_AM_OUT, exiting
// $FAKE_AM_EXIT, and lists a's serial as a ready adb device. With
// $FAKE_AM_GATE set, am start does not answer until that file exists.
func withFakeADB(t *testing.T, a *APKSim, out string, exit int) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	bin := filepath.Join(dir, "adb")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> \"$FAKE_ADB_LOG\"\n" +
		"case \"$*\" in\n" +
		"  *' shell am start '*)\n" +
		"    while [ -n \"$FAKE_AM_GATE\" ] && [ ! -e \"$FAKE_AM_GATE\" ]; do sleep 0.02; done\n" +
		"    printf '%s' \"$FAKE_AM_OUT\"; exit \"$FAKE_AM_EXIT\" ;;\n" +
		"esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_ADB_LOG", log)
	t.Setenv("FAKE_AM_OUT", out)
	t.Setenv("FAKE_AM_EXIT", strconv.Itoa(exit))
	a.rt.cfg.ADB = ADB{Path: bin}
	a.proc.SyncSerial(DeviceInfo{Serial: "emulator-5600", State: "device"}, true)
	return log
}

// TestAPKSimLaunchNeedsNoControl is the first launch after an install: adb
// lists the simulator but the engine has no control.sock yet, so the
// launch has to go through adb.
func TestAPKSimLaunchNeedsNoControl(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	a.ctl = func() (*ApksimControl, error) {
		return nil, errors.New("apksim: connect /x/control.sock: dial unix /x/control.sock: connect: no such file or directory")
	}
	log := withFakeADB(t, a, apksimAmStartWear, 0)
	const pkg, act = "dev.bmcreations.loupe.handset", "dev.bmcreations.loupe.handset.android.MainActivity"
	res, err := a.Launch(context.Background(), pkg, act)
	if err != nil || res.Activity != pkg+"/"+act {
		t.Fatalf("Launch = %+v, %v", res, err)
	}
	argv, _ := os.ReadFile(log)
	want := "-s emulator-5600 shell am start -n '" + pkg + "/" + act + "'\n"
	if string(argv) != want {
		t.Fatalf("adb argv = %q, want %q", argv, want)
	}
	if got := srv.commands(); len(got) != 0 {
		t.Fatalf("control commands = %q, want none", got)
	}
}

func TestAPKSimLaunch(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Main }\n", 0)
	res, err := a.Launch(context.Background(), "com.example", ".Main")
	if err != nil || res.Activity != "com.example/.Main" {
		t.Fatalf("Launch = %+v, %v", res, err)
	}

	for _, tc := range []struct {
		name string
		out  string
		exit int
		is   error
	}{
		{"missing activity", "Starting: Intent { cmp=com.example/.Nope }\nError type 3\nError: Activity class {com.example/com.example.Nope} does not exist.\n", 1, ErrNoSuchActivity},
		{"missing activity, exit 0", "Starting: Intent { cmp=com.example/.Nope }\nError type 3\nError: Activity class {com.example/com.example.Nope} does not exist.\n", 0, ErrNoSuchActivity},
		{"nothing printed", "", 0, nil},
	} {
		b, _ := newTestAPKSim(t, okAll)
		withFakeADB(t, b, tc.out, tc.exit)
		_, err := b.Launch(context.Background(), "com.example", ".Nope")
		if err == nil || (tc.is != nil && !errors.Is(err, tc.is)) {
			t.Errorf("%s: %v, want an error wrapping %v", tc.name, err, tc.is)
		}
	}

	if err := a.CheckLaunch("com.example", ""); !errors.Is(err, target.ErrNoControl) {
		t.Fatalf("package only: %v, want ErrNoControl (501)", err)
	}
	if err := a.CheckLaunch("com.example; reboot", ".Main"); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("bad package: %v", err)
	}
	if err := a.CheckLaunch("com.example", ".Main $(id)"); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("bad activity: %v", err)
	}
}

func TestAPKSimAdbCallsNeedAListedSerial(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	if _, err := a.Install(context.Background(), []string{"/x.apk"}, target.InstallOptions{}); !errors.Is(err, target.ErrDeviceUnreachable) {
		t.Fatalf("Install before adb lists it: %v", err)
	}
	if _, err := a.Launch(context.Background(), "com.example", ".Main"); !errors.Is(err, target.ErrDeviceUnreachable) {
		t.Fatalf("Launch before adb lists it: %v", err)
	}
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if _, err := a.Logcat(context.Background(), target.LogcatQuery{}); !errors.Is(err, ErrApksimNotRunning) {
		t.Fatalf("Logcat while stopped: %v", err)
	}
}

func TestAPKSimCapabilities(t *testing.T) {
	var tg target.Target = &APKSim{}
	for name, ok := range map[string]bool{
		"Actuator":      is[target.Actuator](tg),
		"Screenshotter": is[target.Screenshotter](tg),
		"Inspector":     is[target.Inspector](tg),
		"Installer":     is[target.Installer](tg),
		"Logcatter":     is[target.Logcatter](tg),
		"Launcher":      is[target.Launcher](tg),
		"Starter":       is[target.Starter](tg),
		"Stopper":       is[target.Stopper](tg),
		"Deleter":       is[target.Deleter](tg),
		"Booter":        is[target.Booter](tg),
		"BootReporter":  is[target.BootReporter](tg),
		"Describer":     is[target.Describer](tg),
	} {
		if !ok {
			t.Errorf("APKSim is not a %s", name)
		}
	}
	// Unprobed calls answer 501 because the target does not have them.
	for name, ok := range map[string]bool{
		"LongPresser":    is[target.LongPresser](tg),
		"Pincher":        is[target.Pincher](tg),
		"Rotator":        is[target.Rotator](tg),
		"Terminator":     is[target.Terminator](tg),
		"URLOpener":      is[target.URLOpener](tg),
		"Clipboarder":    is[target.Clipboarder](tg),
		"Uninstaller":    is[target.Uninstaller](tg),
		"ModKeyPresser":  is[target.ModKeyPresser](tg),
		"Resetter":       is[target.Resetter](tg),
		"StateSaver":     is[target.StateSaver](tg),
		"OptionLauncher": is[target.OptionLauncher](tg),
	} {
		if ok {
			t.Errorf("APKSim is a %s, which no saved check backs", name)
		}
	}
	var s target.Stream = &apksimStream{}
	if !is[target.TextTyper](s) || !is[target.LiveBitRater](s) || !is[target.LiveResizer](s) {
		t.Error("apksimStream lost TextTyper, LiveBitRater or LiveResizer")
	}
}

func is[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

func TestAPKSimIdleStop(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	a.mu.Lock()
	a.lastUsed = time.Now().Add(-time.Hour)
	a.streams = 1
	a.mu.Unlock()
	if stopped, _ := a.StopIfIdle(context.Background(), time.Minute); stopped {
		t.Fatal("stopped with a stream open")
	}
	a.mu.Lock()
	a.streams = 0
	a.mu.Unlock()
	if !(a.IdleFor(time.Now()) > 50*time.Minute) || a.InUse() {
		t.Fatalf("idle %v inUse %v", a.IdleFor(time.Now()), a.InUse())
	}
	if err := a.Tap(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	if a.IdleFor(time.Now()) > time.Minute {
		t.Fatal("a tap did not mark the simulator used")
	}
	if stopped, _ := a.StopIfIdle(context.Background(), time.Minute); stopped {
		t.Fatal("stopped right after a tap")
	}
}

func identity(x, y int32) (int, int) { return int(x), int(y) }

func waitCommands(t *testing.T, srv *ctlServer, n int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := srv.commands(); len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("got %q, want %d commands", srv.commands(), n)
	return nil
}

func TestApksimInputCoalescesOnlyMoves(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	srv := newCtlServer(t, func(n int, cmd string) string {
		if n == 2 { // hold the first move's reply while more queue up
			<-gate
		}
		return okReply("")
	})
	ctl := NewApksimControl(srv.path, nil)
	defer ctl.Close()
	in := newApksimInput(ctl, identity, nil)
	defer in.close()

	touch := func(a target.TouchAction, x int32) {
		if err := in.touch(target.Touch{Action: a, PointerID: 1, X: x, Y: x}); err != nil {
			t.Fatal(err)
		}
	}
	touch(target.TouchDown, 1)
	touch(target.TouchMove, 2)
	waitCommands(t, srv, 2) // the first move is in flight
	touch(target.TouchMove, 3)
	touch(target.TouchMove, 4) // replaces 3
	touch(target.TouchUp, 5)
	touch(target.TouchDown, 6)
	touch(target.TouchMove, 7) // after a down: kept
	touch(target.TouchCancel, 8)
	once.Do(func() { close(gate) })

	got := waitCommands(t, srv, 7)
	want := []string{
		"input down 1 1", "input move 2 2", "input move 4 4", "input up 5 5",
		"input down 6 6", "input move 7 7", "input cancel 8 8",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestApksimInputOnePointer(t *testing.T) {
	srv := newCtlServer(t, okAll)
	ctl := NewApksimControl(srv.path, nil)
	defer ctl.Close()
	in := newApksimInput(ctl, identity, nil)
	defer in.close()
	for _, tc := range []target.Touch{
		{Action: target.TouchDown, PointerID: 1, X: 1, Y: 1},
		{Action: target.TouchDown, PointerID: 2, X: 9, Y: 9}, // ignored
		{Action: target.TouchMove, PointerID: 2, X: 9, Y: 9}, // ignored
		{Action: target.TouchUp, PointerID: 2, X: 9, Y: 9},   // ignored
		{Action: target.TouchUp, PointerID: 1, X: 2, Y: 2},
		{Action: target.TouchMove, PointerID: 1, X: 3, Y: 3}, // nothing down: ignored
	} {
		_ = in.touch(tc)
	}
	got := waitCommands(t, srv, 2)
	time.Sleep(30 * time.Millisecond)
	if got = srv.commands(); !slices.Equal(got, []string{"input down 1 1", "input up 2 2"}) {
		t.Fatalf("commands = %q", got)
	}
}

func TestApksimInputCloseCancelsHeldTouch(t *testing.T) {
	srv := newCtlServer(t, okAll)
	ctl := NewApksimControl(srv.path, nil)
	defer ctl.Close()
	in := newApksimInput(ctl, identity, nil)
	_ = in.touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: 10, Y: 10})
	_ = in.touch(target.Touch{Action: target.TouchMove, PointerID: 1, X: 20, Y: 30})
	waitCommands(t, srv, 2)
	in.close()
	got := srv.commands()
	if got[len(got)-1] != "input cancel 20 30" {
		t.Fatalf("commands = %q, want a cancel at the last point sent", got)
	}
	if err := in.touch(target.Touch{Action: target.TouchDown, PointerID: 1}); !errors.Is(err, errApksimInputClosed) {
		t.Fatalf("touch after close: %v", err)
	}
}

func TestApksimInputNeverBlocksTheCaller(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	srv := newCtlServer(t, func(int, string) string { <-block; return okReply("") })
	ctl := NewApksimControl(srv.path, nil)
	defer ctl.Close()
	in := newApksimInput(ctl, identity, nil)
	start := time.Now()
	_ = in.touch(target.Touch{Action: target.TouchDown, PointerID: 1})
	for i := range 500 {
		_ = in.touch(target.Touch{Action: target.TouchMove, PointerID: 1, X: int32(i)})
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("500 touches took %v with the engine stalled", d)
	}
}

func TestApksimStreamScrollKeyText(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	ctl, _ := a.ctl()
	s := &apksimStream{ApksimVideoStream: &ApksimVideoStream{meta: target.Meta{Width: 540, Height: 1200}}, a: a}
	s.in = newApksimInput(ctl, s.toDevice, nil)
	defer s.in.close()

	if err := s.Scroll(target.Scroll{X: 270, Y: 600, VScroll: -1.5, HScroll: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.Key(target.Key{Action: target.KeyDown, Keycode: 4}); err != nil {
		t.Fatal(err)
	}
	if err := s.Key(target.Key{Action: target.KeyUp, Keycode: 4}); err != nil {
		t.Fatal(err)
	}
	if err := s.Key(target.Key{Action: target.KeyDown, Keycode: 29, Mods: target.ModCtrl}); !errors.Is(err, target.ErrModsUnsupported) {
		t.Fatalf("modified key: %v", err)
	}
	if err := s.Text("héllo"); err != nil {
		t.Fatal(err)
	}
	_ = s.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: 540, Y: 1200})
	got := waitCommands(t, srv, 5)
	want := []string{"input scroll 540 1200 -1.5 0", "input keydown 4", "input keyup 4", `input text "héllo"`, "input down 1079 2399"}
	if !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestScaleToDevice(t *testing.T) {
	for _, tc := range []struct {
		x, y, mw, mh, dw, dh int
		wx, wy               int
	}{
		{270, 600, 540, 1200, 1080, 2400, 540, 1200},   // half size
		{600, 270, 1200, 540, 1080, 2400, 1200, 540},   // video landscape, profile portrait
		{-5, 9999, 540, 1200, 1080, 2400, 0, 2399},     // clamped
		{12, 34, 0, 0, 1080, 2400, 12, 34},             // no meta yet
		{1280, 800, 2560, 1600, 2560, 1600, 1280, 800}, // tablet, native
	} {
		x, y := scaleToDevice(tc.x, tc.y, tc.mw, tc.mh, tc.dw, tc.dh)
		if x != tc.wx || y != tc.wy {
			t.Errorf("scale(%d,%d %dx%d→%dx%d) = %d,%d, want %d,%d", tc.x, tc.y, tc.mw, tc.mh, tc.dw, tc.dh, x, y, tc.wx, tc.wy)
		}
	}
}

// An agent call that arrives while an idle stop is under way waits for the
// stop to end, so it never finds the engine half gone.
func TestAPKSimCallWaitsOutAnIdleStop(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	a.mu.Lock()
	a.lastUsed = time.Now().Add(-time.Hour)
	a.mu.Unlock()
	// Holding the process lock keeps Stop from finishing.
	a.proc.opMu.Lock()
	stopped := make(chan bool)
	go func() {
		ok, _ := a.StopIfIdle(context.Background(), time.Minute)
		stopped <- ok
	}()
	// StopIfIdle holds idleMu once it is inside Stop; wait for that.
	deadline := time.Now().Add(2 * time.Second)
	for a.idleMu.TryLock() {
		a.idleMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("StopIfIdle never took idleMu")
		}
		time.Sleep(time.Millisecond)
	}
	began := make(chan struct{})
	go func() {
		end := a.begin()
		close(began)
		end()
	}()
	select {
	case <-began:
		t.Fatal("a call began while the idle stop was under way")
	case <-time.After(50 * time.Millisecond):
	}
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	a.proc.opMu.Unlock()
	if !<-stopped {
		t.Error("StopIfIdle did not stop an idle simulator")
	}
	select {
	case <-began:
	case <-time.After(2 * time.Second):
		t.Fatal("the call never began after the stop")
	}
}

func TestApksimBootRefusedWhileOff(t *testing.T) {
	rt := NewApksimRuntime(ApksimRuntimeConfig{})
	rt.SetEnabled(false)
	if err := rt.Process("pixel").Boot(context.Background()); !errors.Is(err, ErrApksimOff) {
		t.Fatalf("boot while off = %v, want ErrApksimOff", err)
	}
	rt.SetEnabled(true)
	if err := rt.Process("pixel").Boot(context.Background()); errors.Is(err, ErrApksimOff) {
		t.Fatalf("boot while on = %v", err)
	}
}
