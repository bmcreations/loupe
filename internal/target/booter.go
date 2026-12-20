package target

import (
	"context"
	"errors"
)

// ErrNotRunning is what Open returns, wrapped, for a context marked
// WithRunningOnly when the target would have to boot first.
var ErrNotRunning = errors.New("target is not running")

type runningOnlyKey struct{}

// WithRunningOnly marks ctx so that Open, and anything else that would boot
// a target, refuses instead with ErrNotRunning. A target checks it under the
// lock its boot path holds, so a shutdown between a caller's own check and
// the open cannot turn into a boot. It survives context.WithoutCancel.
func WithRunningOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, runningOnlyKey{}, true)
}

// RunningOnly reports whether ctx was marked by WithRunningOnly.
func RunningOnly(ctx context.Context) bool {
	on, _ := ctx.Value(runningOnlyKey{}).(bool)
	return on
}

type explicitStartKey struct{}

// WithExplicitStart marks ctx so a peer relay sends QUICOpen.Start=true on
// this open, lifting the owner's shut-down reopen guard after an explicit
// Start on the hub. Ordinary reconnects leave it unset so both hub and
// owner guards stay in force.
func WithExplicitStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, explicitStartKey{}, true)
}

// ExplicitStart reports whether ctx was marked by WithExplicitStart.
func ExplicitStart(ctx context.Context) bool {
	on, _ := ctx.Value(explicitStartKey{}).(bool)
	return on
}

// Booter reports whether opening a target will trigger a boot rather than
// join something already running. It is optional -- implemented only by
// Emulator -- because a physical device or the synthetic target never boots
// anything on Open, and a target that cannot say so is not a Booter at all
// rather than one that always answers false.
type Booter interface {
	BootsOnOpen() bool
}

// StateRefresher is a target whose running state comes from a periodic
// listing and can be re-read on demand. RefreshState corrects a target the
// listing still calls running; it never marks one running.
type StateRefresher interface {
	RefreshState(ctx context.Context)
}
