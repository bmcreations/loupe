package ios

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// captureTrace collects the freeze trace records written until the test ends.
func captureTrace(t *testing.T) func() []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var recs []map[string]any
	old := freezeTrace.Load()
	tr := func(r map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		recs = append(recs, r)
	}
	freezeTrace.Store(&tr)
	t.Cleanup(func() { freezeTrace.Store(old) })
	return func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), recs...)
	}
}

func setListingWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := listingWait
	listingWait = d
	t.Cleanup(func() { listingWait = old })
}

// listingFor starts `simctl list args...` as counted, ending it after d.
func listingFor(args []string, d time.Duration) {
	end := beginListing(args)
	time.AfterFunc(d, end)
}

var allDevices = []string{"-j", "devices", "available"}

func records(recs []map[string]any, action string) []map[string]any {
	var out []map[string]any
	for _, r := range recs {
		if r["action"] == action {
			out = append(out, r)
		}
	}
	return out
}

func TestListingScope(t *testing.T) {
	for _, tc := range []struct {
		args []string
		udid string
		ok   bool
	}{
		{allDevices, "", true},
		{[]string{"-j", "devices", udidA}, udidA, true},
		{[]string{"devices"}, "", true},
		{[]string{"-j"}, "", true},
		{[]string{"-j", "devicetypes"}, "", false},
		{[]string{"-j", "runtimes"}, "", false},
	} {
		udid, ok := listingScope(tc.args)
		if udid != tc.udid || ok != tc.ok {
			t.Errorf("listingScope(%v) = %q, %v; want %q, %v", tc.args, udid, ok, tc.udid, tc.ok)
		}
	}
}

// A probe of another simulator, or a listing of device types or runtimes,
// reads nothing of this one's state and does not hold up its freeze.
func TestListingsThatDoNotCoverASimulatorDoNotBlockIt(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 50*time.Millisecond)
	trace := captureTrace(t)
	for _, args := range [][]string{{"-j", "devices", udidB}, {"-j", "devicetypes"}, {"-j", "runtimes"}} {
		end := beginListing(args)
		defer end()
	}
	mustFreeze(t, udidA, minute)
	if r := records(trace(), "freeze"); len(r) != 1 || r[0]["listingWaitMs"] != nil {
		t.Errorf("freeze records %v, want one with no wait", r)
	}
}

// The regression: a listing landing mid-pass used to skip the simulator to
// the next pass. Now the freeze waits it out.
func TestFreezeWaitsOutATransientListing(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 2*time.Second)
	trace := captureTrace(t)
	listingFor([]string{"-j", "devices", udidA}, 60*time.Millisecond)

	mustFreeze(t, udidA, minute)
	r := records(trace(), "freeze")
	if len(r) != 1 {
		t.Fatalf("freeze records %v, want one", r)
	}
	if ms, _ := r[0]["listingWaitMs"].(int64); ms < 40 || ms > 1000 {
		t.Errorf("listingWaitMs = %v, want about 60", r[0]["listingWaitMs"])
	}
	if d := records(trace(), "deferred"); len(d) != 0 {
		t.Errorf("deferred records %v, want none", d)
	}
}

// A listing that outlasts the wait leaves the simulator awake for the next
// pass, with one record of what it waited on.
func TestFreezeDefersPastAnActiveListing(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 80*time.Millisecond)
	trace := captureTrace(t)
	end := beginListing(allDevices)
	defer end()

	started := time.Now()
	froze, err := freezeIfIdle(context.Background(), udidA, minute)
	took := time.Since(started)
	if froze || err != nil {
		t.Fatalf("freezeIfIdle = %v, %v; want false, nil", froze, err)
	}
	if took < 80*time.Millisecond || took > time.Second {
		t.Errorf("gave up after %v, want about the 80ms wait", took)
	}
	if Paused(udidA) {
		t.Error("marker written during a listing")
	}
	d := records(trace(), "deferred")
	if len(d) != 1 || d[0]["for"] != "freeze" || d[0]["listings"] != 1 || d[0]["listingsOfThis"] != 0 || d[0]["error"] != nil {
		t.Errorf("deferred records %v, want one for freeze with listings 1", d)
	}
}

func TestListingWaitEndsWithItsContext(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 5*time.Second)
	trace := captureTrace(t)
	end := beginListing([]string{"-j", "devices", udidA})
	defer end()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if froze, _ := freezeIfIdle(ctx, udidA, minute); froze {
		t.Fatal("froze during a listing")
	}
	if took := time.Since(started); took > time.Second {
		t.Errorf("waited %v past a 50ms context", took)
	}
	d := records(trace(), "deferred")
	if len(d) != 1 || d[0]["error"] == nil || d[0]["listingsOfThis"] != 1 {
		t.Errorf("deferred records %v, want one naming the context's end", d)
	}
}

// A use stamped while the freeze waits, or a caller check that no longer
// holds, cancels it.
func TestAChangeDuringTheWaitCancelsTheFreeze(t *testing.T) {
	t.Run("use", func(t *testing.T) {
		newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		setListingWait(t, 2*time.Second)
		end := beginListing(allDevices)
		time.AfterFunc(40*time.Millisecond, func() {
			stampUsed(udidA)
			end()
		})
		if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze {
			t.Fatal("froze after a use during the wait")
		}
	})
	t.Run("still", func(t *testing.T) {
		newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		setListingWait(t, 2*time.Second)
		var claimed atomic.Bool
		c := minute
		c.still = func() bool { return !claimed.Load() }
		end := beginListing(allDevices)
		time.AfterFunc(40*time.Millisecond, func() {
			claimed.Store(true)
			end()
		})
		if froze, _ := freezeIfIdle(context.Background(), udidA, c); froze {
			t.Fatal("froze after the caller's check failed during the wait")
		}
		if Paused(udidA) {
			t.Error("marker left behind")
		}
	})
}

// A listing that begins between the wait and the check under the lock
// sends the freeze back to wait, within the same bound.
func TestAListingAfterTheWaitWaitsAgain(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	setListingWait(t, 2*time.Second)
	var calls atomic.Int32
	c := minute
	c.still = func() bool {
		if calls.Add(1) == 1 {
			listingFor(allDevices, 40*time.Millisecond)
		}
		return true
	}
	mustFreeze(t, udidA, c)
	if n := calls.Load(); n != 3 {
		t.Errorf("still ran %d times, want 3 (one per wait, one after the marker)", n)
	}
}

// Two idle simulators under a steady run of listings both freeze in one
// pass, the case that used to freeze one per pass.
func TestSimulatorsUnderListingsFreezeInOnePass(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	readyToFreeze(t, udidB, 200)
	setListingWait(t, 2*time.Second)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			end := beginListing(allDevices)
			time.Sleep(15 * time.Millisecond)
			end()
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	defer func() { close(stop); <-done }()

	for _, udid := range []string{udidA, udidB} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		mustFreezeCtx(t, ctx, udid)
		cancel()
	}
	if !Paused(udidA) || !Paused(udidB) {
		t.Errorf("paused A=%v B=%v, want both", Paused(udidA), Paused(udidB))
	}
}

func mustFreezeCtx(t *testing.T, ctx context.Context, udid string) {
	t.Helper()
	froze, err := freezeIfIdle(ctx, udid, minute)
	if err != nil || !froze {
		t.Fatalf("freezeIfIdle(%s) = %v, %v; want true, nil", udid, froze, err)
	}
}

// Idle shutdown waits for listings as a freeze does, and drops the
// shutdown when the caller's check fails meanwhile.
func TestStopIfIdleWaitsForListings(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		newFakeProcs(t, twoSims()...)
		a := answerSimctl(t, udidA, "0")
		readyToFreeze(t, udidA, 100)
		setListingWait(t, 2*time.Second)
		trace := captureTrace(t)
		listingFor(allDevices, 50*time.Millisecond)
		stopped, err := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, nil)
		if !stopped || err != nil {
			t.Fatalf("StopIfIdleWhile = %v, %v", stopped, err)
		}
		if a.called("shutdown") != 1 {
			t.Error("no shutdown ran")
		}
		r := records(trace(), "shutdown")
		if len(r) != 1 || r[0]["listingWaitMs"] == nil {
			t.Errorf("shutdown records %v, want one with the wait", r)
		}
	})
	t.Run("claimed during the wait", func(t *testing.T) {
		newFakeProcs(t, twoSims()...)
		a := answerSimctl(t, udidA, "0")
		readyToFreeze(t, udidA, 100)
		setListingWait(t, 2*time.Second)
		var claimed atomic.Bool
		end := beginListing(allDevices)
		time.AfterFunc(40*time.Millisecond, func() {
			claimed.Store(true)
			end()
		})
		still := func() bool { return !claimed.Load() }
		if stopped, _ := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, still); stopped {
			t.Fatal("shut down after a claim during the wait")
		}
		if a.called("shutdown") != 0 {
			t.Error("ran a shutdown")
		}
	})
	t.Run("active", func(t *testing.T) {
		newFakeProcs(t, twoSims()...)
		a := answerSimctl(t, udidA, "0")
		readyToFreeze(t, udidA, 100)
		setListingWait(t, 60*time.Millisecond)
		trace := captureTrace(t)
		end := beginListing([]string{"-j", "devices", udidA})
		defer end()
		if stopped, _ := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, nil); stopped {
			t.Fatal("shut down during a listing")
		}
		if a.called("shutdown") != 0 {
			t.Error("ran a shutdown")
		}
		if d := records(trace(), "deferred"); len(d) != 1 || d[0]["for"] != "shutdown" {
			t.Errorf("deferred records %v, want one for shutdown", d)
		}
	})
}

// A freeze that would land after the exit thaw does not run, so the server
// leaves nothing frozen behind it.
func TestNoFreezeAfterTheExitThaw(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	ThawMine(context.Background())
	if froze, _ := freezeIfIdle(context.Background(), udidA, minute); froze || Paused(udidA) {
		t.Fatal("froze after ThawMine")
	}
}
