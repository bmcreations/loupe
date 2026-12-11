package target

import "context"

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
