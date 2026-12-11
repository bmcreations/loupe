package ios

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

var _ target.Pusher = (*Simulator)(nil)

// Push implements target.Pusher with `simctl push`, the payload on stdin.
// simctl is run with no shell, bundle as its own argument.
//
// The app is probed first: nothing in simctl's help says a push to a bundle
// the simulator lacks fails, and one that exits 0 would answer 200 for a
// notification that went nowhere.
//
// An error here can quote the payload, so the caller must not trace or log
// it.
func (s *Simulator) Push(ctx context.Context, bundle string, payload []byte) error {
	if !ValidBundleID(bundle) {
		return fmt.Errorf("%q is not a bundle ID", bundle)
	}
	if err := s.requireBooted(); err != nil {
		return err
	}
	probeErr := simctlAppContainer(ctx, s.UDID(), bundle)
	if ctx.Err() != nil {
		// The probe used the deadline; simctl push never ran, so say so.
		return fmt.Errorf("app lookup: %w", ctx.Err())
	}
	if appContainerMissing(probeErr) {
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	out, err := simctlPush(ctx, s.UDID(), bundle, payload)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("simctl push: %w", ctx.Err())
	}
	reason := simctlReason(strings.TrimSpace(string(out)))
	if reason == "" {
		reason = err.Error()
	}
	return fmt.Errorf("simctl push: %s", reason)
}

// simctlPush and simctlAppContainer are vars so tests do not run simctl.
var simctlPush = func(ctx context.Context, udid, bundle string, payload []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "xcrun", "simctl", "push", udid, bundle, "-")
	cmd.Stdin = bytes.NewReader(payload)
	return cmd.CombinedOutput()
}

var simctlAppContainer = func(ctx context.Context, udid, bundle string) error {
	return exec.CommandContext(ctx, "xcrun", "simctl", "get_app_container", udid, bundle).Run()
}
