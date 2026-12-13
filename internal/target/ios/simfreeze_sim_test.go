package ios

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// simAnswers stands in for simctl: the hub flag reads as hub, a listing
// says udid is Booted, and every call is kept.
type simAnswers struct {
	mu    sync.Mutex
	calls []string
	hub   string
	// onCall runs on every call before it answers.
	onCall func(args []string)
}

func answerSimctl(t *testing.T, udid, hub string) *simAnswers {
	t.Helper()
	a := &simAnswers{hub: hub}
	simctl = func(_ context.Context, args ...string) ([]byte, error) {
		a.mu.Lock()
		a.calls = append(a.calls, strings.Join(args, " "))
		on := a.onCall
		hub := a.hub
		a.mu.Unlock()
		if on != nil {
			on(args)
		}
		switch {
		case len(args) > 0 && args[0] == "list":
			return []byte(`{"devices":{"r":[{"udid":"` + udid + `","state":"Booted"}]}}`), nil
		case len(args) > 2 && args[0] == "spawn" && args[2] == "notifyutil":
			return []byte(hubFlag + " " + hub + "\n"), nil
		}
		return nil, nil
	}
	return a
}

func (a *simAnswers) called(prefix string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func bootedSimulator(udid string) *Simulator {
	s := NewSimulator(SimInfo{UDID: udid, Name: "freeze", State: "Booted"}, "")
	s.booted.Store(true)
	return s
}

func usedAt(t *testing.T, udid string) time.Time {
	t.Helper()
	st, err := os.Stat(freezeFile(udid, ".used"))
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestFreezeSkipsWhileABootRuns(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	s := bootedSimulator(udidA)

	s.boot.begin()
	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze while a boot was in flight")
	}
	s.boot.end()
	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze after a boot whose wait has not finished")
	}
	if len(f.signalled()) != 0 {
		t.Fatalf("signals sent: %v", f.signalled())
	}
	s.boot.finish()
	if froze, err := s.FreezeIfIdle(context.Background(), time.Minute, nil); !froze || err != nil {
		t.Fatalf("FreezeIfIdle after the boot = %v, %v", froze, err)
	}
}

func TestHubReadNeitherWakesNorStamps(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "1")
	readyToFreeze(t, udidA, 100)
	before := usedAt(t, udidA)
	s := bootedSimulator(udidA)

	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze while Device Hub held the simulator")
	}
	a.mu.Lock()
	a.hub = "0"
	a.mu.Unlock()
	if froze, err := s.FreezeIfIdle(context.Background(), time.Minute, nil); !froze || err != nil {
		t.Fatalf("FreezeIfIdle with the hub free = %v, %v", froze, err)
	}
	if n := a.called("spawn " + udidA + " notifyutil -g " + hubFlag); n != 2 {
		t.Errorf("hub reads = %d, want 2", n)
	}
	if got := usedAt(t, udidA); !got.Equal(before) {
		t.Errorf("hub reads stamped a use: .used moved from %v to %v", before, got)
	}
}

// simcap's CoreDevice route starts dtuhidd inside the simulator, which raises
// the hub flag for the rest of the boot, even after the helper exits. A flag
// raised by this server's own helper must not block a freeze.
func TestHubFlagFromOwnHelperDoesNotBlock(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "1")
	readyToFreeze(t, udidA, 100)
	s := bootedSimulator(udidA)

	s.input().viaHub.Store(false)
	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze with the hub flag set and the helper on the legacy route")
	}
	s.input().viaHub.Store(true)
	if froze, err := s.FreezeIfIdle(context.Background(), time.Minute, nil); !froze || err != nil {
		t.Fatalf("FreezeIfIdle with our helper on the CoreDevice route = %v, %v", froze, err)
	}
	if n := a.called("spawn " + udidA + " notifyutil -g " + hubFlag); n != 1 {
		t.Errorf("hub reads = %d, want 1 (none once our helper took the CoreDevice route)", n)
	}
}

func TestStopIfIdleThawsBeforeTheShutdown(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	hubBefore := a.called("spawn")

	var statAtShutdown string
	a.onCall = func(args []string) {
		if args[0] == "shutdown" {
			statAtShutdown = f.stat(100)
		}
	}
	s := bootedSimulator(udidA)
	stopped, err := s.StopIfIdle(context.Background(), time.Minute, nil)
	if !stopped || err != nil {
		t.Fatalf("StopIfIdle = %v, %v", stopped, err)
	}
	if statAtShutdown != "S" {
		t.Errorf("launchd_sim was %q when the shutdown ran, want thawed (S)", statAtShutdown)
	}
	if a.called("spawn") != hubBefore {
		t.Error("read the hub flag inside a frozen simulator")
	}
	if Paused(udidA) {
		t.Error("marker kept after the shutdown")
	}
}

// A use or a claim that lands while the idle shutdown reads Device Hub's
// flag stops the shutdown: the checks run again once it is reserved.
func TestUseDuringIdleStopChecksCancelsIt(t *testing.T) {
	for name, act := range map[string]func(claimed *atomic.Bool){
		"use":   func(*atomic.Bool) { stampUsed(udidA) },
		"claim": func(c *atomic.Bool) { c.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			newFakeProcs(t, twoSims()...)
			a := answerSimctl(t, udidA, "0")
			readyToFreeze(t, udidA, 100)
			var claimed atomic.Bool
			a.onCall = func(args []string) {
				if args[0] == "spawn" {
					act(&claimed)
				}
			}
			still := func() bool { return !claimed.Load() }
			if stopped, err := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, still); stopped || err != nil {
				t.Fatalf("StopIfIdle = %v, %v after a %s during its checks", stopped, err, name)
			}
			if n := a.called("shutdown"); n != 0 {
				t.Fatalf("shut down %d times after a %s during the checks", n, name)
			}
		})
	}
}

// A use that comes once the idle shutdown is reserved waits for it to end
// instead of running into it, and no freeze lands on the stopping simulator.
func TestUseWaitsOutAnIdleStop(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	inStop, finish := make(chan struct{}), make(chan struct{})
	a.onCall = func(args []string) {
		if args[0] == "shutdown" {
			close(inStop)
			<-finish
		}
	}
	stopped := make(chan error, 1)
	go func() {
		_, err := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, nil)
		stopped <- err
	}()
	<-inStop
	touch(freezeFile(udidA, ".used"), time.Now().Add(-time.Hour))
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Error("froze a simulator while it shut down")
	}
	woke := make(chan error, 1)
	go func() { woke <- Wake(context.Background(), udidA) }()
	select {
	case err := <-woke:
		t.Fatalf("a use ran during the idle shutdown (%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if err := <-woke; err != nil {
		t.Fatalf("the use after the shutdown: %v", err)
	}
}

func TestBootStatusOnAFrozenSimulatorStaysQuiet(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	before := usedAt(t, udidA)
	a := answerSimctl(t, udidA, "0")

	st := bootedSimulator(udidA).BootStatus(context.Background())
	if st.State != "up" || !st.Paused || st.SimState != "Booted" {
		t.Errorf("BootStatus = %+v, want up and paused", st)
	}
	if a.called("bootstatus") != 0 {
		t.Error("ran bootstatus on a frozen simulator")
	}
	if !Paused(udidA) {
		t.Error("a status read thawed the simulator")
	}
	if got := usedAt(t, udidA); !got.Equal(before) {
		t.Errorf("a status read stamped a use: %v to %v", before, got)
	}
}

func TestOutsideBootThawsEveryFrozenSimulator(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidB, 200)
	mustFreeze(t, udidB, minute)

	// Booting, not Booted: the first sign of an outside boot, and it starts
	// no camera sync to outlive the test's seams.
	s := NewSimulator(SimInfo{UDID: udidA, Name: "other", State: "Shutdown"}, "")
	s.UpdateListed(SimInfo{UDID: udidA, Name: "other", State: "Booting"}, time.Now())
	waitFor(t, "the frozen simulator to thaw", func() bool { return !Paused(udidB) })
	if f.stat(200) != "S" || f.stat(201) != "S" {
		t.Errorf("B's tree = %q %q, want running", f.stat(200), f.stat(201))
	}
}

func TestCallsThawWithThePauseOff(t *testing.T) {
	SetFreezeEnabled(false)
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidB, 200)
	mustFreeze(t, udidB, minute)
	before := usedAt(t, udidB)

	if _, err := simctlOn(context.Background(), udidB, "getenv", udidB, "HOME"); err != nil {
		t.Fatal(err)
	}
	if Paused(udidB) || f.stat(200) != "S" {
		t.Errorf("paused %v, root %q after a call with the pause off", Paused(udidB), f.stat(200))
	}
	if got := usedAt(t, udidB); !got.After(before) {
		t.Error("the call did not stamp a use")
	}
}

func TestInputHelperKeptWarmWhileFreezeManaged(t *testing.T) {
	bin, _ := fakeSimcap(t)
	old := simInputWarmCheck
	simInputWarmCheck = 10 * time.Millisecond
	t.Cleanup(func() { simInputWarmCheck = old })
	var warm atomic.Bool
	warm.Store(true)
	in := &simInput{bin: bin, udid: "u", keepWarm: warm.Load}
	defer in.close()
	if _, err := in.do(context.Background(), 0, "size"); err != nil {
		t.Fatal(err)
	}
	running := func() bool {
		in.mu.Lock()
		defer in.mu.Unlock()
		return in.proc != nil
	}

	in.idleClose()
	time.Sleep(5 * simInputWarmCheck)
	if !running() {
		t.Fatal("the idle close stopped a helper kept warm")
	}
	warm.Store(false)
	waitFor(t, "the helper to close once no longer kept warm", func() bool { return !running() })

	cold := &simInput{bin: bin, udid: "u"}
	defer cold.close()
	if _, err := cold.do(context.Background(), 0, "size"); err != nil {
		t.Fatal(err)
	}
	cold.idleClose()
	cold.mu.Lock()
	gone := cold.proc == nil
	cold.mu.Unlock()
	if !gone {
		t.Error("the idle close left a helper with no keepWarm running")
	}
}

func TestKeepWarmFollowsThePauseSetting(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	in := bootedSimulator(udidA).input()
	t.Cleanup(func() { SetFreezeEnabled(false) })

	SetFreezeEnabled(true)
	if !in.keepWarm() {
		t.Error("a slim-booted simulator with the pause on is not kept warm")
	}
	os.Remove(freezeFile(udidA, ".booted"))
	if in.keepWarm() {
		t.Error("a simulator loupe did not boot slim is kept warm")
	}
	readyToFreeze(t, udidA, 100)
	SetFreezeEnabled(false)
	if in.keepWarm() {
		t.Error("kept warm with the pause off")
	}
}

func TestLogFollowHoldsUntilClosed(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	old := simLogStart
	simLogStart = func(context.Context, string, []string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("")), nil
	}
	t.Cleanup(func() { simLogStart = old })
	readyToFreeze(t, udidA, 100)
	before := usedAt(t, udidA)

	lc, err := bootedSimulator(udidA).Logcat(context.Background(), target.LogcatQuery{Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := freezeOf(udidA).holds.Load(); n != 1 {
		t.Fatalf("holds while following = %d, want 1", n)
	}
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
		t.Fatal("froze during a log follow")
	}
	lc.Close()
	if n := freezeOf(udidA).holds.Load(); n != 0 {
		t.Errorf("holds after close = %d, want 0", n)
	}
	if !usedAt(t, udidA).After(before) {
		t.Error("closing the follow did not stamp a use")
	}
}

// A flag read that fails says nothing about Device Hub, so it blocks.
func TestHubReadErrorBlocksFreeze(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	simctl = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 2 && args[0] == "spawn" && args[2] == "notifyutil" {
			return []byte("launchd failed"), errors.New("exit status 1")
		}
		return nil, nil
	}
	if froze, _ := bootedSimulator(udidA).FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze when the hub flag could not be read")
	}
	if len(f.signalled()) != 0 {
		t.Fatalf("signals sent: %v", f.signalled())
	}
}

// Once our helper took the CoreDevice route the flag is not read, so Device
// Hub's own process is what keeps a simulator it shows from freezing.
func TestDeviceHubBlocksFreezeWhenOurHelperRaisedTheFlag(t *testing.T) {
	newFakeProcs(t, append(twoSims(), proc{400, 1, "S", "/Applications/Xcode.app/Contents/Applications/DeviceHub.app/Contents/MacOS/DeviceHub"})...)
	answerSimctl(t, udidA, "1")
	readyToFreeze(t, udidA, 100)
	s := bootedSimulator(udidA)
	s.input().viaHub.Store(true)
	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze while Device Hub was open")
	}
}

// After a restart nothing says whose the raised flag is, so the simulator
// stays awake until a call through the helper learns the route. /api/ui is
// one: its tree comes from the helper.
func TestUIReadLearnsTheRouteAfterARestart(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	answerSimctl(t, udidA, "1")
	readyToFreeze(t, udidA, 100)
	bin, _ := fakeSimcapRoute(t, "hub")
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"}, bin)
	s.booted.Store(true)
	defer s.input().close()

	if froze, _ := s.FreezeIfIdle(context.Background(), time.Minute, nil); froze {
		t.Fatal("froze on a raised flag no helper of ours has explained")
	}
	if _, err := s.dumpTree(context.Background(), 1206, 2622); err != nil {
		t.Fatal(err)
	}
	if !s.input().viaHub.Load() {
		t.Fatal("the ui read did not record the CoreDevice route")
	}
	touch(freezeFile(udidA, ".used"), time.Now().Add(-time.Hour))
	if froze, err := s.FreezeIfIdle(context.Background(), time.Minute, nil); !froze || err != nil {
		t.Fatalf("FreezeIfIdle after the ui read = %v, %v", froze, err)
	}
}

func TestInvalidateForgetsTheRoute(t *testing.T) {
	in := &simInput{}
	in.viaHub.Store(true)
	in.invalidate()
	if in.viaHub.Load() {
		t.Fatal("a route from a stale helper survived invalidate")
	}
}

// The idle pass reads the route its helper last took and never starts one.
func TestIdlePassStartsNoHelper(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	bin, logPath := fakeSimcapRoute(t, "hub")
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"}, bin)
	s.booted.Store(true)
	if froze, err := s.FreezeIfIdle(context.Background(), time.Minute, nil); !froze || err != nil {
		t.Fatalf("FreezeIfIdle = %v, %v", froze, err)
	}
	if stopped, err := s.StopIfIdle(context.Background(), time.Minute, nil); !stopped || err != nil {
		t.Fatalf("StopIfIdle = %v, %v", stopped, err)
	}
	in := s.input()
	in.mu.Lock()
	started := in.proc != nil || in.gone != nil
	in.mu.Unlock()
	if _, err := os.Stat(logPath); started || err == nil {
		t.Fatal("the idle pass started the input helper")
	}
}

func TestDropClosesAWarmHelper(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	SetFreezeEnabled(true)
	t.Cleanup(func() { SetFreezeEnabled(false) })
	bin, _ := fakeSimcap(t)
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"}, bin)
	s.booted.Store(true)
	in := s.input()
	if _, err := in.do(context.Background(), 0, "size"); err != nil {
		t.Fatal(err)
	}
	if !in.keepWarm() {
		t.Fatal("not kept warm; the test proves nothing")
	}
	s.Drop()
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.proc != nil {
		t.Fatal("Drop left the helper running")
	}
}

// The pause setting changes from the settings handler while helper timers
// ask keepWarm on their own goroutines. Run under -race.
func TestPauseSettingRacesTheWarmCheck(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	t.Cleanup(func() { SetFreezeEnabled(false) })
	old := simInputWarmCheck
	simInputWarmCheck = time.Millisecond
	t.Cleanup(func() { simInputWarmCheck = old })
	bin, _ := fakeSimcap(t)
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"}, bin)
	in := s.input()
	defer in.close()
	SetFreezeEnabled(true)
	if _, err := in.do(context.Background(), 0, "size"); err != nil {
		t.Fatal(err)
	}
	in.idleClose()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				SetFreezeEnabled(i%2 == 0)
				_ = freezeManaged(udidA)
			}
		}()
	}
	wg.Wait()
	SetFreezeEnabled(false)
	waitFor(t, "the helper to close with the pause off", func() bool {
		in.mu.Lock()
		defer in.mu.Unlock()
		return in.proc == nil
	})
}

// bootSim is a Shutdown simulator whose simctl is the fake boot, listing it.
func bootSim(t *testing.T, udid string, states ...string) (*Simulator, *fakeBoot) {
	t.Helper()
	f := installFakeBoot(t, states...)
	f.listOut = func(state string) string {
		return `{"devices":{"r":[{"udid":"` + udid + `","state":"` + state + `"}]}}`
	}
	s := NewSimulator(SimInfo{UDID: udid, Name: "freeze", State: "Shutdown"}, "")
	return s, f
}

// The slim preference alone proves nothing: a boot that did not come up
// with its slim labels disabled is recorded as a full boot.
func TestBootRecordsSlimOnlyWhenTheBootConfirmsIt(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	os.Remove(freezeFile(udidA, ".booted"))
	s, _ := bootSim(t, udidA, "Shutdown")
	s.SetBootHooks(func() bool { return true }, nil)

	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, ok := readBootRecord(udidA)
	if !ok || r.Root != 100 {
		t.Fatalf("boot record %+v, %v; want loupe's boot of root 100", r, ok)
	}
	if r.Slim {
		t.Fatal("recorded slim with no slim label confirmed")
	}
}

// A Boot that waits out an earlier Boot's timed-out bootstatus still records
// the boot as loupe's own.
func TestBootRecordSurvivesATimedOutWait(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	os.Remove(freezeFile(udidA, ".booted"))
	s, f := bootSim(t, udidA, "Shutdown", "Booting")
	h := holdBootstatus(f)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Boot(ctx); err == nil {
		t.Fatal("Boot with a held bootstatus returned no error")
	}
	f.setStates("Booting")
	h.let()
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := readBootRecord(udidA); !ok {
		t.Fatal("the boot loupe started has no boot record after the retry")
	}
}

// The use is stamped before the probe, so another server's freeze during it
// sees a fresh use rather than finding the simulator idle.
func TestBootStampsAUseBeforeTheProbe(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	s, f := bootSim(t, udidA, "Booted")
	s.Update(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"})
	var fresh, probed atomic.Bool
	f.hook = func(verb string) {
		if verb == "list" && !probed.Swap(true) {
			fresh.Store(freshFile(freezeFile(udidA, ".used"), time.Minute, time.Now()))
		}
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !fresh.Load() {
		t.Fatal("the probe ran with no use stamped")
	}
}

// No freeze lands while a boot runs anywhere on the Mac: the boot's thaw-all
// has already passed, and a simulator stopped now stalls the boot.
func TestNoFreezeDuringABoot(t *testing.T) {
	procs := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	s, f := bootSim(t, udidB, "Shutdown")
	var froze atomic.Bool
	var tried atomic.Int32
	// Only the boot's own wait: the fake simctl is shared, so a bootstatus
	// from anything else must not freeze A behind the check below.
	f.ctxHook = func(_ context.Context, args []string) error {
		if strings.Join(args, " ") == "bootstatus "+udidB+" -b" {
			tried.Add(1)
			ok, _ := freezeIfIdle(context.Background(), udidA, minute)
			froze.Store(ok)
		}
		return nil
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Without this the test passes when the boot never reached its wait.
	if n := tried.Load(); n != 1 {
		t.Fatalf("freeze tried %d times during the boot's bootstatus -b, want 1 (simctl calls %q)", n, f.all())
	}
	if froze.Load() || Paused(udidA) || len(procs.signalled()) != 0 {
		t.Fatalf("froze %v, marker %v, signals %v during a boot", froze.Load(), Paused(udidA), procs.signalled())
	}
	if froze, err := freezeIfIdle(context.Background(), udidA, minute); !froze || err != nil {
		unboots, bootsFree := tryFreezeBoots()
		if bootsFree {
			unboots()
		}
		now := time.Now()
		t.Fatalf("freeze after the boot = %v, %v (paused %v, holds %d, used fresh %v, awake fresh %v, stopping %v, boots free %v, simctl calls %q)",
			froze, err, Paused(udidA), freezeOf(udidA).holds.Load(), freshFile(freezeFile(udidA, ".used"), time.Minute, now),
			freshFile(freezeFile(udidA, ".awake"), time.Minute, now), stopping(udidA), bootsFree, f.all())
	}
}

// A frozen simulator that will not thaw fails the boot before simctl boot,
// which would stall beside it.
func TestBootFailsWhenAFrozenSimulatorStaysStopped(t *testing.T) {
	procs := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	procs.deaf[sent{100, sigCont}] = true
	s, f := bootSim(t, udidB, "Shutdown")
	if err := s.Boot(t.Context()); err == nil {
		t.Fatal("Boot went ahead beside a simulator that stayed frozen")
	}
	if n := f.count("boot"); n != 0 {
		t.Fatalf("simctl boot ran %d times beside a frozen simulator", n)
	}
}

// A status read holds the simulator's lock from the marker check through
// bootstatus, so another server cannot freeze it in between and leave
// bootstatus hanging on a stopped tree.
func TestBootStatusHoldsOffAFreezeOnAnotherServer(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	a := answerSimctl(t, udidA, "0")
	var froze atomic.Bool
	a.onCall = func(args []string) {
		if args[0] != "bootstatus" {
			return
		}
		// Another server sees none of this one's holds.
		f := freezeOf(udidA)
		held := f.holds.Swap(0)
		defer f.holds.Add(held)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		ok, _ := freezeIfIdle(ctx, udidA, minute)
		froze.Store(ok)
	}
	st := bootedSimulator(udidA).BootStatus(context.Background())
	if froze.Load() || Paused(udidA) {
		t.Fatalf("froze during the status read (status %+v)", st)
	}
	if st.State != "up" {
		t.Errorf("BootStatus = %+v, want up", st)
	}
}
