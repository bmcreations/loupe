package ios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// Every simctl command that reaches inside an existing simulator goes
// through this file. The guarded doors (simctlCmd, simctlOn, launchctlOn,
// launchctlList, simctlLaunchOn, simctlArgv) normally call wake first.
// Settings restores hold the freeze lock instead, without stamping a use.
// The simctl list doors never wake, so listing simulators or reading their
// state cannot start one. simctl_door_test.go fails the build on a simctl
// command assembled anywhere else.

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

// wake readies the simulator for a command that reaches inside it: it
// stamps the use and thaws a frozen simulator (simfreeze.go). A var so tests
// can make it fail.
var wake = wakeSim

// holdOn keeps udid from freezing while a synchronous command runs.
func holdOn(udid string) func() {
	if udid == "" {
		return func() {}
	}
	return holdSim(udid)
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
	if target.RestoringSettings(ctx) {
		// The freeze lock excludes both a freeze and a new idle shutdown
		// across servers. Neither wake nor releasing a normal hold is safe
		// here: both stamp .used, so recurring retries defeat both timers.
		unlock, err := lockSim(ctx, udid)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if Paused(udid) || stopping(udid) {
			return nil, fmt.Errorf("%w: %s is paused or stopping", ErrNotThawed, udid)
		}
		return simctl(ctx, args...)
	}
	defer holdOn(udid)()
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simctl(ctx, args...)
}

// launchctlOn runs launchctl inside udid's simulator, stdout only.
func launchctlOn(ctx context.Context, udid string, args ...string) ([]byte, error) {
	defer holdOn(udid)()
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simLaunchctl(ctx, udid, args...)
}

// launchctlList wakes and holds the simulator even when we can read its
// running jobs from the host without spawning launchctl.
func (s *Simulator) launchctlList(ctx context.Context) (string, error) {
	udid := s.UDID()
	if target.RestoringSettings(ctx) {
		// A background restore must not reset the simulator's idle timer.
		unlock, err := lockSim(ctx, udid)
		if err != nil {
			return "", err
		}
		defer unlock()
		if Paused(udid) || stopping(udid) {
			return "", ErrNotThawed
		}
		out, err := launchctlPassive(ctx, udid, "list")
		return string(out), err
	}
	defer holdOn(udid)()
	err := wake(ctx, udid)
	if err == nil {
		if list, ok := simulatorJobs(udid); ok && ctx.Err() == nil {
			return list, nil
		}
		var out []byte
		out, err = simLaunchctl(ctx, udid, "list")
		if err == nil {
			return string(out), nil
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// A killed process reports only "signal: killed".
		return "", errors.New("launchctl list: timed out waiting for the simulator")
	}
	return "", fmt.Errorf("launchctl list: %w", err)
}

// launchctlPassive runs launchctl inside udid's simulator without waking it
// or stamping a use, for work nobody asked for, such as the camera sync a
// listing starts. On a frozen simulator it would hang, so the caller holds
// the simulator's lock and checks Paused first, as simctlHubFlag's does.
func launchctlPassive(ctx context.Context, udid string, args ...string) ([]byte, error) {
	return simLaunchctl(ctx, udid, args...)
}

// simctlLaunchOn runs simctl with env added, through the simctlLaunch seam.
func simctlLaunchOn(ctx context.Context, udid string, env []string, args ...string) ([]byte, error) {
	defer holdOn(udid)()
	if err := wake(ctx, udid); err != nil {
		return nil, err
	}
	return simctlLaunch(ctx, env, args...)
}

// simctlList runs `simctl list args...`, stdout only. It never wakes.
func simctlList(ctx context.Context, args ...string) ([]byte, error) {
	defer beginListing(args)()
	return xcrunSimctl(ctx, append([]string{"list"}, args...)...).Output()
}

// simctlListSeam runs `simctl list args...` through the simctl seam, stdout
// and stderr combined. It never wakes.
func simctlListSeam(ctx context.Context, args ...string) ([]byte, error) {
	defer beginListing(args)()
	return simctl(ctx, append([]string{"list"}, args...)...)
}

// simctlBootStatus and simctlHubFlag are the two reads that run through the
// simctl seam without waking or stamping a use: a boot-status poll, and the
// Device Hub check before a freeze. On a frozen simulator either would hang,
// so the caller holds the simulator's lock and checks Paused first.
func simctlBootStatus(ctx context.Context, udid string) ([]byte, error) {
	return simctl(ctx, "bootstatus", udid)
}

func simctlHubFlag(ctx context.Context, udid string) ([]byte, error) {
	return simctl(ctx, "spawn", udid, "notifyutil", "-g", hubFlag)
}

// simctlNaming reports whether a process command line is a simctl command
// naming udid, so a freeze can see one still running from any server.
func simctlNaming(cmdline, udid string) bool {
	f := strings.Fields(cmdline)
	isSimctl, names := false, false
	for _, a := range f {
		if a == "simctl" || filepath.Base(a) == "simctl" {
			isSimctl = true
		}
		if a == udid {
			names = true
		}
	}
	return isSimctl && names
}
