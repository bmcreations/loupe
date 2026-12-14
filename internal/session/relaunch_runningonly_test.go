package session

import (
	"context"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// A session a share opened running-only relaunches running-only too, so a
// bitrate change never boots a target that stopped since; an ordinary open
// relaunches unmarked, as before. The open's context is cancelled before the
// relaunch, the way a request's is, and the relaunch still runs: only the
// flag is kept, not the context.
func TestRelaunchKeepsARunningOnlyOpen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"running-only", true}, {"unmarked", false}} {
		t.Run(tc.name, func(t *testing.T) {
			tgt := &swapTarget{queue: []*swapStream{newSwapStream(), newSwapStream()}}
			ctx, cancel := context.WithCancel(context.Background())
			if tc.marked {
				ctx = target.WithRunningOnly(ctx)
			}
			s, err := Open(ctx, "test", tgt, target.Options{MaxFPS: 60, BitRate: 3_000_000})
			cancel()
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })

			if err := s.Relaunch(1_000_000); err != nil {
				t.Fatalf("relaunch: %v", err)
			}
			tgt.mu.Lock()
			marked := append([]bool(nil), tgt.marked...)
			tgt.mu.Unlock()
			if len(marked) != 2 || marked[0] != tc.marked || marked[1] != tc.marked {
				t.Fatalf("running-only per open = %v, want [%v %v]", marked, tc.marked, tc.marked)
			}
		})
	}
}
