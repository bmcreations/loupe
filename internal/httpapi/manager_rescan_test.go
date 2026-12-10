package httpapi

import (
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
