package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/target/android"
)

// recorder stands in for the resolvers and the manager: names marks every
// emulator pending until answered is set, and apply counts what it is given.
type recorder struct {
	mu       sync.Mutex
	answered bool
	named    int
	applied  [][]android.DeviceInfo
}

func (r *recorder) names(_ context.Context, ds []android.DeviceInfo) []android.DeviceInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.named++
	out := append([]android.DeviceInfo(nil), ds...)
	for i := range out {
		if out[i].Emulator && r.answered {
			out[i].Class = android.EmulatorOther
		}
	}
	return out
}

func (r *recorder) apply(ds []android.DeviceInfo) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applied = append(r.applied, ds)
	n := 0
	for _, d := range ds {
		if d.Emulator && d.Class == android.EmulatorPending {
			n++
		}
	}
	return n
}

func (r *recorder) answer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answered = true
}

func (r *recorder) applies() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.applied)
}

var pendingEmu = android.DeviceInfo{Serial: "emulator-5560", State: "offline", Emulator: true, TransportID: "3"}

// adoptedEmu is an apksim engine's serial as adb lists it.
var adoptedEmu = android.DeviceInfo{Serial: "emulator-6100", State: "device", Emulator: true, TransportID: "7", Product: "droidsim_arm64", Device: "droidsim"}

// A retry re-applies the last listing adb sent, without a new one, until
// nothing in it is pending; then retries stop costing anything.
func TestRetryReappliesTheLastListingWhilePending(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.listed(ctx, []android.DeviceInfo{pendingEmu})
	if got := s.retry(ctx); got != 1 {
		t.Fatalf("retry pending = %d, want 1", got)
	}
	if r.applies() != 2 {
		t.Fatalf("applied %d times, want 2 (listing + retry)", r.applies())
	}
	if last := r.applied[1]; len(last) != 1 || last[0] != pendingEmu {
		t.Errorf("retry applied %+v, want the last listing", last)
	}

	r.answer()
	if got := s.retry(ctx); got != 0 {
		t.Fatalf("retry pending = %d after the answer, want 0", got)
	}
	n := r.applies()
	s.retry(ctx)
	s.retry(ctx)
	if r.applies() != n {
		t.Errorf("retried with nothing pending: %d applies, want %d", r.applies(), n)
	}
}

// A listing with nothing pending is not retried, and a new listing replaces
// the one a retry uses.
func TestRetryUsesTheNewestListing(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.listed(ctx, []android.DeviceInfo{{Serial: "ACME00000000001", State: "device", USB: true}})
	if got := s.retry(ctx); got != 0 || r.applies() != 1 {
		t.Fatalf("retry after a listing with nothing pending: pending %d, applies %d", got, r.applies())
	}
	next := pendingEmu
	next.State = "device"
	s.listed(ctx, []android.DeviceInfo{next})
	s.retry(ctx)
	if last := r.applied[len(r.applied)-1]; len(last) != 1 || last[0] != next {
		t.Errorf("retry applied %+v, want the newest listing", last)
	}
}

// Once track-devices ends the last listing may be stale, so nothing is
// retried until adb sends a new one.
func TestResetStopsRetriesUntilTheNextListing(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.listed(ctx, []android.DeviceInfo{pendingEmu})
	s.reset()
	if got := s.retry(ctx); got != 0 || r.applies() != 1 {
		t.Errorf("retry after reset: pending %d, applies %d; want 0, 1", got, r.applies())
	}
	s.listed(ctx, []android.DeviceInfo{pendingEmu})
	if got := s.retry(ctx); got != 1 {
		t.Errorf("retry after a new listing: pending %d, want 1", got)
	}
}

// The track callback and the retry ticker run on different goroutines.
func TestListedAndRetryAreSafeTogether(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s.listed(ctx, []android.DeviceInfo{pendingEmu})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s.retry(ctx)
				if j%10 == 0 {
					s.reset()
				}
			}
		}()
	}
	wg.Wait()
}

// A replay applies the last listing even when nothing in it was pending: an
// adopted apksim engine's serial was dropped as an external droidsim
// instance, so no retry would ever offer it to its new owner.
func TestReplayAppliesTheLastListingWithNothingPending(t *testing.T) {
	r := &recorder{answered: true}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	listing := []android.DeviceInfo{adoptedEmu}
	s.listed(ctx, listing)
	s.replay(ctx)
	if r.applies() != 2 {
		t.Fatalf("applied %d times, want 2 (listing + replay)", r.applies())
	}
	if last := r.applied[1]; len(last) != 1 || last[0].Serial != adoptedEmu.Serial {
		t.Errorf("replay applied %+v, want the last listing", last)
	}
}

// Before any listing, and once track-devices has ended, there is nothing to
// replay: the next track-devices call sends a fresh listing first.
func TestReplayWithoutAListingDoesNothing(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.replay(ctx)
	s.listed(ctx, []android.DeviceInfo{adoptedEmu})
	s.reset()
	s.replay(ctx)
	if r.applies() != 1 {
		t.Errorf("applied %d times, want 1 (the listing only)", r.applies())
	}
}

// A replay keeps the pending count it gets back, so retries carry on for a
// serial it left pending.
func TestReplayKeepsThePendingCount(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.listed(ctx, []android.DeviceInfo{{Serial: "ACME00000000001", State: "device", USB: true}})
	s.mu.Lock()
	s.last = []android.DeviceInfo{pendingEmu}
	s.mu.Unlock()
	s.replay(ctx)
	if got := s.retry(ctx); got != 1 {
		t.Errorf("retry after a replay that left a serial pending = %d, want 1", got)
	}
}

// Ending a tracking session forgets what the resolvers remember: adb's next
// server can hand the same transport_id to a different emulator on the same
// port, and a remembered answer would skip asking it.
func TestResetForgetsResolverAnswers(t *testing.T) {
	r := &recorder{}
	forgot := 0
	s := &deviceSync{names: r.names, apply: r.apply, forget: func() { forgot++ }}
	s.listed(context.Background(), []android.DeviceInfo{pendingEmu})
	s.reset()
	if forgot != 1 {
		t.Errorf("forget called %d times on reset, want 1", forgot)
	}
}

// A pending serial is tried again for as long as it stays pending, offline
// throughout: there is no give-up count.
func TestPendingRetryHasNoLimitWhileOffline(t *testing.T) {
	r := &recorder{}
	s := &deviceSync{names: r.names, apply: r.apply}
	ctx := context.Background()

	s.listed(ctx, []android.DeviceInfo{pendingEmu})
	for i := 0; i < 100; i++ {
		if got := s.retry(ctx); got != 1 {
			t.Fatalf("retry %d: pending = %d, want 1", i, got)
		}
	}
	if r.applies() != 101 {
		t.Errorf("applied %d times, want 101", r.applies())
	}
}

// Replay, reset and forget run beside the track callback and the retry
// ticker; forget must not run while a listing is being applied.
func TestReplayResetAndListedAreSafeTogether(t *testing.T) {
	r := &recorder{}
	var applying, overlaps atomic.Int32
	apply := func(ds []android.DeviceInfo) int {
		applying.Add(1)
		defer applying.Add(-1)
		return r.apply(ds)
	}
	s := &deviceSync{names: r.names, apply: apply, forget: func() {
		if applying.Load() != 0 {
			overlaps.Add(1)
		}
	}}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s.listed(ctx, []android.DeviceInfo{pendingEmu, adoptedEmu})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s.replay(ctx)
				s.retry(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				s.reset()
			}
		}()
	}
	wg.Wait()
	if n := overlaps.Load(); n != 0 {
		t.Errorf("forget ran during an apply %d times", n)
	}
}
