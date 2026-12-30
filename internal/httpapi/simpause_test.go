package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// psCalls is the file the fake ps appends a line to on each run; while
// psFail exists, the fake ps fails.
var psCalls, psFail string

// TestMain keeps the freeze code off the real machine: its shared directory
// is a temporary one, and `ps` is a script that lists no process, so a pass
// here can never find or signal a real simulator.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "loupe-httpapi-freeze-")
	if err != nil {
		panic(err)
	}
	os.Setenv("LOUPE_SIMFREEZE_DIR", filepath.Join(dir, "simfreeze"))
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		panic(err)
	}
	psCalls, psFail = filepath.Join(dir, "ps-calls"), filepath.Join(dir, "ps-fail")
	script := "#!/bin/sh\necho ps >> \"" + psCalls + "\"\n[ -e \"" + psFail + "\" ] && exit 1\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(script), 0o755); err != nil {
		panic(err)
	}
	os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	restore := fakeAndroidProcesses()
	code := m.Run()
	restore()
	os.RemoveAll(dir)
	os.Exit(code)
}

func freezeFile(t *testing.T, udid, ext string) string {
	t.Helper()
	dir := os.Getenv("LOUPE_SIMFREEZE_DIR")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, udid+ext)
}

func bootedSim(t *testing.T, m *Manager, udid string) *ios.Simulator {
	t.Helper()
	sim := ios.NewSimulator(ios.SimInfo{UDID: udid, Name: "Test " + udid, State: "Booted", OSVersion: "27.0", Form: "phone"}, "")
	m.Register(sim)
	t.Cleanup(func() {
		for _, ext := range []string{".used", ".frozen", ".booted", ".awake", ".lock"} {
			os.Remove(freezeFile(t, udid, ext))
		}
	})
	return sim
}

// A viewer, a claim or the hands-off mark on this server restarts a
// simulator's idle clock, even with the freeze off here: another server
// that freezes reads the same clock and not this server's hands-off list.
func TestSimulatorPassStampsHoldersWithPauseOff(t *testing.T) {
	m := NewManager(target.Options{})
	watched := bootedSim(t, m, "SIM-WATCHED")
	claimed := bootedSim(t, m, "SIM-CLAIMED")
	handsOff := bootedSim(t, m, "SIM-HANDSOFF")
	idle := bootedSim(t, m, "SIM-IDLE")
	m.SetSimulatorPause(0)
	m.mu.Lock()
	m.sessions[watched.ID()] = nil
	m.mu.Unlock()
	m.SetClaimed(func(id string) bool { return id == claimed.ID() })
	m.SetHandsOff(func(id string) bool { return id == handsOff.ID() })

	// The stamp loop's own tick, which no pass waits on.
	m.stampHeldSimulators()

	now := time.Now()
	for _, sim := range []*ios.Simulator{watched, claimed, handsOff} {
		if d, ok := sim.IdleFor(now); !ok || d > time.Minute {
			t.Errorf("%s: idle %v ok=%v, want just stamped", sim.ID(), d, ok)
		}
	}
	if d, ok := idle.IdleFor(now); ok {
		t.Errorf("%s: stamped (idle %v) with nothing holding it", idle.ID(), d)
	}
}

// The listing reads the marker file and nothing else: a frozen simulator
// answers no simctl call, and the process table is not needed for a row.
func TestTargetsReportsAFrozenSimulatorWithoutAsking(t *testing.T) {
	m := NewManager(target.Options{})
	frozen := bootedSim(t, m, "SIM-FROZEN")
	awake := bootedSim(t, m, "SIM-AWAKE")
	if err := os.WriteFile(freezeFile(t, "SIM-FROZEN", ".frozen"), []byte(`{"root":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(psCalls)

	start := time.Now()
	rows := m.Targets(context.Background())
	if took := time.Since(start); took > time.Second {
		t.Errorf("listing took %v", took)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.ID] = r.Paused
	}
	if !got[frozen.ID()] || got[awake.ID()] {
		t.Errorf("paused %v, want only %s", got, frozen.ID())
	}
	if _, err := os.Stat(psCalls); err == nil {
		t.Error("listing read the process table")
	}
	if _, err := os.Stat(freezeFile(t, "SIM-FROZEN", ".frozen")); err != nil {
		t.Errorf("listing thawed the simulator: %v", err)
	}
}

// Taking a claim thaws a frozen simulator, as it resumes a paused emulator,
// so the holder's first call does not pay for the thaw.
func TestAClaimThawsAFrozenSimulator(t *testing.T) {
	m := NewManager(target.Options{})
	sim := bootedSim(t, m, "SIM-CLAIM")
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	marker := freezeFile(t, "SIM-CLAIM", ".frozen")
	if err := os.WriteFile(marker, []byte(`{"root":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := claimReq(s, http.MethodPost, "target="+sim.ID(), "", map[string]string{HeaderAgent: "claude", HeaderSession: "s1"})
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("marker still there after the claim: %v", err)
	}
	if d, ok := sim.IdleFor(time.Now()); !ok || d > time.Minute {
		t.Errorf("idle %v ok=%v after the claim, want just stamped", d, ok)
	}
}

// A claim on a simulator that will not thaw answers 502, and a claim the
// call made goes with it, so nothing holds a device that cannot answer. A
// renewal keeps the claim the caller already had.
func TestAClaimThatCannotThawAnswers502(t *testing.T) {
	m := NewManager(target.Options{})
	sim := bootedSim(t, m, "SIM-STUCK")
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	hdr := map[string]string{HeaderAgent: "claude", HeaderSession: "s1"}
	marker := freezeFile(t, "SIM-STUCK", ".frozen")
	stuck := func(on bool) {
		t.Helper()
		if !on {
			os.Remove(psFail)
			os.Remove(marker)
			return
		}
		for _, f := range []string{psFail, marker} {
			if err := os.WriteFile(f, []byte(`{"root":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { stuck(false) })

	stuck(true)
	rec := claimReq(s, http.MethodPost, "target="+sim.ID(), "", hdr)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("new claim on a stuck simulator: %d %s, want 502", rec.Code, rec.Body.String())
	}
	if _, _, held := s.claims.holderOf(sim.ID()); held {
		t.Error("a failed claim left its lease")
	}

	stuck(false)
	if rec := claimReq(s, http.MethodPost, "target="+sim.ID(), "", hdr); rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
	}
	stuck(true)
	if rec := claimReq(s, http.MethodPost, "target="+sim.ID(), "", hdr); rec.Code != http.StatusBadGateway {
		t.Fatalf("renewal on a stuck simulator: %d %s, want 502", rec.Code, rec.Body.String())
	}
	if agent, _, held := s.claims.holderOf(sim.ID()); !held || agent != "claude" {
		t.Error("a failed renewal dropped the caller's claim")
	}
}

// A simulator that would not thaw answers 502 with the reason, whatever
// status the handler chose for its own errors.
func TestNotThawedAnswers502(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError, http.StatusBadGateway} {
		w := httptest.NewRecorder()
		writeJSON(w, status, ErrorResponse{Error: "simctl launch: " + ios.ErrNotThawed.Error() + ": 1 of 4 processes still stopped"})
		if w.Code != http.StatusBadGateway {
			t.Errorf("handler status %d answered %d, want 502", status, w.Code)
		}
	}
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "bad body"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("an unrelated error answered %d, want 400", w.Code)
	}
}

// passActions replaces the pass's freeze and stop with a record of which
// simulator each went to, and the deadline the freeze was given.
func passActions(t *testing.T) (frozen, stopped func() []string, budget func() time.Duration) {
	t.Helper()
	var mu sync.Mutex
	var f, s []string
	var b time.Duration
	oldF, oldS := freezeSim, stopSim
	freezeSim = func(ctx context.Context, sim *ios.Simulator, _ time.Duration, _ func() bool) {
		mu.Lock()
		defer mu.Unlock()
		f = append(f, sim.ID())
		if dl, ok := ctx.Deadline(); ok {
			b = time.Until(dl)
		}
	}
	stopSim = func(sim *ios.Simulator, _ context.Context, _ time.Duration, _ func() bool) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		s = append(s, sim.ID())
		return true, nil
	}
	t.Cleanup(func() { freezeSim, stopSim = oldF, oldS })
	get := func(p *[]string) func() []string {
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), (*p)...)
		}
	}
	return get(&f), get(&s), func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return b
	}
}

// idleSince backdates a simulator's last use.
func idleSince(t *testing.T, udid string, d time.Duration) {
	t.Helper()
	p := freezeFile(t, udid, ".used")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-d)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

// A viewer or recording (both are sessions), a claim, the hands-off mark, a
// shutdown or boot in flight here: each keeps an idle simulator from the
// freeze. The rest of the rules sit in ios.FreezeIfIdle.
func TestSimulatorPassSkipsHeldSimulators(t *testing.T) {
	frozen, _, budget := passActions(t)
	m := NewManager(target.Options{})
	sims := map[string]*ios.Simulator{}
	for _, name := range []string{"FREE", "SESSION", "CLAIM", "HANDSOFF", "STOPPING", "BUSY"} {
		sims[name] = bootedSim(t, m, "SIM-"+name)
		idleSince(t, "SIM-"+name, 10*time.Minute)
	}
	m.SetSimulatorPause(5 * time.Minute)
	t.Cleanup(func() { m.SetSimulatorPause(0) })
	m.SetClaimed(func(id string) bool { return id == sims["CLAIM"].ID() })
	m.SetHandsOff(func(id string) bool { return id == sims["HANDSOFF"].ID() })
	m.mu.Lock()
	m.sessions[sims["SESSION"].ID()] = nil
	m.shutAt[sims["STOPPING"].ID()] = endedAt{pending: true}
	m.lifeBusy[sims["BUSY"].ID()] = true
	m.mu.Unlock()

	m.pauseIdleSimulators(context.Background())

	if got := frozen(); len(got) != 1 || got[0] != sims["FREE"].ID() {
		t.Errorf("froze %v, want only %s", got, sims["FREE"].ID())
	}
	if b := budget(); b <= 0 || b > pauseBudget {
		t.Errorf("freeze deadline %v away, want within %v", b, pauseBudget)
	}
}

// The freezes share one pauseBudget: a later freeze does not get a fresh
// budget of its own, and once that deadline is gone the rest wait. A
// shutdown is bounded on its own, by deviceLifeTimeout from its start, so a
// slow freeze does not cut it short.
func TestSimulatorPassSharesOneFreezeBudget(t *testing.T) {
	var mu sync.Mutex
	var freezes []time.Time
	var stopAt, stopDeadline time.Time
	oldF, oldS := freezeSim, stopSim
	freezeSim = func(ctx context.Context, _ *ios.Simulator, _ time.Duration, _ func() bool) {
		dl, _ := ctx.Deadline()
		mu.Lock()
		freezes = append(freezes, dl)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	stopSim = func(_ *ios.Simulator, ctx context.Context, _ time.Duration, _ func() bool) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		stopAt = time.Now()
		stopDeadline, _ = ctx.Deadline()
		return true, nil
	}
	t.Cleanup(func() { freezeSim, stopSim = oldF, oldS })
	m := NewManager(target.Options{})
	for _, u := range []string{"SIM-B1", "SIM-B2"} {
		bootedSim(t, m, u)
		idleSince(t, u, 10*time.Minute)
	}
	bootedSim(t, m, "SIM-B3")
	idleSince(t, "SIM-B3", 2*time.Hour)
	m.SetSimulatorPause(5 * time.Minute)
	m.SetSimulatorShutdown(time.Hour)
	t.Cleanup(func() { m.SetSimulatorPause(0) })

	started := time.Now()
	m.pauseIdleSimulators(context.Background())
	finished := time.Now()

	mu.Lock()
	defer mu.Unlock()
	if len(freezes) != 2 || !freezes[0].Equal(freezes[1]) {
		t.Fatalf("freeze deadlines %v, want two equal ones", freezes)
	}
	if dl := freezes[0]; dl.Before(started.Add(pauseBudget)) || dl.After(finished.Add(pauseBudget)) {
		t.Errorf("freeze deadline %v after the pass began, want %v from a moment inside the pass", dl.Sub(started), pauseBudget)
	}
	if stopAt.IsZero() {
		t.Fatal("the idle shutdown did not run")
	}
	if !stopDeadline.After(freezes[0]) {
		t.Errorf("shutdown deadline %v is not past the freeze deadline %v", stopDeadline, freezes[0])
	}
	if b := stopDeadline.Sub(stopAt); b <= pauseBudget || b > deviceLifeTimeout {
		t.Errorf("shutdown deadline %v after it began, want over %v and within %v", b, pauseBudget, deviceLifeTimeout)
	}
}

// An idle shutdown reserves the simulator in the claims book every server
// shares, as an emulator's does: while it runs, a claim through another
// server is refused, and a claim another server already holds keeps the
// shutdown from starting.
func TestIdleSimulatorShutdownReservesTheTarget(t *testing.T) {
	a, b, _, _ := twoServers(t)
	var during struct {
		ran, stopping bool
		claimErr      error
	}
	oldS := stopSim
	stopSim = func(sim *ios.Simulator, _ context.Context, _ time.Duration, _ func() bool) (bool, error) {
		during.ran = true
		during.stopping = b.isStopping(sim.ID())
		_, _, during.claimErr = b.take(sim.ID(), "b", "sb", "")
		return true, nil
	}
	t.Cleanup(func() { stopSim = oldS })
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	sim := bootedSim(t, m, "SIM-RES")
	idleSince(t, "SIM-RES", 2*time.Hour)
	wireBook(m, a)
	m.SetSimulatorShutdown(time.Hour)

	m.pauseIdleSimulators(context.Background())

	if !during.ran {
		t.Fatal("the idle shutdown did not run")
	}
	if !during.stopping {
		t.Error("the other server did not see the shutdown's reservation")
	}
	if !errors.Is(during.claimErr, errTargetStopping) {
		t.Errorf("claim through the other server during the shutdown: %v, want %v", during.claimErr, errTargetStopping)
	}
	if a.isStopping(sim.ID()) || b.isStopping(sim.ID()) {
		t.Fatal("the reservation outlived the shutdown")
	}
	if b.held(sim.ID()) {
		t.Fatal("the refused claim was granted")
	}

	// A claim through the other server, which this one's claim check may
	// not have read yet: the reservation reads the file and refuses.
	if _, holder, err := b.take(sim.ID(), "b", "sb", ""); holder != nil || err != nil {
		t.Fatalf("claim through b: holder %+v err %v", holder, err)
	}
	during.ran = false
	m.pauseIdleSimulators(context.Background())
	if during.ran {
		t.Fatal("the idle shutdown ran under a claim held through the other server")
	}
	m.mu.Lock()
	busy, ended := m.lifeBusy[sim.ID()], m.shutAt[sim.ID()]
	m.mu.Unlock()
	if busy || ended.pending {
		t.Fatalf("a refused reservation left lifeBusy=%v pending=%v", busy, ended.pending)
	}
}

// Under the threshold nothing happens; past it the simulator freezes; past
// the shutdown it is shut down instead; with both 0 neither runs.
func TestSimulatorPassThresholds(t *testing.T) {
	for _, tc := range []struct {
		name            string
		idle            time.Duration
		pause, shutdown time.Duration
		freeze, stop    bool
	}{
		{"under", 4 * time.Minute, 5 * time.Minute, 30 * time.Minute, false, false},
		{"pause", 6 * time.Minute, 5 * time.Minute, 30 * time.Minute, true, false},
		{"shutdown", 31 * time.Minute, 5 * time.Minute, 30 * time.Minute, false, true},
		{"shutdown only", 31 * time.Minute, 0, 30 * time.Minute, false, true},
		{"off", 48 * time.Hour, 0, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frozen, stopped, _ := passActions(t)
			m := NewManager(target.Options{})
			bootedSim(t, m, "SIM-T")
			idleSince(t, "SIM-T", tc.idle)
			m.SetSimulatorPause(tc.pause)
			m.SetSimulatorShutdown(tc.shutdown)
			t.Cleanup(func() { m.SetSimulatorPause(0) })

			m.pauseIdleSimulators(context.Background())

			if got := len(frozen()) > 0; got != tc.freeze {
				t.Errorf("froze=%v, want %v", got, tc.freeze)
			}
			if got := len(stopped()) > 0; got != tc.stop {
				t.Errorf("stopped=%v, want %v", got, tc.stop)
			}
		})
	}
}

// After an action waits for a listing it asks the manager again: a claim, a
// session, the hands-off mark or a shutdown begun here since the pass looked
// ends it. An idle shutdown's own lifecycle mark does not.
func TestSimulatorPassRechecksAfterAWait(t *testing.T) {
	stills := map[string]func() bool{}
	var stopSaw bool
	oldF, oldS := freezeSim, stopSim
	freezeSim = func(_ context.Context, sim *ios.Simulator, _ time.Duration, still func() bool) {
		stills[sim.ID()] = still
	}
	stopSim = func(sim *ios.Simulator, _ context.Context, _ time.Duration, still func() bool) (bool, error) {
		stopSaw = still()
		stills[sim.ID()] = still
		return true, nil
	}
	t.Cleanup(func() { freezeSim, stopSim = oldF, oldS })

	m := NewManager(target.Options{})
	free := bootedSim(t, m, "SIM-RE-FREE")
	old := bootedSim(t, m, "SIM-RE-OLD")
	idleSince(t, "SIM-RE-FREE", 10*time.Minute)
	idleSince(t, "SIM-RE-OLD", 2*time.Hour)
	m.SetSimulatorPause(5 * time.Minute)
	m.SetSimulatorShutdown(time.Hour)
	t.Cleanup(func() { m.SetSimulatorPause(0) })

	m.pauseIdleSimulators(context.Background())

	fs, ss := stills[free.ID()], stills[old.ID()]
	if fs == nil || ss == nil {
		t.Fatalf("actions ran on %v, want both simulators", stills)
	}
	if !stopSaw {
		t.Error("the idle shutdown's own lifecycle mark failed its recheck")
	}
	if !fs() || !ss() {
		t.Fatal("recheck failed with nothing changed")
	}
	var claim, hands string
	m.SetClaimed(func(id string) bool { return id == claim })
	m.SetHandsOff(func(id string) bool { return id == hands })
	for _, tc := range []struct {
		name  string
		set   func(id string)
		clear func(id string)
		stop  bool
	}{
		{"claim", func(id string) { claim = id }, func(string) { claim = "" }, true},
		{"hands off", func(id string) { hands = id }, func(string) { hands = "" }, true},
		{"session", func(id string) { m.mu.Lock(); m.sessions[id] = nil; m.mu.Unlock() },
			func(id string) { m.mu.Lock(); delete(m.sessions, id); m.mu.Unlock() }, true},
		{"shutdown", func(id string) { m.mu.Lock(); m.shutAt[id] = endedAt{pending: true}; m.mu.Unlock() },
			func(id string) { m.mu.Lock(); delete(m.shutAt, id); m.mu.Unlock() }, false},
		{"busy", func(id string) { m.mu.Lock(); m.lifeBusy[id] = true; m.mu.Unlock() },
			func(id string) { m.mu.Lock(); delete(m.lifeBusy, id); m.mu.Unlock() }, false},
	} {
		tc.set(free.ID())
		if fs() {
			t.Errorf("%s: freeze recheck passed", tc.name)
		}
		tc.clear(free.ID())
		tc.set(old.ID())
		if got := ss(); got == tc.stop {
			t.Errorf("%s: shutdown recheck = %v, want %v", tc.name, got, !tc.stop)
		}
		tc.clear(old.ID())
	}
}

// A simulator first listed already up was booted outside loupe, so frozen
// simulators thaw before that boot stalls beside them. The first listing
// finds every simulator up and thaws nothing.
func TestSimulatorFirstListedBootedThawsFrozenOnes(t *testing.T) {
	const frozen = "SIM-FROZEN-ARRIVAL"
	marker := freezeFile(t, frozen, ".frozen")
	if err := os.WriteFile(marker, []byte(`{"root":4242,"owner":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(marker) })
	m := NewManager(target.Options{})
	t0 := time.Now()
	up := ios.SimInfo{UDID: "SIM-UP-AT-START", Name: "up", State: "Booted"}
	m.SyncSimulatorsAt(t0, []ios.SimInfo{up}, "")
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the first listing thawed: %v", err)
	}
	arrived := ios.SimInfo{UDID: "SIM-BOOTED-OUTSIDE", Name: "outside", State: "Booting"}
	m.SyncSimulatorsAt(t0.Add(time.Second), []ios.SimInfo{up, arrived}, "")
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a simulator first listed Booting left the frozen one marked")
		}
	}
}
