//go:build !windows

package apksim

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

// newReadyAPKSim is an apksim target whose engine pack is on disk and whose
// fake CLI prints its listening line at once. The manager's device sync has
// reached its runtime, as it has in a loupe that runs adb.
func newReadyAPKSim(t *testing.T) (*apksimTestEnv, *Target) {
	t.Helper()
	e := newApksimTestEnv(t, "listen")
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	_ = a.OwnedSerial() // what the manager's device sync calls on every listing
	return e, a
}

// setReadyBound shortens the wait for adb for one test.
func setReadyBound(t *testing.T, e *apksimTestEnv, d time.Duration) {
	t.Helper()
	old := apksimReadyBound
	apksimReadyBound = d
	t.Cleanup(func() {
		_ = e.rt.StopAll(context.Background())
		apksimReadyBound = old
	})
}

// startBoot runs boot and returns once the simulator it started has printed
// its listening line, with the CLI's pid and the serial it runs.
func startBoot(t *testing.T, e *apksimTestEnv, a *Target, boot func() error) (booted chan error, pid int, serial string) {
	t.Helper()
	starts := len(e.f.lines("cli.json"))
	booted = make(chan error, 1)
	go func() { booted <- boot() }()
	apksimWaitFor(t, func() bool { return len(e.f.lines("cli.json")) > starts })
	pid = e.f.cliRecord(t).PID
	killOnCleanup(t, pid)
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	return booted, pid, procSerial(a.proc)
}

// procSerial reads the serial without counting as a device sync, which
// OwnedSerial does.
func procSerial(p *Process) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.serial
}

// notYet fails the test if the boot returns within 300ms.
func notYet(t *testing.T, booted chan error, when string) {
	t.Helper()
	select {
	case err := <-booted:
		t.Fatalf("Boot returned %v %s", err, when)
	case <-time.After(300 * time.Millisecond):
	}
}

// bootResult is what the boot returned, within 10 s.
func bootResult(t *testing.T, booted chan error) error {
	t.Helper()
	select {
	case err := <-booted:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Boot did not return in 10s")
		return nil
	}
}

// adbd's listening line comes a few seconds before adb lists the serial as a
// device. An install sent in that gap was refused with "not listed by adb
// yet", so a boot returns only once the install would go through.
func TestAPKSimBootWaitsForAdbToListTheSerialReady(t *testing.T) {
	e, a := newReadyAPKSim(t)
	booted, _, serial := startBoot(t, e, a, func() error { return a.Boot(context.Background()) })

	notYet(t, booted, "before adb listed "+serial)
	a.SyncSerial(android.DeviceInfo{Serial: serial}, false)
	notYet(t, booted, "while adb does not list "+serial)
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true)
	notYet(t, booted, "while adb lists "+serial+" offline")
	a.SyncSerial(android.DeviceInfo{Serial: "emulator-5554", State: "device"}, true)
	notYet(t, booted, "when adb listed another serial as a device")

	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	if _, err := a.adbDevice(); err != nil {
		t.Errorf("adb device after Boot returned = %v", err)
	}
	// A boot of a simulator that is already ready returns at once.
	if err := a.Boot(context.Background()); err != nil {
		t.Errorf("second Boot = %v", err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// adb can list the serial as a device before loupe has read the listening
// line. That listing counts: the boot does not wait for another.
func TestAPKSimBootCountsAListingFromBeforeTheListeningLine(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	killOnCleanup(t, e.f.cliRecord(t).PID)
	apksimWaitFor(t, func() bool { return a.OwnedSerial() != "" })
	a.SyncSerial(android.DeviceInfo{Serial: a.OwnedSerial(), State: "device"}, true)
	if err := os.WriteFile(e.f.dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}

// A listing adb has taken back by the time the listening line is read is not
// one of the adbd that printed the line: adb can still list the serial of the
// run before it, on the same port, for a moment after a restart.
func TestAPKSimBootIgnoresAListingAdbTookBackBeforeTheLine(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	killOnCleanup(t, e.f.cliRecord(t).PID)
	apksimWaitFor(t, func() bool { return a.OwnedSerial() != "" })
	serial := a.OwnedSerial()
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	a.SyncSerial(android.DeviceInfo{Serial: serial}, false)
	if err := os.WriteFile(e.f.dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	notYet(t, booted, "on a listing adb took back before the listening line")
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}

// booted, which marks the simulator used, runs once for a boot whose pack is
// on disk, after the wait for adb and not before it.
func TestAPKSimBootMarksUseAfterTheAdbWait(t *testing.T) {
	e, a := newReadyAPKSim(t)
	var calls atomic.Int32
	booted, _, serial := startBoot(t, e, a, func() error {
		return a.proc.bootDetached(context.Background(), func() { calls.Add(1) })
	})
	notYet(t, booted, "before adb listed "+serial)
	if calls.Load() != 0 {
		t.Error("booted ran before adb listed the serial")
	}
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("booted ran %d times, want 1", got)
	}
	_ = a.Stop(context.Background())
}

// A simulator adb never lists as a device cannot take an install, so its
// boot fails, and the failed boot leaves neither adbd nor the engine behind.
func TestAPKSimBootStopsASimulatorAdbNeverLists(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	setReadyBound(t, e, 2*time.Second)
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	_ = a.OwnedSerial()
	var calls atomic.Int32
	booted := make(chan error, 1)
	go func() { booted <- a.proc.bootDetached(context.Background(), func() { calls.Add(1) }) }()
	pid := e.f.cliRecord(t).PID
	killOnCleanup(t, pid)
	// The engine is in place before the listening line starts the wait, so
	// the wait cannot run out while the test is still starting fakes.
	w := newEngineWorld(t, e, "term")
	if err := os.WriteFile(e.f.dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	serial := procSerial(a.proc)
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true)

	err = bootResult(t, booted)
	if err == nil || !strings.Contains(err.Error(), "adb did not list "+serial+" as a device within 2s") {
		t.Fatalf("Boot = %v, want the wait for adb to have run out", err)
	}
	if calls.Load() != 0 {
		t.Error("booted ran for a boot that failed")
	}
	apksimWaitGone(t, pid, 3*time.Second)
	w.reaped(t)
	st := a.proc.Status()
	if st.State != "stopped" || st.LastError != err.Error() {
		t.Errorf("status = %q, last error %q; want stopped with %q", st.State, st.LastError, err)
	}
}

// Stop, Delete and turning apksim off reach a boot that waits for adb: the
// boot returns that the simulator stopped, and the stop leaves no process.
func TestAPKSimBootStoppedWhileItWaitsForAdb(t *testing.T) {
	stop := func(_ *apksimTestEnv, a *Target) error { return a.Stop(context.Background()) }
	disable := func(e *apksimTestEnv, _ *Target) error {
		e.rt.SetEnabled(false)
		return e.rt.StopAll(context.Background())
	}
	del := func(_ *apksimTestEnv, a *Target) error { return a.Delete(context.Background()) }
	for _, tc := range []struct {
		name  string
		stops []func(*apksimTestEnv, *Target) error
		off   bool
	}{
		{"Stop", []func(*apksimTestEnv, *Target) error{stop}, false},
		{"Delete", []func(*apksimTestEnv, *Target) error{del}, false},
		{"disable", []func(*apksimTestEnv, *Target) error{disable}, true},
		{"Stop and disable together", []func(*apksimTestEnv, *Target) error{stop, disable, stop}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a := newReadyAPKSim(t)
			var calls atomic.Int32
			booted, pid, serial := startBoot(t, e, a, func() error {
				return a.proc.bootDetached(context.Background(), func() { calls.Add(1) })
			})
			a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true)
			notYet(t, booted, "while adb lists "+serial+" offline")

			errs := make(chan error, len(tc.stops))
			for _, s := range tc.stops {
				go func() { errs <- s(e, a) }()
			}
			for range tc.stops {
				if err := <-errs; err != nil {
					t.Errorf("stop = %v", err)
				}
			}
			if err := bootResult(t, booted); !errors.Is(err, ErrNotRunning) {
				t.Errorf("Boot = %v, want ErrNotRunning", err)
			}
			if calls.Load() != 0 {
				t.Error("booted ran for a boot that was stopped")
			}
			apksimWaitGone(t, pid, 3*time.Second)
			if st := a.proc.Status(); st.State != "stopped" || st.LastError != "" {
				t.Errorf("status = %q, last error %q; want stopped with none", st.State, st.LastError)
			}
			if !tc.off {
				return
			}
			if err := a.Boot(context.Background()); !errors.Is(err, ErrOff) {
				t.Errorf("Boot after apksim was turned off = %v, want ErrOff", err)
			}
		})
	}
}

// A caller whose wait runs out while the simulator waits for adb gets its
// context's error. The simulator keeps running and the next caller joins the
// same wait.
func TestAPKSimBootCallerLeavingTheAdbWaitLeavesItRunning(t *testing.T) {
	e, a := newReadyAPKSim(t)
	ctx, cancel := context.WithCancel(context.Background())
	booted, pid, serial := startBoot(t, e, a, func() error { return a.Boot(ctx) })
	notYet(t, booted, "before adb listed "+serial)
	cancel()
	if err := bootResult(t, booted); !errors.Is(err, context.Canceled) {
		t.Fatalf("Boot after its caller left = %v, want context.Canceled", err)
	}
	time.Sleep(200 * time.Millisecond) // a kill would land well within this
	if syscall.Kill(pid, 0) != nil || a.proc.Status().State != "running" {
		t.Fatal("the simulator was stopped when its caller left")
	}

	rejoined := make(chan error, 1)
	go func() { rejoined <- a.Boot(context.Background()) }()
	notYet(t, rejoined, "before adb listed "+serial)
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, rejoined); err != nil {
		t.Fatalf("Boot that joined the wait = %v", err)
	}
	if got := len(e.f.lines("cli.json")); got != 1 {
		t.Errorf("the CLI started %d times, want 1", got)
	}
	_ = a.Stop(context.Background())
}

// A first boot, detached while the pack downloads, waits for adb as well:
// every caller joined to it returns after the listing, booted runs once, and
// a caller that leaves during the wait leaves the boot running.
func TestAPKSimFirstBootWaitsForAdb(t *testing.T) {
	e, a, release := newFirstBootAPKSim(t)
	_ = a.OwnedSerial()
	var calls atomic.Int32
	boot := func(ctx context.Context) chan error {
		c := make(chan error, 1)
		go func() { c <- a.proc.bootDetached(ctx, func() { calls.Add(1) }) }()
		return c
	}
	first := boot(context.Background())
	killOnCleanup(t, e.f.cliRecord(t).PID)
	second := boot(context.Background())
	release()
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	serial := a.OwnedSerial()

	ctx, cancel := context.WithCancel(context.Background())
	third := boot(ctx)
	notYet(t, first, "before adb listed "+serial)
	cancel()
	err := bootResult(t, third)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "still booting") {
		t.Errorf("Boot after its caller left = %v, want still booting: context canceled", err)
	}
	if calls.Load() != 0 {
		t.Error("booted ran before adb listed the serial")
	}

	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	for _, c := range []chan error{first, second} {
		if err := bootResult(t, c); err != nil {
			t.Errorf("Boot = %v", err)
		}
	}
	apksimWaitFor(t, func() bool { return calls.Load() == 1 && !apksimBootInFlight(a.proc) })
	if got := len(e.f.lines("cli.json")); got != 1 {
		t.Errorf("the CLI started %d times, want 1", got)
	}
	_ = a.Stop(context.Background())
}

// A first boot stopped while it waits for adb ends for the callers joined to
// it, and nothing of it is left for the next caller.
func TestAPKSimFirstBootStoppedWhileItWaitsForAdb(t *testing.T) {
	e, a, release := newFirstBootAPKSim(t)
	_ = a.OwnedSerial()
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	pid := e.f.cliRecord(t).PID
	killOnCleanup(t, pid)
	release()
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	notYet(t, booted, "before adb listed its serial")
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bootResult(t, booted); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Boot = %v, want ErrNotRunning", err)
	}
	apksimWaitGone(t, pid, 3*time.Second)
	apksimWaitFor(t, func() bool { return !apksimBootInFlight(a.proc) })
}

// In a loupe that runs without adb no device sync ever arrives, and a boot
// returns shortly after the listening line as it always did. Once a sync has
// reached the runtime, boots wait for the listing.
func TestAPKSimBootWithNoDeviceSyncDoesNotWaitForAdb(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	setReadyBound(t, e, 2*time.Second)
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	for i := range 2 {
		booted, _, _ := startBoot(t, e, a, func() error { return a.Boot(context.Background()) })
		if err := bootResult(t, booted); err != nil {
			t.Fatalf("Boot %d with no device sync = %v", i+1, err)
		}
		if st := a.proc.Status(); st.State != "running" {
			t.Fatalf("State after boot %d = %q, want running", i+1, st.State)
		}
		if err := a.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	_ = a.OwnedSerial() // the first device sync
	booted, _, serial := startBoot(t, e, a, func() error { return a.Boot(context.Background()) })
	notYet(t, booted, "before adb listed "+serial+", though a device sync has arrived")
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}

// The first device sync can arrive while a boot is still deciding whether one
// ever will. From then on the boot waits for the listing.
func TestAPKSimBootWaitsOnceAFirstDeviceSyncArrives(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	old := apksimSyncWait
	apksimSyncWait = time.Second
	t.Cleanup(func() {
		_ = e.rt.StopAll(context.Background())
		apksimSyncWait = old
	})
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	booted, _, serial := startBoot(t, e, a, func() error { return a.Boot(context.Background()) })
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true)
	select {
	case err := <-booted:
		t.Fatalf("Boot returned %v with %s offline, after a device sync arrived", err, serial)
	case <-time.After(1500 * time.Millisecond):
	}
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}

// An adopted simulator is one adb connected to under the loupe that started
// it, and no new listing is due for it, so a boot of it does not wait.
func TestAPKSimBootOfAnAdoptedSimulatorDoesNotWaitForAdb(t *testing.T) {
	e, a := newReadyAPKSim(t)
	oldPoll, oldPS := apksimAdoptPoll, apksimProcesses
	apksimAdoptPoll = 20 * time.Millisecond
	t.Cleanup(func() {
		_ = e.rt.StopAll(context.Background())
		apksimAdoptPoll, apksimProcesses = oldPoll, oldPS
	})
	adbdArgs := []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6191"}
	cmd := execFake(t, e.f.cli, adbdArgs[1:]...)
	go func() { _ = cmd.Wait() }()
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	t.Cleanup(func() { android.ReleasePort(6190) })
	apksimProcesses = func(context.Context) ([]process, error) {
		if syscall.Kill(cmd.Process.Pid, 0) != nil {
			return nil, nil
		}
		return []process{{pid: cmd.Process.Pid, args: adbdArgs}}, nil
	}
	if ok, err := a.proc.Adopt(context.Background()); !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot of an adopted simulator = %v", err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A listing reads the limitations while a boot runs. The listening line sets
// the run's pack under the process lock, so the read takes that lock too.
// Run with -race.
func TestAPKSimLimitationsReadDuringBootDoNotRace(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	killOnCleanup(t, e.f.cliRecord(t).PID)
	// Several readers, so one is likely between its locks when the line comes.
	stop := make(chan struct{})
	var polled sync.WaitGroup
	for range 8 {
		polled.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = a.Limitations()
				}
			}
		})
	}
	if err := os.WriteFile(e.f.dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	close(stop)
	polled.Wait()
	a.SyncSerial(android.DeviceInfo{Serial: procSerial(a.proc), State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}

// A boot whose caller stopped waiting (POST boot with wait=0) has printed its
// listening line, but adb does not list the serial yet. Until it does, the
// status says booting: an install sent then is refused, and the boot can
// still run out and stop the simulator.
func TestAPKSimStatusSaysBootingUntilAdbListsTheSerial(t *testing.T) {
	e, a := newReadyAPKSim(t)
	ctx, cancel := context.WithCancel(context.Background())
	booted, _, serial := startBoot(t, e, a, func() error { return a.Boot(ctx) })
	cancel()
	if err := bootResult(t, booted); err == nil {
		t.Fatal("Boot with a cancelled context = nil, want the wait's error")
	}

	bs := a.BootStatus(context.Background())
	if bs.State != "booting" || bs.BootCompleted || !bs.ProcessAlive {
		t.Errorf("before adb lists %s: BootStatus = %+v, want booting, process alive, boot not completed", serial, bs)
	}
	if !a.BootUnfinished() {
		t.Errorf("before adb lists %s: BootUnfinished = false, want true", serial)
	}

	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	apksimWaitFor(t, func() bool { return !a.BootUnfinished() })
	if bs := a.BootStatus(context.Background()); bs.State != "up" || !bs.BootCompleted {
		t.Errorf("after adb lists %s: BootStatus = %+v, want up", serial, bs)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// adb listed the engine's serial while nothing owned it (a startup adoption
// failed), and its feed has been quiet since. A boot that adopts the engine
// replays adb's listing before it returns, with the simulator's locks
// released, or adb calls fail until adb's state changes.
func TestAPKSimBootThatAdoptsReplaysAdbsListing(t *testing.T) {
	e, a := newReadyAPKSim(t)
	oldPoll, oldPS := apksimAdoptPoll, apksimProcesses
	apksimAdoptPoll = 20 * time.Millisecond
	t.Cleanup(func() {
		_ = e.rt.StopAll(context.Background())
		apksimAdoptPoll, apksimProcesses = oldPoll, oldPS
	})
	adbdArgs := []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6193"}
	cmd := execFake(t, e.f.cli, adbdArgs[1:]...)
	go func() { _ = cmd.Wait() }()
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	t.Cleanup(func() { android.ReleasePort(6192) })
	apksimProcesses = func(context.Context) ([]process, error) {
		if syscall.Kill(cmd.Process.Pid, 0) != nil {
			return nil, nil
		}
		return []process{{pid: cmd.Process.Pid, args: adbdArgs}}, nil
	}
	const serial = "emulator-6192"
	// The listing that came while nothing owned the serial: dropped.
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)

	var replays int
	e.rt.OnAdopt(func() {
		replays++
		if !a.proc.opMu.TryLock() {
			t.Error("replay ran with the simulator's op lock held")
		} else {
			a.proc.opMu.Unlock()
		}
		if !a.proc.mu.TryLock() {
			t.Error("replay ran with the simulator's lock held")
		} else {
			a.proc.mu.Unlock()
		}
		a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	})
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot that adopts = %v", err)
	}
	if st := a.proc.Status(); !st.Adopted || st.Serial != serial {
		t.Fatalf("after Boot: adopted %v serial %q, want adopted %s", st.Adopted, st.Serial, serial)
	}
	if replays != 1 {
		t.Errorf("replays = %d, want 1", replays)
	}
	if _, err := a.adbDevice(); err != nil {
		t.Errorf("adb device after Boot returned = %v", err)
	}
	// A boot of a simulator that already runs adopts nothing and replays
	// nothing.
	if err := a.Boot(context.Background()); err != nil || replays != 1 {
		t.Errorf("second Boot = %v, replays %d, want nil, 1", err, replays)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// R9. A boot onto the pair adb still lists offline from the run before waits
// for the device listing of its own adbd: not the stale offline row, not the
// row going away, not the offline row of the new adbd.
func TestAPKSimBootOntoAStaleOfflinePairWaitsForDevice(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	port := e.realPorts(t)
	serial := "emulator-" + strconv.Itoa(port)
	e.adbLists(t, serial+"\toffline")
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := NewTarget(e.rt, sim)
	_ = a.OwnedSerial()
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(context.Background()) }()
	killOnCleanup(t, e.f.cliRecord(t).PID)
	apksimWaitFor(t, func() bool { return procSerial(a.proc) == serial })
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true) // the old adbd's row
	if err := os.WriteFile(e.f.dir+"/go", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return a.proc.Status().State == "running" })
	notYet(t, booted, "while adb lists the old adbd offline")
	a.SyncSerial(android.DeviceInfo{Serial: serial}, false)
	notYet(t, booted, "while adb lists nothing")
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "offline"}, true)
	notYet(t, booted, "while adb lists the new adbd offline")
	a.SyncSerial(android.DeviceInfo{Serial: serial, State: "device"}, true)
	if err := bootResult(t, booted); err != nil {
		t.Fatalf("Boot = %v", err)
	}
	_ = a.Stop(context.Background())
}
