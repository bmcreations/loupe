package apksim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// apksimPackages is the part of the sandbox's data/system/packages.json
// that InstalledApps and launcherActivity read. apksim writes the file on
// install, so it can be read with the simulator stopped.
type apksimPackages struct {
	Packages []apksimPackage `json:"packages"`
}

type apksimPackage struct {
	PackageName string `json:"packageName"`
	Label       string `json:"label"`
	VersionName string `json:"versionName"`
	VersionCode int    `json:"versionCode"`
	Activities  []struct {
		Name     string `json:"name"`
		Main     bool   `json:"main"`
		Launcher bool   `json:"launcher"`
	} `json:"activities"`
}

// launcher is the activity a package-only launch starts: the first MAIN
// LAUNCHER activity, else the first MAIN one, which is what apksim's own
// launch picks with no activity named. Empty when there is neither.
func (p apksimPackage) launcher() string {
	for _, act := range p.Activities {
		if act.Main && act.Launcher {
			return act.Name
		}
	}
	for _, act := range p.Activities {
		if act.Main {
			return act.Name
		}
	}
	return ""
}

// validLauncher reports whether act, a package's launcher() answer, is one a
// package-only launch would start. InstalledApps' Launchable and
// launcherActivity both use it, so a listing never offers a launch that
// launcherActivity then refuses.
func validLauncher(act string) bool {
	return act != "" && android.ValidActivityName(act)
}

func (a *Target) packagesPath() string {
	return filepath.Join(a.rt.cfg.Store.SandboxDir(a.name), "data", "system", "packages.json")
}

// readPackages reads packages.json. A missing file is no packages: a
// sandbox before its first install has none. A file that does not parse is
// read once more, in case it was read mid-write.
func (a *Target) readPackages() ([]apksimPackage, error) {
	path := a.packagesPath()
	var lastErr error
	for range 2 {
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("apksim %s: read installed packages: %w", a.name, err)
		}
		var p apksimPackages
		if lastErr = json.Unmarshal(b, &p); lastErr == nil {
			return p.Packages, nil
		}
	}
	return nil, fmt.Errorf("apksim %s: parse %s: %w", a.name, path, lastErr)
}

// InstalledApps implements target.AppLister from the sandbox's
// packages.json, so it needs no running simulator and sends nothing over
// the control connection.
func (a *Target) InstalledApps(ctx context.Context) ([]target.InstalledApp, error) {
	pkgs, err := a.readPackages()
	if err != nil {
		return nil, err
	}
	apps := []target.InstalledApp{}
	for _, p := range pkgs {
		if p.PackageName == "" || p.PackageName == "android" {
			continue
		}
		apps = append(apps, target.InstalledApp{
			Package:     p.PackageName,
			Label:       p.Label,
			VersionName: p.VersionName,
			VersionCode: p.VersionCode,
			Launchable:  validLauncher(p.launcher()),
		})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Package < apps[j].Package })
	return apps, nil
}

// launcherActivity names the activity a launch of pkg with no activity
// starts. It reads packages.json because `cmd package resolve-activity`,
// which Android targets use, is broken on apksim.
func (a *Target) launcherActivity(pkg string) (string, error) {
	pkgs, err := a.readPackages()
	if err != nil {
		return "", err
	}
	for _, p := range pkgs {
		if p.PackageName != pkg {
			continue
		}
		act := p.launcher()
		if act == "" {
			return "", fmt.Errorf("%w: %s", android.ErrNoLaunchActivity, pkg)
		}
		if !validLauncher(act) {
			return "", fmt.Errorf("apksim %s: %s lists launcher activity %q, which is not a class name", a.name, pkg, act)
		}
		return act, nil
	}
	return "", fmt.Errorf("%w: %s", target.ErrAppNotInstalled, pkg)
}

// ForegroundApp implements target.AppInfo. A running simulator with no
// engine has no app up and answers an empty App. With an engine, the app is
// the first shown window's activity from `windows`, or failing that the
// component the last launch of this run sent. It does not mark the target
// used, so a client polling it does not hold off the idle stop.
func (a *Target) ForegroundApp(ctx context.Context) (*target.App, error) {
	run := a.proc.current()
	if run == nil || a.proc.Status().State != "running" {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, a.name)
	}
	scan, err := a.proc.scanEngines()
	if err != nil {
		return nil, err
	}
	switch n := len(scan.own); {
	case n == 0:
		return &target.App{}, nil
	case n > 1:
		return nil, fmt.Errorf("apksim %s runs %d engines (pids %v); which app is on screen is not known", a.name, n, scan.own)
	}
	sent := appOf(apksimLaunchStateOf(a.proc).lastSent(run))
	// Before the engine accepts, an adb launch holds the control turn, so
	// asking would wait behind it.
	if a.proc.engineUp(run).IsZero() {
		if sent != nil {
			return sent, nil
		}
		return nil, fmt.Errorf("apksim %s: an engine is starting and its app is not known yet", a.name)
	}
	ctl, err := a.ctl()
	if err != nil {
		return nil, err
	}
	// Detached: ctx bounds only the wait in line, so a poll its client gave
	// up on leaves the queue instead of delaying input behind a launch. Once
	// sent, the connection's own 2 s deadline bounds it, since a client that
	// leaves mid-reply would otherwise drop the connection input and video
	// share.
	out, err := ctl.DoDetached(ctx, "windows")
	if err != nil {
		return nil, fmt.Errorf("apksim %s: windows: %w", a.name, err)
	}
	c := windowsActivity(out)
	if app := appOf(c); app != nil {
		return app, nil
	}
	if c != "" {
		// A bare class name: the package that lists it.
		if app := a.appOfClass(c); app != nil {
			return app, nil
		}
	}
	if sent != nil {
		return sent, nil
	}
	if c != "" {
		return nil, fmt.Errorf("apksim %s: the shown window's activity %q names no installed package", a.name, c)
	}
	return nil, fmt.Errorf("apksim %s: an engine runs with no app window shown", a.name)
}

// appOfClass finds the installed package that lists activity class, nil
// when none or more than one does.
func (a *Target) appOfClass(class string) *target.App {
	pkgs, err := a.readPackages()
	if err != nil {
		return nil
	}
	var found *target.App
	for _, p := range pkgs {
		for _, act := range p.Activities {
			if act.Name == class {
				if found != nil {
					return nil
				}
				found = &target.App{Package: p.PackageName, Activity: class}
				break
			}
		}
	}
	return found
}

// windowsActivity is the component of the first shown window that names an
// activity, drawn or not, or "" when there is none.
func windowsActivity(out []byte) string {
	var w apksimWindows
	if err := json.Unmarshal(out, &w); err != nil {
		return ""
	}
	for _, win := range w.Windows {
		if win.Activity != nil && *win.Activity != "" && win.Shown != nil && *win.Shown {
			return *win.Activity
		}
	}
	return ""
}

// appOf splits a "pkg/activity" component, nil when it is not one.
func appOf(component string) *target.App {
	pkg, act, ok := strings.Cut(component, "/")
	if !ok || pkg == "" || act == "" {
		return nil
	}
	return &target.App{Package: pkg, Activity: act}
}
