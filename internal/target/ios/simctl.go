package ios

import (
	"context"
	"os"
	"os/exec"
)

// Every simctl command that reaches inside an existing simulator goes
// through this file. The guarded doors (simctlCmd, simctlOn, launchctlOn,
// simctlLaunchOn, simctlArgv) call wake first and hand its error back the
// way the command's own error would come; the list doors never wake, so
// listing simulators or reading their state cannot start one. simctl_door_test.go
// fails the build on a simctl command assembled anywhere else.

// The seams below run simctl without waking. Tests replace them; production
// code reaches them only through the doors.
var (
	defaultSimctl = func(ctx context.Context, args ...string) ([]byte, error) {
		return xcrunSimctl(ctx, args...).CombinedOutput()
	}
	simctl = defaultSimctl

	// simLaunchctl runs launchctl inside the simulator.
	simLaunchctl = func(ctx context.Context, udid string, args ...string) ([]byte, error) {
		return xcrunSimctl(ctx, append([]string{"spawn", udid, "launchctl"}, args...)...).Output()
	}

	// simctlLaunch runs simctl with env added to loupe's own.
	simctlLaunch = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		cmd := xcrunSimctl(ctx, args...)
		cmd.Env = append(os.Environ(), env...)
		return cmd.CombinedOutput()
	}
)

// xcrunSimctl builds `xcrun simctl args...` without waking anything.
func xcrunSimctl(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "xcrun", append([]string{"simctl"}, args...)...)
}

// wake readies the simulator for a command that reaches inside it. It does
// nothing yet. A var so tests can make it fail.
var wake = func(ctx context.Context, udid string) error {
	return nil
}

// simctlCmd builds `xcrun simctl args...` for a command inside the simulator
// udid names; args carry the udid where simctl wants it. A failed wake is set
// as the command's Err, so Run, Output, CombinedOutput and Start return it.
func simctlCmd(ctx context.Context, udid string, args ...string) *exec.Cmd {
	err := wake(ctx, udid)
	cmd := xcrunSimctl(ctx, args...)
	if err != nil {
		cmd.Err = err
	}
	return cmd
}

// simctlArgv is xcrun's argv for a simctl command inside udid's simulator,
// for callers that start the process themselves.
func simctlArgv(ctx context.Context, udid string, args ...string) ([]string, error) {
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return append([]string{"simctl"}, args...), nil
}

// simctlOn runs simctl through the simctl seam, stdout and stderr combined.
func simctlOn(ctx context.Context, udid string, args ...string) ([]byte, error) {
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simctl(ctx, args...)
}

// launchctlOn runs launchctl inside udid's simulator, stdout only.
func launchctlOn(ctx context.Context, udid string, args ...string) ([]byte, error) {
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simLaunchctl(ctx, udid, args...)
}

// simctlLaunchOn runs simctl with env added, through the simctlLaunch seam.
func simctlLaunchOn(ctx context.Context, udid string, env []string, args ...string) ([]byte, error) {
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simctlLaunch(ctx, env, args...)
}

// simctlList runs `simctl list args...`, stdout only. It never wakes.
func simctlList(ctx context.Context, args ...string) ([]byte, error) {
	return xcrunSimctl(ctx, append([]string{"list"}, args...)...).Output()
}

// simctlListSeam runs `simctl list args...` through the simctl seam, stdout
// and stderr combined. It never wakes.
func simctlListSeam(ctx context.Context, args ...string) ([]byte, error) {
	return simctl(ctx, append([]string{"list"}, args...)...)
}
