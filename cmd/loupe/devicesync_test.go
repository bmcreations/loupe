package main

import (
	"context"
	"sync"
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
