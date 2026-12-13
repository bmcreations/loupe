package ios

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// simBootProbe bounds the `simctl bootstatus` (no -b) BootStatus runs on a
// Booted simulator: it returns in about 0.1s once the boot has finished, and
// blocks until then. A var so a test can shorten it.
var simBootProbe = time.Second

// bootTrack is what BootStatus and the boot handler read about a boot this
// server started, without bootMu, which a boot holds throughout.
type bootTrack struct {
	mu sync.Mutex
	// inFlight is set while ensureBooted is booting or waiting for a boot.
	inFlight bool
	// since is when a boot this server started began, until a `bootstatus -b`
	// wait for it completes; zero when there is none. A wait cut off by its
	// context leaves it set, so the next Boot waits again instead of trusting
	// a Booted listing.
	since time.Time
	// changed is when a boot last began or ended. A reading taken before it
	// is stale: it may predate the boot, or have been read mid-boot.
	changed time.Time
}

// begin records a boot starting, or a wait for an unfinished one resuming.
func (b *bootTrack) begin() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.since.IsZero() {
		b.since = now
	}
	b.inFlight, b.changed = true, now
}

// end records the boot in flight returning, finished or not.
func (b *bootTrack) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight, b.changed = false, time.Now()
}

// finish clears the mark: the boot's wait completed, or the boot in flight
// found nothing booting. Only the boot itself calls it.
func (b *bootTrack) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.since = time.Time{}
}

// unfinished reports whether a boot this server started has not finished.
func (b *bootTrack) unfinished() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.since.IsZero()
}

// snapshot returns inFlight and since together.
func (b *bootTrack) snapshot() (bool, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inFlight, b.since
}

// sawShutdown clears the unfinished mark on a Shutdown reading whose read
// began at readAt, unless a boot is in flight or began or ended since then.
// The mark is set before `simctl boot` takes, so a listing or probe can read
// Shutdown during a boot, and one that began before the boot can land after
// its wait ran out.
func (b *bootTrack) sawShutdown(state string, readAt time.Time) {
	if state != "Shutdown" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.inFlight && readAt.After(b.changed) {
		b.since = time.Time{}
	}
}

// BootUnfinished reports whether a boot this server started has not finished:
// one a caller's wait ran out on. The boot handler treats such a simulator as
// not running, whatever the listing says.
func (s *Simulator) BootUnfinished() bool { return s.boot.unfinished() }

// BootStatus implements target.BootReporter. It boots nothing and takes no
// lock a boot holds: one probe of simctl's state, plus a bounded `simctl
// bootstatus` once simctl says Booted. up here is what a POST waits for.
func (s *Simulator) BootStatus(ctx context.Context) target.BootStatus {
	st := target.BootStatus{Target: s.ID(), State: "stopped"}
	inFlight, since := s.boot.snapshot()
	readAt := time.Now()
	state, err := s.probeState(ctx)
	switch {
	case err != nil:
		if inFlight {
			st.State = "booting"
		}
	case state == "Booted":
		st.State, st.Paused = s.bootedStatus(ctx)
	case state == "Booting" || inFlight:
		st.State = "booting"
	default:
		s.boot.sawShutdown(state, readAt)
	}
	st.SimState = state
	st.ProcessAlive = state == "Booting" || state == "Booted"
	st.BootCompleted = st.State == "up"
	if st.State == "booting" && !since.IsZero() {
		st.ElapsedMs = max(1, time.Since(since).Milliseconds())
	}
	return st
}

// bootedStatus reads whether a Booted simulator is up. A poll is a read, not
// a use: it stamps nothing, and holds the simulator's lock, which a freeze on
// any server takes, so the simulator cannot freeze between the marker check
// and bootstatus, which would hang on it.
func (s *Simulator) bootedStatus(ctx context.Context) (state string, paused bool) {
	bctx, cancel := context.WithTimeout(ctx, simBootProbe)
	defer cancel()
	unlock, err := lockSim(bctx, s.UDID())
	if err != nil {
		return "booting", false
	}
	defer unlock()
	if Paused(s.UDID()) {
		// Frozen after a boot that finished: a status read must not wake it.
		return "up", true
	}
	if _, err := simctlBootStatus(bctx, s.UDID()); err != nil {
		return "booting", false
	}
	return "up", false
}

// bootFailed is the error for a `simctl boot` or `bootstatus -b` that failed.
// A wait that ran out reads the state once more: a simulator still booting gets a message on how to follow it and the
// mark stays, and one still shut down (the wait ended before `simctl boot`
// took) has nothing booting, so the mark is cleared.
func (s *Simulator) bootFailed(ctx context.Context, began time.Time, err error) error {
	if ctx.Err() == nil {
		return err
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), simProbeTimeout)
	defer cancel()
	state, perr := s.probeState(pctx)
	switch {
	case perr != nil:
		return err
	case state == "Shutdown":
		s.boot.finish()
		return err
	case state != "Booting" && state != "Booted":
		return err
	}
	return fmt.Errorf("%s is still booting after %s (simctl: %s). A first boot after a create or an OS update migrates data and can take minutes. "+
		"Watch it with GET /api/devices/boot?target=%s. Before driving it or shutting it down, POST /api/devices/boot again (wait up to 15m): "+
		"that answers 200 once the boot has finished",
		s.Label(), time.Since(began).Round(time.Second), state, s.ID())
}
