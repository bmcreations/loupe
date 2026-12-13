package ios

import (
	"context"
	"errors"
	"os"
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

func newFakeProcs(t *testing.T, procs ...proc) *fakeProcs {
	t.Helper()
	f := &fakeProcs{procs: procs, deaf: map[sent]bool{}}
	oldPS, oldSig, oldAlive := psTable, signalPID, pidAlive
	oldSimctl, oldLaunchctl := simctl, simLaunchctl
	t.Cleanup(func() {
		psTable, signalPID, pidAlive = oldPS, oldSig, oldAlive
		simctl, simLaunchctl = oldSimctl, oldLaunchctl
	})
	simctl = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	simLaunchctl = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	psTable = func(context.Context) ([]proc, error) {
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
					if sig == syscall.SIGSTOP {
						f.procs[i].stat = "T"
					} else if sig == syscall.SIGCONT {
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
	if len(got) == 0 || got[0] != (sent{100, syscall.SIGSTOP}) {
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
		if !forked && s == (sent{102, syscall.SIGSTOP}) {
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
	f.deaf[sent{103, syscall.SIGSTOP}] = true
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
	delete(f.deaf, sent{103, syscall.SIGSTOP})
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze inside the awake hold")
	}
}

func TestThawFailureKeepsMarker(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	f.deaf[sent{101, syscall.SIGCONT}] = true
	err := wakeSim(context.Background(), udidA)
	if !errors.Is(err, ErrNotThawed) {
		t.Fatalf("wake = %v, want ErrNotThawed", err)
	}
	if !Paused(udidA) {
		t.Fatal("thaw failure removed the marker")
	}
	delete(f.deaf, sent{101, syscall.SIGCONT})
	if err := wakeSim(context.Background(), udidA); err != nil || Paused(udidA) {
		t.Fatalf("second wake = %v, paused %v; want thawed", err, Paused(udidA))
	}
}

func TestMarkerWrittenBeforeFirstStop(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	seen := false
	f.onSignal = func(_ *fakeProcs, s sent) {
		if !seen && s.sig == syscall.SIGSTOP {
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
		{"stamp", func() { stampUsed(udidA, true) }},
		{"hold", func() { holdQuiet(udidA) }},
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
		"Simulator.app": {400, 1, "S", "/Applications/Xcode.app/Contents/Developer/Applications/Simulator.app/Contents/MacOS/Simulator"},
		"simctl call":   {401, 1, "S", "/Applications/Xcode.app/Contents/Developer/usr/bin/simctl spawn " + udidA + " launchctl list"},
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
	stampUsed(udidA, true)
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

	readyToFreeze(t, udidA, 100)
	quiet := holdQuiet(udidA)
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze under a quiet hold")
	}
	quiet()
	mustFreeze(t, udidA, minute) // a quiet hold leaves no stamp
}

func TestListingBlocksFreeze(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	listing.Add(1)
	froze, _ := freezeIfIdle(context.Background(), udidA, minute)
	listing.Add(-1)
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
	f := newFakeProcs(t, procs...)
	os.Remove(freezeFile(udidA, ".frozen"))
	os.Remove(freezeFile(udidB, ".frozen"))
	SweepStopped(context.Background())
	if f.stat(100) != "S" || f.stat(101) != "S" {
		t.Fatal("unmarked stopped tree left stopped")
	}
	if f.stat(201) != "T+" {
		t.Fatal("swept a stopped child under a running root")
	}
}

func TestThawAllSetsHoldNotUse(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	idleBefore, _ := IdleFor(udidA, time.Now())
	if n := ThawAll(context.Background(), "boot"); n != 1 {
		t.Fatalf("ThawAll = %d, want 1", n)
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

func TestForgetClearsState(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	Forget(context.Background(), udidA)
	if Paused(udidA) {
		t.Fatal("marker left")
	}
	if _, ok := readBootRecord(udidA); ok {
		t.Fatal("boot record left")
	}
}

func TestForgetDeletedClearsUseStamps(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	setAwake(udidA)
	ForgetDeleted(context.Background(), udidA)
	for _, ext := range []string{".frozen", ".booted", ".used", ".awake"} {
		if _, err := os.Stat(freezeFile(udidA, ext)); err == nil {
			t.Errorf("%s left after the simulator was deleted", ext)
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
