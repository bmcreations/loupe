package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// stopServers is two Servers whose claim books share one claims file, as two
// loupe servers on one machine do. Each lists dev1 and dev2.
func stopServers(t *testing.T) (sa, sb *Server, now *time.Time) {
	t.Helper()
	a, b, now, _ := twoServers(t)
	return bookServer(t, a, "dev1", "dev2"), bookServer(t, b, "dev1", "dev2"), now
}

// bookServer is a Server on book that lists ids, with its Manager wired to
// the book as NewServer wires it.
func bookServer(t *testing.T, book *claimBook, ids ...string) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	for _, id := range ids {
		m.Register(&fakeAgentTarget{id: id, screenW: 1080, screenH: 2400})
	}
	wireBook(m, book)
	return &Server{mgr: m, claims: book}
}

func wantBusy(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusConflict || decodeErr(t, rec).Code != ErrCodeBusy {
		t.Fatalf("%s = %d %s, want 409 %s", what, rec.Code, rec.Body.String(), ErrCodeBusy)
	}
}

// A stop reserved through one server refuses a claim through the other, with
// or without ?wait=, and the other server reports the target as stopping.
func TestAStopReservedOnOneServerRefusesAClaimOnAnother(t *testing.T) {
	sa, sb, _ := stopServers(t)
	end, err := sa.claims.reserveStop("dev1", stopOpts)
	if err != nil {
		t.Fatal(err)
	}
	wantBusy(t, "claim through b", claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")))
	wantBusy(t, "wait through b", claimReq(sb, http.MethodPost, "target=dev1&wait=1m", "", as("b", "sb")))
	if sb.claims.held("dev1") || sa.claims.held("dev1") {
		t.Fatal("a refused claim was left in the file")
	}
	if !sb.lifeInFlight("dev1") {
		t.Fatal("b does not see the stop a is running")
	}
	end()
	if sb.lifeInFlight("dev1") {
		t.Fatal("b still sees a stop after a released it")
	}
	claimedTo(t, claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")), "sb")
}

// A claim through one server refuses an automatic stop through the other. A
// person's shutdown goes through, and the holder's renewal through its own
// server still passes during it.
func TestAClaimOnOneServerRefusesAStopOnAnother(t *testing.T) {
	sa, sb, _ := stopServers(t)
	claimedTo(t, claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")), "sb")
	if _, err := sa.claims.reserveStop("dev1", stopOpts); !errors.Is(err, errTargetClaimed) {
		t.Fatalf("automatic stop through a: err %v, want errTargetClaimed", err)
	}
	if _, err := sa.claims.reserveStop("dev1", stopReserveOpts{callerKey: callerKey("a", "sa")}); !errors.Is(err, errTargetClaimed) {
		t.Fatalf("another agent's shutdown through a: err %v, want errTargetClaimed", err)
	}
	end, err := sa.claims.reserveStop("dev1", stopReserveOpts{allowClaimed: true})
	if err != nil {
		t.Fatalf("a person's shutdown through a: %v", err)
	}
	defer end()
	claimedTo(t, claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")), "sb")
}

// Two servers cannot both reserve one stop.
func TestOnlyOneServerReservesAStop(t *testing.T) {
	sa, sb, _ := stopServers(t)
	end, err := sa.claims.reserveStop("dev1", stopOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.claims.reserveStop("dev1", stopReserveOpts{allowClaimed: true}); !errors.Is(err, errTargetStopping) {
		t.Fatalf("second reservation through b: err %v, want errTargetStopping", err)
	}
	if _, err := sb.claims.reserveStop("dev2", stopOpts); err != nil {
		t.Fatalf("another target through b: %v", err)
	}
	end()
	again, err := sb.claims.reserveStop("dev1", stopOpts)
	if err != nil {
		t.Fatalf("through b once a released: %v", err)
	}
	again()
}

// While a shutdown runs through one server, the other refuses a claim, a
// boot and a second shutdown, and reaches neither Boot nor Stop.
func TestAShutdownOnOneServerRefusesClaimsBootsAndShutdownsOnAnother(t *testing.T) {
	a, b, _, _ := twoServers(t)
	sa, la := newLifeServer(t, "avd:a", nil)
	sa.claims = a
	wireBook(sa.mgr, a)
	sb, lb := newLifeServer(t, "avd:a", nil)
	sb.claims = b
	wireBook(sb.mgr, b)
	la.holdStop = make(chan struct{})
	la.entered = make(chan struct{})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", nil) }()
	<-la.entered

	wantBusy(t, "claim through b", doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("b", "sb")))
	wantBusy(t, "boot through b", doRecord(sb, http.MethodPost, "/api/devices/boot?target=avd:a", nil))
	wantBusy(t, "shutdown through b", doRecord(sb, http.MethodPost, "/api/devices/shutdown?target=avd:a", nil))
	if lb.stops.Load() != 0 || lb.bootCalls.Load() != 0 {
		t.Fatalf("b reached Stop %d and Boot %d times, want 0", lb.stops.Load(), lb.bootCalls.Load())
	}

	close(la.holdStop)
	if w := <-done; w.Code != http.StatusOK {
		t.Fatalf("shutdown through a = %d %s", w.Code, w.Body.String())
	}
	if b.isStopping("avd:a") {
		t.Fatal("the reservation outlived the shutdown")
	}
	claimedTo(t, doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("b", "sb")), "sb")
}

// A shutdown through one server is refused while another server's agent
// holds the claim, before anything is stopped.
func TestAShutdownIsRefusedForAClaimHeldThroughAnotherServer(t *testing.T) {
	a, b, _, _ := twoServers(t)
	sa, la := newLifeServer(t, "avd:a", nil)
	sa.claims = a
	wireBook(sa.mgr, a)
	if _, holder, err := b.take("avd:a", "b", "sb", ""); holder != nil || err != nil {
		t.Fatalf("claim through b: holder %+v err %v", holder, err)
	}
	w := doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", as("a", "sa"))
	if w.Code != http.StatusConflict || decodeErr(t, w).Code != ErrCodeClaimed {
		t.Fatalf("another agent's shutdown through a = %d %s, want 409 %s", w.Code, w.Body.String(), ErrCodeClaimed)
	}
	if la.stops.Load() != 0 {
		t.Fatal("the refused shutdown reached Stop")
	}
	if a.isStopping("avd:a") {
		t.Fatal("the refused shutdown left a reservation")
	}
}

// A shutdown or delete that cannot get the claims lock answers 503
// claimLockBusy before anything is stopped, and reserves nothing.
func TestAShutdownWhileTheClaimsLockIsHeldStopsNothing(t *testing.T) {
	shortLockWait(t, 50*time.Millisecond)
	a, _, _, dir := twoServers(t)
	sa, la := newLifeServer(t, "avd:a", nil)
	sa.claims = a
	wireBook(sa.mgr, a)
	unlock := holdClaimLock(t, filepath.Join(dir, "cache", "claims.json"))
	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/api/devices/shutdown?target=avd:a"},
		{http.MethodDelete, "/api/devices?target=avd:a"},
	} {
		w := doRecord(sa, req.method, req.path, as("a", "sa"))
		if w.Code != http.StatusServiceUnavailable || decodeErr(t, w).Code != ErrCodeClaimLockBusy {
			t.Fatalf("%s %s with the lock held = %d %s, want 503 %s", req.method, req.path, w.Code, w.Body.String(), ErrCodeClaimLockBusy)
		}
		if w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s %s: no Retry-After", req.method, req.path)
		}
	}
	if la.stops.Load() != 0 {
		t.Fatalf("stops = %d with the lock held, want 0", la.stops.Load())
	}
	if sa.mgr.lifeInFlight("avd:a") {
		t.Fatal("a refused shutdown left the target marked in flight")
	}
	unlock()
	if a.isStopping("avd:a") {
		t.Fatal("a refused shutdown left a reservation")
	}
	if w := doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", as("a", "sa")); w.Code != http.StatusOK {
		t.Fatalf("shutdown after the lock let go = %d %s", w.Code, w.Body.String())
	}
}

// A waiter in line through one server keeps its place while a stop runs
// through the other, and is granted the claim on its own poll once the stop
// ends.
func TestAWaiterOnAnotherServerIsGrantedOnceTheStopEnds(t *testing.T) {
	fastWaitTick(t)
	sa, sb, _ := stopServers(t)
	claimedTo(t, claimReq(sa, http.MethodPost, "target=dev1", "", as("a", "sa")), "sa")
	w := waitReq(t.Context(), sb, "target=dev1&wait=1m", as("b", "sb"))
	eventually(t, "sb in line on b", func() bool { return len(lineOf(sb, "dev1")) == 1 })
	end, err := sa.claims.reserveStop("dev1", stopReserveOpts{callerKey: callerKey("a", "sa")})
	if err != nil {
		t.Fatalf("the holder's shutdown through a: %v", err)
	}
	if rec := claimReq(sa, http.MethodDelete, "target=dev1", "", as("a", "sa")); rec.Code != http.StatusNoContent {
		t.Fatalf("release through a = %d %s", rec.Code, rec.Body.String())
	}
	notAnswered(t, w)
	if sa.claims.held("dev1") {
		t.Fatal("b's waiter was granted the claim during a's stop")
	}
	end()
	claimedTo(t, answer(t, w), "sb")
	if agent, session, ok := sa.claims.holderOf("dev1"); !ok || agent != "b" || session != "sb" {
		t.Fatalf("a sees holder %q/%q %v, want b/sb", agent, session, ok)
	}
}

// The watchdog's stop through one server refuses a claim through the other
// for as long as it runs.
func TestAClaimOnAnotherServerDuringTheWatchdogsStopIsRefused(t *testing.T) {
	f := newUnreadyFixture(t)
	a, b, _, _ := twoServers(t)
	wireBook(f.m, a)
	id := f.e.ID()
	sb := bookServer(t, b, id)
	var during *httptest.ResponseRecorder
	unreadyStop = func(context.Context, *android.Emulator) error {
		f.stops.Add(1)
		during = claimReq(sb, http.MethodPost, "target="+id, "", as("b", "sb"))
		return nil
	}
	f.pastTheLimit(t)
	if f.stops.Load() != 1 {
		t.Fatalf("stops = %d, want 1", f.stops.Load())
	}
	wantBusy(t, "claim through b during the stop", during)
	if b.held(id) {
		t.Fatal("the refused claim was left in the file")
	}
	f.idle(t)
	claimedTo(t, claimReq(sb, http.MethodPost, "target="+id, "", as("b", "sb")), "sb")
}

// A claim through another server holds the watchdog off.
func TestTheWatchdogLeavesAnEmulatorClaimedThroughAnotherServer(t *testing.T) {
	f := newUnreadyFixture(t)
	a, b, _, _ := twoServers(t)
	wireBook(f.m, a)
	if _, holder, err := b.take(f.e.ID(), "b", "sb", ""); holder != nil || err != nil {
		t.Fatalf("claim through b: holder %+v err %v", holder, err)
	}
	f.pastTheLimit(t)
	if f.stops.Load() != 0 {
		t.Fatalf("stops = %d for an emulator claimed through b, want 0", f.stops.Load())
	}
	f.idle(t)
}

// The idle tick picks its candidates once and stops them one at a time. A
// claim through another server on a later candidate, made while an earlier
// one is being stopped, keeps the later one running.
func TestTheIdleTickSkipsACandidateClaimedThroughAnotherServerMeanwhile(t *testing.T) {
	restore := headlessAVDs
	headlessAVDs = func(context.Context) map[string]bool { return map[string]bool{"one": true, "two": true} }
	t.Cleanup(func() { headlessAVDs = restore })

	release := make(chan struct{})
	adb, calls := killADB(t, release)
	runFakeEmulator(t, &fakeProc{pid: 5554, port: 5554, avd: "one",
		gone: fileExists(filepath.Join(filepath.Dir(adb.Path), "killed-emulator-5554"))})
	runFakeEmulator(t, &fakeProc{pid: 5556, port: 5556, avd: "two",
		gone: fileExists(filepath.Join(filepath.Dir(adb.Path), "killed-emulator-5556"))})
	a, b, _, _ := twoServers(t)
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	one := attachedEmulator(m, adb, "one", "emulator-5554")
	two := attachedEmulator(m, adb, "two", "emulator-5556")
	wireBook(m, a)
	m.SetEmulatorShutdown(time.Nanosecond)
	time.Sleep(time.Millisecond)

	done := make(chan struct{})
	go func() { m.pauseIdle(context.Background()); close(done) }()
	var first, later *android.Emulator
	// Wait for the reservation, not lifeInFlight: that is set before the
	// reservation takes the lock, and a claim through b holding the lock at
	// that moment makes the tick skip the stop, as it should.
	eventually(t, "the idle tick reserved a stop", func() bool {
		switch {
		case a.isStopping(one.ID()):
			first, later = one, two
		case a.isStopping(two.ID()):
			first, later = two, one
		}
		return first != nil
	})
	if _, holder, err := b.take(later.ID(), "b", "sb", ""); holder != nil || err != nil {
		t.Fatalf("claim through b: holder %+v err %v", holder, err)
	}
	close(release)
	<-done

	want := map[*android.Emulator]string{one: "kill:emulator-5554", two: "kill:emulator-5556"}[first]
	if got := calls(); len(got) != 1 || got[0] != want {
		t.Fatalf("calls %v, want only %s", got, want)
	}
	if later.Serial() == "" {
		t.Fatalf("%s was stopped under a claim held through b ", later.ID())
	}
}

// A server that dies holding a reservation leaves it in the file. Another
// server stops honouring it once its time is up.
func TestAReservationLeftByADeadServerEndsAfterItsTime(t *testing.T) {
	sa, sb, now := stopServers(t)
	if _, err := sa.claims.reserveStop("dev1", stopOpts); err != nil {
		t.Fatal(err)
	}
	// sa now stands for the dead server: nothing releases its reservation.
	moveClock(sb, now, stopReserveTTL-time.Second)
	wantBusy(t, "claim through b inside the reservation's time", claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")))
	moveClock(sb, now, time.Second)
	if sb.claims.isStopping("dev1") {
		t.Fatal("b still honours the reservation once its time is up")
	}
	claimedTo(t, claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")), "sb")
}

// A server whose reservation ran out and that releases it late leaves the
// reservation another server made since in place: a claim through either
// server is still refused, and so is a second stop through the late one.
func TestALateReleaseKeepsAnotherServersLaterReservation(t *testing.T) {
	sa, sb, now := stopServers(t)
	endA, err := sa.claims.reserveStop("dev1", stopOpts)
	if err != nil {
		t.Fatal(err)
	}
	moveClock(sb, now, stopReserveTTL+time.Second)
	endB, err := sb.claims.reserveStop("dev1", stopOpts)
	if err != nil {
		t.Fatalf("b's reservation once a's ran out: %v", err)
	}
	defer endB()
	endA()
	// Through a: b's own entry stays in b's memory whatever the file says,
	// so only a shows whether the file kept it.
	if !sa.claims.isStopping("dev1") {
		t.Fatal("a's late release dropped b's reservation")
	}
	wantBusy(t, "claim through a", claimReq(sa, http.MethodPost, "target=dev1", "", as("a", "sa")))
	wantBusy(t, "claim through b", claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")))
	if _, err := sa.claims.reserveStop("dev1", stopOpts); !errors.Is(err, errTargetStopping) {
		t.Fatalf("a second stop through a: err %v, want errTargetStopping", err)
	}
	endB()
	claimedTo(t, claimReq(sa, http.MethodPost, "target=dev1", "", as("a", "sa")), "sa")
}

// A reservation whose server process is gone ends at once, without waiting
// out its time.
func TestAReservationFromAProcessThatIsGoneEndsAtOnce(t *testing.T) {
	sa, sb, _ := stopServers(t)
	if _, err := sa.claims.reserveStop("dev1", stopOpts); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, "claim through b while a's process lives", claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")))
	// Both books run in this test's process, so b is told a's pid is gone.
	sb.claims.mu.Lock()
	sb.claims.pidAlive = func(int) bool { return false }
	sb.claims.mu.Unlock()
	if sb.claims.isStopping("dev1") {
		t.Fatal("b honours a reservation whose process is gone")
	}
	claimedTo(t, claimReq(sb, http.MethodPost, "target=dev1", "", as("b", "sb")), "sb")
}

// The idle tick picks its pause candidates before it asks which emulators
// are headless. A claim through another server in that gap holds the
// emulator awake.
func TestTheIdleTickDoesNotPauseAnEmulatorClaimedThroughAnotherServerMeanwhile(t *testing.T) {
	a, b, _, _ := twoServers(t)
	adb, stops := pauseADB(t)
	m := NewManager(target.Options{})
	e := attachedEmulator(m, adb, "idle", "emulator-5554")
	wireBook(m, a)
	restore := headlessAVDs
	headlessAVDs = func(context.Context) map[string]bool {
		if _, holder, err := b.take(e.ID(), "b", "sb", ""); holder != nil || err != nil {
			t.Errorf("claim through b: holder %+v err %v", holder, err)
		}
		return map[string]bool{"idle": true}
	}
	t.Cleanup(func() { headlessAVDs = restore })
	m.SetEmulatorPause(time.Nanosecond)
	time.Sleep(time.Millisecond)

	m.pauseIdle(context.Background())

	if got := stops(); len(got) != 0 || e.Paused() {
		t.Fatalf("paused %v (%v) under a claim held through b, want nothing", got, e.Paused())
	}
}

// openCounter is a target that counts the streams opened on it.
type openCounter struct {
	fakeAgentTarget
	opens atomic.Int32
}

func (o *openCounter) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	o.opens.Add(1)
	return o.fakeAgentTarget.Open(ctx, opts)
}

// An open through one server, with start=1 or without, is refused while
// another server stops the target, as an open through the stopping server
// is, and goes through once the stop ends. Every transport (/ws, /wt, raw
// QUIC, a recording) opens through Acquire.
func TestAnOpenOnAnotherServerDuringAStopIsRefused(t *testing.T) {
	a, b, _, _ := twoServers(t)
	ta := &openCounter{fakeAgentTarget: fakeAgentTarget{id: "dev1"}}
	tb := &openCounter{fakeAgentTarget: fakeAgentTarget{id: "dev1"}}
	sa := bookServer(t, a)
	sa.mgr.Register(ta)
	sb := bookServer(t, b)
	sb.mgr.Register(tb)
	end, err := sa.claims.reserveStop("dev1", stopReserveOpts{allowClaimed: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, start := range []bool{false, true} {
		sb.startTarget(start, "dev1")
		if _, err := sb.mgr.Acquire(t.Context(), "dev1"); !errors.Is(err, ErrJustShutDown) {
			t.Fatalf("open through b (start=%v) during a's stop: err %v, want ErrJustShutDown", start, err)
		}
	}
	if _, err := sa.mgr.Acquire(t.Context(), "dev1"); !errors.Is(err, ErrJustShutDown) {
		t.Fatalf("open through a during its own stop: err %v, want ErrJustShutDown", err)
	}
	if n := tb.opens.Load() + ta.opens.Load(); n != 0 {
		t.Fatalf("%d streams opened during the stop, want 0", n)
	}
	end()
	if _, err := sb.mgr.Acquire(t.Context(), "dev1"); err != nil {
		t.Fatalf("open through b once the stop ended: %v", err)
	}
	sb.mgr.Release("dev1")
	if tb.opens.Load() != 1 {
		t.Fatalf("b opened %d streams once the stop ended, want 1", tb.opens.Load())
	}
}

// lifeServers is two lifeServers on one AVD whose books share one claims
// file, as two loupe servers on one machine, and that file's path.
func lifeServers(t *testing.T) (sa, sb *Server, la *lifeTarget, now *time.Time, file string) {
	t.Helper()
	a, b, now, dir := twoServers(t)
	sa, la = newLifeServer(t, "avd:a", nil)
	sa.claims = a
	wireBook(sa.mgr, a)
	sb, _ = newLifeServer(t, "avd:a", nil)
	sb.claims = b
	wireBook(sb.mgr, b)
	return sa, sb, la, now, filepath.Join(dir, "cache", "claims.json")
}

// onSessionsEnded runs fn where deviceLife has ended the target's sessions,
// for the rest of the test.
func onSessionsEnded(t *testing.T, fn func()) {
	t.Helper()
	old := lifeSessionsEnded
	t.Cleanup(func() { lifeSessionsEnded = old })
	lifeSessionsEnded = func(string) { fn() }
}

// wantStoppedNothing checks that a refused shutdown or delete through sa
// reached no target call and left nothing behind on sa: no reservation, no
// in-flight mark, and no reopen guard.
func wantStoppedNothing(t *testing.T, sa *Server, la *lifeTarget) {
	t.Helper()
	if n := la.stops.Load() + la.warmSaves.Load() + la.deletes.Load(); n != 0 {
		t.Fatalf("stops %d, warm saves %d, deletes %d, want none", la.stops.Load(), la.warmSaves.Load(), la.deletes.Load())
	}
	if sa.claims.isStopping("avd:a") {
		t.Fatal("the refused stop left a reservation")
	}
	if sa.mgr.lifeInFlight("avd:a") {
		t.Fatal("the refused stop left the target marked in flight")
	}
	if _, err := sa.mgr.Acquire(t.Context(), "avd:a"); err != nil {
		t.Fatalf("Acquire through a after the refused stop = %v; the guard should be lifted", err)
	}
}

var lifeStops = []struct{ method, path string }{
	{http.MethodPost, "/api/devices/shutdown?target=avd:a"},
	{http.MethodDelete, "/api/devices?target=avd:a"},
}

// A shutdown or delete whose sessions took longer to end than its
// reservation lasts stops nothing: a claim through another server may have
// landed once the reservation ran out, and that claim stands.
func TestAStopWhoseReservationRanOutWhileEndingSessionsStopsNothing(t *testing.T) {
	for _, req := range lifeStops {
		t.Run(req.method, func(t *testing.T) {
			sa, sb, la, now, _ := lifeServers(t)
			var during *httptest.ResponseRecorder
			onSessionsEnded(t, func() {
				moveClock(sb, now, stopReserveTTL+time.Second)
				during = doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("b", "sb"))
			})
			w := doRecord(sa, req.method, req.path, nil)
			claimedTo(t, during, "sb")
			wantBusy(t, req.method+" through a after its reservation ran out", w)
			wantStoppedNothing(t, sa, la)
			if sb.claims.isStopping("avd:a") {
				t.Fatal("b still honours the reservation that ran out")
			}
			if !sa.claims.held("avd:a") {
				t.Fatal("b's claim is gone")
			}
		})
	}
}

// A stop that cannot take the claims lock to renew its reservation, with
// too little of it left for the work, answers 503 claimLockBusy and stops
// nothing. Other servers honour the reservation until its until, since its
// release cannot take the lock either.
func TestAStopThatCannotRenewForTheLockStopsNothing(t *testing.T) {
	shortLockWait(t, 50*time.Millisecond)
	for _, req := range lifeStops {
		t.Run(req.method, func(t *testing.T) {
			sa, sb, la, now, file := lifeServers(t)
			unlock := func() {}
			onSessionsEnded(t, func() {
				moveClock(sb, now, stopReserveTTL-stopReserveWork+time.Second)
				unlock = holdClaimLock(t, file)
			})
			w := doRecord(sa, req.method, req.path, nil)
			unlock()
			if w.Code != http.StatusServiceUnavailable || decodeErr(t, w).Code != ErrCodeClaimLockBusy {
				t.Fatalf("%s with the lock held at renewal = %d %s, want 503 %s", req.method, w.Code, w.Body.String(), ErrCodeClaimLockBusy)
			}
			wantStoppedNothing(t, sa, la)
			// The release could not take the lock either, so b honours the
			// reservation until its until, as reserveStop says.
			moveClock(sb, now, stopReserveWork)
			if sb.claims.isStopping("avd:a") {
				t.Fatal("b honours the reservation past its until")
			}
		})
	}
}

// A stop that cannot take the claims lock to renew, with enough of its
// reservation left for the work, goes on: every other server still reads
// the reservation's until from the file.
func TestAStopWithTimeLeftGoesOnWhenItCannotRenewForTheLock(t *testing.T) {
	shortLockWait(t, 50*time.Millisecond)
	sa, _, la, _, file := lifeServers(t)
	unlock := func() {}
	onSessionsEnded(t, func() { unlock = holdClaimLock(t, file) })
	w := doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", nil)
	unlock()
	if w.Code != http.StatusOK || la.stops.Load() != 1 {
		t.Fatalf("shutdown = %d %s with %d stops, want 200 and one stop", w.Code, w.Body.String(), la.stops.Load())
	}
}

// A shutdown renews its reservation once its sessions have ended, so a
// claim through another server is refused for the whole of the work after
// it, however long ending the sessions took.
func TestAShutdownRenewsItsReservationOnceItsSessionsHaveEnded(t *testing.T) {
	sa, sb, la, now, _ := lifeServers(t)
	onSessionsEnded(t, func() { moveClock(sb, now, stopReserveTTL-time.Second) })
	la.holdStop = make(chan struct{})
	la.entered = make(chan struct{})
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", nil) }()
	<-la.entered
	// Past the reservation's first until, inside the renewed one.
	moveClock(sb, now, stopReserveWork-time.Second)
	wantBusy(t, "claim through b during the renewed reservation", doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("b", "sb")))
	close(la.holdStop)
	if w := <-done; w.Code != http.StatusOK {
		t.Fatalf("shutdown through a = %d %s", w.Code, w.Body.String())
	}
	claimedTo(t, doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("b", "sb")), "sb")
}

// Acquire on server B refuses even when B already has a live session (and a
// pending reaper) for the target while server A holds a stop reservation, and
// does not cancel B's reaper.
func TestAnExistingSessionOnAnotherServerIsRefusedDuringAStop(t *testing.T) {
	a, b, _, _ := twoServers(t)
	ta := &openCounter{fakeAgentTarget: fakeAgentTarget{id: "dev1"}}
	tb := &openCounter{fakeAgentTarget: fakeAgentTarget{id: "dev1"}}
	sa := bookServer(t, a)
	sa.mgr.Register(ta)
	sb := bookServer(t, b)
	sb.mgr.Register(tb)

	// Open a live session on B, then release so a reaper is pending.
	if _, err := sb.mgr.Acquire(t.Context(), "dev1"); err != nil {
		t.Fatalf("initial open on b: %v", err)
	}
	sb.mgr.Release("dev1")
	sb.mgr.mu.Lock()
	_, hadReaper := sb.mgr.reapers["dev1"]
	sb.mgr.mu.Unlock()
	if !hadReaper {
		t.Fatal("expected pending reaper on b after Release")
	}

	end, err := sa.claims.reserveStop("dev1", stopReserveOpts{allowClaimed: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.mgr.Acquire(t.Context(), "dev1"); !errors.Is(err, ErrJustShutDown) {
		t.Fatalf("Acquire existing session on b during a's stop: err %v, want ErrJustShutDown", err)
	}
	sb.mgr.mu.Lock()
	_, stillHasReaper := sb.mgr.reapers["dev1"]
	sb.mgr.mu.Unlock()
	if !stillHasReaper {
		t.Fatal("refused Acquire cancelled b's pending reaper")
	}
	end()
}

// When renewing a persisted stop reservation cannot write the shared claims
// file and less than stopReserveWork remains on disk, the stop fails closed
// instead of extending memory past what other servers see.
func TestAStopWhoseRenewalCannotWriteSharedFileStopsNothing(t *testing.T) {
	sa, sb, la, now, file := lifeServers(t)
	cacheDir := filepath.Dir(file)
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })

	onSessionsEnded(t, func() {
		moveClock(sb, now, stopReserveTTL-stopReserveWork+time.Second)
		// Make the cache dir read-only so writing the temp file fails while
		// the lock file (already created) can still be opened and locked.
		if err := os.Chmod(cacheDir, 0o500); err != nil {
			t.Fatal(err)
		}
	})
	w := doRecord(sa, http.MethodPost, "/api/devices/shutdown?target=avd:a", nil)
	_ = os.Chmod(cacheDir, 0o700)
	wantBusy(t, "shutdown when renewal cannot persist to claims.json", w)
	wantStoppedNothing(t, sa, la)
}

// Deleting a target through one server ends waits queued on another server
// with 404 rather than granting a claim on the deleted device, while a later
// wait on a recreated target with the same ID is not affected by the old
// deletion marker.
func TestADeleteOnOneServerEndsWaitersOnAnotherServerWith404(t *testing.T) {
	fastWaitTick(t)
	sa, sb, _, _, _ := lifeServers(t)
	claimedTo(t, doRecord(sa, http.MethodPost, "/api/claims?target=avd:a", as("a", "sa")), "sa")

	// Agent b waits on server B while agent a holds the claim on server A.
	b := waitReq(t.Context(), sb, "target=avd:a&wait=1m", as("b", "sb"))
	inLine(t, sb, "avd:a", "sb")

	// Server A deletes the device.
	if w := doRecord(sa, http.MethodDelete, "/api/devices?target=avd:a", as("a", "sa")); w.Code != http.StatusNoContent {
		t.Fatalf("delete through a = %d %s, want 204", w.Code, w.Body.String())
	}

	// Server B's waiter must receive 404, not a claim on the deleted device.
	rec := answer(t, b)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("wait on b during delete on a = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if sa.claims.held("avd:a") || sb.claims.held("avd:a") {
		t.Fatal("a deleted device was left claimed")
	}

	// Recreating a target with the same ID and waiting on it after the delete
	// must not be killed by the earlier deletion marker.
	claimedTo(t, doRecord(sb, http.MethodPost, "/api/claims?target=avd:a", as("c", "sc")), "sc")
	d := waitReq(t.Context(), sb, "target=avd:a&wait=1m", as("d", "sd"))
	inLine(t, sb, "avd:a", "sd")
	if w := doRecord(sb, http.MethodDelete, "/api/claims?target=avd:a", as("c", "sc")); w.Code != http.StatusNoContent {
		t.Fatalf("release c = %d %s", w.Code, w.Body.String())
	}
	claimedTo(t, answer(t, d), "sd")
}
