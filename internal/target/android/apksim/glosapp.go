package apksim

// What a glos row is running: its package and activity from the control port,
// its process from apksim's state folder, and its versions from the APK as it
// was when the instance booted. None of these reads boots an instance.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// glosAPKTimeout bounds the aapt2 read a boot makes.
const glosAPKTimeout = 10 * time.Second

// startGlosSnapshot launches apk and records what it declared when the
// instance loaded it. The file can be replaced while the instance runs, so it
// is read here and never again. Nothing is recorded when there is no aapt2, it
// cannot read the file, or the file changed during the boot.
func startGlosSnapshot(ctx context.Context, bin, apk, aapt2 string) (*glosInstance, error) {
	before, statErr := os.Stat(apk)
	actx, cancel := context.WithTimeout(ctx, glosAPKTimeout)
	declared, readErr := android.APKVersion(actx, aapt2, apk)
	cancel()

	inst, err := startGlosInstance(ctx, bin, apk)
	if err != nil {
		return nil, err
	}
	if statErr != nil || readErr != nil {
		return inst, nil
	}
	after, err := os.Stat(apk)
	if err == nil && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()) {
		inst.apk = declared
	}
	return inst, nil
}

// running returns the instance, without booting one.
func (g *GlosTarget) running() (*glosInstance, error) {
	if i := g.instance(); i != nil {
		return i, nil
	}
	return nil, fmt.Errorf("%w: %s; open it in the viewer to boot it", ErrNotRunning, g.ID())
}

// ForegroundApp implements target.AppInfo: the resumed activity, as on an
// Android device, which answers an error when there is none.
func (g *GlosTarget) ForegroundApp(ctx context.Context) (*target.App, error) {
	inst, err := g.running()
	if err != nil {
		return nil, err
	}
	w, err := inst.appWindow(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || !w.resumed {
		return nil, fmt.Errorf("apksim %s: no resumed activity found", g.name)
	}
	app := &target.App{Package: w.pkg, Activity: w.activity, PID: inst.pid()}
	if inst.apk.Package == w.pkg {
		app.VersionName, app.VersionCode = inst.apk.VersionName, inst.apk.VersionCode
	}
	return app, nil
}

// AppPID implements target.AppPIDFinder for the one app the instance runs.
func (g *GlosTarget) AppPID(ctx context.Context, pkg string) (int, error) {
	if !android.ValidPackageName(pkg) {
		return 0, fmt.Errorf("%w: %q is not an application id", target.ErrBadLaunchName, pkg)
	}
	inst, err := g.running()
	if err != nil {
		return 0, err
	}
	running, err := inst.runningPackage(ctx)
	if err != nil {
		return 0, err
	}
	if running != pkg {
		return 0, fmt.Errorf("%w: %s", target.ErrAppNotRunning, pkg)
	}
	return inst.pid(), nil
}

// InstalledApps implements target.AppLister: the one app a running instance
// has, and none while it is stopped. The file name is not a package name, so a
// stopped row names nothing. Launchable is false: a glos row takes no launch.
func (g *GlosTarget) InstalledApps(ctx context.Context) ([]target.InstalledApp, error) {
	apps := []target.InstalledApp{}
	inst := g.instance()
	if inst == nil {
		return apps, nil
	}
	pkg, err := inst.runningPackage(ctx)
	if err != nil || pkg == "" {
		return apps, err
	}
	app := target.InstalledApp{Package: pkg}
	if inst.apk.Package == pkg {
		app.VersionName, app.VersionCode = inst.apk.VersionName, inst.apk.VersionCode
	}
	return append(apps, app), nil
}

// glosWindow is an activity's window in `ui tree`.
type glosWindow struct {
	pkg, activity string
	resumed       bool
}

// appWindow is the activity window to report: the resumed one, the focused of
// two, else any. It is nil when no window is titled "package/activity".
func (i *glosInstance) appWindow(ctx context.Context) (*glosWindow, error) {
	r, err := i.query.do(ctx, "ui tree")
	if err != nil {
		return nil, err
	}
	var t struct {
		Windows []struct {
			Title   string `json:"title"`
			State   string `json:"state"`
			Focused bool   `json:"focused"`
		} `json:"windows"`
	}
	if err := json.Unmarshal([]byte(r), &t); err != nil {
		return nil, fmt.Errorf("apksim: ui tree: %w", err)
	}
	var best *glosWindow
	bestRank := -1
	for _, w := range t.Windows {
		pkg, activity, ok := strings.Cut(w.Title, "/")
		if !ok || !android.ValidPackageName(pkg) || !android.ValidActivityName(activity) {
			continue
		}
		if strings.HasPrefix(activity, ".") {
			activity = pkg + activity
		}
		rank := 0
		if w.State == "resumed" {
			rank += 2
		}
		if w.Focused {
			rank++
		}
		if rank > bestRank {
			best, bestRank = &glosWindow{pkg: pkg, activity: activity, resumed: w.State == "resumed"}, rank
		}
	}
	return best, nil
}

// runningPackage is the package of the app the instance runs, in front or not.
// With no activity window it is the APK's own, and "" when that was not read.
func (i *glosInstance) runningPackage(ctx context.Context) (string, error) {
	w, err := i.appWindow(ctx)
	if err != nil {
		return "", err
	}
	if w == nil {
		return i.apk.Package, nil
	}
	return w.pkg, nil
}

// pid is the process running the app. With a warm standby the launcher only
// waits while another process runs the app, and that one's folder under
// apksim's tmp names our control port. The launcher's pid stands in when no
// folder does. It is looked up each time: an app that restarts its own process
// gets a new one.
func (i *glosInstance) pid() int {
	launcher := i.cmd.Process.Pid
	tmp := filepath.Join(apksimStateDir(), "tmp")
	ents, err := os.ReadDir(tmp)
	if err != nil {
		return launcher
	}
	found := launcher
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		f := filepath.Join(tmp, e.Name(), "control.port")
		// A killed instance leaves its folder behind, and a later one can
		// be given the same port.
		st, err := os.Stat(f)
		if err != nil || st.ModTime().Before(i.started.Add(-time.Second)) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(i.port) || syscall.Kill(pid, 0) != nil {
			continue
		}
		if pid == launcher {
			return launcher
		}
		found = pid
	}
	return found
}

// apksimStateDir is where apksim's launcher keeps its state, by the launcher's
// own rule for an installed release.
func apksimStateDir() string {
	if d := os.Getenv("APKSIM_HOME"); d != "" {
		return d
	}
	home := os.Getenv("HOME")
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "apksim")
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "apksim")
	}
	return filepath.Join(home, ".local", "state", "apksim")
}
