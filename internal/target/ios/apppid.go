package ios

import (
	"context"
	"fmt"

	"github.com/bmcreations/loupe/internal/target"
)

// AppPID is bundle's process ID as this simulator's own launchd lists it,
// so a pid can never be another simulator's copy of the same app.
func (s *Simulator) AppPID(ctx context.Context, bundle string) (int, error) {
	if !ValidBundleID(bundle) {
		return 0, fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, bundle)
	}
	list, err := s.launchctlList(ctx)
	if err != nil {
		return 0, err
	}
	pid := pidForApp(list, bundle)
	if pid == 0 {
		return 0, fmt.Errorf("%w: %s", target.ErrAppNotRunning, bundle)
	}
	return pid, nil
}
