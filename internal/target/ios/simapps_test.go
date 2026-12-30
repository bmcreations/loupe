package ios

import (
	"context"
	"errors"
	"testing"
)

func TestLaunchctlListFallback(t *testing.T) {
	newFakeProcs(t)
	t.Setenv("PATH", t.TempDir())
	s := &Simulator{info: SimInfo{UDID: udidA}}
	failed := errors.New("spawn failed")
	calls := 0
	simLaunchctl = func(_ context.Context, udid string, args ...string) ([]byte, error) {
		calls++
		if udid != udidA || len(args) != 1 || args[0] != "list" {
			t.Fatalf("launchctl on %s with %v", udid, args)
		}
		return nil, failed
	}
	_, err := s.launchctlList(t.Context())
	if !errors.Is(err, failed) || err.Error() != "launchctl list: spawn failed" || calls != 1 {
		t.Fatalf("got %v, %d calls, want wrapped spawn error and one call", err, calls)
	}
}
