package android

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ownPids are the processes a test started itself, the only ones a test may
// send a real signal to.
var ownPids sync.Map

// TestMain keeps every test in this package off the machine's real processes.
// The process table reads as empty unless a test supplies one, and the two
// real signal functions panic for any pid no test registered in ownPids. The
// guard sits on defaultKillPid and defaultForceKillPid themselves because
// test cleanups restore killPid and forceKillPid to those: a Stop that got a
// made-up pid such as 4242 from a stubbed lookup used to SIGTERM whatever
// process had that pid.
func TestMain(m *testing.M) {
	guard := func(real func(int) error, sig string) func(int) error {
		return func(pid int) error {
			if _, ok := ownPids.Load(pid); !ok {
				panic(fmt.Sprintf("a test reached the real %s for pid %d, which no test registered in ownPids", sig, pid))
			}
			return real(pid)
		}
	}
	defaultKillPid = guard(defaultKillPid, "SIGTERM")
	defaultForceKillPid = guard(defaultForceKillPid, "SIGKILL")
	killPid, forceKillPid = defaultKillPid, defaultForceKillPid
	listProcesses = func(context.Context) ([]process, error) { return nil, nil }
	// Port lock files go to a directory of this run, off a running loupe's.
	lockDir, err := os.MkdirTemp("", "loupe-ports-test-")
	if err != nil {
		panic(err)
	}
	ports.lockDir = lockDir
	code := m.Run()
	os.RemoveAll(lockDir)
	os.Exit(code)
}

func TestDeleteAVDRemovesThePathDirectoryAndTheIni(t *testing.T) {
	home := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "custom.avd")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(elsewhere, "config.ini"), "x=1\n")
	ini := filepath.Join(home, "swipe.ini")
	mustWrite(t, ini, "path="+elsewhere+"\n")
	keep := filepath.Join(home, "other.avd")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := DeleteAVD(home, "swipe"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{elsewhere, ini} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("deleted a neighbour: %v", err)
	}
}

func TestDeleteAVDRefusesNamesThatLeaveTheHome(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"../x", "a/b", "..", "", "-flag"} {
		if err := DeleteAVD(home, name); err == nil {
			t.Errorf("DeleteAVD(%q) succeeded", name)
		}
	}
}

func TestDeleteAVDRefusesAPathThatIsTheHome(t *testing.T) {
	home := t.TempDir()
	mustWrite(t, filepath.Join(home, "bad.ini"), "path="+home+"\n")
	if err := DeleteAVD(home, "bad"); err == nil {
		t.Fatal("deleted the AVD home")
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatal(err)
	}
}

// fakeStopADB writes a script that answers `emu kill` with emuReply and
// `get-state` with success until the marker file exists.
func fakeStopADB(t *testing.T, emuReply string) (ADB, string) {
	dir := t.TempDir()
	gone := filepath.Join(dir, "gone")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *'emu kill'*) echo '" + emuReply + "'; touch " + gone + " ;;\n" +
		"  *get-state*) [ -e " + gone + " ] && exit 1; echo device ;;\n" +
		"esac\n"
	p := filepath.Join(dir, "adb")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: p}, gone
}

// stubStopSeams gives a Stop test seams that touch nothing real: both
// signals only count, and the process table is whatever the test then puts in
// findAVDProc. Production's seams and waits come back when the test ends.
func stubStopSeams(t *testing.T) (signals *stopSignals) {
	t.Helper()
	signals = &stopSignals{}
	killPid = func(pid int) error { signals.term = append(signals.term, pid); return nil }
	forceKillPid = func(pid int) error { signals.kill = append(signals.kill, pid); return nil }
	t.Cleanup(func() {
		findAVDProc, killPid, forceKillPid = readAVDProc, defaultKillPid, defaultForceKillPid
		stopPoll, stopADBDropGrace, stopKillAfter = 200*time.Millisecond, 3*time.Second, 10*time.Second
		stopConsoleBudget, stopADBCall = 5*time.Second, 2*time.Second
	})
	return signals
}

// stopSignals is what a Stop under stubStopSeams sent: the pids it gave
// SIGTERM and SIGKILL, in order.
type stopSignals struct{ term, kill []int }

// noProc is a process table read that found nothing running the AVD, and
// qemuProc one that found its qemu, started with -no-snapshot-save.
var noProc = avdProc{read: true}

func qemuProc(pid int) avdProc {
	return avdProc{read: true, pid: pid, qemu: RunningAVD{PID: pid}}
}

// launcherProc is a read taken while only the `emulator` launcher runs.
func launcherProc(pid int) avdProc { return avdProc{read: true, pid: pid, launcher: pid} }

func TestEmulatorStopKillsThroughTheConsoleAndWaitsForADB(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK: killing emulator, bye bye")
	signals := stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	alive := true
	findAVDProc = func(context.Context, string) avdProc {
		if alive {
			alive = false // gone on the second look
			return qemuProc(4242)
		}
		return noProc
	}

	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if len(signals.term)+len(signals.kill) != 0 {
		t.Errorf("signalled %+v; the console should have done it", *signals)
	}
	if !e.BootsOnOpen() {
		t.Error("still reads as running after Stop")
	}
}

func TestEmulatorStopFallsBackToThePidWhenADBCannotReachIt(t *testing.T) {
	adb, _ := fakeStopADB(t, "error: device offline")
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	pid := 4242
	findAVDProc = func(context.Context, string) avdProc {
		if pid == 0 {
			return noProc
		}
		return qemuProc(pid)
	}
	killPid = func(p int) error {
		if p != 4242 {
			t.Errorf("killed pid %d", p)
		}
		pid = 0
		return nil
	}

	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if pid != 0 {
		t.Error("the pid was never killed")
	}
}

func TestEmulatorStopClearsTheBootThisServerStarted(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK: killing emulator, bye bye")
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	findAVDProc = func(context.Context, string) avdProc {
		if closed(exited) {
			return noProc
		}
		return qemuProc(cmd.Process.Pid)
	}
	// A real SIGTERM, to the sleep this test started and to nothing else.
	ownPids.Store(cmd.Process.Pid, true)
	killPid = defaultKillPid
	t.Cleanup(func() { cmd.Process.Kill(); ownPids.Delete(cmd.Process.Pid) })

	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.proc, e.exited, e.port = cmd, exited, 5560
	// No serial attached, so the console is skipped and the pid path kills sleep.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.proc != nil || e.port != 0 {
		t.Errorf("proc=%v port=%d after Stop; the next open would wait on a dead boot", e.proc, e.port)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteAVDRefusesEmptyHomeAndNonAVDDirs(t *testing.T) {
	if err := DeleteAVD("", "x"); err == nil {
		t.Error("empty home accepted")
	}
	home := t.TempDir()
	victim := filepath.Join(t.TempDir(), "documents")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(home, "x.ini"), "path="+victim+"\n")
	if err := DeleteAVD(home, "x"); err == nil {
		t.Error("removed a directory not named .avd")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Error(err)
	}
}

func TestEmulatorStopOnANotRunningEmulatorIsNil(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	findAVDProc = func(context.Context, string) avdProc { return noProc }
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	if err := e.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestEmulatorStopKillsItsOwnProcWhenNoPidIsFound(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	findAVDProc = func(context.Context, string) avdProc { return noProc }
	t.Cleanup(func() { cmd.Process.Kill() })
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.proc, e.exited = cmd, exited
	if err := e.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("own process was not killed")
	}
}

func TestEmulatorStopRefusesWhenItBootedWhileShuttingDown(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	calls := 0
	findAVDProc = func(context.Context, string) avdProc {
		calls++
		if calls <= 2 { // the read Stop begins with, then the poll: nothing running
			return noProc
		}
		return qemuProc(99) // the boot's process appeared once mu was free
	}
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	if err := e.Stop(context.Background()); err == nil {
		t.Fatal("Stop reported success over a live emulator")
	}
}

// loggingADB writes a fake adb that appends each call's arguments to the
// returned log before it runs body, a shell fragment.
func loggingADB(t *testing.T, body string) (ADB, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	p := filepath.Join(dir, "adb")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: p}, log
}

// adbCalls is the calls a loggingADB got so far, one line each.
func adbCalls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// listingADB answers the console and keeps listing the serial after it,
// which is what adb does for a while after the emulator process is gone.
func listingADB(t *testing.T) (ADB, string) {
	t.Helper()
	return loggingADB(t, "case \"$*\" in\n"+
		"  *'emu kill'*) echo 'OK: killing emulator, bye bye' ;;\n"+
		"  *get-state*) echo device ;;\n"+
		"esac")
}

// hangingADB answers nothing within any deadline Stop gives it.
func hangingADB(t *testing.T) (ADB, string) {
	t.Helper()
	return loggingADB(t, "exec sleep 30")
}

// scaleStopWaits divides every wait Stop has by div, so a test runs on
// production's budgets in proportion and a wait that is too long for the
// real ones is too long for the test's.
func scaleStopWaits(div time.Duration) {
	stopPoll /= div
	stopADBDropGrace /= div
	stopKillAfter /= div
	stopConsoleBudget /= div
	stopADBCall /= div
}

// The 2026-12 shape: the emulator died by itself, adb kept listing its
// serial, and Stop waited the whole request for a pid that was never coming
// back, then answered 502 naming it.
func TestEmulatorStopSucceedsWhenTheProcessIsGoneButADBStillListsTheSerial(t *testing.T) {
	signals := stubStopSeams(t)
	scaleStopWaits(10)
	findAVDProc = func(context.Context, string) avdProc { return noProc }

	adb, log := listingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	began := time.Now()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop with the process gone: %v", err)
	}
	// An adb that answers at once and never drops the serial is the longest
	// this can take: the whole grace, and no more than a poll past it.
	if took := time.Since(began); took > stopADBDropGrace+150*time.Millisecond {
		t.Errorf("Stop took %v with the process already gone, over the %v grace", took, stopADBDropGrace)
	}
	if len(signals.term)+len(signals.kill) != 0 {
		t.Errorf("signalled %+v for a process that is gone", *signals)
	}
	if calls := adbCalls(t, log); strings.Contains(calls, "emu kill") {
		t.Errorf("asked the console to kill a process that is gone:\n%s", calls)
	}
	if e.Serial() != "" {
		t.Errorf("still attached as %q after Stop", e.Serial())
	}
}

// The process is gone and adb does not answer. Nothing is asked of the
// console, which on production's budgets held the answer for 5s before the
// first look at adb, and the one adb call ends inside the grace.
func TestEmulatorStopDoesNotWaitOnAHangingADBForAProcessThatIsGone(t *testing.T) {
	stubStopSeams(t)
	scaleStopWaits(5) // console 1s, adb call 400ms, grace 600ms
	findAVDProc = func(context.Context, string) avdProc { return noProc }

	adb, log := hangingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	began := time.Now()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	took := time.Since(began)
	if calls := adbCalls(t, log); strings.Contains(calls, "emu kill") {
		t.Errorf("asked the console to kill a process that is gone:\n%s", calls)
	}
	if took > stopADBDropGrace+150*time.Millisecond {
		t.Errorf("Stop took %v on a hanging adb with the process gone, over the %v grace", took, stopADBDropGrace)
	}
}

// adb answers, slowly, and keeps listing the serial. The grace runs from the
// first look that found no process, and the adb call that would outlast it is
// cut short: Stop is back at the grace, not a call and a poll past it.
func TestEmulatorStopCapsEveryWaitAtTheGraceLeft(t *testing.T) {
	stubStopSeams(t)
	scaleStopWaits(5) // adb call 400ms, grace 600ms, poll 40ms
	alive := true
	findAVDProc = func(context.Context, string) avdProc {
		if alive {
			alive = false // exits to the console's kill
			return qemuProc(4242)
		}
		return noProc
	}
	// get-state takes 350ms to say "device". The first one ends 350ms into
	// the grace; a second would end near 740ms, past it.
	adb, log := loggingADB(t, "case \"$*\" in\n"+
		"  *'emu kill'*) echo 'OK: killing emulator, bye bye' ;;\n"+
		"  *get-state*) sleep 0.35; echo answered >> \"$0.answers\"; echo device ;;\n"+
		"esac")
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	began := time.Now()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	took := time.Since(began)
	answers, _ := os.ReadFile(adb.Path + ".answers")
	if n := strings.Count(string(answers), "answered"); n > 1 {
		t.Errorf("%d get-state calls ran to their end; the second outlasts the grace and should have been cut off (calls:\n%s)", n, adbCalls(t, log))
	}
	if took > stopADBDropGrace+250*time.Millisecond {
		t.Errorf("Stop took %v, over the %v grace", took, stopADBDropGrace)
	}
}

// An emulator that ignores the console's kill and SIGTERM is killed hard
// after the grace, when it has no snapshot to save. Both signals go to the
// process Stop began with.
func TestEmulatorStopKillsHardWhenTheProcessOutlivesTheGrace(t *testing.T) {
	signals := stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	stopKillAfter = 40 * time.Millisecond
	alive := true
	findAVDProc = func(context.Context, string) avdProc {
		if alive {
			return qemuProc(4242)
		}
		return noProc
	}
	forceKillPid = func(pid int) error { signals.kill = append(signals.kill, pid); alive = false; return nil }

	adb, _ := listingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if len(signals.term) != 1 || signals.term[0] != 4242 || len(signals.kill) != 1 || signals.kill[0] != 4242 {
		t.Errorf("signals %+v, want one SIGTERM and one SIGKILL, both to pid 4242", *signals)
	}
}

// An emulator started without -no-snapshot-save may be writing its exit
// snapshot; a SIGKILL would leave it half written. One that never got past
// its launcher has no qemu to kill.
func TestEmulatorStopDoesNotKillHardAnEmulatorThatSavesOnExit(t *testing.T) {
	saving := qemuProc(4242)
	saving.qemu.SavesOnExit = true
	for name, proc := range map[string]avdProc{
		"saves on exit":     saving,
		"only its launcher": launcherProc(4242),
	} {
		t.Run(name, func(t *testing.T) {
			signals := stubStopSeams(t)
			stopPoll = 5 * time.Millisecond
			stopKillAfter = 20 * time.Millisecond
			findAVDProc = func(context.Context, string) avdProc { return proc }
			adb, _ := listingADB(t)
			e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			if err := e.Stop(ctx); err == nil {
				t.Error("Stop returned nil with the process still running")
			}
			if len(signals.kill) != 0 {
				t.Errorf("SIGKILL sent to %v", signals.kill)
			}
		})
	}
}

// After a Stop, boot status says stopped and names no pid, even for an
// emulator this server booted and one that was already gone.
func TestEmulatorStopLeavesBootStatusStoppedWithNoPid(t *testing.T) {
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	stopADBDropGrace = 30 * time.Millisecond
	findAVDProc = func(context.Context, string) avdProc { return noProc }

	adb, _ := listingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	e.boot.alive.Store(true)
	e.boot.pid.Store(37186)
	e.boot.started.Store(time.Now().Add(-time.Minute).UnixNano())
	e.NoteUnready(time.Now().Add(-time.Hour), 37186, "offline")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	st := e.BootStatus(ctx)
	if st.State != BootStateStopped || st.PID != 0 || st.ProcessAlive || st.ElapsedMs != 0 || st.UnreadyForSec != 0 {
		t.Errorf("boot status after Stop: %+v, want stopped with no pid and no unready time", st)
	}
}

// The process Stop began with exits and a qemu under another pid holds the
// AVD's name by the time the grace ends. That one was never asked to stop,
// and gets no SIGKILL. SIGTERM went to the first, and to nothing else.
func TestEmulatorStopDoesNotKillHardAReplacementUnderTheSameName(t *testing.T) {
	signals := stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	stopKillAfter = 30 * time.Millisecond
	calls := 0
	findAVDProc = func(context.Context, string) avdProc {
		calls++
		if calls == 1 {
			return qemuProc(4242)
		}
		return qemuProc(4243) // the replacement
	}

	adb, _ := listingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := e.Stop(ctx); err == nil {
		t.Error("Stop returned nil with a process still running")
	}
	if len(signals.term) != 1 || signals.term[0] != 4242 {
		t.Errorf("SIGTERM went to %v, want only 4242, the process Stop began with", signals.term)
	}
	if len(signals.kill) != 0 {
		t.Errorf("SIGKILL sent to %v, a process Stop did not begin with", signals.kill)
	}
	if calls < 3 {
		t.Errorf("process table read %d times; the wait never reached the hard kill", calls)
	}
}

// Stop began while only the launcher ran. The qemu it turned into is the
// same emulator, whether the launcher exec'd it under its own pid or started
// it as a child, and is killed hard like one Stop saw from the start.
func TestEmulatorStopKillsHardTheQemuItsLauncherBecame(t *testing.T) {
	child := avdProc{read: true, pid: 4242, launcher: 4242, qemu: RunningAVD{PID: 4250}, qemuParent: 4242}
	for name, later := range map[string]avdProc{
		"exec in place":       qemuProc(4242),
		"child of launcher":   child,
		"child, launcher row": {read: true, pid: 4250, qemu: RunningAVD{PID: 4250}, qemuParent: 4242},
	} {
		t.Run(name, func(t *testing.T) {
			signals := stubStopSeams(t)
			stopPoll = 5 * time.Millisecond
			stopKillAfter = 30 * time.Millisecond
			calls, alive := 0, true
			findAVDProc = func(context.Context, string) avdProc {
				calls++
				switch {
				case calls == 1:
					return launcherProc(4242)
				case alive:
					return later
				}
				return noProc
			}
			forceKillPid = func(pid int) error { signals.kill = append(signals.kill, pid); alive = false; return nil }

			adb, _ := listingADB(t)
			e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := e.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if len(signals.kill) != 1 || signals.kill[0] != later.qemu.PID {
				t.Errorf("hard kills %v, want one, of qemu pid %d", signals.kill, later.qemu.PID)
			}
		})
	}
}

// Stop began with a launcher, and the qemu now under the AVD's name has
// neither its pid nor it as a parent: nothing ties the two, so it may be an
// emulator started since. The same goes for a qemu that shows up when Stop
// began with no process at all.
func TestEmulatorStopDoesNotKillHardAQemuWithNoTieToWhatItBeganWith(t *testing.T) {
	stranger := avdProc{read: true, pid: 5555, qemu: RunningAVD{PID: 5555}, qemuParent: 1}
	for name, first := range map[string]avdProc{
		"began with a launcher": launcherProc(4242),
		"began with no process": noProc,
		"began with no table":   {},
	} {
		t.Run(name, func(t *testing.T) {
			signals := stubStopSeams(t)
			stopPoll = 5 * time.Millisecond
			stopKillAfter = 30 * time.Millisecond
			calls := 0
			findAVDProc = func(context.Context, string) avdProc {
				calls++
				if calls == 1 {
					return first
				}
				return stranger
			}
			adb, _ := listingADB(t)
			e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if err := e.Stop(ctx); err == nil {
				t.Error("Stop returned nil with a process still running")
			}
			if len(signals.kill) != 0 {
				t.Errorf("SIGKILL sent to %v, which nothing ties to what Stop began with", signals.kill)
			}
			for _, pid := range signals.term {
				if pid == 5555 {
					t.Error("SIGTERM sent to the qemu Stop did not begin with")
				}
			}
		})
	}
}

// Every pairing of the read Stop began with and the one its wait took.
func TestHardKillTarget(t *testing.T) {
	saving := qemuProc(4242)
	saving.qemu.SavesOnExit = true
	for _, c := range []struct {
		name      string
		orig, cur avdProc
		want      int
	}{
		{"the same qemu", qemuProc(4242), qemuProc(4242), 4242},
		{"another qemu", qemuProc(4242), qemuProc(4243), 0},
		{"began saving on exit", saving, qemuProc(4242), 0},
		{"saves on exit now", qemuProc(4242), saving, 0},
		{"launcher exec'd qemu in place", launcherProc(4242), qemuProc(4242), 4242},
		{"launcher's child", launcherProc(4242), avdProc{read: true, pid: 4250, qemu: RunningAVD{PID: 4250}, qemuParent: 4242}, 4250},
		{"qemu of another parent", launcherProc(4242), avdProc{read: true, pid: 4250, qemu: RunningAVD{PID: 4250}, qemuParent: 1}, 0},
		{"launcher's child saves on exit", launcherProc(4242), avdProc{read: true, pid: 4250, qemu: RunningAVD{PID: 4250, SavesOnExit: true}, qemuParent: 4242}, 0},
		{"still only the launcher", launcherProc(4242), launcherProc(4242), 0},
		{"began with nothing", noProc, qemuProc(4242), 0},
		{"began unread", avdProc{}, qemuProc(4242), 0},
		{"unread now", qemuProc(4242), avdProc{}, 0},
		{"gone now", qemuProc(4242), noProc, 0},
	} {
		if got := hardKillTarget(c.orig, c.cur); got != c.want {
			t.Errorf("%s: hardKillTarget = %d, want %d", c.name, got, c.want)
		}
	}
}

// A console that never answers must not use up the time the hard kill needs.
func TestEmulatorStopEscalatesPastAFrozenConsole(t *testing.T) {
	signals := stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	// The console's budget is long enough for a fresh script to start and
	// log its call before it is cut off.
	stopConsoleBudget = 400 * time.Millisecond
	stopADBCall = 60 * time.Millisecond
	stopKillAfter = 150 * time.Millisecond
	alive := true
	findAVDProc = func(context.Context, string) avdProc {
		if alive {
			return qemuProc(4242)
		}
		return noProc
	}
	// SIGTERM is ignored.
	forceKillPid = func(pid int) error { signals.kill = append(signals.kill, pid); alive = false; return nil }

	adb, log := hangingADB(t)
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(signals.kill) != 1 || signals.kill[0] != 4242 {
		t.Errorf("hard kills = %v, want one, of pid 4242", signals.kill)
	}
	if calls := adbCalls(t, log); !strings.Contains(calls, "emu kill") {
		t.Errorf("the console was never asked to stop a live emulator:\n%s", calls)
	}
}

// A process table that cannot be read is not a process that is gone: the
// console is still asked, and no pid is signalled, since none is known. With
// the table unreadable for the whole request Stop cannot confirm anything, so
// it ends with an error, never with success.
func TestEmulatorStopStillAsksTheConsoleWhenTheTableCannotBeRead(t *testing.T) {
	signals := stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	findAVDProc = func(context.Context, string) avdProc { return avdProc{} }

	adb, log := loggingADB(t, "case \"$*\" in\n"+
		"  *'emu kill'*) echo 'OK: killing emulator, bye bye' ;;\n"+
		"  *get-state*) exit 1 ;;\n"+
		"esac")
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := e.Stop(ctx); err == nil {
		t.Fatal("Stop reported success with a process table it could not read")
	}
	if calls := adbCalls(t, log); !strings.Contains(calls, "emu kill") {
		t.Errorf("the console was not asked:\n%s", calls)
	}
	if len(signals.term)+len(signals.kill) != 0 {
		t.Errorf("signalled %+v with no pid known", *signals)
	}
}

// ps failing, or the request's deadline cutting it off, leaves avdProc{} with
// read false. The wait must not take that for a stopped emulator: the process
// was seen running before the kill, so Stop cannot return nil over it and let
// Delete remove its AVD directory.
func TestEmulatorStopDoesNotTakeAnUnreadableTableForAGoneProcess(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	calls := 0
	findAVDProc = func(context.Context, string) avdProc {
		calls++
		if calls == 1 {
			return qemuProc(99) // the read Stop begins with: it is running
		}
		return avdProc{} // every read after: ps failed
	}
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := e.Stop(ctx); err == nil {
		t.Fatal("Stop reported success over an emulator whose process table it could not read")
	}
}

// A read that fails once is not fatal: the next one that shows no process
// ends the wait.
func TestEmulatorStopRecoversWhenTheTableReadsAgain(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	calls := 0
	findAVDProc = func(context.Context, string) avdProc {
		calls++
		switch calls {
		case 1:
			return qemuProc(99)
		case 2, 3:
			return avdProc{}
		}
		return noProc
	}
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// The read after the lock is the one that says nothing booted meanwhile. If
// it fails, Stop cannot say that.
func TestEmulatorStopRefusesWhenTheFinalReadFails(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	calls := 0
	findAVDProc = func(context.Context, string) avdProc {
		calls++
		if calls <= 2 { // the read Stop begins with, then the poll
			return noProc
		}
		return avdProc{}
	}
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	if err := e.Stop(context.Background()); err == nil {
		t.Fatal("Stop reported success though its last read of the process table failed")
	}
}

// A boot keeps e.mu for its whole length. Stop must give up on the lock after
// the same grace it gives adb rather than wait out the boot.
func TestEmulatorStopDoesNotWaitOutABootHoldingTheLifecycleLock(t *testing.T) {
	adb, _ := fakeStopADB(t, "OK")
	stubStopSeams(t)
	stopPoll = 5 * time.Millisecond
	stopADBDropGrace = 100 * time.Millisecond
	findAVDProc = func(context.Context, string) avdProc { return noProc }
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.mu.Lock() // a boot in WaitForBoot
	released := false
	release := func() {
		if !released {
			released = true
			e.mu.Unlock()
		}
	}
	defer release()

	done := make(chan error, 1)
	go func() { done <- e.Stop(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Stop reported success while a boot held the lifecycle lock")
		}
	case <-time.After(2 * time.Second):
		release()
		<-done
		t.Fatal("Stop waited out the boot holding the lifecycle lock")
	}
}

// A stale serial and a boot holding the lifecycle lock share one grace. adb
// keeps listing the serial, so the wait on it uses the whole grace, and the
// lock gets none of its own: Stop is back at the grace, not at twice it.
func TestEmulatorStopSharesOneGraceBetweenADBAndTheLifecycleLock(t *testing.T) {
	stubStopSeams(t)
	stopPoll = 10 * time.Millisecond
	stopADBDropGrace = 300 * time.Millisecond
	findAVDProc = func(context.Context, string) avdProc { return noProc }

	adb, _ := listingADB(t) // get-state answers at once and never drops the serial
	e := NewEmulator(adb, EmulatorConfig{AVD: "swipe"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	e.mu.Lock() // a boot in WaitForBoot
	defer e.mu.Unlock()

	began := time.Now()
	err := e.Stop(context.Background())
	took := time.Since(began)
	if err == nil || !strings.Contains(err.Error(), "boot is still running") {
		t.Fatalf("Stop = %v, want the boot-still-running error", err)
	}
	// Stacked, the two waits take at least 2x the grace (600ms).
	if took >= 2*stopADBDropGrace-50*time.Millisecond {
		t.Errorf("Stop took %v, over the one %v grace shared by the adb wait and the lock", took, stopADBDropGrace)
	}
	if took < stopADBDropGrace {
		t.Errorf("Stop took %v, under the %v grace it should have used on adb", took, stopADBDropGrace)
	}
}

func TestBorrowAVDRequiresOriginalDirectoryNameAndMarker(t *testing.T) {
	home := t.TempDir()
	name := "loupe-borrow-1234abcd"
	dir := filepath.Join(home, name+".avd")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ini := filepath.Join(home, name+".ini")
	config := filepath.Join(dir, "config.ini")
	marker := filepath.Join(dir, "loupe-borrow.id")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		got, err := BorrowAVDMatches(home, name, dir, "bor_test")
		if err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	write(ini, "path="+dir)
	write(config, "avd.ini.displayname="+name)
	check(false)
	write(marker, "bor_test")
	check(true)
	write(ini, "path="+filepath.Join(home, "personal.avd"))
	check(false)
	write(ini, "path="+dir)
	write(config, "avd.ini.displayname=keep")
	check(false)
	write(config, "avd.ini.displayname="+name)
	write(marker, "bor_other")
	check(false)
}
