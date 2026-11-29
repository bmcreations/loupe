package android

import (
	"context"
	"fmt"

	"github.com/bmcreations/loupe/internal/target"
)

// AppPID is pkg's main process ID, from pidof on the device.
func (t *Device) AppPID(ctx context.Context, pkg string) (int, error) {
	if !ValidPackageName(pkg) {
		return 0, fmt.Errorf("%w: %q is not a package name", target.ErrBadLaunchName, pkg)
	}
	return t.pidOf(ctx, pkg)
}

func (e *Emulator) AppPID(ctx context.Context, pkg string) (int, error) {
	in, done, err := e.running()
	if err != nil {
		return 0, err
	}
	defer done()
	return in.AppPID(ctx, pkg)
}
