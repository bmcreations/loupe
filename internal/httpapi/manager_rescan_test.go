package httpapi

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// An AVD created outside loupe is picked up by the first lookup that names
// it, and the scan is throttled so a typo'd id does not rescan per request.
func TestTargetRescansAVDsOnAnUnknownAVDID(t *testing.T) {
	m := NewManager(target.Options{})
	scans := 0
	m.SetAVDRescan(func() {
		scans++
		if scans >= 1 {
			m.Register(&fakeAgentTarget{id: "avd:made_outside", screenW: 1, screenH: 1})
		}
	})
	if _, ok := m.Target("dev-unknown"); ok || scans != 0 {
		t.Fatalf("non-avd id: ok %v scans %d, want a plain miss with no scan", ok, scans)
	}
	if _, ok := m.Target("avd:made_outside"); !ok || scans != 1 {
		t.Fatalf("avd id: ok %v scans %d, want found after one scan", ok, scans)
	}
	if _, ok := m.Target("avd:typo"); ok || scans != 1 {
		t.Fatalf("second miss inside the throttle: ok %v scans %d, want no rescan", ok, scans)
	}
	m.mu.Lock()
	m.rescanAt = time.Now().Add(-avdRescanEvery)
	m.mu.Unlock()
	if _, ok := m.Target("avd:typo"); ok || scans != 2 {
		t.Fatalf("after the throttle: ok %v scans %d, want a second scan", ok, scans)
	}
}

// A simulator made by `simctl create` is found by the first lookup that names
// it, before the 5s poll lists it. Only a sim: id rescans, and the throttle
// keeps a typo'd id from listing simctl per request.
func TestTargetRescansSimulatorsOnAnUnknownSimID(t *testing.T) {
	m := NewManager(target.Options{})
	scans := 0
	m.SetSimulatorRescan(func() {
		scans++
		m.SyncSimulatorsAt(time.Now(), []ios.SimInfo{{UDID: "NEW", Name: "New", OSVersion: "27.0", State: "Shutdown"}}, "simcap")
	})
	for _, id := range []string{"emulator-5554", "avd:x"} {
		if _, ok := m.Target(id); ok || scans != 0 {
			t.Fatalf("%s: ok %v scans %d, want a plain miss with no simulator scan", id, ok, scans)
		}
	}
	if _, ok := m.Target("sim:NEW"); !ok || scans != 1 {
		t.Fatalf("sim id: ok %v scans %d, want found after one scan", ok, scans)
	}
	if _, ok := m.Target("sim:typo"); ok || scans != 1 {
		t.Fatalf("second miss inside the throttle: ok %v scans %d, want no rescan", ok, scans)
	}
	m.mu.Lock()
	m.simRescanAt = time.Now().Add(-simRescanEvery)
	m.mu.Unlock()
	if _, ok := m.Target("sim:typo"); ok || scans != 2 {
		t.Fatalf("after the throttle: ok %v scans %d, want a second scan", ok, scans)
	}
}

// Each prefix rescans only its own kind: a sim: miss does not read the AVD
// directory, and an avd: miss does not list simctl.
func TestAnUnknownSimIDDoesNotRescanAVDs(t *testing.T) {
	m := NewManager(target.Options{})
	avds, sims := 0, 0
	m.SetAVDRescan(func() { avds++ })
	m.SetSimulatorRescan(func() { sims++ })
	m.Target("sim:x")
	if avds != 0 || sims != 1 {
		t.Fatalf("sim:x: avd scans %d sim scans %d, want 0 and 1", avds, sims)
	}
	m.Target("avd:x")
	if avds != 1 || sims != 1 {
		t.Fatalf("avd:x: avd scans %d sim scans %d, want 1 and 1", avds, sims)
	}
}

// GET /api/targets lists simctl too, throttled, so `simctl create` then
// `targets` shows the new simulator before the 5s poll does.
func TestTargetsListsASimulatorMadeSinceThePoll(t *testing.T) {
	m := NewManager(target.Options{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() {
		scans.Add(1)
		m.SyncSimulatorsAt(time.Now(), []ios.SimInfo{{UDID: "NEW", Name: "New", OSVersion: "27.0", State: "Shutdown"}}, "simcap")
	})
	s := &Server{mgr: m}
	if _, ok := targetRow(t, s, "sim:NEW"); !ok || scans.Load() != 1 {
		t.Fatalf("first listing: found %v scans %d, want found after one scan", ok, scans.Load())
	}
	targetRow(t, s, "sim:NEW")
	if n := scans.Load(); n != 1 {
		t.Fatalf("second listing inside the throttle: scans %d, want 1", n)
	}
}

// The picker polls the list every 5s. A listing's rescan must not use up the
// throttle of a lookup that names a simulator made after it, or boot answers
// 404 for 2s of every 5.
func TestAListingRescanLeavesALookupItsOwn(t *testing.T) {
	m := NewManager(target.Options{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() {
		sims := []ios.SimInfo{{UDID: "OLD", Name: "Old", OSVersion: "27.0", State: "Shutdown"}}
		if scans.Add(1) > 1 {
			sims = append(sims, ios.SimInfo{UDID: "LATER", Name: "Later", OSVersion: "27.0", State: "Shutdown"})
		}
		m.SyncSimulatorsAt(time.Now(), sims, "simcap")
	})
	s := &Server{mgr: m}
	targetRow(t, s, "sim:OLD")
	if _, ok := m.Target("sim:LATER"); !ok || scans.Load() != 2 {
		t.Fatalf("lookup after a listing: found %v scans %d, want found after its own scan", ok, scans.Load())
	}
}

// A simctl that hangs holds GET /api/targets for at most simListRescanWait,
// not the listing's 5s timeout; the list answers with what loupe has.
func TestAHungSimctlDoesNotHoldTheTargetList(t *testing.T) {
	m := NewManager(target.Options{})
	release := make(chan struct{})
	defer close(release)
	m.SetSimulatorRescan(func() { <-release })
	s := &Server{mgr: m}
	start := time.Now()
	if code := do(s, http.MethodGet, "/api/targets", "").Code; code != http.StatusOK {
		t.Fatalf("GET /api/targets = %d", code)
	}
	if took := time.Since(start); took > simListRescanWait+time.Second {
		t.Fatalf("GET /api/targets took %v with simctl hung, want about %v", took, simListRescanWait)
	}
}

// Two lookups of a just-made simulator at once: the second arrives while the
// first's listing runs. It waits for that listing rather than answering 404
// because the throttle was stamped when the listing started.
func TestASecondLookupWaitsForTheListingInFlight(t *testing.T) {
	m := NewManager(target.Options{})
	started := make(chan struct{})
	release := make(chan struct{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() {
		if scans.Add(1) == 1 {
			close(started)
		}
		<-release
		m.SyncSimulatorsAt(time.Now(), []ios.SimInfo{{UDID: "NEW", Name: "New", OSVersion: "27.0", State: "Shutdown"}}, "simcap")
	})
	found := make(chan bool, 2)
	lookup := func() {
		_, ok := m.Target("sim:NEW")
		found <- ok
	}
	go lookup()
	<-started
	go lookup()
	time.Sleep(100 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		if ok := <-found; !ok {
			t.Fatalf("lookup %d: not found, want both lookups to find sim:NEW", i+1)
		}
	}
	if n := scans.Load(); n != 1 {
		t.Fatalf("scans %d, want the two lookups to share one listing", n)
	}
}
