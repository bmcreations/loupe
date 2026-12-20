package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/trace"
)

const (
	unreadyAVD    = "fake_unready_avd"
	unreadySerial = "emulator-5560"
)

// unreadyFixture is a manager with one AVD whose qemu runs headless as pid
// 777 and which adb lists as offline. procs, stops and probe are what the
// seams answer; a test changes them.
type unreadyFixture struct {
	m     *Manager
	e     *android.Emulator
	procs map[string]android.RunningAVD
	stops atomic.Int32
	probe target.BootStatus
}

func newUnreadyFixture(t *testing.T) *unreadyFixture {
	t.Helper()
	f := &unreadyFixture{
		procs: map[string]android.RunningAVD{unreadyAVD: {PID: 777, Port: 5560, Headless: true}},
		probe: target.BootStatus{State: android.BootStateBooting, ProcessAlive: true, PID: 777, Serial: unreadySerial, ADBState: "offline"},
	}
	f.m = NewManager(target.Options{})
	t.Cleanup(f.m.Shutdown)
	f.e = android.NewEmulator(android.ADB{}, android.EmulatorConfig{AVD: unreadyAVD}, "", "")
	f.m.Register(f.e)
	f.m.SetEmulatorShutdown(time.Hour)

	oldProcs, oldProbe, oldStop := runningAVDs, unreadyProbe, unreadyStop
	runningAVDs = func(context.Context) map[string]android.RunningAVD { return f.procs }
	unreadyProbe = func(context.Context, *android.Emulator) target.BootStatus { return f.probe }
	unreadyStop = func(context.Context, *android.Emulator) error { f.stops.Add(1); return nil }
	t.Cleanup(func() { runningAVDs, unreadyProbe, unreadyStop = oldProcs, oldProbe, oldStop })

	f.sync("offline")
	return f
}

// sync is a SyncDevices in which adb lists the emulator in state, as adb
// does for one that has not come up and cannot be named for an AVD.
func (f *unreadyFixture) sync(state string) {
	f.m.SyncDevices([]android.DeviceInfo{{Serial: unreadySerial, State: state, Emulator: true}}, buildADB)
}

func (f *unreadyFixture) unreadyFor(now time.Time) time.Duration {
	d, _, _ := f.e.UnreadyFor(now)
	return d
}

func (f *unreadyFixture) idle(t *testing.T) {
	t.Helper()
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if len(f.m.shutAt) != 0 || len(f.m.lifeBusy) != 0 {
		t.Errorf("guard left behind: shutAt %v lifeBusy %v", f.m.shutAt, f.m.lifeBusy)
	}
}

func TestCheckUnreadyStopsAHeadlessUnclaimedEmulatorPastTheLimit(t *testing.T) {
	f := newUnreadyFixture(t)
	t0 := time.Now()
	f.m.mu.Lock()
	f.m.lastErr[f.e.ID()] = "stale"
	f.m.mu.Unlock()

	f.m.checkUnready(t.Context(), t0)
	if got := f.unreadyFor(t0.Add(time.Minute)); got != time.Minute {
		t.Fatalf("unready for %v a minute in, want 1m", got)
	}
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter-time.Second))
	if f.stops.Load() != 0 {
		t.Fatal("stopped before the limit")
	}

	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
	if f.stops.Load() != 1 {
		t.Fatalf("stops = %d past the limit, want 1", f.stops.Load())
	}
	if got := f.unreadyFor(t0.Add(unreadyStopAfter + 2*time.Second)); got != 0 {
		t.Errorf("still marked unready for %v after the stop", got)
	}
	if got := infoFor(t, f.m, f.e.ID()).LastError; got != "" {
		t.Errorf("lastError %q after the stop", got)
	}
	f.idle(t)
}

func TestCheckUnreadyReportsButLeavesAnExemptEmulator(t *testing.T) {
	for name, exempt := range map[string]func(f *unreadyFixture){
		"claimed":        func(f *unreadyFixture) { f.m.SetClaimed(func(string) bool { return true }) },
		"in session":     func(f *unreadyFixture) { f.m.mu.Lock(); f.m.sessions[f.e.ID()] = nil; f.m.mu.Unlock() },
		"windowed":       func(f *unreadyFixture) { f.procs[unreadyAVD] = android.RunningAVD{PID: 777, Port: 5560} },
		"shutdown 0":     func(f *unreadyFixture) { f.m.SetEmulatorShutdown(0) },
		"lifecycle busy": func(f *unreadyFixture) { f.m.mu.Lock(); f.m.lifeBusy[f.e.ID()] = true; f.m.mu.Unlock() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnreadyFixture(t)
			exempt(f)
			// A nil session stands for an open one; Shutdown must not close it.
			t.Cleanup(func() { f.m.mu.Lock(); delete(f.m.sessions, f.e.ID()); f.m.mu.Unlock() })
			t0 := time.Now()
			f.m.checkUnready(t.Context(), t0)
			late := t0.Add(unreadyStopAfter + time.Minute)
			f.m.checkUnready(t.Context(), late)

			if f.stops.Load() != 0 {
				t.Error("stopped an emulator that is in use")
			}
			// Still reported: boot status, the row and the boot error say so.
			if got := f.unreadyFor(late); got < unreadyStopAfter {
				t.Errorf("unready for %v, want the report to keep counting", got)
			}
			if name == "lifecycle busy" {
				return
			}
			f.idle(t)
		})
	}
}

func TestCheckUnreadyDoesNothingBeforeTheFirstSyncOrWhileADBIsDown(t *testing.T) {
	f := newUnreadyFixture(t)
	// A manager no SyncDevices has reached, as with -no-adb.
	fresh := NewManager(target.Options{})
	t.Cleanup(fresh.Shutdown)
	e := android.NewEmulator(android.ADB{}, android.EmulatorConfig{AVD: unreadyAVD}, "", "")
	fresh.Register(e)
	fresh.SetEmulatorShutdown(time.Hour)
	t0 := time.Now()
	fresh.checkUnready(t.Context(), t0)
	fresh.checkUnready(t.Context(), t0.Add(2*unreadyStopAfter))
	if d, _, _ := e.UnreadyFor(t0.Add(time.Hour)); d != 0 {
		t.Errorf("marked unready before any sync: %v", d)
	}

	// adb down: whatever was marked is cleared, nothing is stopped.
	f.m.checkUnready(t.Context(), t0)
	if f.unreadyFor(t0.Add(time.Minute)) == 0 {
		t.Fatal("not marked with adb up")
	}
	f.m.SetADBDown("adb is not responding")
	f.m.checkUnready(t.Context(), t0.Add(2*unreadyStopAfter))
	if f.stops.Load() != 0 || f.unreadyFor(t0.Add(3*unreadyStopAfter)) != 0 {
		t.Errorf("with adb down: stops %d, unready %v", f.stops.Load(), f.unreadyFor(t0.Add(3*unreadyStopAfter)))
	}
	f.idle(t)
}

func TestCheckUnreadyIgnoresASerialADBDoesNotList(t *testing.T) {
	f := newUnreadyFixture(t)
	// adb lists a different device only.
	f.m.SyncDevices([]android.DeviceInfo{{Serial: "emulator-5999", State: "offline", Emulator: true}}, buildADB)
	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)
	f.m.checkUnready(t.Context(), t0.Add(2*unreadyStopAfter))
	if f.stops.Load() != 0 || f.unreadyFor(t0.Add(3*unreadyStopAfter)) != 0 {
		t.Errorf("judged a serial adb does not list: stops %d, unready %v", f.stops.Load(), f.unreadyFor(t0.Add(3*unreadyStopAfter)))
	}

	// An AVD whose argv names no port has no serial to judge.
	f.procs[unreadyAVD] = android.RunningAVD{PID: 777, Headless: true}
	f.sync("offline")
	f.m.checkUnready(t.Context(), t0)
	if got := f.unreadyFor(t0.Add(time.Minute)); got != 0 {
		t.Errorf("marked unready with no serial: %v", got)
	}
}

func TestCheckUnreadyRestartsTheClockOnReadyOrANewPid(t *testing.T) {
	f := newUnreadyFixture(t)
	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)

	// Same pid, still offline: the clock keeps running.
	f.m.checkUnready(t.Context(), t0.Add(10*time.Minute))
	if got := f.unreadyFor(t0.Add(10 * time.Minute)); got != 10*time.Minute {
		t.Errorf("unready for %v, want 10m", got)
	}

	// A new qemu under the same AVD is a new boot.
	f.procs[unreadyAVD] = android.RunningAVD{PID: 888, Port: 5560, Headless: true}
	f.m.checkUnready(t.Context(), t0.Add(11*time.Minute))
	if got := f.unreadyFor(t0.Add(11 * time.Minute)); got != 0 {
		t.Errorf("a new pid kept the old clock: %v", got)
	}

	// Ready clears it, and a later offline starts over.
	f.sync("device")
	f.m.checkUnready(t.Context(), t0.Add(12*time.Minute))
	if got := f.unreadyFor(t0.Add(12 * time.Minute)); got != 0 {
		t.Errorf("ready emulator marked unready for %v", got)
	}
	f.sync("offline")
	f.m.checkUnready(t.Context(), t0.Add(30*time.Minute))
	if got := f.unreadyFor(t0.Add(30 * time.Minute)); got != 0 {
		t.Errorf("clock did not restart: %v", got)
	}
	if f.stops.Load() != 0 {
		t.Errorf("stopped %d times though the clock restarted", f.stops.Load())
	}

	// The process going away clears it too.
	delete(f.procs, unreadyAVD)
	f.m.checkUnready(t.Context(), t0.Add(31*time.Minute))
	if got := f.unreadyFor(t0.Add(31 * time.Minute)); got != 0 {
		t.Errorf("marked with no process: %v", got)
	}
}

func TestCheckUnreadySkipsAPausedEmulator(t *testing.T) {
	adb, _ := pauseADB(t)
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	m.SetEmulatorShutdown(time.Hour)
	e := attachedEmulator(m, adb, unreadyAVD, unreadySerial)
	time.Sleep(time.Millisecond)
	if paused, err := e.PauseIfIdle(t.Context(), time.Nanosecond); err != nil || !paused {
		t.Fatalf("PauseIfIdle = %v, %v", paused, err)
	}
	// adb calls a paused VM offline.
	m.mu.Lock()
	m.adbSynced = time.Now()
	m.adbStates = map[string]string{unreadySerial: "offline"}
	m.mu.Unlock()
	var stops atomic.Int32
	oldProcs, oldStop := runningAVDs, unreadyStop
	runningAVDs = func(context.Context) map[string]android.RunningAVD {
		return map[string]android.RunningAVD{unreadyAVD: {PID: 777, Port: 5560, Headless: true}}
	}
	unreadyStop = func(context.Context, *android.Emulator) error { stops.Add(1); return nil }
	t.Cleanup(func() { runningAVDs, unreadyStop = oldProcs, oldStop })

	t0 := time.Now()
	m.checkUnready(t.Context(), t0)
	m.checkUnready(t.Context(), t0.Add(2*unreadyStopAfter))
	if d, _, _ := e.UnreadyFor(t0.Add(3 * unreadyStopAfter)); d != 0 || stops.Load() != 0 {
		t.Errorf("paused emulator: unready %v, stops %d", d, stops.Load())
	}
}

// The stop is Stop, which kills the process. A snapshot of a wedged guest
// would replace the good one loupe-warm holds, so nothing may reach the
// snapshot store on the way, even with saving on and the emulator attached.
func TestStopUnreadyNeverSavesState(t *testing.T) {
	dir := t.TempDir()
	avdDir := filepath.Join(dir, "avd")
	if err := os.MkdirAll(avdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	warm := filepath.Join(avdDir, android.WarmSnapshot)
	if err := os.WriteFile(warm, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "adb")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n" +
		"case \"$*\" in\n  *get-state*) exit 1 ;;\n  *'emu kill'*) echo 'OK: killing emulator' ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tracePath := filepath.Join(dir, "trace.jsonl")
	tw, err := trace.Open(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	f := newUnreadyFixture(t)
	f.m.SetTrace(tw)
	unreadyStop = func(ctx context.Context, e *android.Emulator) error { return e.Stop(ctx) }
	f.e = android.NewEmulator(android.ADB{Path: bin}, android.EmulatorConfig{
		AVD: unreadyAVD, Dir: avdDir, KeepState: func() bool { return true },
	}, dir, "")
	f.m.Register(f.e)
	f.e.Attach(android.DeviceInfo{Serial: unreadySerial, State: "device"})
	// The process is there until the console kill, which is what makes Stop
	// ask the console at all.
	runFakeEmulator(t, &fakeProc{pid: 777, port: 5560, avd: unreadyAVD, gone: func() bool {
		b, _ := os.ReadFile(log)
		return strings.Contains(string(b), "emu kill")
	}})

	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
	_ = tw.Close()

	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "emu kill") {
		t.Fatalf("the stop never reached the console; adb calls:\n%s", b)
	}
	for _, banned := range []string{"snapshot", "savevm", "wipe"} {
		if strings.Contains(string(b), banned) {
			t.Errorf("the stop called adb %q:\n%s", banned, b)
		}
	}
	if got, err := os.ReadFile(warm); err != nil || string(got) != "good" {
		t.Errorf("loupe-warm after the stop: %q, %v; want it untouched", got, err)
	}
	for _, marker := range []string{"loupe-wipe", ".wipe"} {
		if _, err := os.Stat(filepath.Join(avdDir, marker)); err == nil {
			t.Errorf("the stop left %s", marker)
		}
	}
	if f.e.Serial() != "" {
		t.Errorf("still attached as %q after the stop", f.e.Serial())
	}
	if got := f.unreadyFor(t0.Add(unreadyStopAfter + 2*time.Second)); got != 0 {
		t.Errorf("not marked ready again after the stop: %v", got)
	}
	// The record names the serial and adb state the fresh probe saw, which
	// Stop detached by the time the trace is written.
	tb, _ := os.ReadFile(tracePath)
	for _, want := range []string{`"action":"offline-stop"`, `"serial":"emulator-5560"`, `"adbState":"offline"`, `"pid":777`} {
		if !strings.Contains(string(tb), want) {
			t.Errorf("trace %s lacks %s", tb, want)
		}
	}
}

// The pass read adb a moment before it acts. If the emulator came up in
// between, or the process is gone, stopping it would kill a healthy one.
func TestStopUnreadyBacksOffWhenTheFreshProbeDisagrees(t *testing.T) {
	for name, probe := range map[string]target.BootStatus{
		"came up":      {State: android.BootStateUp, ProcessAlive: true, PID: 777, ADBState: "device"},
		"adb ready":    {State: android.BootStateBooting, ProcessAlive: true, PID: 777, ADBState: "device"},
		"process gone": {State: android.BootStateStopped, ADBState: "offline"},
		"unlisted":     {State: android.BootStateBooting, ProcessAlive: true, PID: 777, ADBState: "absent"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnreadyFixture(t)
			f.probe = probe
			t0 := time.Now()
			f.m.checkUnready(t.Context(), t0)
			f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
			if f.stops.Load() != 0 {
				t.Error("stopped on a probe that disagrees")
			}
			f.idle(t)
		})
	}
}

// A probe that reads ready or unlisted ends the stretch the mark counts. If
// the emulator then goes offline again, its clock starts over: the old start
// would stop it on the first offline tick after, not unreadyStopAfter later.
func TestStopUnreadyClearsTheMarkWhenTheProbeReadsReadyOrAbsent(t *testing.T) {
	for _, adbState := range []string{"device", "absent"} {
		t.Run(adbState, func(t *testing.T) {
			f := newUnreadyFixture(t)
			offline := f.probe
			t0 := time.Now()
			f.m.checkUnready(t.Context(), t0)

			f.probe = target.BootStatus{State: android.BootStateBooting, ProcessAlive: true, PID: 777, Serial: unreadySerial, ADBState: adbState}
			late := t0.Add(unreadyStopAfter + time.Second)
			f.m.checkUnready(t.Context(), late)
			if f.stops.Load() != 0 {
				t.Fatal("stopped on a probe that disagrees")
			}
			if got := f.unreadyFor(late); got != 0 {
				t.Errorf("still marked unready for %v after a probe read %q", got, adbState)
			}

			f.probe = offline
			f.m.checkUnready(t.Context(), late.Add(30*time.Second))
			if f.stops.Load() != 0 {
				t.Error("stopped 30s into a new offline stretch on the old stretch's mark")
			}
			if got := f.unreadyFor(late.Add(30 * time.Second)); got != 0 {
				t.Errorf("new offline stretch already %v old", got)
			}
			f.idle(t)
		})
	}
}

func TestUnreadyStopAfterExceedsTheLongestBootWait(t *testing.T) {
	if unreadyStopAfter <= bootWaitMax {
		t.Errorf("unreadyStopAfter %v must exceed bootWaitMax %v, or a slow boot is killed under its caller", unreadyStopAfter, bootWaitMax)
	}
	if unreadyNoteAfter >= unreadyStopAfter {
		t.Errorf("the note at %v must come before the stop at %v", unreadyNoteAfter, unreadyStopAfter)
	}
}

func TestAnUnreadyRowSaysToShutItDownAndStaysAvailable(t *testing.T) {
	f := newUnreadyFixture(t)
	before := infoFor(t, f.m, f.e.ID())
	t0 := time.Now().Add(-5 * time.Minute)
	f.m.checkUnready(t.Context(), t0)
	got := infoFor(t, f.m, f.e.ID())
	if !strings.Contains(got.Reason, "shut it down") || !strings.Contains(got.Reason, "pid 777") {
		t.Errorf("reason %q", got.Reason)
	}
	if got.Available != before.Available || got.State != before.State {
		t.Errorf("available/state changed from %v/%q to %v/%q", before.Available, before.State, got.Available, got.State)
	}
}

// A replacement emulator starts its own clock; a fresh probe that finds a
// different pid than the one marked must not inherit the old mark.
func TestStopUnreadyBacksOffWhenTheProbeSeesAReplacementPid(t *testing.T) {
	f := newUnreadyFixture(t)
	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)
	f.probe.PID = 888
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
	if f.stops.Load() != 0 {
		t.Error("stopped a replacement process on the old process's mark")
	}
	f.idle(t)
}

// The probe can take seconds. What it lets through is checked again at the
// moment of the stop.
func TestStopUnreadyRechecksEligibilityAfterTheProbe(t *testing.T) {
	for name, change := range map[string]func(f *unreadyFixture){
		"claim lands":  func(f *unreadyFixture) { f.m.SetClaimed(func(string) bool { return true }) },
		"shutdown off": func(f *unreadyFixture) { f.m.SetEmulatorShutdown(0) },
		"adb goes down": func(f *unreadyFixture) {
			f.m.mu.Lock()
			f.m.adbDown = "adb unreachable"
			f.m.mu.Unlock()
		},
		"session opens": func(f *unreadyFixture) {
			f.m.mu.Lock()
			f.m.sessions[f.e.ID()] = nil
			f.m.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnreadyFixture(t)
			// A nil session stands for an open one; Shutdown must not meet it.
			t.Cleanup(func() { f.m.mu.Lock(); delete(f.m.sessions, f.e.ID()); f.m.mu.Unlock() })
			t0 := time.Now()
			f.m.checkUnready(t.Context(), t0)
			probe := f.probe
			unreadyProbe = func(context.Context, *android.Emulator) target.BootStatus {
				change(f)
				return probe
			}
			f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
			if f.stops.Load() != 0 {
				t.Error("stopped after the emulator became ineligible during the probe")
			}
			f.idle(t)
		})
	}
}

// wedged is an AVD whose emulator attached while adb listed it as ready and
// which adb now lists as offline. Only the edges are fake: an adb that logs
// each call and a row in the fake process table. The probe, the process read,
// the pause, the save and the stop are the real ones, with saving on and a
// good loupe-warm in the AVD's directory.
type wedged struct {
	m    *Manager
	e    *android.Emulator
	dir  string
	warm string
}

const wedgedPid = 777

func newWedged(t *testing.T) *wedged {
	t.Helper()
	w := &wedged{dir: t.TempDir()}
	avdDir := filepath.Join(w.dir, "avd")
	if err := os.MkdirAll(avdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	w.warm = filepath.Join(avdDir, android.WarmSnapshot)
	if err := os.WriteFile(w.warm, []byte("good"), 0o644); err != nil {
		t.Fatal(err)
	}
	killed := filepath.Join(w.dir, "killed")
	script := `#!/bin/sh
echo "$*" >> "` + w.dir + `/calls"
case "$*" in
  "devices -l") [ -e "` + killed + `" ] || echo "` + unreadySerial + ` $(cat "` + w.dir + `/state")" ;;
  *get-state*) [ -e "` + killed + `" ] && exit 1; cat "` + w.dir + `/state" ;;
  *"emu kill"*) : > "` + killed + `"; echo "OK: killing emulator" ;;
  *"emu avd status"*) echo "virtual device is running"; echo OK ;;
  *emu*) echo OK ;;
esac
`
	bin := filepath.Join(w.dir, "adb")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w.m = NewManager(target.Options{})
	t.Cleanup(w.m.Shutdown)
	w.e = android.NewEmulator(android.ADB{Path: bin}, android.EmulatorConfig{
		AVD: unreadyAVD, Dir: avdDir, KeepState: func() bool { return true },
	}, w.dir, "")
	w.m.Register(w.e)
	// The process is there until the console kill.
	runFakeEmulator(t, &fakeProc{pid: wedgedPid, port: 5560, avd: unreadyAVD, gone: fileExists(killed)})
	w.list(t, "device")
	if w.e.Serial() != unreadySerial {
		t.Fatalf("serial %q after a ready listing, want it attached as %s", w.e.Serial(), unreadySerial)
	}
	w.list(t, "offline")
	return w
}

// list is adb listing the emulator in state from now on, and a SyncDevices
// of that listing. The device carries its AVD's name as AVDResolver gives it,
// from its cache, for a serial that is no longer ready.
func (w *wedged) list(t *testing.T, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, "state"), []byte(state+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.m.SyncDevices([]android.DeviceInfo{{Serial: unreadySerial, State: state, Emulator: true, AVD: unreadyAVD}}, buildADB)
}

// calls is every adb call so far, one per line.
func (w *wedged) calls() string {
	b, _ := os.ReadFile(filepath.Join(w.dir, "calls"))
	return string(b)
}

// An emulator attached from a listing that said ready, whose serial adb then
// moves to offline, stays attached, is marked through SyncDevices and is
// stopped through the real probe: its cached device info does not make it up.
func TestAnAttachedEmulatorThatGoesOfflineIsMarkedAndStopped(t *testing.T) {
	w := newWedged(t)
	w.m.SetEmulatorShutdown(time.Hour)
	if w.e.Serial() != unreadySerial {
		t.Fatalf("serial %q after the offline listing, want it still attached as %s", w.e.Serial(), unreadySerial)
	}
	t0 := time.Now()
	w.m.checkUnready(t.Context(), t0)
	if d, pid, state := w.e.UnreadyFor(t0.Add(time.Minute)); d != time.Minute || pid != wedgedPid || state != "offline" {
		t.Fatalf("marked unready for %v as pid %d in state %q, want 1m, %d, offline", d, pid, state, wedgedPid)
	}
	st := w.e.BootStatus(t.Context())
	if st.State != android.BootStateBooting || st.ADBState != "offline" || st.PID != wedgedPid || st.Serial != unreadySerial {
		t.Fatalf("boot status %+v, want booting as pid %d on %s with adb saying offline", st, wedgedPid, unreadySerial)
	}
	if w.e.Serial() != unreadySerial {
		t.Fatalf("serial %q before the limit, want it still attached", w.e.Serial())
	}

	w.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))

	if calls := w.calls(); strings.Count(calls, "emu kill") != 1 {
		t.Errorf("want one console kill past the limit; adb calls:\n%s", calls)
	}
	if got := fakeSignals(); len(got) != 0 {
		t.Errorf("signals %v, want none: the console kill ended it", got)
	}
	if st := w.e.BootStatus(t.Context()); st.State != android.BootStateStopped || st.PID != 0 {
		t.Errorf("boot status after the stop %+v, want stopped with no pid", st)
	}
}

// The tick runs the idle pause and shutdown before the watchdog. An attached
// emulator that adb lists as offline still answers its console, so the idle
// pass could pause it, which clears its unready mark, and its shutdown saves
// first, which writes a wedged guest over loupe-warm. Neither may happen:
// the watchdog alone times it, for the whole of unreadyStopAfter, and stops
// it without a save.
func TestTheIdleTickLeavesAnOfflineEmulatorToTheWatchdog(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pause, shutdown time.Duration
	}{
		{"pause due", time.Nanosecond, time.Hour},
		{"shutdown due", 0, time.Nanosecond},
		{"both due", time.Nanosecond, time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWedged(t)
			w.m.SetEmulatorPause(tc.pause)
			w.m.SetEmulatorShutdown(tc.shutdown)
			time.Sleep(time.Millisecond)

			t0 := time.Now()
			half := t0.Add(unreadyStopAfter / 2)
			w.m.idleTick(t.Context(), t0)
			w.m.idleTick(t.Context(), half)
			for _, banned := range []string{"avd stop", "snapshot", "emu kill"} {
				if calls := w.calls(); strings.Contains(calls, banned) {
					t.Fatalf("%q reached adb before the watchdog's limit; adb calls:\n%s", banned, calls)
				}
			}
			if w.e.Paused() || w.e.Serial() != unreadySerial {
				t.Fatalf("paused %v, serial %q: want it left running and attached", w.e.Paused(), w.e.Serial())
			}
			if d, _, _ := w.e.UnreadyFor(half); d != unreadyStopAfter/2 {
				t.Fatalf("unready for %v at the halfway tick, want %v counted without a break", d, unreadyStopAfter/2)
			}

			w.m.idleTick(t.Context(), t0.Add(unreadyStopAfter+time.Second))

			calls := w.calls()
			if strings.Count(calls, "emu kill") != 1 {
				t.Errorf("want one console kill past the limit; adb calls:\n%s", calls)
			}
			for _, banned := range []string{"avd stop", "snapshot"} {
				if strings.Contains(calls, banned) {
					t.Errorf("%q reached adb for an offline emulator; adb calls:\n%s", banned, calls)
				}
			}
			if b, _ := os.ReadFile(w.warm); string(b) != "good" {
				t.Errorf("loupe-warm is %q after the stop, want it untouched", b)
			}
		})
	}
}

// A VM loupe paused is listed by adb the same way and is not wedged: the idle
// shutdown still reaches it.
func TestTheIdleTickStillShutsDownAPausedEmulatorADBListsOffline(t *testing.T) {
	w := newWedged(t)
	w.list(t, "device")
	w.m.SetEmulatorPause(time.Nanosecond)
	time.Sleep(time.Millisecond)
	w.m.idleTick(t.Context(), time.Now())
	if !w.e.Paused() {
		t.Fatalf("an idle ready emulator was not paused; adb calls:\n%s", w.calls())
	}
	w.list(t, "offline")
	w.m.SetEmulatorShutdown(time.Nanosecond)

	w.m.idleTick(t.Context(), time.Now())

	if calls := w.calls(); strings.Count(calls, "emu kill") != 1 {
		t.Errorf("want the idle shutdown to stop a paused emulator; adb calls:\n%s", calls)
	}
	if d, _, _ := w.e.UnreadyFor(time.Now().Add(time.Hour)); d != 0 {
		t.Errorf("a paused emulator is marked unready for %v", d)
	}
}

// fakeProcs is the process table and the signals every test in this package
// gets in place of the machine's. TestMain installs it through
// android.FakeProcesses, so a Stop under test neither reads the real table
// nor signals whatever emulator on this machine runs an AVD of the test's
// name. It starts empty: a test that needs a running emulator adds one with
// runFakeEmulator.
var fakeProcs struct {
	sync.Mutex
	rows    []*fakeProc
	signals []fakeSignal
}

// fakeProc is one headless qemu in fakeProcs. gone, when set, takes it out
// of the table once it reports true, which is how a console kill that a fake
// adb logged ends the process.
type fakeProc struct {
	pid, port int
	avd       string
	// saves leaves -no-snapshot-save off the argv, as an emulator loupe did
	// not boot runs.
	saves bool
	// deaf keeps the row through SIGTERM, as a frozen qemu does.
	deaf bool
	gone func() bool
}

// claimingFixture is the unready fixture behind a Server, so a claim can come
// in through the route while the watchdog works. The Manager reads claims
// from the Server's book and reserves its stops there, as it does in the
// running server.
func claimingFixture(t *testing.T) (*unreadyFixture, *Server) {
	t.Helper()
	f := newUnreadyFixture(t)
	s := &Server{mgr: f.m, claims: newClaimBook(nil)}
	wireBook(f.m, s.claims)
	return f, s
}

// wireBook hands m the book's claims and stop reservations through the same
// useClaims NewServer calls.
func wireBook(m *Manager, b *claimBook) { m.useClaims(b) }

// pastTheLimit runs the watchdog twice: once to start the clock and once
// past unreadyStopAfter.
func (f *unreadyFixture) pastTheLimit(t *testing.T) {
	t.Helper()
	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
}

// The stop reads the claims for the last time just before it calls Stop, and
// Stop can run for ten seconds. A claim made in that time must not be
// answered with a 200 for an emulator that is being killed.
func TestAClaimMadeWhileTheWatchdogStopsAnEmulatorIsRefused(t *testing.T) {
	for name, wait := range map[string]string{"claim": "", "wait": "&wait=1m"} {
		t.Run(name, func(t *testing.T) {
			f, s := claimingFixture(t)
			id := f.e.ID()
			who := as("claude", "s1")
			var during *httptest.ResponseRecorder
			heldDuring := false
			unreadyStop = func(context.Context, *android.Emulator) error {
				f.stops.Add(1)
				during = claimReq(s, http.MethodPost, "target="+id+wait, "", who)
				heldDuring = s.claims.held(id)
				return nil
			}
			f.pastTheLimit(t)

			if f.stops.Load() != 1 {
				t.Fatalf("stops = %d, want 1", f.stops.Load())
			}
			if during.Code != http.StatusConflict || decodeErr(t, during).Code != ErrCodeBusy {
				t.Fatalf("claim during the stop = %d %s, want 409 %s", during.Code, during.Body.String(), ErrCodeBusy)
			}
			if heldDuring || s.claims.held(id) {
				t.Fatal("the refused claim was left in the book")
			}
			if s.claims.isStopping(id) {
				t.Fatal("the reservation outlived the stop")
			}
			f.idle(t)
			// The refusal says to claim again, and that works once the stop has ended.
			claimedTo(t, claimReq(s, http.MethodPost, "target="+id+wait, "", who), "s1")
		})
	}
}

// The probe runs after the reservation is made. A claim made during it must
// not end as a 200 and a stop both.
func TestAClaimMadeWhileTheWatchdogProbesNeverGetsBothA200AndAStop(t *testing.T) {
	f, s := claimingFixture(t)
	id := f.e.ID()
	var during *httptest.ResponseRecorder
	unreadyProbe = func(context.Context, *android.Emulator) target.BootStatus {
		during = claimReq(s, http.MethodPost, "target="+id, "", as("claude", "s1"))
		return f.probe
	}
	f.pastTheLimit(t)

	if during == nil {
		t.Fatal("the probe never ran")
	}
	stopped := f.stops.Load() != 0
	if during.Code == http.StatusOK && stopped {
		t.Fatal("the claim got its 200 and the emulator was stopped under it")
	}
	if (during.Code == http.StatusOK) != s.claims.held(id) {
		t.Fatalf("claim answered %d but held = %v", during.Code, s.claims.held(id))
	}
	// The reservation was already made, so the claim is the side that backs off.
	if during.Code != http.StatusConflict || decodeErr(t, during).Code != ErrCodeBusy || !stopped {
		t.Fatalf("claim during the probe = %d %s, stopped = %v; want 409 %s and a stop", during.Code, during.Body.String(), stopped, ErrCodeBusy)
	}
	f.idle(t)
}

// A claim that came first refuses an automatic stop. A reservation refuses a
// new claim, with or without ?wait=, and leaves nothing in the book; the
// holder that asked for the shutdown renews its claim as before.
func TestAReservedTargetRefusesANewClaimAndRenewsAHeldOne(t *testing.T) {
	s, _ := claimServer(t)
	a, b := as("a", "sa"), as("b", "sb")
	claimedTo(t, claimReq(s, http.MethodPost, "target=dev1", "", a), "sa")
	if _, err := s.claims.reserveStop("dev1", stopOpts); !errors.Is(err, errTargetClaimed) {
		t.Fatalf("an automatic stop of a claimed target: err %v, want errTargetClaimed", err)
	}
	keep, err := s.claims.reserveStop("dev1", stopReserveOpts{callerKey: callerKey("a", "sa")})
	if err != nil {
		t.Fatalf("the holder's own shutdown: %v", err)
	}
	defer keep()
	end, err := s.claims.reserveStop("dev2", stopOpts)
	if err != nil {
		t.Fatalf("a stop of an unclaimed target: %v", err)
	}

	claimedTo(t, claimReq(s, http.MethodPost, "target=dev1", "", a), "sa")
	claimedTo(t, answer(t, waitReq(t.Context(), s, "target=dev1&wait=1m", a)), "sa")

	for _, q := range []string{"target=dev2", "target=dev2&wait=1m"} {
		rec := claimReq(s, http.MethodPost, q, "", b)
		if e := decodeErr(t, rec); rec.Code != http.StatusConflict || e.Code != ErrCodeBusy || e.Claim != nil {
			t.Fatalf("%s on a reserved target = %d %s, want 409 %s with no holder", q, rec.Code, rec.Body.String(), ErrCodeBusy)
		}
	}
	if s.claims.held("dev2") || len(lineOf(s, "dev2")) != 0 {
		t.Fatal("a refused claim left a claim or a place in line")
	}
	if !s.claims.held("dev1") {
		t.Fatal("the holder's claim on dev1 ended")
	}

	end()
	end() // a second release is a no-op
	claimedTo(t, claimReq(s, http.MethodPost, "target=dev2", "", b), "sb")
}

// lineOf is the line for id by session, read from the book: GET /api/claims
// shows a line only beside a claim.
func lineOf(s *Server, id string) []string {
	s.claims.mu.Lock()
	defer s.claims.mu.Unlock()
	var out []string
	for _, w := range s.claims.waiters(id) {
		out = append(out, w.Session)
	}
	return out
}

// A waiter already in line when a stop begins keeps its place. The holder's
// release during the stop grants it nothing, and it gets the claim once the
// stop ends.
func TestAWaiterInLineIsGrantedOnlyOnceTheStopEnds(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimedTo(t, claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa")), "sa")
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	end, err := s.claims.reserveStop("dev1", stopReserveOpts{callerKey: callerKey("a", "sa")})
	if err != nil {
		t.Fatalf("the holder's shutdown: %v", err)
	}

	if rec := claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa")); rec.Code != http.StatusNoContent {
		t.Fatalf("release = %d %s", rec.Code, rec.Body.String())
	}
	notAnswered(t, b)
	if s.claims.held("dev1") {
		t.Fatal("the waiter was granted the claim during the stop")
	}
	if got := lineOf(s, "dev1"); len(got) != 1 || got[0] != "sb" {
		t.Fatalf("line during the stop = %v, want [sb]", got)
	}

	end()
	claimedTo(t, answer(t, b), "sb")
}

// A delete on the server the waiter waits through ends the wait with a 404,
// not a claim on the deleted target.
func TestAWaiterInLineDuringADeleteIsToldItWasDeleted(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimedTo(t, claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa")), "sa")
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	end, err := s.claims.reserveStop("dev1", stopReserveOpts{allowClaimed: true})
	if err != nil {
		t.Fatalf("a person's delete: %v", err)
	}
	s.claims.drop("dev1", "deleted")
	end()
	if rec := answer(t, b); rec.Code != http.StatusNotFound {
		t.Fatalf("wait on a deleted target = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if s.claims.held("dev1") {
		t.Fatal("the deleted target was granted to its waiter")
	}
}

// An automatic stop that cannot reach the claims file does not run: it
// cannot tell whether a claim through another server landed. The next pass
// stops the emulator once the file is free.
func TestTheWatchdogSkipsAStopWhileTheClaimsLockIsHeld(t *testing.T) {
	f := newUnreadyFixture(t)
	book, _, _, dir := twoServers(t)
	wireBook(f.m, book)
	unlock := holdClaimLock(t, filepath.Join(dir, "cache", "claims.json"))
	t0 := time.Now()
	f.m.checkUnready(t.Context(), t0)
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+time.Second))
	if f.stops.Load() != 0 {
		t.Fatalf("stops = %d with the claims lock held, want 0", f.stops.Load())
	}
	f.idle(t)

	unlock()
	f.m.checkUnready(t.Context(), t0.Add(unreadyStopAfter+2*time.Second))
	if f.stops.Load() != 1 {
		t.Fatalf("stops = %d once the lock was free, want 1", f.stops.Load())
	}
	f.idle(t)
}

type fakeSignal struct {
	pid  int
	hard bool
}

// fakeAndroidProcesses swaps the Android process table for fakeProcs until
// the returned func runs; TestMain (simpause_test.go) sets it for the package.
func fakeAndroidProcesses() func() {
	return android.FakeProcesses(fakeProcessTable, signalFakeProc)
}

func fakeProcessTable() string {
	fakeProcs.Lock()
	defer fakeProcs.Unlock()
	var b strings.Builder
	for _, p := range fakeProcs.rows {
		if p.gone != nil && p.gone() {
			continue
		}
		fmt.Fprintf(&b, "%d 1 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd %s -port %d", p.pid, p.avd, p.port)
		if !p.saves {
			b.WriteString(" -no-snapshot-save")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// signalFakeProc records a signal to a fake process and ends it, unless it
// is deaf to SIGTERM. A signal to any other pid is a test reaching for a
// process on this machine, so it panics before anything is sent.
func signalFakeProc(pid int, hard bool) error {
	fakeProcs.Lock()
	defer fakeProcs.Unlock()
	for i, p := range fakeProcs.rows {
		if p.pid != pid {
			continue
		}
		fakeProcs.signals = append(fakeProcs.signals, fakeSignal{pid: pid, hard: hard})
		if hard || !p.deaf {
			fakeProcs.rows = append(fakeProcs.rows[:i:i], fakeProcs.rows[i+1:]...)
		}
		return nil
	}
	panic(fmt.Sprintf("a test signalled pid %d, which is not a fake process (hard=%v)", pid, hard))
}

// runFakeEmulator puts p in the process table until the test ends.
func runFakeEmulator(t *testing.T, p *fakeProc) {
	t.Helper()
	fakeProcs.Lock()
	fakeProcs.rows = append(fakeProcs.rows, p)
	fakeProcs.Unlock()
	t.Cleanup(func() {
		fakeProcs.Lock()
		defer fakeProcs.Unlock()
		fakeProcs.signals = nil
		for i, q := range fakeProcs.rows {
			if q == p {
				fakeProcs.rows = append(fakeProcs.rows[:i:i], fakeProcs.rows[i+1:]...)
				return
			}
		}
	})
}

// fakeSignals returns the signals sent to fake processes so far.
func fakeSignals() []fakeSignal {
	fakeProcs.Lock()
	defer fakeProcs.Unlock()
	return append([]fakeSignal(nil), fakeProcs.signals...)
}

// fileExists is a fakeProc.gone that ends the process once path exists.
func fileExists(path string) func() bool {
	return func() bool {
		_, err := os.Stat(path)
		return err == nil
	}
}
