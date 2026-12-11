package ios

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// appContainerMissing reports whether get_app_container failed because the
// app is not installed, which it signals with exit status 2 (ENOENT). A
// simulator that is not booted, a bad UDID or a missing xcrun exit with
// something else.
func appContainerMissing(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 2
}

// bundleIDRE is the characters Apple allows in a bundle ID. simctl gets it
// as its own exec argument with no shell between, so this is a sanity check
// on the request rather than a quoting guard.
var bundleIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

// Launch opens an installed app on the simulator by bundle ID, booting
// nothing: a simulator that is not running fails in simctl. iOS has no
// activities, so naming one is an error rather than ignored.
func (s *Simulator) Launch(ctx context.Context, bundle, activity string) (*target.LaunchResult, error) {
	if err := s.CheckLaunch(bundle, activity); err != nil {
		return nil, err
	}
	began := time.Now()
	handled, out, err := s.cameraLaunch(ctx, bundle)
	if !handled {
		out, err = exec.CommandContext(ctx, "xcrun", "simctl", "launch", s.UDID(), bundle).CombinedOutput()
	}
	if errors.Is(err, target.ErrCameraShim) {
		return nil, err
	}
	if err != nil {
		return nil, s.launchFailed(ctx, bundle, out, err, began)
	}
	// Both launches above are `simctl launch`, which prints "bundle: pid".
	return &target.LaunchResult{PID: simctlLaunchPid(string(out))}, nil
}

// Terminate implements target.Terminator with `simctl terminate`. simctl
// exits 3, "found nothing to terminate", both for an app that is not running
// and for one that is not installed, so the app's container tells the two
// apart: the first is success and the second is ErrAppNotInstalled.
func (s *Simulator) Terminate(ctx context.Context, bundle string) error {
	if err := s.CheckLaunch(bundle, ""); err != nil {
		return err
	}
	if err := s.requireBooted(); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "xcrun", "simctl", "terminate", s.UDID(), bundle).CombinedOutput()
	if err == nil {
		return nil
	}
	if !nothingToTerminate(err) || ctx.Err() != nil {
		return fmt.Errorf("simctl terminate %s: %w: %s", bundle, err, strings.TrimSpace(string(out)))
	}
	if appContainerMissing(exec.CommandContext(ctx, "xcrun", "simctl", "get_app_container", s.UDID(), bundle).Run()) && ctx.Err() == nil {
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	return nil
}

// nothingToTerminate reports whether `simctl terminate` failed with exit
// status 3 (ESRCH), its answer when no process of the app is running.
func nothingToTerminate(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 3
}

// launchFailed words a failed `simctl launch` of bundle that began at began.
func (s *Simulator) launchFailed(ctx context.Context, bundle string, out []byte, err error, began time.Time) error {
	// A launch cut off by the request's deadline dies by SIGKILL, and
	// "signal: killed" says nothing about why. The wait is the deadline's,
	// not simctl's, so name it.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("simctl launch %s: timed out after %s", bundle, launchWaited(time.Since(began)))
	}
	// simctl's error for a missing app is FBSOpenApplicationService code
	// 4, "The request to open ... failed", which names no cause. Asking
	// for the app's container does: on loupe-probe it exits 2 with
	// ENOENT for a bundle that is not installed and 0 for Settings.
	// Any other failure of that check says nothing about the app, so the
	// launch's own error stands.
	if appContainerMissing(exec.CommandContext(ctx, "xcrun", "simctl", "get_app_container", s.UDID(), bundle).Run()) && ctx.Err() == nil {
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	return fmt.Errorf("simctl launch %s: %w: %s", bundle, err, strings.TrimSpace(string(out)))
}

// launchWaited words how long a launch ran before its deadline ended it:
// whole seconds from one second up, milliseconds below.
func launchWaited(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	return d.Round(time.Millisecond)
}

// CheckLaunchOptions implements target.OptionLauncher: a simulator takes
// args, env and relaunch.
func (s *Simulator) CheckLaunchOptions(o target.LaunchOptions) error { return o.Check() }

// LaunchWithOptions implements target.OptionLauncher. Any option starts a
// new process, terminating a running one first: simctl only brings a
// running app to the front, and that process never sees the arguments or
// the environment. The camera shim rides along when an image is staged, as
// it does for a launch with extensions.
func (s *Simulator) LaunchWithOptions(ctx context.Context, bundle, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	if err := s.CheckLaunch(bundle, activity); err != nil {
		return nil, false, err
	}
	if err := o.Check(); err != nil {
		return nil, false, err
	}
	if o.Empty() {
		res, err := s.Launch(ctx, bundle, activity)
		return res, false, err
	}
	file := s.stagedCamera()
	shim := ""
	if file != "" {
		var err error
		if shim, err = loupecamDylib(ctx); err != nil {
			return nil, false, err
		}
	}
	// The request's env goes through simLaunchEnv as if it were an
	// extension's, so DYLD_INSERT_LIBRARIES joins the shim's. Check
	// refused LOUPE_CAMERA_FILE, the one key it could collide on.
	var exts []target.LaunchExtension
	if len(o.Env) > 0 {
		exts = []target.LaunchExtension{{Name: "launch", Env: o.Env}}
	}
	env, err := simLaunchEnv(shim, file, exts)
	if err != nil {
		return nil, false, err
	}
	list, err := simAppList(ctx, s)
	if err != nil {
		return nil, false, err
	}
	running := pidForApp(list, bundle) > 0
	args := append([]string{"launch", "--terminate-running-process", s.UDID(), bundle}, o.Args...)
	began := time.Now()
	out, err := simctlLaunch(ctx, env, args...)
	if err != nil {
		return nil, false, s.launchFailed(ctx, bundle, out, err, began)
	}
	pid := simctlLaunchPid(string(out))
	if file != "" {
		s.noteShimmed(bundle, pid)
	}
	return &target.LaunchResult{PID: pid}, running, nil
}

var _ target.OptionLauncher = (*Simulator)(nil)

// CheckLaunch implements Launcher.
func (s *Simulator) CheckLaunch(bundle, activity string) error {
	if activity != "" {
		return fmt.Errorf("%w: a simulator app has no activities to name", target.ErrBadLaunchName)
	}
	if !bundleIDRE.MatchString(bundle) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, bundle)
	}
	return nil
}
