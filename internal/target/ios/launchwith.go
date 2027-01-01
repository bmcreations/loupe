package ios

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// A launch with extensions on a simulator is `simctl launch` with each
// extension's environment as SIMCTL_CHILD_ variables, which simctl hands to
// the app. A running app is terminated first, always: simctl only brings a
// running app to the front, and it would not load what the extension asked
// for. The camera shim rides along when an image is staged, its
// DYLD_INSERT_LIBRARIES joined with the extensions' rather than replaced.

// LaunchFacts implements target.LaunchInjector.
func (s *Simulator) LaunchFacts(ctx context.Context) (target.LaunchFacts, error) {
	info := s.Info()
	return target.LaunchFacts{Platform: target.LaunchIOSSimulator, UDID: info.UDID, IOSVersion: info.OSVersion}, nil
}

// LaunchWith implements target.LaunchInjector: it terminates bundle if it is
// running and launches it with the camera shim, when an image is staged,
// and every extension's environment.
func (s *Simulator) LaunchWith(ctx context.Context, bundle, activity string, exts []target.LaunchExtension) (*target.LaunchWithResult, error) {
	if err := s.CheckLaunch(bundle, activity); err != nil {
		return nil, err
	}
	for _, e := range exts {
		if err := e.Validate(target.LaunchIOSSimulator); err != nil {
			return nil, fmt.Errorf("extension %s: %w", e.Name, err)
		}
	}
	result, running, err := s.launchConfigured(ctx, bundle, nil, exts)
	if err != nil {
		return nil, err
	}
	pid := result.PID
	res := &target.LaunchWithResult{LaunchResult: target.LaunchResult{PID: pid}, Relaunched: running}
	for _, e := range exts {
		res.With = append(res.With, target.LaunchedExtension{Name: e.Name, PID: pid})
	}
	return res, nil
}

// simLaunchEnv is the SIMCTL_CHILD_ environment for a launch with the camera
// shim (when shim is set) and exts.
func simLaunchEnv(shim, cameraFile string, exts []target.LaunchExtension, extra ...string) ([]string, error) {
	var shims []string
	if shim != "" {
		shims = []string{shim}
	}
	return launchEnv("SIMCTL_CHILD_", append(shims, extra...), cameraFile, exts)
}

// launchEnv is the environment for a launch with the camera shims (when
// any are set) and exts, each key with prefix and sorted by key.
// DYLD_INSERT_LIBRARIES lists the shims first and then each extension's
// libraries in order, each once. Any other key two extensions both set is
// an error: one of them would silently lose.
func launchEnv(prefix string, shims []string, cameraFile string, exts []target.LaunchExtension) ([]string, error) {
	inserts := slices.Clone(shims)
	vars := map[string]string{}
	owner := map[string]string{}
	if cameraFile != "" {
		vars[target.ReservedLaunchEnv] = cameraFile
		owner[target.ReservedLaunchEnv] = "loupe's camera"
	}
	for _, e := range exts {
		keys := make([]string, 0, len(e.Env))
		for k := range e.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := e.Env[k]
			if k == target.InsertLibrariesKey {
				for _, lib := range strings.Split(v, ":") {
					if !slices.Contains(inserts, lib) {
						inserts = append(inserts, lib)
					}
				}
				continue
			}
			if by, ok := owner[k]; ok {
				return nil, fmt.Errorf("extension %s: %w: env %s is already set by %s", e.Name, target.ErrBadLaunchSpec, k, by)
			}
			vars[k] = v
			owner[k] = "extension " + e.Name
		}
	}
	if len(inserts) > 0 {
		vars[target.InsertLibrariesKey] = strings.Join(inserts, ":")
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, prefix+k+"="+vars[k])
	}
	return env, nil
}

var _ target.LaunchInjector = (*Simulator)(nil)

func (s *Simulator) launchConfigured(ctx context.Context, bundle string, arguments []string, exts []target.LaunchExtension) (*target.LaunchResult, bool, error) {
	file := s.stagedCamera()
	shim := ""
	if file != "" {
		var err error
		if shim, err = loupecamDylib(ctx); err != nil {
			return nil, false, err
		}
	}
	var extra []string
	var control string
	if ctx.Value(offlineLaunchKey{}) == true {
		lib, path, err := s.prepareOffline(ctx, bundle)
		if err != nil {
			return nil, false, err
		}
		control = path
		defer os.Remove(path)
		extra = append(extra, lib)
		exts = append(slices.Clone(exts), target.LaunchExtension{Name: "loupe offline", Env: map[string]string{"LOUPE_OFFLINE_FILE": control}})
	}
	env, err := simLaunchEnv(shim, file, exts, extra...)
	if err != nil {
		return nil, false, err
	}
	list, err := simAppList(ctx, s)
	if err != nil {
		return nil, false, err
	}
	running := pidForApp(list, bundle) > 0
	args := append([]string{"launch", "--terminate-running-process", s.UDID(), bundle}, arguments...)
	began := time.Now()
	out, err := simctlLaunchOn(ctx, s.UDID(), env, args...)
	if err != nil {
		return nil, false, s.launchFailed(ctx, bundle, out, err, began)
	}
	pid := simctlLaunchPid(string(out))
	if file != "" {
		s.noteShimmed(bundle, pid)
	}
	if control != "" {
		if err := s.confirmOffline(ctx, bundle, control, pid); err != nil {
			cmd := offlineCommand(false)
			if f, e := os.OpenFile(control, os.O_WRONLY, 0); e == nil {
				_, _ = f.WriteAt(cmd[:], 0)
				f.Close()
			}
			return nil, false, err
		}
	}
	return &target.LaunchResult{PID: pid}, running, nil
}
