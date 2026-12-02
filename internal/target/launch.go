package target

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Launcher is implemented by targets that can open an installed app.
// Synthetic cannot, so this is deliberately not part of Target.
type Launcher interface {
	// Launch opens app: an Android package or an iOS bundle ID. activity
	// names an Android activity to start instead of the package's launcher
	// one, either qualified or starting with "."; empty means the launcher
	// activity.
	Launch(ctx context.Context, app, activity string) (*LaunchResult, error)

	// CheckLaunch is Launch's name check alone, with no I/O, so a request
	// naming nothing launchable is a 400 before arbitration rather than a
	// 409 humanHeld that a retry cannot fix. It wraps ErrBadLaunchName.
	CheckLaunch(app, activity string) error
}

// LaunchResult says what came to the front. Activity is the component the
// device reports as started, which for a trampoline launcher activity is
// not the one asked for; it is empty where the target cannot tell.
type LaunchResult struct {
	Activity string
	// TimedOut is am's "Status: timeout": the activity was started and
	// had not drawn when am stopped waiting.
	TimedOut bool
	// PID is the launched app's process ID on the target, or 0 where the
	// target cannot tell.
	PID int
}

var (
	// ErrAppNotInstalled is a launch of a package the device does not have.
	ErrAppNotInstalled = errors.New("app is not installed")
	// ErrBadLaunchName is a package, bundle ID or activity that failed its
	// pattern check, so nothing was sent to the target.
	ErrBadLaunchName = errors.New("bad launch name")
	// ErrBadLaunchOptions is launch arguments, environment or relaunch that
	// failed a check or that the target cannot take, so nothing was sent to
	// the target.
	ErrBadLaunchOptions = errors.New("bad launch options")
)

// LaunchOptions is what a launch asks for beyond the app's name.
type LaunchOptions struct {
	// Args are the app's process arguments, each its own argv entry.
	Args []string
	// Env is set in the app's environment, by the rules an extension's env
	// follows (docs/extensions.md, "Launch-time injection").
	Env map[string]string
	// Relaunch stops a running app first, so the launch starts a new
	// process rather than bringing the running one to the front.
	Relaunch bool
}

// Empty reports whether o asks for nothing beyond a plain launch.
func (o LaunchOptions) Empty() bool {
	return len(o.Args) == 0 && len(o.Env) == 0 && !o.Relaunch
}

const (
	maxLaunchArgs   = 64
	maxLaunchArgLen = 1024
)

// Check validates o with no I/O. Errors wrap ErrBadLaunchOptions.
func (o LaunchOptions) Check() error {
	if len(o.Args) > maxLaunchArgs {
		return fmt.Errorf("%w: %d args, at most %d", ErrBadLaunchOptions, len(o.Args), maxLaunchArgs)
	}
	for i, a := range o.Args {
		if len(a) > maxLaunchArgLen {
			return fmt.Errorf("%w: arg %d is %d bytes, at most %d", ErrBadLaunchOptions, i, len(a), maxLaunchArgLen)
		}
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("%w: arg %d holds a NUL", ErrBadLaunchOptions, i)
		}
	}
	if err := checkLaunchEnv(o.Env, nil, false); err != nil {
		// The rules are an extension's, but the env is the request's own.
		return fmt.Errorf("%w: %s", ErrBadLaunchOptions, strings.TrimPrefix(err.Error(), ErrBadLaunchSpec.Error()+": "))
	}
	return nil
}

// OptionLauncher is implemented by launchers that can start an app with
// LaunchOptions.
type OptionLauncher interface {
	// CheckLaunchOptions is LaunchWithOptions' check of o alone, with no
	// I/O, so options the target cannot take are a 400 before
	// arbitration. It wraps ErrBadLaunchOptions.
	CheckLaunchOptions(o LaunchOptions) error

	// LaunchWithOptions opens app as Launch does, with o. relaunched says
	// a running process was stopped first.
	LaunchWithOptions(ctx context.Context, app, activity string, o LaunchOptions) (res *LaunchResult, relaunched bool, err error)
}
