package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// Every test in the package writes freeze state, through the doors'
	// wake if nothing else; keep it out of the real cache.
	dir, err := os.MkdirTemp("", "simfreeze-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("LOUPE_SIMFREEZE_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const (
	udidA = "AAAAAAAA-0000-0000-0000-000000000001"
	udidB = "BBBBBBBB-0000-0000-0000-000000000002"
	udidC = "CCCCCCCC-0000-0000-0000-000000000003"
)

func rootCmd(udid string) string {
	return "launchd_sim /Users/me/Library/Developer/CoreSimulator/Devices/" + udid + "/data/var/run/launchd_bootstrap.plist"
}

type sent struct {
	pid int
	sig syscall.Signal
}

// fakeProcs stands in for the process table and kill(2): SIGSTOP marks a
// process T and SIGCONT marks it S, unless the test says otherwise.
type fakeProcs struct {
	mu    sync.Mutex
	procs []proc
	sent  []sent
	// deaf lists pids that ignore a signal.
	deaf map[sent]bool
	// onSignal runs after each signal, under mu.
	onSignal func(f *fakeProcs, s sent)
}

// restoreSimctl puts the real simctl back once the goroutines a listing or
// boot started have finished, since they may still call the fake: a boot
// syncs the camera environment in the background.
func restoreSimctl() {
	bg.Wait()
	simctl = defaultSimctl
}

func newFakeProcs(t *testing.T, procs ...proc) *fakeProcs {
	t.Helper()
	f := &fakeProcs{procs: procs, deaf: map[sent]bool{}}
	// A goroutine an earlier test left running may still read the seams.
	bg.Wait()
	oldPS, oldSig, oldAlive := psTable, signalPID, pidAlive
	oldSimctl, oldLaunchctl := simctl, simLaunchctl
	t.Cleanup(func() {
		psTable, signalPID, pidAlive = oldPS, oldSig, oldAlive
		simctl, simLaunchctl = oldSimctl, oldLaunchctl
	})
	// Runs first: a thaw or forget a listing started must not outlive the
	// fakes and reach the real ps or freeze directory.
	t.Cleanup(bg.Wait)
	simctl = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	simLaunchctl = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	pidAlive = func(pid int) bool { return f.stat(pid) != "" }
	psTable = func(ctx context.Context) ([]proc, error) {
		// Real ps runs under exec.CommandContext.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.procs), nil
	}
	signalPID = func(pid int, sig syscall.Signal) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		s := sent{pid, sig}
		f.sent = append(f.sent, s)
		if !f.deaf[s] {
			for i := range f.procs {
				if f.procs[i].pid == pid {
					if sig == sigStop {
						f.procs[i].stat = "T"
					} else if sig == sigCont {
						f.procs[i].stat = "S"
					}
				}
			}
		}
		if f.onSignal != nil {
			f.onSignal(f, s)
		}
		return nil
	}
	return f
}

func (f *fakeProcs) stat(pid int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.procs {
		if p.pid == pid {
			return p.stat
		}
	}
	return ""
}

func (f *fakeProcs) signalled() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// twoSims is a table with simulator A (100 → 101 → 102, 100 → 103), simulator
// B (200 → 201) and processes outside both.
func twoSims() []proc {
	return []proc{
		{1, 0, "Ss", "/sbin/launchd"},
		{50, 1, "S", "/Library/Developer/PrivateFrameworks/CoreSimulator.framework/Versions/A/XPCServices/com.apple.CoreSimulator.CoreSimulatorService.xpc/Contents/MacOS/com.apple.CoreSimulator.CoreSimulatorService"},
		{100, 1, "Ss", rootCmd(udidA)},
		{101, 100, "S", "/Library/.../SpringBoard"},
		{102, 101, "S", "/Library/.../child of SpringBoard"},
		{103, 100, "S", "/usr/libexec/backboardd"},
		{200, 1, "Ss", rootCmd(udidB)},
		{201, 200, "S", "/Library/.../SpringBoard"},
		{300, 1, "S", "/Applications/Other.app/Contents/MacOS/Other " + udidA},
	}
}

// readyToFreeze resets udid's files so a freeze would go ahead: idle for an
// hour, booted slim by loupe with root as its launchd_sim.
func readyToFreeze(t *testing.T, udid string, root int) {
	t.Helper()
	exiting.Store(false) // a ThawMine in an earlier test
	for _, ext := range []string{".used", ".frozen", ".booted", ".awake"} {
		os.Remove(freezeFile(udid, ext))
	}
	if err := writeJSONFile(freezeFile(udid, ".booted"), bootRecord{Root: root, Slim: true}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	touch(freezeFile(udid, ".used"), old)
	freezeOf(udid).stamped.Store(old.UnixNano())
	t.Cleanup(func() {
		for _, ext := range []string{".used", ".frozen", ".booted", ".awake"} {
			os.Remove(freezeFile(udid, ext))
		}
	})
}

var minute = freezeChecks{idle: time.Minute}

func mustFreeze(t *testing.T, udid string, c freezeChecks) {
	t.Helper()
	froze, err := freezeIfIdle(context.Background(), udid, c)
	if err != nil || !froze {
		t.Fatalf("freezeIfIdle = %v, %v; want true, nil", froze, err)
	}
}

func TestSimTreeSelectsOneSimulator(t *testing.T) {
	var pids []int
	for _, p := range simTree(twoSims(), udidA) {
		pids = append(pids, p.pid)
	}
	if want := []int{100, 101, 103, 102}; !slices.Equal(pids, want) {
		t.Fatalf("tree = %v, want %v (root first, descendants by ppid)", pids, want)
	}
	if simTree(twoSims(), "CCCCCCCC-0000-0000-0000-000000000003") != nil {
		t.Fatal("a simulator that is not running has a tree")
	}
}

func TestFreezeSignalsOnlyTheTree(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	got := f.signalled()
	if len(got) == 0 || got[0] != (sent{100, sigStop}) {
		t.Fatalf("first signal = %v, want SIGSTOP to the root", got)
	}
	for _, s := range got {
		if !slices.Contains([]int{100, 101, 102, 103}, s.pid) {
			t.Fatalf("signalled %d, outside simulator A's tree", s.pid)
		}
	}
	for _, pid := range []int{100, 101, 102, 103} {
		if f.stat(pid) != "T" {
			t.Fatalf("pid %d is %q after freeze, want T", pid, f.stat(pid))
		}
	}
	if !Paused(udidA) {
		t.Fatal("no marker after freeze")
	}
	if err := wakeSim(context.Background(), udidA); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{100, 101, 102, 103} {
		if f.stat(pid) != "S" {
			t.Fatalf("pid %d is %q after thaw, want S", pid, f.stat(pid))
		}
	}
	for _, s := range f.signalled() {
		if s.pid >= 200 {
			t.Fatalf("thaw signalled %d, outside the tree", s.pid)
		}
	}
	if Paused(udidA) {
		t.Fatal("marker left after thaw")
	}
}

func TestFreezeCatchesChildForkedBetweenRounds(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	forked := false
	f.onSignal = func(f *fakeProcs, s sent) {
		// The root forks a child just as the first round reaches its last
		// process: the child is missing from that round's scan.
		if !forked && s == (sent{102, sigStop}) {
			forked = true
			f.procs = append(f.procs, proc{104, 103, "R", "/usr/libexec/late"})
		}
	}
	mustFreeze(t, udidA, minute)
	if f.stat(104) != "T" {
		t.Fatalf("late child is %q, want T", f.stat(104))
	}
}

func TestFreezeRollsBackWhenAProcessWontStop(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	f.deaf[sent{103, sigStop}] = true
	froze, err := freezeIfIdle(context.Background(), udidA, minute)
	if froze || err == nil {
		t.Fatalf("freezeIfIdle = %v, %v; want false and an error", froze, err)
	}
	for _, pid := range []int{100, 101, 102, 103} {
		if f.stat(pid) != "S" {
			t.Fatalf("pid %d is %q after rollback, want S", pid, f.stat(pid))
		}
	}
	if Paused(udidA) {
		t.Fatal("marker left after rollback")
	}
	if !freshFile(freezeFile(udidA, ".awake"), time.Minute, time.Now()) {
		t.Fatal("rollback did not set the awake hold")
	}
	// The hold keeps the next pass from trying again at once.
	delete(f.deaf, sent{103, sigStop})
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze inside the awake hold")
	}
}

func TestThawFailureKeepsMarker(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	f.deaf[sent{101, sigCont}] = true
	err := wakeSim(context.Background(), udidA)
	if !errors.Is(err, ErrNotThawed) {
		t.Fatalf("wake = %v, want ErrNotThawed", err)
	}
	if !Paused(udidA) {
		t.Fatal("thaw failure removed the marker")
	}
	delete(f.deaf, sent{101, sigCont})
	if err := wakeSim(context.Background(), udidA); err != nil || Paused(udidA) {
		t.Fatalf("second wake = %v, paused %v; want thawed", err, Paused(udidA))
	}
}

func TestMarkerWrittenBeforeFirstStop(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	seen := false
	f.onSignal = func(_ *fakeProcs, s sent) {
		if !seen && s.sig == sigStop {
			seen = true
			if !Paused(udidA) {
				t.Error("first SIGSTOP sent before the marker was written")
			}
		}
	}
	mustFreeze(t, udidA, minute)
}

func TestUseBetweenCheckAndMarkerAbortsFreeze(t *testing.T) {
	for _, tc := range []struct {
		name string
		use  func()
	}{
		{"stamp", func() { stampUsed(udidA) }},
		{"hold", func() { freezeOf(udidA).holds.Add(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			before := freezeOf(udidA).holds.Load()
			t.Cleanup(func() { freezeOf(udidA).holds.Store(before) })
			// The hub check runs after the idle checks and before the
			// marker: a use landing there is the race's first side.
			c := freezeChecks{idle: time.Minute, hub: func(context.Context) (bool, error) {
				tc.use()
				return false, nil
			}}
			froze, err := freezeIfIdle(context.Background(), udidA, c)
			if froze || err != nil {
				t.Fatalf("freezeIfIdle = %v, %v; want false, nil", froze, err)
			}
			if len(f.signalled()) != 0 {
				t.Fatalf("signals sent: %v", f.signalled())
			}
			if Paused(udidA) {
				t.Fatal("marker left behind")
			}
		})
	}
}

func TestUseAfterMarkerThaws(t *testing.T) {
	// The race's other side: the use stamps after the marker landed, sees
	// it, and thaws before it runs.
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	if _, err := simctlOn(context.Background(), udidA, "help"); err != nil && errors.Is(err, ErrNotThawed) {
		t.Fatal(err)
	}
	if f.stat(100) != "S" || Paused(udidA) {
		t.Fatal("a guarded door ran without thawing")
	}
}

func TestHubCheckBlocksFreeze(t *testing.T) {
	for name, hub := range map[string]func(context.Context) (bool, error){
		"held":  func(context.Context) (bool, error) { return true, nil },
		"error": func(context.Context) (bool, error) { return false, errors.New("timeout") },
		"slow": func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			if froze, _ := freezeIfIdle(context.Background(), udidA, freezeChecks{idle: time.Minute, hub: hub}); froze {
				t.Fatal("froze")
			}
			if len(f.signalled()) != 0 {
				t.Fatalf("signals sent: %v", f.signalled())
			}
		})
	}
}

func TestFreezeNeedsLoupeSlimBoot(t *testing.T) {
	for name, rec := range map[string]*bootRecord{
		"no record": nil,
		"stale pid": {Root: 999, Slim: true},
		"not slim":  {Root: 100, Slim: false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			os.Remove(freezeFile(udidA, ".booted"))
			if rec != nil {
				writeJSONFile(freezeFile(udidA, ".booted"), *rec)
			}
			if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
				t.Fatal("froze")
			}
			if len(f.signalled()) != 0 {
				t.Fatalf("signals sent: %v", f.signalled())
			}
		})
	}
}

func TestFreezeBlockedByProcessTable(t *testing.T) {
	for name, extra := range map[string]proc{
		"Simulator.app":         {400, 1, "S", "/Applications/Xcode.app/Contents/Developer/Applications/Simulator.app/Contents/MacOS/Simulator"},
		"simctl call":           {401, 1, "S", "/Applications/Xcode.app/Contents/Developer/usr/bin/simctl spawn " + udidA + " launchctl list"},
		"Device Hub":            {403, 1, "S", "/Applications/Xcode.app/Contents/Applications/DeviceHub.app/Contents/MacOS/DeviceHub"},
		"Device Hub trampoline": {404, 1, "S", "/Applications/Xcode.app/Contents/Applications/DeviceHub.app/Contents/MacOS/DevicesTrampoline"},
	} {
		t.Run(name, func(t *testing.T) {
			newFakeProcs(t, append(twoSims(), extra)...)
			readyToFreeze(t, udidA, 100)
			if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
				t.Fatal("froze")
			}
		})
	}
	t.Run("simctl for another simulator", func(t *testing.T) {
		newFakeProcs(t, append(twoSims(), proc{402, 1, "S", "xcrun simctl spawn " + udidB + " ls"})...)
		readyToFreeze(t, udidA, 100)
		mustFreeze(t, udidA, minute)
	})
}

func TestFreezeWaitsForIdleAndHolds(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	stampUsed(udidA)
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze a simulator used just now")
	}

	readyToFreeze(t, udidA, 100)
	release := holdSim(udidA)
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze while held")
	}
	release()
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze right after a hold ended: release must stamp a use")
	}

}

func TestListingBlocksFreeze(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 20*time.Millisecond)
	end := beginListing([]string{"-j", "devices", "available"})
	froze, _ := freezeIfIdle(context.Background(), udidA, minute)
	end()
	if froze {
		t.Fatal("froze during a listing")
	}
}

func TestWakeWhenAnotherServerThawed(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	// Another server thaws and removes the marker.
	if err := thawSim(context.Background(), udidA, "other", false); err != nil {
		t.Fatal(err)
	}
	n := len(f.signalled())
	if err := wakeSim(context.Background(), udidA); err != nil {
		t.Fatal(err)
	}
	if len(f.signalled()) != n {
		t.Fatal("wake signalled a simulator another server had thawed")
	}
}

func TestSweepAtStart(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	pidAlive = func(pid int) bool { return pid == os.Getpid() }

	// A: frozen by a server that died.
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	m, _ := readMarker(udidA)
	m.Owner = 424242
	writeJSONFile(freezeFile(udidA, ".frozen"), m)

	// B: frozen by a server still running (this one).
	readyToFreeze(t, udidB, 200)
	mustFreeze(t, udidB, minute)

	SweepAtStart(context.Background())
	if Paused(udidA) || f.stat(100) != "S" {
		t.Fatal("a dead owner's freeze was left")
	}
	if !Paused(udidB) || f.stat(200) != "T" {
		t.Fatal("a live owner's freeze was thawed")
	}
	ThawMine(context.Background())
	if Paused(udidB) || f.stat(200) != "S" {
		t.Fatal("ThawMine left this server's freeze")
	}
}

func TestSweepStoppedOnlyUnmarkedRoots(t *testing.T) {
	procs := twoSims()
	procs[2].stat = "T"  // A's launchd_sim, no marker: a crashed freeze
	procs[3].stat = "T"  // and a child
	procs[7].stat = "T+" // B's SpringBoard alone, under a running root
	// C: stopped, but no boot record here names it. A server with its own
	// freezeDir froze it, or a person stopped it.
	procs = append(procs, proc{400, 1, "T", rootCmd(udidC)}, proc{401, 400, "T", "/Library/.../SpringBoard"})
	f := newFakeProcs(t, procs...)
	readyToFreeze(t, udidA, 100)
	readyToFreeze(t, udidB, 200)
	for _, ext := range []string{".frozen", ".booted"} {
		os.Remove(freezeFile(udidC, ext))
	}
	SweepStopped(context.Background())
	if f.stat(100) != "S" || f.stat(101) != "S" {
		t.Fatal("unmarked stopped tree left stopped")
	}
	if f.stat(201) != "T+" {
		t.Fatal("swept a stopped child under a running root")
	}
	if f.stat(400) != "T" || f.stat(401) != "T" {
		t.Fatal("swept a stopped tree this freezeDir never booted")
	}
}

// The hub probe runs between the eligibility check and the first SIGSTOP. A
// simulator that reboots inside it has a new launchd_sim, which the freeze
// never decided on and must not stop.
func TestFreezeRefusesARootReplacedDuringTheProbe(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	hub := func(context.Context) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.procs[2].pid, f.procs[3].ppid, f.procs[5].ppid = 110, 110, 110
		return false, nil
	}
	if froze, err := freezeIfIdle(context.Background(), udidA, freezeChecks{idle: time.Minute, hub: hub}); froze || err == nil {
		t.Fatalf("freezeIfIdle = %v, %v; want false and an error", froze, err)
	}
	for _, s := range f.signalled() {
		t.Errorf("signalled %d with %v", s.pid, s.sig)
	}
	if Paused(udidA) {
		t.Error("marker left after the refused freeze")
	}
}

// A caller whose context ends after the first SIGSTOP still gets the tree
// rolled back: the rollback has its own context.
func TestFreezeRollsBackAfterTheCallerCancels(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.deaf[sent{101, sigStop}] = true // so a second round is needed
	f.onSignal = func(_ *fakeProcs, s sent) {
		if s.sig == sigStop {
			cancel()
		}
	}
	if froze, err := freezeIfIdle(ctx, udidA, minute); froze || err == nil {
		t.Fatalf("freezeIfIdle = %v, %v; want false and an error", froze, err)
	}
	for _, pid := range []int{100, 101, 102, 103} {
		if st := f.stat(pid); st == "T" {
			t.Errorf("pid %d left stopped", pid)
		}
	}
	if Paused(udidA) {
		t.Error("marker left after a rollback that worked")
	}
}

// ThawMine starts on a server's exit grace at once: a freeze stuck in its
// hub probe on one simulator neither delays the thaw of another nor freezes
// once ThawMine has run.
func TestThawMineDoesNotWaitForAFreezeInFlight(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidB, 200)
	mustFreeze(t, udidB, minute)
	readyToFreeze(t, udidA, 100)
	inHub, release := make(chan struct{}), make(chan struct{})
	hub := func(context.Context) (bool, error) {
		close(inHub)
		<-release
		return false, nil
	}
	done := make(chan bool)
	go func() {
		froze, _ := freezeIfIdle(context.Background(), udidA, freezeChecks{idle: time.Minute, hub: hub})
		done <- froze
	}()
	<-inHub
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	ThawMine(ctx)
	if took := time.Since(started); took > time.Second || Paused(udidB) || f.stat(200) != "S" {
		t.Fatalf("ThawMine took %v, B paused %v stat %q; want B thawed at once", took, Paused(udidB), f.stat(200))
	}
	close(release)
	if <-done || Paused(udidA) || f.stat(100) != "Ss" {
		t.Fatal("froze after ThawMine")
	}
}

// A marker whose launchd_sim is not the one running is from an earlier
// boot. The thaw drops it and signals nothing: a stopped process in the new
// boot belongs to a debugger.
func TestThawDropsAStaleMarkerWithoutSignalling(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	n := len(f.signalled())
	f.mu.Lock()
	f.procs[2] = proc{110, 1, "Ss", rootCmd(udidA)}
	f.procs[3] = proc{111, 110, "T", "/Library/.../debugged app"}
	f.procs[4].ppid, f.procs[5].ppid = 999, 999
	f.mu.Unlock()
	if err := wakeSim(context.Background(), udidA); err != nil {
		t.Fatal(err)
	}
	if got := f.signalled()[n:]; len(got) != 0 {
		t.Errorf("signalled %v after a reboot", got)
	}
	if Paused(udidA) || f.stat(111) != "T" {
		t.Errorf("paused %v, debugged process %q; want marker gone, process stopped", Paused(udidA), f.stat(111))
	}
}

func TestThawAllSetsHoldNotUse(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	idleBefore, _ := IdleFor(udidA, time.Now())
	if n, err := ThawAll(context.Background(), "boot"); n != 1 || err != nil {
		t.Fatalf("ThawAll = %d, %v; want 1, nil", n, err)
	}
	if Paused(udidA) {
		t.Fatal("still frozen")
	}
	idleAfter, _ := IdleFor(udidA, time.Now())
	if idleAfter < idleBefore {
		t.Fatalf("ThawAll stamped a use: idle %s → %s", idleBefore, idleAfter)
	}
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("refroze inside the awake hold")
	}
}

func TestDeferredWorkRunsAfterThaw(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	ran := false
	if deferUntilThaw(udidA, func() { ran = true }) {
		t.Fatal("deferred on an awake simulator")
	}
	mustFreeze(t, udidA, minute)
	if !deferUntilThaw(udidA, func() {
		ran = true
		// The work may call in again: the thaw lock must be free.
		if _, err := launchctlOn(context.Background(), udidA, "list"); errors.Is(err, ErrNotThawed) {
			t.Error(err)
		}
	}) {
		t.Fatal("did not defer on a frozen simulator")
	}
	if ran {
		t.Fatal("ran while frozen")
	}
	if err := wakeSim(context.Background(), udidA); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("deferred work did not run after the thaw")
	}
}

// shutDown takes udid's launchd_sim and its tree out of the table.
func (f *fakeProcs) shutDown(udid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := map[int]bool{}
	for _, p := range f.procs {
		if p.cmd == rootCmd(udid) || gone[p.ppid] {
			gone[p.pid] = true
		}
	}
	f.procs = slices.DeleteFunc(f.procs, func(p proc) bool { return gone[p.pid] })
}

// deviceDirAt points deviceDir at a temporary directory, which exists only
// while the simulator does.
func deviceDirAt(t *testing.T, exists bool) {
	t.Helper()
	dir := t.TempDir()
	old := deviceDir
	t.Cleanup(func() { deviceDir = old })
	deviceDir = func(udid string) string { return filepath.Join(dir, udid) }
	if exists {
		if err := os.Mkdir(filepath.Join(dir, udidA), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func freezeFilesLeft(udid string) []string {
	var left []string
	for _, ext := range []string{".frozen", ".booted", ".used", ".awake"} {
		if _, err := os.Stat(freezeFile(udid, ext)); err == nil {
			left = append(left, ext)
		}
	}
	return left
}

func TestForgetClearsState(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	f.shutDown(udidA)
	Forget(context.Background(), udidA)
	if got := freezeFilesLeft(udidA); !slices.Equal(got, []string{".used"}) {
		t.Fatalf("left %v, want only .used", got)
	}
}

// A shutdown seen late, or a listing that missed a running simulator, must
// not take the files of the boot that is running now: the boot record that
// lets it freeze, or its use stamps. A frozen tree is thawed instead, which
// is the only way its marker goes while it runs.
func TestForgetLeavesARunningSimulator(t *testing.T) {
	for name, frozen := range map[string]bool{"frozen": true, "awake": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeProcs(t, twoSims()...)
			deviceDirAt(t, false)
			readyToFreeze(t, udidA, 100)
			if frozen {
				mustFreeze(t, udidA, minute)
			}
			setAwake(udidA)
			want := slices.DeleteFunc(freezeFilesLeft(udidA), func(s string) bool { return s == ".frozen" })
			Forget(context.Background(), udidA)
			ForgetDeleted(context.Background(), udidA, time.Now())
			waitFor(t, "the tree to thaw", func() bool { return !Paused(udidA) })
			if got := freezeFilesLeft(udidA); !slices.Equal(got, want) {
				t.Fatalf("left %v, want %v", got, want)
			}
			for _, pid := range []int{100, 101, 102, 103} {
				if f.stat(pid) == "T" {
					t.Fatalf("pid %d = %q after forget, want running", pid, f.stat(pid))
				}
			}
		})
	}
}

// An outside shutdown of a frozen simulator: the listing's Shutting Down
// thaws the tree while launchd_sim can still act on the SIGTERM, and its
// Shutdown, once the tree is gone, drops the boot record. A probe that saw
// the simulator down first has already cleared the booted flag.
func TestOutsideShutdownThawsThenForgets(t *testing.T) {
	for name, probeFirst := range map[string]bool{"listing": false, "probe first": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			mustFreeze(t, udidA, minute)
			s := NewSimulator(SimInfo{UDID: udidA, Name: "a", State: "Booted"}, "")
			if probeFirst {
				s.setBooted(false)
			}
			s.UpdateListed(SimInfo{UDID: udidA, Name: "a", State: "Shutting Down"}, time.Now())
			waitFor(t, "the tree to thaw", func() bool { return !Paused(udidA) && f.stat(100) == "S" })
			if got := freezeFilesLeft(udidA); !slices.Contains(got, ".booted") {
				t.Fatalf("left %v, want the boot record kept while launchd_sim runs", got)
			}
			f.shutDown(udidA)
			s.UpdateListed(SimInfo{UDID: udidA, Name: "a", State: "Shutdown"}, time.Now())
			// f.stat orders the test after forget's last table read, before cleanup.
			waitFor(t, "the boot record to go", func() bool {
				return !slices.Contains(freezeFilesLeft(udidA), ".booted") && f.stat(100) == ""
			})
		})
	}
}

// A probe that finds a frozen simulator shutting down thaws it, though the
// listings after it see no edge, and each such listing retries a thaw that
// failed.
func TestProbedShutdownThawsAndListingsRetry(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	s := NewSimulator(SimInfo{UDID: udidA, Name: "a", State: "Booted"}, "")
	f.mu.Lock()
	f.deaf[sent{100, sigCont}] = true
	f.mu.Unlock()
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	if !s.applyState("Shutting Down", gen, time.Now(), 0) {
		t.Fatal("probe not applied")
	}
	waitFor(t, "a thaw attempt", func() bool { return slices.Contains(f.signalled(), sent{100, sigCont}) })
	unlock, err := lockSim(context.Background(), udidA) // waits out the attempt
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	f.mu.Lock()
	delete(f.deaf, sent{100, sigCont})
	f.mu.Unlock()
	s.UpdateListed(SimInfo{UDID: udidA, Name: "a", State: "Shutting Down"}, time.Now())
	waitFor(t, "the retry to thaw", func() bool { return !Paused(udidA) && f.stat(100) == "S" })
}

// A thaw that fails leaves the marker, so a later call tries again and the
// tree is not taken for awake.
func TestForgetKeepsTheMarkerWhenTheThawFails(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	f.mu.Lock()
	f.deaf[sent{100, sigCont}] = true
	f.mu.Unlock()
	Forget(context.Background(), udidA)
	waitFor(t, "a thaw attempt", func() bool { return slices.Contains(f.signalled(), sent{100, sigCont}) })
	unlock, err := lockSim(context.Background(), udidA) // waits out the attempt
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if !Paused(udidA) || f.stat(100) != "T" {
		t.Fatalf("paused %v, root %q after a failed thaw", Paused(udidA), f.stat(100))
	}
}

func TestForgetChangesNothingWithoutAProcessTable(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	deviceDirAt(t, false)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	f.shutDown(udidA)
	psTable = func(context.Context) ([]proc, error) { return nil, errors.New("ps failed") }
	want := freezeFilesLeft(udidA)
	Forget(context.Background(), udidA)
	ForgetDeleted(context.Background(), udidA, time.Now())
	if got := freezeFilesLeft(udidA); !slices.Equal(got, want) {
		t.Fatalf("left %v, want %v", got, want)
	}
}

func TestForgetDeletedClearsUseStamps(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	deviceDirAt(t, false)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	setAwake(udidA)
	f.shutDown(udidA)
	ForgetDeleted(context.Background(), udidA, time.Now().Add(time.Second))
	if got := freezeFilesLeft(udidA); len(got) != 0 {
		t.Fatalf("left %v after the simulator was deleted", got)
	}
}

// One listing can miss a simulator that still exists. Its use stamps stay,
// so the next boot does not start out idle and freeze at once.
func TestForgetDeletedOnAMissedListingKeepsUse(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	deviceDirAt(t, true)
	readyToFreeze(t, udidA, 100)
	setAwake(udidA)
	f.shutDown(udidA)
	ForgetDeleted(context.Background(), udidA, time.Now().Add(time.Second))
	if got := freezeFilesLeft(udidA); !slices.Equal(got, []string{".used", ".awake"}) {
		t.Fatalf("left %v, want .used and .awake", got)
	}
}

// A use stamped after the listing began came from a simulator that exists.
func TestForgetDeletedKeepsStampsNewerThanTheListing(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	deviceDirAt(t, false)
	readyToFreeze(t, udidA, 100)
	f.shutDown(udidA)
	listedAt := time.Now().Add(-time.Second)
	stampUsed(udidA)
	setAwake(udidA)
	ForgetDeleted(context.Background(), udidA, listedAt)
	if got := freezeFilesLeft(udidA); !slices.Equal(got, []string{".used", ".awake"}) {
		t.Fatalf("left %v, want .used and .awake", got)
	}
}

// recordBoot takes the lock, so a forget that saw no launchd_sim cannot
// remove the record of a boot that finished while it ran.
func TestRecordBootWaitsForTheLock(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	os.Remove(freezeFile(udidA, ".booted"))
	unlock, err := lockSim(context.Background(), udidA)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { recordBoot(context.Background(), udidA, true, 100); close(done) }()
	time.Sleep(50 * time.Millisecond)
	if _, ok := readBootRecord(udidA); ok {
		unlock()
		t.Fatal("recordBoot wrote under another holder's lock")
	}
	unlock()
	<-done
	if r, ok := readBootRecord(udidA); !ok || r.Root != 100 || !r.Slim {
		t.Fatalf("boot record = %+v, %v", r, ok)
	}
}

func TestViewerApp(t *testing.T) {
	for cmd, want := range map[string]string{
		"/Applications/Xcode.app/Contents/Developer/Applications/Simulator.app/Contents/MacOS/Simulator": "simulator-app",
		"/Applications/Xcode.app/Contents/Applications/DeviceHub.app/Contents/MacOS/DeviceHub":           "device-hub",
		"/Applications/Other.app/Contents/MacOS/Other":                                                   "",
	} {
		if got := viewerApp(append(twoSims(), proc{400, 1, "S", cmd})); got != want {
			t.Errorf("viewerApp(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestParsePS(t *testing.T) {
	got := parsePS("  100     1 Ss   launchd_sim /a b/Devices/X/data/var/run/launchd_bootstrap.plist\n 7 1 T+ /bin/sleep 10\nbad line\n")
	want := []proc{
		{100, 1, "Ss", "launchd_sim /a b/Devices/X/data/var/run/launchd_bootstrap.plist"},
		{7, 1, "T+", "/bin/sleep 10"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parsePS = %#v", got)
	}
	if !want[1].stopped() || want[0].stopped() {
		t.Fatal("stopped() reads the wrong letter")
	}
}

func TestSimctlNaming(t *testing.T) {
	for cmd, want := range map[string]bool{
		"/Applications/Xcode.app/Contents/Developer/usr/bin/simctl spawn " + udidA + " ls": true,
		"xcrun simctl bootstatus " + udidA:                                                 true,
		"xcrun simctl bootstatus " + udidB:                                                 false,
		"/usr/bin/grep simctl":                                                             false,
		"/bin/echo " + udidA:                                                               false,
		"/tmp/notsimctl spawn " + udidA + " ls":                                            false,
	} {
		if got := simctlNaming(cmd, udidA); got != want {
			t.Errorf("simctlNaming(%q) = %v, want %v", cmd, got, want)
		}
	}
}

// A stamp is published only once its touch lands, so a failed write is
// retried by the next use rather than skipped for a second.
func TestFailedStampIsRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the mode")
	}
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	os.Remove(freezeFile(udidA, ".used"))
	dir := freezeDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	stampUsed(udidA)
	os.Chmod(dir, 0o700)
	stampUsed(udidA)
	if _, err := os.Stat(freezeFile(udidA, ".used")); err != nil {
		t.Fatalf("the use after a failed stamp wrote nothing: %v", err)
	}
}

// Ending a hold stamps within the one-a-second limit like any other use.
func TestHoldReleaseKeepsTheStampLimit(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	stampUsed(udidA)
	st, err := os.Stat(freezeFile(udidA, ".used"))
	if err != nil {
		t.Fatal(err)
	}
	holdSim(udidA)()
	if got, _ := os.Stat(freezeFile(udidA, ".used")); !got.ModTime().Equal(st.ModTime()) {
		t.Fatalf("a release right after a stamp wrote again: %v to %v", st.ModTime(), got.ModTime())
	}
}
