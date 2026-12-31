package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// A physical iPhone's side of a ready wait. It reads the phone over USB and
// reports no drawn frame and no system prompt.

var _ target.ReadyHost = (*Device)(nil)

// ReadySample binds FrontApp and Inspect to one USB dump. The sampler
// calls them in order and drops the sample even if a deadline cuts it short.
func (d *Device) ReadySample() target.ReadyHost {
	return &phoneReadySample{Device: d}
}

type phoneReadySample struct {
	*Device
	ui  *target.UI
	err error
}

// Inspect must never fall back to Device.Inspect. A fresh dump could belong
// to another app, and ScreenSize below iOS 27 could launch the test runner.
func (s *phoneReadySample) Inspect(ctx context.Context) (*target.UI, error) {
	ui, err := s.ui, s.err
	s.ui, s.err = nil, nil
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ui == nil && err == nil {
		return nil, errors.New("no accessibility dump for this ready sample")
	}
	return ui, err
}

// CheckReady implements target.ReadyHost. The tree and the screen size both
// need the cable, and what reads them must be built; nothing is sent to the
// phone.
func (d *Device) CheckReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	info, bin := d.info, d.simcap
	d.mu.Unlock()
	if info.Transport != "wired" {
		return fmt.Errorf("%w: ready reads the accessibility tree over USB", ErrIOSStreamNeedsCable)
	}
	if bin == "" {
		return errors.New("simcap is not built (make simcap); ready needs it to read a physical iPhone")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(bin), simcapBridgeName)); err != nil {
		return fmt.Errorf("%s is not built (make simcap): %w", simcapBridgeName, err)
	}
	_, err := d.input(ctx)
	return err
}

// FrontApp implements target.ReadyHost: the bundle id of the app whose
// process the tree's root names, or "" when the tree names none or the
// process's executable is not inside exactly one listed app.
func (d *Device) FrontApp(ctx context.Context) (string, error) {
	return d.ReadySample().FrontApp(ctx)
}

func (s *phoneReadySample) FrontApp(ctx context.Context) (string, error) {
	ui, pid, err := s.phoneTree(ctx, s.readySize)
	s.ui, s.err = ui, err
	if err != nil || pid == 0 {
		return "", err
	}
	// Listed after the dump, never reused from AppAlive, so the pid is not
	// looked up among processes from before the tree.
	procs, err := s.readyProcesses(ctx)
	if err != nil {
		return "", err
	}
	exe, found := "", 0
	for _, p := range procs {
		if p.PID == pid {
			exe = p.Executable
			found++
		}
	}
	if found != 1 {
		return "", nil
	}
	var owners []string
	err = s.matchApps(ctx, func(apps map[string]string) bool {
		owners = owners[:0]
		for bundle, url := range apps {
			if mainExecutable(url, exe) {
				owners = append(owners, bundle)
			}
		}
		return len(owners) > 0
	})
	if err != nil || len(owners) != 1 {
		return "", err
	}
	return owners[0], nil
}

// AppAlive implements target.ReadyHost: whether the launched process, or with
// no pid any process, is still running pkg's own executable. An extension of
// the app does not count.
func (d *Device) AppAlive(ctx context.Context, pkg string, pid int) (bool, error) {
	procs, err := d.readyProcesses(ctx)
	if err != nil {
		return false, err
	}
	listed, alive := false, false
	err = d.matchApps(ctx, func(apps map[string]string) bool {
		url := apps[pkg]
		listed = url != ""
		for _, p := range procs {
			if (pid == 0 || p.PID == pid) && mainExecutable(url, p.Executable) {
				alive = true
			}
		}
		return alive
	})
	if err != nil {
		return false, err
	}
	if !listed {
		return false, fmt.Errorf("%w: %s", target.ErrAppNotInstalled, pkg)
	}
	return alive, nil
}

// readySize is the display size. ScreenSize asks the XCUITest runner below
// iOS 27, and starting that launches its app over the one being waited for,
// so there the size comes from CoreDevice through simcap.
func (d *Device) readySize(ctx context.Context) (int, int, error) {
	if !d.touchesViaRunner() {
		return d.ScreenSize(ctx)
	}
	in, err := d.input(ctx)
	if err != nil {
		return 0, 0, err
	}
	out, err := in.do(ctx, 0, "size")
	if err != nil {
		return 0, 0, failureCause(err)
	}
	var w, h int
	if _, err := fmt.Sscanf(out, "%d %d", &w, &h); err != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("simcap size: unexpected reply %q", out)
	}
	return w, h, nil
}

// readyProcesses is the phone's process list. An empty one is output that did
// not parse, not a phone with nothing running.
func (d *Device) readyProcesses(ctx context.Context) ([]phoneProc, error) {
	procs, err := d.processes(ctx)
	if err == nil && len(procs) == 0 {
		err = errors.New("devicectl listed no processes")
	}
	return procs, err
}

// matchApps runs match over the app list, and when the list kept from an
// earlier sample does not match, once more over a fresh one: an install moves
// an app's bundle. A match from the kept list holds, since a bundle's URL is
// unique to the install that made it.
func (d *Device) matchApps(ctx context.Context, match func(map[string]string) bool) error {
	d.mu.Lock()
	apps := d.readyApps
	d.mu.Unlock()
	if apps != nil && match(apps) {
		return nil
	}
	raw, err := d.listedApps(ctx, "--include-default-apps")
	if err != nil {
		return err
	}
	apps, err = parseAppURLs(raw)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.readyApps = apps
	d.mu.Unlock()
	match(apps)
	return nil
}

// parseAppURLs is each bundle's URL in devicectl's app list JSON, with a
// trailing slash.
func parseAppURLs(raw []byte) (map[string]string, error) {
	var v struct {
		Result struct {
			Apps []struct {
				Bundle string `json:"bundleIdentifier"`
				URL    string `json:"url"`
			} `json:"apps"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("devicectl apps: %w", err)
	}
	apps := map[string]string{}
	for _, a := range v.Result.Apps {
		if a.Bundle != "" && a.URL != "" {
			apps[a.Bundle] = strings.TrimSuffix(a.URL, "/") + "/"
		}
	}
	if len(apps) == 0 {
		return nil, errors.New("devicectl listed no apps")
	}
	return apps, nil
}

// mainExecutable reports whether exe sits directly in the app bundle at url,
// as an iOS app's own executable does and an extension's does not.
func mainExecutable(url, exe string) bool {
	name, ok := strings.CutPrefix(exe, url)
	return url != "" && ok && name != "" && !strings.Contains(name, "/")
}
