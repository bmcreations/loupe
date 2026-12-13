package main

import (
	"context"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

// pendingRetry is how often an emulator serial nothing has classified yet is
// looked at again. adb does not send a new listing when an emulator's shell
// comes up or its adbd starts answering getprop, so without a retry a serial
// would stay pending until some other device changed state.
const pendingRetry = 2 * time.Second

// deviceSync feeds adb listings through the name resolvers into the manager,
// and remembers the last listing so serials held pending can be tried again
// without asking adb for a new one (never poll `adb devices`; trap 33).
type deviceSync struct {
	names func(context.Context, []android.DeviceInfo) []android.DeviceInfo
	apply func([]android.DeviceInfo) (pending int)

	mu      sync.Mutex
	last    []android.DeviceInfo
	have    bool
	pending int
}

// listed applies a listing adb just sent, and returns it as resolved.
func (s *deviceSync) listed(ctx context.Context, ds []android.DeviceInfo) []android.DeviceInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = append(s.last[:0:0], ds...)
	s.have = true
	named := s.names(ctx, ds)
	s.pending = s.apply(named)
	return named
}

// retry applies the last listing again if it left any serial pending, and
// reports how many are still pending.
func (s *deviceSync) retry(ctx context.Context) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.have || s.pending == 0 {
		return s.pending
	}
	s.pending = s.apply(s.names(ctx, s.last))
	return s.pending
}

// reset forgets the last listing once track-devices has ended: it may no
// longer be true, and the next track-devices call sends a fresh one first.
func (s *deviceSync) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last, s.have, s.pending = nil, false, 0
}

// retryPending tries pending serials again every pendingRetry until ctx ends.
func (s *deviceSync) retryPending(ctx context.Context) {
	t := time.NewTicker(pendingRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.retry(ctx)
		}
	}
}
