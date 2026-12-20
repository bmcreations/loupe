package ios

import (
	"context"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

// launchctlCalls records each launchctl call made inside a simulator.
func launchctlCalls(t *testing.T) func() [][]string {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	simLaunchctl = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(args))
		return nil, nil
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// frozenWithDeferredCamera freezes udidA and has a listing's boot defer its
// camera sync, as bootedChanged does on a frozen simulator.
func frozenWithDeferredCamera(t *testing.T) (f *fakeProcs, s *Simulator, calls func() [][]string, used time.Time) {
	t.Helper()
	f = newFakeProcs(t, twoSims()...)
	calls = launchctlCalls(t)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	used = usedAt(t, udidA)
	s = NewSimulator(SimInfo{UDID: udidA, Name: "A", State: "Booted", OSVersion: "26.2", Form: "phone"}, "")
	s.syncCameraEnvSoon()
	bg.Wait()
	if c := calls(); len(c) != 0 {
		t.Fatalf("camera sync reached a frozen simulator: %v", c)
	}
	return f, s, calls, used
}

// A camera sync a listing put off runs after a thaw-all without stamping a
// use: nobody asked for the simulator, so its idle clock stands.
func TestDeferredCameraSyncAfterThawAllLeavesTheUseAlone(t *testing.T) {
	_, _, calls, used := frozenWithDeferredCamera(t)
	if n, err := ThawAll(context.Background(), "boot"); n != 1 || err != nil {
		t.Fatalf("ThawAll = %d, %v; want 1, nil", n, err)
	}
	bg.Wait()
	if len(calls()) == 0 {
		t.Fatal("the deferred camera sync did not run after the thaw")
	}
	if got := usedAt(t, udidA); !got.Equal(used) {
		t.Errorf("the deferred camera sync stamped a use: .used %s → %s", used, got)
	}
}

// Another server's thaw never runs this process's deferred work, so the
// next listing here that finds the simulator thawed runs it, still without
// stamping a use.
func TestDeferredCameraSyncRunsAfterAnotherServerThaws(t *testing.T) {
	f, s, calls, used := frozenWithDeferredCamera(t)
	// Another server thaws: the tree runs again and its marker goes.
	f.mu.Lock()
	for i := range f.procs {
		if f.procs[i].stat == "T" {
			f.procs[i].stat = "S"
		}
	}
	f.mu.Unlock()
	if err := os.Remove(freezeFile(udidA, ".frozen")); err != nil {
		t.Fatal(err)
	}
	s.UpdateListed(SimInfo{UDID: udidA, Name: "A", State: "Booted", OSVersion: "26.2", Form: "phone"}, time.Now())
	bg.Wait()
	if len(calls()) == 0 {
		t.Fatal("the deferred camera sync did not run after another server's thaw")
	}
	if got := usedAt(t, udidA); !got.Equal(used) {
		t.Errorf("the deferred camera sync stamped a use: .used %s → %s", used, got)
	}
}
