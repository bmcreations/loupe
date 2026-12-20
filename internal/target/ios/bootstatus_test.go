package ios

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// heldBootstatus makes every `bootstatus -b` block until its context ends or
// release is called.
type heldBootstatus struct {
	release chan struct{}
	once    sync.Once
	entered chan struct{}
}

func holdBootstatus(f *fakeBoot) *heldBootstatus {
	h := &heldBootstatus{release: make(chan struct{}), entered: make(chan struct{}, 16)}
	f.ctxHook = func(ctx context.Context, args []string) error {
		if args[0] != "bootstatus" || len(args) < 3 || args[2] != "-b" {
			return nil
		}
		h.entered <- struct{}{}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-h.release:
			return nil
		}
	}
	return h
}

func (h *heldBootstatus) let() { h.once.Do(func() { close(h.release) }) }

// The second Boot after a timed-out first one must wait on bootstatus again,
// not take the listing's Booted as finished.
func TestBootAfterATimeoutWaitsForTheBootToFinish(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown", "Booting")
	h := holdBootstatus(f)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Boot(ctx); err == nil {
		t.Fatal("Boot with a held bootstatus returned no error")
	}
	if s.claimed.Load() {
		t.Fatal("bootedHere ran for a boot that timed out")
	}
	// The listing sees Booted while the boot is still finishing.
	s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"})
	f.setStates("Booted")
	h.let()

	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("bootstatus"); n != 2 {
		t.Errorf("bootstatus calls = %d, want 2 (verbs %q)", n, f.verbs())
	}
	if n := f.count("boot"); n != 1 {
		t.Errorf("boot calls = %d, want 1 (verbs %q)", n, f.verbs())
	}
	if !s.claimed.Load() {
		t.Error("bootedHere did not run for the boot the second call waited out")
	}
}

func (f *fakeBoot) setStates(states ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states, f.nlist = states, 0
}

func shortBootProbe(t *testing.T, d time.Duration) {
	t.Helper()
	old := simBootProbe
	simBootProbe = d
	t.Cleanup(func() { simBootProbe = old })
}

func TestBootThatRunsOutOfTimeSaysHowToFollowIt(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown", "Booting")
	h := holdBootstatus(f)
	defer h.let()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := s.Boot(ctx)
	if err == nil {
		t.Fatal("Boot with a held bootstatus returned no error")
	}
	for _, want := range []string{"still booting", "(simctl: Booting)", "GET /api/devices/boot?target=sim:U1", "or shutting it down, POST /api/devices/boot again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "POST /api/devices/shutdown") {
		t.Errorf("error %q offers a shutdown during the boot", err)
	}
	st := s.BootStatus(t.Context())
	if st.State != "booting" || st.ElapsedMs <= 0 || st.SimState != "Booting" || !st.ProcessAlive || st.Target != "sim:U1" {
		t.Errorf("BootStatus after the timeout = %+v, want booting with elapsedMs, simState Booting", st)
	}
}

// A shutdown after a boot's wait ran out clears the unfinished mark, so the
// next boot starts fresh rather than waiting on one that is gone.
func TestStopAfterATimedOutBootClearsTheMark(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown", "Booting")
	h := holdBootstatus(f)
	defer h.let()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Boot(ctx); err == nil {
		t.Fatal("Boot with a held bootstatus returned no error")
	}
	if !s.BootUnfinished() {
		t.Fatal("no unfinished mark after the wait ran out")
	}
	f.setStates("Shutdown")
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.BootUnfinished() {
		t.Error("the unfinished mark survived Stop")
	}
	if st := s.BootStatus(t.Context()); st.State != "stopped" {
		t.Errorf("BootStatus after Stop = %+v, want stopped", st)
	}
}

func TestBootStatusDoesNotWaitForABootInFlight(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown", "Booting")
	h := holdBootstatus(f)
	done := make(chan error, 1)
	go func() { done <- s.Boot(t.Context()) }()
	<-h.entered

	st := s.BootStatus(t.Context()) // ensureBooted holds bootMu throughout
	if st.State != "booting" || st.ElapsedMs <= 0 {
		t.Errorf("BootStatus during a boot = %+v, want booting with elapsedMs", st)
	}
	f.setStates("Booted")
	h.let()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st := s.BootStatus(t.Context()); st.State != "up" || !st.BootCompleted || st.ElapsedMs != 0 {
		t.Errorf("BootStatus after the boot = %+v, want up", st)
	}
}

func TestAShutdownListingDuringABootLeavesItBooting(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown")
	// The 5s listing lands before `simctl boot` takes.
	f.onBoot = func() { s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}) }
	h := holdBootstatus(f)
	done := make(chan error, 1)
	go func() { done <- s.Boot(t.Context()) }()
	<-h.entered

	if !s.BootUnfinished() {
		t.Error("a Shutdown listing during the boot cleared the unfinished mark")
	}
	if st := s.BootStatus(t.Context()); st.State != "booting" {
		t.Errorf("BootStatus = %+v, want booting", st)
	}
	h.let()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBootStatusReadsSimctl(t *testing.T) {
	cases := []struct {
		name, state string
		slow        bool
		want        string
		bootstatus  int
	}{
		{"shut down", "Shutdown", false, "stopped", 0},
		{"booted and finished", "Booted", false, "up", 1},
		{"booted and still finishing", "Booted", true, "booting", 1},
		{"booting", "Booting", false, "booting", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: c.state}, "")
			f := installFakeBoot(t, c.state)
			shortBootProbe(t, 50*time.Millisecond)
			if c.slow {
				f.ctxHook = func(ctx context.Context, args []string) error {
					if args[0] == "bootstatus" {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
			}
			st := s.BootStatus(t.Context())
			if st.State != c.want || st.SimState != c.state || st.ElapsedMs != 0 {
				t.Errorf("BootStatus = %+v, want %s", st, c.want)
			}
			if n := f.count("bootstatus"); n != c.bootstatus {
				t.Errorf("bootstatus calls = %d, want %d", n, c.bootstatus)
			}
			if st.AVD != "" || st.PID != 0 || st.Serial != "" || st.LogPath != "" {
				t.Errorf("BootStatus carries AVD fields: %+v", st)
			}
		})
	}
}

func TestBootThatEndsBeforeSimctlBootTakesClearsTheMark(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown")
	f.ctxHook = func(ctx context.Context, args []string) error {
		if args[0] == "boot" {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := s.Boot(ctx)
	if err == nil || strings.Contains(err.Error(), "still booting") {
		t.Errorf("Boot = %v, want the plain boot error", err)
	}
	if s.BootUnfinished() {
		t.Error("the unfinished mark is set though nothing is booting")
	}
}

// A Shutdown reading taken before a boot began is stale once the boot has
// started, whether it lands during the boot or after its wait ran out: it
// must not clear the mark, or a later Booted listing reads as finished.
func TestAShutdownReadBeforeABootDoesNotClearItsMark(t *testing.T) {
	var b bootTrack
	readAt := time.Now()
	b.begin()
	b.sawShutdown("Shutdown", readAt)
	if !b.unfinished() {
		t.Fatal("a reading from before the boot cleared the mark while it was in flight")
	}
	b.end()
	b.sawShutdown("Shutdown", readAt)
	if !b.unfinished() {
		t.Fatal("a reading from before the boot cleared the mark after its wait ran out")
	}
	b.sawShutdown("Shutdown", time.Now())
	if b.unfinished() {
		t.Error("a reading from after the boot ended left the mark set")
	}
}

// The listing that began before a boot and applies after the boot's wait ran
// out must not let the next Boot skip bootstatus -b.
func TestAStaleShutdownListingAfterATimedOutBootKeepsTheWait(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Shutdown", "Booting")
	h := holdBootstatus(f)

	listedAt := time.Now() // the 5s listing starts and reads Shutdown
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Boot(ctx); err == nil {
		t.Fatal("Boot with a held bootstatus returned no error")
	}
	s.UpdateListed(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, listedAt)
	if !s.BootUnfinished() {
		t.Fatal("a listing from before the boot cleared the unfinished mark")
	}
	s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"})
	f.setStates("Booted")
	h.let()
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("bootstatus"); n != 2 {
		t.Errorf("bootstatus calls = %d, want 2: the second Boot skipped the wait (verbs %q)", n, f.verbs())
	}
}
