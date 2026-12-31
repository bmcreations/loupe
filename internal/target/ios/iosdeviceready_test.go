package ios

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	// readyRootPid is the pid on the application element at the root of the
	// phoneax fixtures; their other elements belong to readyOtherPid.
	readyRootPid  = 47425
	readyOtherPid = 47450

	porchURL = "file:///private/var/containers/Bundle/Application/9C1E/Porchlight.app/"
	porchExe = porchURL + "Porchlight"
	otherURL = "file:///private/var/containers/Bundle/Application/77AB/Lantern.app/"
	otherExe = otherURL + "Lantern"
)

// readyPhone is a wired phone whose dumps, apps and processes a test sets.
type readyPhone struct {
	*Device
	dir string

	apps    map[string]string // bundle -> URL
	procs   []phoneProc
	appsErr error
	procErr error

	appLists, procLists int
}

func newReadyPhone(t *testing.T) *readyPhone {
	t.Helper()
	bin, _, _ := fakePhoneSimcap(t)
	p := &readyPhone{
		Device: phoneUnderTest(t, bin),
		dir:    filepath.Dir(bin),
		apps:   map[string]string{"com.example.porchlight": porchURL, "com.example.lantern": otherURL},
		procs:  []phoneProc{{PID: readyRootPid, Executable: porchExe}, {PID: readyOtherPid, Executable: otherExe}},
	}
	p.info.Transport = "wired"

	bridge := `#!/bin/sh
d="$(dirname "$0")"
echo dump >> "$d/dumps"
if [ -f "$d/hang" ]; then sleep 30 & wait; fi
cat "$d/frames"
`
	if err := os.WriteFile(filepath.Join(p.dir, simcapBridgeName), []byte(bridge), 0o755); err != nil {
		t.Fatal(err)
	}
	var frames []byte
	for _, name := range []string{"initialdump", "additionaldata"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "phoneax", name+".bplist"))
		if err != nil {
			t.Fatal(err)
		}
		frames = binary.LittleEndian.AppendUint32(frames, uint32(len(raw)))
		frames = append(frames, raw...)
	}
	if err := os.WriteFile(filepath.Join(p.dir, "frames"), frames, 0o644); err != nil {
		t.Fatal(err)
	}

	old := devicectl
	t.Cleanup(func() { devicectl = old })
	devicectl = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		var result map[string]any
		switch strings.Join(args[:3], " ") {
		case "device info apps":
			p.appLists++
			if p.appsErr != nil {
				return []byte("apps failed"), p.appsErr
			}
			apps := []map[string]string{}
			for bundle, url := range p.apps {
				apps = append(apps, map[string]string{"bundleIdentifier": bundle, "url": url})
			}
			result = map[string]any{"apps": apps}
		case "device info processes":
			p.procLists++
			if p.procErr != nil {
				return []byte("processes failed"), p.procErr
			}
			result = map[string]any{"runningProcesses": p.procs}
		default:
			t.Errorf("ready ran devicectl %v, which is not a read", args)
			return nil, errors.New("unexpected")
		}
		raw, err := json.Marshal(map[string]any{"result": result})
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(flag(args, "-j"), raw, 0o644)
	}
	return p
}

func (p *readyPhone) dumps(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(p.dir, "dumps"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "dump")
}

// sample is one wait sample's context.
func sample(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPhoneCheckReady(t *testing.T) {
	p := newReadyPhone(t)
	if err := p.CheckReady(t.Context()); err != nil {
		t.Fatalf("CheckReady on a wired phone: %v", err)
	}

	for _, transport := range []string{"localNetwork", ""} {
		p.info.Transport = transport
		if err := p.CheckReady(t.Context()); !errors.Is(err, ErrIOSStreamNeedsCable) {
			t.Errorf("CheckReady over %q = %v; want ErrIOSStreamNeedsCable", transport, err)
		}
	}
	p.info.Transport = "wired"

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.CheckReady(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("CheckReady under a cancelled context = %v", err)
	}

	if err := os.Remove(filepath.Join(p.dir, simcapBridgeName)); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckReady(t.Context()); err == nil || !strings.Contains(err.Error(), simcapBridgeName) {
		t.Errorf("CheckReady without the bridge = %v", err)
	}
	p.SetSimcap("")
	if err := p.CheckReady(t.Context()); err == nil || !strings.Contains(err.Error(), "simcap") {
		t.Errorf("CheckReady without simcap = %v", err)
	}

	if p.appLists+p.procLists+p.dumps(t) != 0 {
		t.Errorf("CheckReady read the phone: %d app lists, %d process lists, %d dumps", p.appLists, p.procLists, p.dumps(t))
	}
}

func TestPhoneFrontApp(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*readyPhone)
		want string
	}{
		{"the app in front", func(*readyPhone) {}, "com.example.porchlight"},
		{"another app in front", func(p *readyPhone) {
			p.procs = []phoneProc{{PID: readyRootPid, Executable: otherExe}, {PID: 9, Executable: porchExe}}
		}, "com.example.lantern"},
		{"an unlisted process, as SpringBoard", func(p *readyPhone) {
			p.procs = []phoneProc{{PID: readyRootPid, Executable: "file:///System/Library/CoreServices/SpringBoard.app/SpringBoard"}}
		}, ""},
		{"two bundles at one URL", func(p *readyPhone) {
			p.apps["com.example.twin"] = porchURL
		}, ""},
		{"an extension of the app", func(p *readyPhone) {
			p.procs = []phoneProc{{PID: readyRootPid, Executable: porchURL + "PlugIns/Widget.appex/Widget"}}
		}, ""},
		{"the pid is gone", func(p *readyPhone) {
			p.procs = []phoneProc{{PID: 9, Executable: porchExe}}
		}, ""},
		{"the pid is listed twice", func(p *readyPhone) {
			p.procs = []phoneProc{{PID: readyRootPid, Executable: porchExe}, {PID: readyRootPid, Executable: otherExe}}
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newReadyPhone(t)
			c.set(p)
			got, err := p.FrontApp(sample(t))
			if err != nil || got != c.want {
				t.Fatalf("FrontApp = %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestPhoneReadySampleDumpsOnce(t *testing.T) {
	p := newReadyPhone(t)
	ctx := sample(t)
	host := p.ReadySample()
	if _, err := host.FrontApp(ctx); err != nil {
		t.Fatal(err)
	}
	ui, err := host.Inspect(ctx)
	if err != nil || ui.Width != 1206 || ui.Height != 2622 || len(ui.Root.Children) == 0 {
		t.Fatalf("Inspect in the sample = %+v, %v", ui, err)
	}
	if n := p.dumps(t); n != 1 {
		t.Fatalf("one sample took %d dumps", n)
	}

	// A missing or already consumed dump must fail closed, even when an
	// ordinary Inspect could read a fresh tree.
	for _, h := range []target.ReadyHost{host, p.ReadySample()} {
		if ui, err := h.Inspect(ctx); ui != nil || err == nil || p.dumps(t) != 1 {
			t.Fatalf("Inspect without a dump = %v, %v after %d dumps", ui, err, p.dumps(t))
		}
	}
	if _, err := p.Inspect(ctx); err != nil || p.dumps(t) != 2 {
		t.Fatalf("ordinary Inspect: %v, %d dumps; want its own", err, p.dumps(t))
	}
}

// Pause one sample after its dump. A second wait on the same phone fails
// its dump before the first can inspect the tree it identified.
func TestPhoneReadyOverlappingSamples(t *testing.T) {
	p := newReadyPhone(t)
	p.info.OSVersion = "26.1"
	a, b := p.ReadySample(), p.ReadySample()
	first, second := sample(t), sample(t)
	dumped, resume := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		front, err := a.FrontApp(first)
		close(dumped)
		<-resume
		if front != "com.example.porchlight" || err != nil {
			t.Errorf("first FrontApp = %q, %v", front, err)
		}
		if ui, err := a.Inspect(first); err != nil || ui == nil || ui.Width != 1206 {
			t.Errorf("first Inspect = %v, %v", ui, err)
		}
	}()
	<-dumped
	if err := os.Remove(filepath.Join(p.dir, "frames")); err != nil {
		close(resume)
		<-done
		t.Fatal(err)
	}
	_, failed := b.FrontApp(second)
	close(resume)
	<-done
	if ui, err := b.Inspect(second); failed == nil || ui != nil || err != failed {
		t.Fatalf("second FrontApp error = %v, Inspect = %v, %v", failed, ui, err)
	}
	if n := p.dumps(t); n != 2 {
		t.Fatalf("two samples took %d dumps", n)
	}
}

func TestPhoneReadyFailedDumpIsNotRetried(t *testing.T) {
	p := newReadyPhone(t)
	if err := os.Remove(filepath.Join(p.dir, "frames")); err != nil {
		t.Fatal(err)
	}
	ctx := sample(t)
	host := p.ReadySample()
	_, first := host.FrontApp(ctx)
	_, second := host.Inspect(ctx)
	if first == nil || second != first || p.dumps(t) != 1 || p.procLists != 0 {
		t.Fatalf("FrontApp = %v, Inspect = %v after %d dumps and %d process lists", first, second, p.dumps(t), p.procLists)
	}
}

func TestPhoneReadyKeepsTheAppListUntilItMisses(t *testing.T) {
	p := newReadyPhone(t)
	for range 3 {
		if got, err := p.FrontApp(sample(t)); err != nil || got != "com.example.porchlight" {
			t.Fatalf("FrontApp = %q, %v", got, err)
		}
		if alive, err := p.AppAlive(sample(t), "com.example.porchlight", readyRootPid); err != nil || !alive {
			t.Fatalf("AppAlive = %v, %v", alive, err)
		}
	}
	if p.appLists != 1 {
		t.Fatalf("listed the apps %d times", p.appLists)
	}

	// A reinstall moves the bundle.
	moved := "file:///private/var/containers/Bundle/Application/F00D/Porchlight.app/"
	p.apps["com.example.porchlight"] = moved
	p.procs = []phoneProc{{PID: readyRootPid, Executable: moved + "Porchlight"}}
	if alive, err := p.AppAlive(sample(t), "com.example.porchlight", 0); err != nil || !alive {
		t.Fatalf("AppAlive after a reinstall = %v, %v", alive, err)
	}
	if got, err := p.FrontApp(sample(t)); err != nil || got != "com.example.porchlight" || p.appLists != 2 {
		t.Fatalf("FrontApp after a reinstall = %q, %v, %d app lists", got, err, p.appLists)
	}
}

func TestPhoneAppAlive(t *testing.T) {
	const porch = "com.example.porchlight"
	for _, c := range []struct {
		name  string
		procs []phoneProc
		pid   int
		want  bool
	}{
		{"the launched pid", []phoneProc{{PID: 12, Executable: porchExe}}, 12, true},
		{"restarted under another pid", []phoneProc{{PID: 13, Executable: porchExe}}, 12, false},
		{"the pid is another app now", []phoneProc{{PID: 12, Executable: otherExe}}, 12, false},
		{"no pid, running", []phoneProc{{PID: 13, Executable: porchExe}}, 0, true},
		{"no pid, only its extension", []phoneProc{{PID: 13, Executable: porchURL + "PlugIns/W.appex/W"}}, 0, false},
		{"no pid, gone", []phoneProc{{PID: 13, Executable: otherExe}}, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newReadyPhone(t)
			p.procs = c.procs
			alive, err := p.AppAlive(sample(t), porch, c.pid)
			if err != nil || alive != c.want {
				t.Fatalf("AppAlive = %v, %v; want %v", alive, err, c.want)
			}
		})
	}
}

// Each of these cannot say whether the app is running, so each is an error:
// false with no error would end the wait as exited.
func TestPhoneAppAliveCannotTell(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*readyPhone)
	}{
		{"the process list fails", func(p *readyPhone) { p.procErr = errors.New("exit status 1") }},
		{"the process list is empty", func(p *readyPhone) { p.procs = nil }},
		{"the app list fails", func(p *readyPhone) { p.appsErr = errors.New("exit status 1") }},
		{"the app list is empty", func(p *readyPhone) { p.apps = nil }},
		{"the bundle is not listed", func(p *readyPhone) { delete(p.apps, "com.example.porchlight") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newReadyPhone(t)
			c.set(p)
			if alive, err := p.AppAlive(sample(t), "com.example.porchlight", 0); err == nil || alive {
				t.Fatalf("AppAlive = %v, %v; want an error", alive, err)
			}
		})
	}
}

// The bridge's child keeps stdout open, which killing the bridge alone would
// leave the read waiting on.
func TestPhoneReadyDumpEndsWithItsContext(t *testing.T) {
	p := newReadyPhone(t)
	if err := os.WriteFile(filepath.Join(p.dir, "hang"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ScreenSize(t.Context()); err != nil { // start simcap outside the budget
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	front, err := p.FrontApp(ctx)
	if front != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FrontApp = %q, %v; want the deadline", front, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("FrontApp took %v past a 1s deadline", took)
	}
}

// Below iOS 27 ScreenSize asks the XCUITest runner, which launches an app on
// the phone; a ready sample must not.
func TestPhoneReadyLeavesTheRunnerAlone(t *testing.T) {
	p := newReadyPhone(t)
	p.info.OSVersion = "26.1"
	if _, _, err := p.ScreenSize(t.Context()); !errors.Is(err, ErrRunnerNotBuilt) {
		t.Fatalf("ScreenSize below iOS 27 = %v; want it to go to the runner", err)
	}
	if err := p.CheckReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := sample(t)
	host := p.ReadySample()
	if got, err := host.FrontApp(ctx); err != nil || got != "com.example.porchlight" {
		t.Fatalf("FrontApp = %q, %v", got, err)
	}
	if ui, err := host.Inspect(ctx); err != nil || ui.Width != 1206 {
		t.Fatalf("Inspect = %+v, %v", ui, err)
	}
}

// Use the controllable simcap script in phone mode. The capability check
// has already succeeded, as it would have in CheckReady.
func readySizePhone(t *testing.T) (*Device, readySim) {
	t.Helper()
	r := newReadySim(t)
	d := phoneUnderTest(t, r.simcap)
	d.phoneInput = new(true)
	d.info.OSVersion = "26.1"
	return d, r
}

func TestPhoneReadySizeCanceledDuringRoute(t *testing.T) {
	d, r := readySizePhone(t)
	r.set(t, "route-hang", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := d.readySize(ctx)
		done <- err
	}()
	r.awaitSent(t, "route")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("size during route = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("size kept waiting for route after cancellation")
	}
	r.unset(t, "route-hang")
	if w, _, err := d.readySize(t.Context()); err != nil || w != 1206 {
		t.Fatalf("next size = %d, %v", w, err)
	}
	if got := r.sent(t); !slices.Equal(got, []string{"route", "route", "size"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestPhoneReadySizeCanceledBehindInput(t *testing.T) {
	d, r := readySizePhone(t)
	in, err := d.input(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	swiped := make(chan error, 1)
	go func() {
		_, err := in.do(t.Context(), time.Minute, "swipe 1 1 2 2 100")
		swiped <- err
	}()
	defer func() {
		r.set(t, "release", "")
		if err := <-swiped; err != nil {
			t.Errorf("swipe = %v", err)
		}
	}()
	r.awaitSent(t, "swipe_1_1_2_2_100")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := d.readySize(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued size = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("size kept waiting for the swipe after its deadline")
	}
	if got := r.sent(t); !slices.Equal(got, []string{"route", "swipe_1_1_2_2_100"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestPhoneReleaseStillSentWithCanceledContext(t *testing.T) {
	d, r := readySizePhone(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _ = d.do(ctx, 0, "keyup 4")
	r.awaitSent(t, "keyup_4")
}

func TestPhoneFrontPid(t *testing.T) {
	app := func(pid uint64, kids ...uint64) *phoneNode {
		return &phoneNode{pid: pid, app: true, childIDs: kids}
	}
	elem := func(pid uint64) *phoneNode { return &phoneNode{pid: pid} }
	for _, c := range []struct {
		name string
		all  map[uint64]*phoneNode
		want int
	}{
		{"an app at the root", map[uint64]*phoneNode{1: app(7, 2), 2: elem(7)}, 7},
		{"another process's app below it", map[uint64]*phoneNode{1: app(7, 2), 2: app(8)}, 7},
		{"a stray element of another process", map[uint64]*phoneNode{1: app(7), 2: elem(8)}, 7},
		{"the root is no application element", map[uint64]*phoneNode{1: elem(7)}, 0},
		{"the root has no pid", map[uint64]*phoneNode{1: app(0)}, 0},
		{"two parentless apps", map[uint64]*phoneNode{1: app(7), 2: app(8)}, 0},
		{"one node, two pids", map[uint64]*phoneNode{1: {pid: 7, app: true, pidClash: true}}, 0},
	} {
		referenced := map[uint64]bool{}
		for _, n := range c.all {
			for _, id := range n.childIDs {
				referenced[id] = true
			}
		}
		if got := phoneFrontPid(c.all, referenced, 1); got != c.want {
			t.Errorf("%s: pid %d; want %d", c.name, got, c.want)
		}
	}

	merged := app(7)
	mergePhoneNode(merged, elem(0))
	if merged.pid != 7 || !merged.app || merged.pidClash {
		t.Errorf("merging a node with no pid: %+v", merged)
	}
	mergePhoneNode(merged, elem(8))
	if !merged.pidClash {
		t.Error("two dumps naming two pids for one node is not marked")
	}
}
