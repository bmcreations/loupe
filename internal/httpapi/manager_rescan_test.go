package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// waitAVDScanWaiters waits until n callers are in or waiting on an AVD scan,
// so a test knows the overlap it means to test has happened.
func waitAVDScanWaiters(t *testing.T, m *Manager, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for m.avdScanWaiters.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d callers in the AVD scan, want %d", m.avdScanWaiters.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// madeOutside registers the AVD a scan finds.
func madeOutside(m *Manager, name string) {
	m.Register(&fakeAgentTarget{id: "avd:" + name, screenW: 1, screenH: 1})
}

// Two lookups of an AVD made outside loupe at once: the second arrives while
// the first's scan runs. It waits for that scan rather than answering "no
// such target" because the throttle was stamped when the scan started.
func TestASecondAVDLookupWaitsForTheScanInFlight(t *testing.T) {
	m := NewManager(target.Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) == 1 {
			close(started)
		}
		<-release
		madeOutside(m, "made_outside")
	})
	found := make(chan bool, 2)
	lookup := func() {
		_, ok := m.Target("avd:made_outside")
		found <- ok
	}
	go lookup()
	<-started
	go lookup()
	waitAVDScanWaiters(t, m, 2)
	close(release)
	for i := 1; i <= 2; i++ {
		if ok := <-found; !ok {
			t.Fatalf("lookup %d: not found, want both lookups to find avd:made_outside", i)
		}
	}
	if n := scans.Load(); n != 1 {
		t.Fatalf("scans %d, want the two lookups to share one", n)
	}
}

// Two GET /api/targets at once share one scan too, and both report one ended.
func TestASecondAVDListingWaitsForTheScanInFlight(t *testing.T) {
	m := NewManager(target.Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) == 1 {
			close(started)
		}
		<-release
	})
	scanned := make(chan bool, 2)
	go func() { scanned <- m.RescanAVDsForList() }()
	<-started
	go func() { scanned <- m.RescanAVDsForList() }()
	waitAVDScanWaiters(t, m, 2)
	close(release)
	for i := 1; i <= 2; i++ {
		if !<-scanned {
			t.Fatalf("listing %d: no scan ended, want it to have waited for the one in flight", i)
		}
	}
	if n := scans.Load(); n != 1 {
		t.Fatalf("scans %d, want the two listings to share one", n)
	}
}

// The picker polls the list every 5s. A listing's scan must not use up the
// throttle of a lookup that names an AVD made after it, or boot answers 404
// for 2s of every 5.
func TestAnAVDListingScanLeavesALookupItsOwn(t *testing.T) {
	m := NewManager(target.Options{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) > 1 {
			madeOutside(m, "later")
		}
	})
	if !m.RescanAVDsForList() || scans.Load() != 1 {
		t.Fatalf("listing: scans %d, want one scan", scans.Load())
	}
	if _, ok := m.Target("avd:later"); !ok || scans.Load() != 2 {
		t.Fatalf("lookup after a listing: found %v scans %d, want found after its own scan", ok, scans.Load())
	}
}

// A listing and a lookup never scan at once: a listing during a lookup's scan
// waits for it, then takes its own turn.
func TestOneAVDScanRunsAtATime(t *testing.T) {
	m := NewManager(target.Options{})
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var running, most, scans atomic.Int32
	m.SetAVDRescan(func() {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			if old := most.Load(); n <= old || most.CompareAndSwap(old, n) {
				break
			}
		}
		scans.Add(1)
		started <- struct{}{}
		<-release
	})
	lookedUp, listed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(lookedUp)
		m.Target("avd:new")
	}()
	<-started
	go func() {
		defer close(listed)
		m.RescanAVDsForList()
	}()
	waitAVDScanWaiters(t, m, 2)
	if n := most.Load(); n != 1 {
		t.Fatalf("%d scans ran at once, want 1", n)
	}
	close(release)
	<-lookedUp
	<-listed
	if n := scans.Load(); n != 2 {
		t.Fatalf("scans %d, want the listing to take its own turn after the lookup's", n)
	}
	if n := most.Load(); n != 1 {
		t.Fatalf("%d scans ran at once, want 1", n)
	}
}

// A lookup that arrives during the picker's scan waits for it, and when that
// scan read the directory before the AVD was made, takes its own turn rather
// than answering 404.
func TestAnAVDLookupDuringAListingTakesItsOwnTurn(t *testing.T) {
	m := NewManager(target.Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) == 1 {
			close(started)
			<-release
			return
		}
		madeOutside(m, "later")
	})
	listed := make(chan struct{})
	go func() {
		defer close(listed)
		m.RescanAVDsForList()
	}()
	<-started
	found := make(chan bool, 1)
	go func() {
		_, ok := m.Target("avd:later")
		found <- ok
	}()
	waitAVDScanWaiters(t, m, 2)
	close(release)
	<-listed
	if ok := <-found; !ok || scans.Load() != 2 {
		t.Fatalf("lookup during a listing: found %v scans %d, want found after its own scan", ok, scans.Load())
	}
}

// A lookup that arrives during a lookup's scan waits for it, and when that
// scan read the directory before the AVD was made, takes a scan of its own
// rather than answering 404, though the scan it waited on stamped the throttle.
func TestAnAVDLookupDuringALookupScanTakesItsOwnTurn(t *testing.T) {
	m := NewManager(target.Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) == 1 {
			// The first scan has read the directory; the AVD is made
			// after, so only a later scan finds it.
			close(started)
			<-release
			return
		}
		madeOutside(m, "later")
	})
	first := make(chan bool, 1)
	go func() {
		_, ok := m.Target("avd:later")
		first <- ok
	}()
	<-started
	second := make(chan bool, 1)
	go func() {
		_, ok := m.Target("avd:later")
		second <- ok
	}()
	waitAVDScanWaiters(t, m, 2)
	close(release)
	// The first lookup's own scan found nothing and it returns, as a lookup
	// that ran a scan does. The second waited on that scan and must scan again.
	<-first
	if ok := <-second; !ok || scans.Load() != 2 {
		t.Fatalf("lookup during a lookup's scan: found %v scans %d, want found after its own scan", ok, scans.Load())
	}
}

// A scan that panics still clears itself, so later lookups are not left
// waiting on a scan that will never end.
func TestAnAVDScanThatPanicsDoesNotWedgeLaterLookups(t *testing.T) {
	m := NewManager(target.Options{})
	var scans atomic.Int32
	m.SetAVDRescan(func() {
		if scans.Add(1) == 1 {
			panic("scan failed")
		}
		madeOutside(m, "after")
	})
	func() {
		defer func() { _ = recover() }()
		m.RescanAVDsForList()
	}()
	done := make(chan bool, 1)
	go func() {
		_, ok := m.Target("avd:after")
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("lookup after a panicked scan: not found, want its own scan to find it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lookup after a panicked scan never returned")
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

// Even a successful empty listing is a snapshot. Once it ages, the next
// poll starts a refresh, but neither it nor a second poll waits on simctl.
func TestTargetsRefreshesSimulatorsWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(target.Options{})
		m.SyncSimulators(nil, "")
		s := &Server{mgr: m}
		release := make(chan struct{})
		defer close(release)
		var scans atomic.Int32
		m.SetSimulatorRescan(func() {
			scans.Add(1)
			<-release
		})
		poll := func(want int32) {
			t.Helper()
			start := time.Now()
			if code := do(s, http.MethodGet, "/api/targets", "").Code; code != http.StatusOK {
				t.Fatalf("GET /api/targets = %d", code)
			}
			synctest.Wait()
			if elapsed := time.Since(start); elapsed != 0 || scans.Load() != want {
				t.Errorf("waited %v, scans %d, want no wait and %d scans", elapsed, scans.Load(), want)
			}
		}
		poll(0)
		time.Sleep(simRescanEvery)
		poll(1)
		poll(1)
	})
}

// `simctl create` then `targets` shows the new simulator (#195), and `simctl
// delete` drops it, before the 5s poll. The next request waits on nothing.
func TestTargetsWaitsWhenTheSimulatorSetChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const simctl = 250 * time.Millisecond
		m := NewManager(target.Options{})
		m.SyncSimulators(nil, "")
		var sims []ios.SimInfo
		changedAt := time.Now()
		m.SetSimulatorSetChanged(func() time.Time { return changedAt })
		m.SetSimulatorRescan(func() {
			at := time.Now()
			time.Sleep(simctl)
			m.SyncSimulatorsAt(at, sims, "simcap")
		})
		s := &Server{mgr: m}
		check := func(listed bool, wait time.Duration) {
			t.Helper()
			start := time.Now()
			_, ok := targetRow(t, s, "sim:NEW")
			if took := time.Since(start); ok != listed || took != wait {
				t.Errorf("listed %v after %v, want %v after %v", ok, took, listed, wait)
			}
		}
		check(false, 0)
		time.Sleep(time.Second)
		sims, changedAt = []ios.SimInfo{{UDID: "NEW", Name: "New", OSVersion: "27.0", State: "Shutdown"}}, time.Now()
		time.Sleep(time.Millisecond)
		check(true, simctl)
		check(true, 0)
		time.Sleep(simRescanEvery)
		sims, changedAt = nil, time.Now()
		time.Sleep(time.Millisecond)
		check(false, simctl)
		check(false, 0)
	})
}

// When startup failed to list any simulators, wait for the first snapshot.
func TestTargetsWaitsForTheFirstSimulatorListing(t *testing.T) {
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
	waitSimScanWaiters(t, m, 2)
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

// listsSim reports whether GET /api/targets lists id. Unlike targetRow it
// may run off the test goroutine.
func listsSim(s *Server, id string) bool {
	var list []TargetInfo
	if json.Unmarshal(do(s, http.MethodGet, "/api/targets", "").Body.Bytes(), &list) != nil {
		return false
	}
	for _, ti := range list {
		if ti.ID == id {
			return true
		}
	}
	return false
}

// Two GET /api/targets at once: the second arrives while the first's listing
// runs. It waits for that listing, within simListRescanWait, rather than
// answering without the simulator because the throttle was stamped.
func TestASecondListingWaitsForTheListingInFlight(t *testing.T) {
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
	s := &Server{mgr: m}
	found := make(chan bool, 2)
	go func() { found <- listsSim(s, "sim:NEW") }()
	<-started
	go func() { found <- listsSim(s, "sim:NEW") }()
	waitSimScanWaiters(t, m, 2)
	close(release)
	for i := 0; i < 2; i++ {
		if !<-found {
			t.Fatalf("listing %d: sim:NEW missing, want both listings to show it", i+1)
		}
	}
	if n := scans.Load(); n != 1 {
		t.Fatalf("scans %d, want the two listings to share one", n)
	}
}

// A listing and a lookup never run simctl at once: GET /api/targets during a
// lookup's listing waits for it, then takes its own turn.
func TestOneSimctlListingRunsAtATime(t *testing.T) {
	m := NewManager(target.Options{})
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var running, most, scans atomic.Int32
	m.SetSimulatorRescan(func() {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			if old := most.Load(); n <= old || most.CompareAndSwap(old, n) {
				break
			}
		}
		scans.Add(1)
		started <- struct{}{}
		<-release
	})
	s := &Server{mgr: m}
	lookedUp := make(chan struct{})
	go func() {
		defer close(lookedUp)
		m.Target("sim:NEW")
	}()
	<-started
	listed := make(chan struct{})
	go func() {
		defer close(listed)
		listsSim(s, "sim:NEW")
	}()
	waitSimScanWaiters(t, m, 2)
	if n := most.Load(); n != 1 {
		t.Fatalf("%d simctl listings ran at once, want 1", n)
	}
	close(release)
	<-lookedUp
	<-listed
	if n := scans.Load(); n != 2 {
		t.Fatalf("scans %d, want the listing to take its own turn after the lookup's", n)
	}
	if n := most.Load(); n != 1 {
		t.Fatalf("%d simctl listings ran at once, want 1", n)
	}
}

// A lookup that arrives during the picker's listing waits for it, and when
// that listing began before the simulator was made, takes its own turn
// rather than answering 404.
func TestALookupDuringAListingTakesItsOwnTurn(t *testing.T) {
	m := NewManager(target.Options{})
	started := make(chan struct{})
	release := make(chan struct{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() {
		sims := []ios.SimInfo{{UDID: "OLD", Name: "Old", OSVersion: "27.0", State: "Shutdown"}}
		if scans.Add(1) == 1 {
			close(started)
			<-release
		} else {
			sims = append(sims, ios.SimInfo{UDID: "LATER", Name: "Later", OSVersion: "27.0", State: "Shutdown"})
		}
		m.SyncSimulatorsAt(time.Now(), sims, "simcap")
	})
	s := &Server{mgr: m}
	listed := make(chan struct{})
	go func() {
		defer close(listed)
		listsSim(s, "sim:OLD")
	}()
	<-started
	found := make(chan bool, 1)
	go func() {
		_, ok := m.Target("sim:LATER")
		found <- ok
	}()
	waitSimScanWaiters(t, m, 2)
	close(release)
	<-listed
	if ok := <-found; !ok || scans.Load() != 2 {
		t.Fatalf("lookup during a listing: found %v scans %d, want found after its own scan", ok, scans.Load())
	}
}

// waitSimScanWaiters waits until n callers are waiting on a simctl listing,
// so a test knows the overlap it means to test has happened.
func waitSimScanWaiters(t *testing.T, m *Manager, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for m.simScanWaiters.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d callers waiting on the simctl listing, want %d", m.simScanWaiters.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// A lookup that arrives during the picker's listing waits for it and then
// takes its own turn, and both waits together stay inside simLookupWait, so
// a peer's 5s request timeout is not spent on simctl. Here the listing ends
// two thirds of the way through and the lookup's own turn hangs. The
// listing left behind runs to its end.
func TestALookupWaitsOnSimctlAtMostSimLookupWait(t *testing.T) {
	m := NewManager(target.Options{})
	started := make(chan struct{}, 2)
	first, hung := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() {
		if scans.Add(1) == 1 {
			started <- struct{}{}
			<-first
			return
		}
		started <- struct{}{}
		<-hung
	})
	s := &Server{mgr: m}
	go listsSim(s, "sim:NEW")
	<-started
	found := make(chan bool, 1)
	start := time.Now()
	go func() {
		_, ok := m.Target("sim:NEW")
		found <- ok
	}()
	waitSimScanWaiters(t, m, 2)
	time.AfterFunc(simLookupWait*2/3, func() { close(first) })
	select {
	case ok := <-found:
		if ok {
			t.Fatal("found sim:NEW, want a miss: no listing has it")
		}
		if took := time.Since(start); took > simLookupWait+500*time.Millisecond {
			t.Fatalf("lookup took %v, want at most about %v", took, simLookupWait)
		}
	case <-time.After(simLookupWait + 3*time.Second):
		close(hung)
		t.Fatalf("lookup still waiting after %v, want it to give up at %v", time.Since(start), simLookupWait)
	}
	if n := scans.Load(); n != 2 {
		t.Fatalf("scans %d, want the lookup to have taken its own turn", n)
	}
	close(hung)
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		running := m.simScanDone != nil
		m.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the hung listing never cleared after simctl returned")
		}
		time.Sleep(time.Millisecond)
	}
}

// A request that goes away stops its lookup's wait on simctl at once rather
// than holding the handler for simLookupWait.
func TestALookupStopsWaitingWhenItsRequestEnds(t *testing.T) {
	m := NewManager(target.Options{})
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	m.SetSimulatorRescan(func() {
		close(started)
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	found := make(chan bool, 1)
	go func() {
		_, ok := m.TargetContext(ctx, "sim:NEW")
		found <- ok
	}()
	<-started
	waitSimScanWaiters(t, m, 1)
	start := time.Now()
	cancel()
	select {
	case ok := <-found:
		if ok {
			t.Fatal("found sim:NEW, want a miss")
		}
		if took := time.Since(start); took > simLookupWait/2 {
			t.Fatalf("lookup took %v after its request ended, want it to stop at once", took)
		}
	case <-time.After(simLookupWait + 3*time.Second):
		t.Fatal("lookup still waiting after its request ended")
	}
}
