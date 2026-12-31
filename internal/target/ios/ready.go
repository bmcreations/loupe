package ios

import (
	"context"
	"errors"

	"github.com/bmcreations/loupe/internal/target"
)

var _ target.ReadyHost = (*Simulator)(nil)

const springBoardBundleID = "com.apple.springboard"

// CheckReady implements target.ReadyHost: every simulator can be waited on,
// so it sends nothing to it and boots nothing.
func (s *Simulator) CheckReady(context.Context) error { return nil }

// FrontApp implements target.ReadyHost. Unlike frontApp it names SpringBoard
// and returns a failed read.
func (s *Simulator) FrontApp(ctx context.Context) (string, error) {
	if err := s.requireBooted(); err != nil {
		return "", err
	}
	pid, err := s.input().do(ctx, 0, "front")
	if err != nil {
		return "", err
	}
	list, err := s.launchctlList(ctx)
	if err != nil {
		return "", err
	}
	if pid != "" && pid == springBoardIn(list) {
		return springBoardBundleID, nil
	}
	return appForPid(list, pid), nil
}

// AppAlive implements target.ReadyHost. Another pid for pkg means the process
// the launch started is gone, as no pid for it does.
func (s *Simulator) AppAlive(ctx context.Context, pkg string, pid int) (bool, error) {
	got, err := s.AppPID(ctx, pkg)
	if errors.Is(err, target.ErrAppNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pid == 0 || got == pid, nil
}
