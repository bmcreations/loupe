package apksim

// What a glos row is running: its package, activity and process from the
// control port, and its versions from the APK as it was when the instance
// booted. None of these reads boots an instance.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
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
	// The process that booted is the one a later restart is told from.
	pctx, cancel := context.WithTimeout(ctx, glosAPKTimeout)
	_, _ = inst.pid(pctx)
	cancel()
	if statErr != nil || readErr != nil {
		return inst, nil
	}
	after, err := os.Stat(apk)
	if err == nil && sameAPK(before, after) {
		inst.apk, inst.apkStat, inst.apkPath = declared, before, apk
	}
	return inst, nil
}

func sameAPK(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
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
	// The process first: a restart seen after the window would leave the
	// window of the old one.
	pid, _ := inst.pid(ctx)
	w, err := inst.appWindow(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || !w.resumed {
		return nil, fmt.Errorf("apksim %s: no resumed activity found", g.name)
	}
	// A pid that could not be read stays out; the app is still reported.
	app := &target.App{Package: w.pkg, Activity: w.activity, PID: pid}
	if d := inst.declared(pid); d.Package == w.pkg {
		app.VersionName, app.VersionCode = d.VersionName, d.VersionCode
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
	pid, err := inst.pid(ctx)
	if errors.Is(err, errGlosGone) {
		return 0, fmt.Errorf("%w: %s", target.ErrAppNotRunning, pkg)
	}
	return pid, err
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
	pid, _ := inst.pid(ctx)
	if d := inst.declared(pid); d.Package == pkg {
		app.VersionName, app.VersionCode = d.VersionName, d.VersionCode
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
	defer func() {
		if best != nil {
			i.mu.Lock()
			i.seen = best.pkg
			i.mu.Unlock()
		}
	}()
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
// With no activity window it is the last one a window named, else the APK's
// own as read at boot, and "" when neither is known. A restart that ran other
// code takes both away.
func (i *glosInstance) runningPackage(ctx context.Context) (string, error) {
	pid, _ := i.pid(ctx)
	w, err := i.appWindow(ctx)
	if err != nil {
		return "", err
	}
	if w != nil {
		return w.pkg, nil
	}
	i.mu.Lock()
	seen := i.seen
	i.mu.Unlock()
	if seen != "" {
		return seen, nil
	}
	return i.declared(pid).Package, nil
}

// errGlosGone is the answer for an instance, or an app process, that has exited.
var errGlosGone = errors.New("apksim: the process has exited")

// glosStatsPID is the process id in apksim's `stats` reply. The reply holds a
// path with spaces after it, so only the one token is read.
var glosStatsPID = lazyregexp.New(`(?:^|\s)pid=(\d+)(?:\s|$)`)

// pid is the process running the app, which `stats` on the control connection
// names: with a warm standby it is not the launcher Loupe started. It is asked
// each time, since an app that restarts its own process gets a new one, and
// the first answer, at boot, is the one a restart is told from. It is
// errGlosGone when the instance or that process has exited, and any other
// error when apksim did not say.
func (i *glosInstance) pid(ctx context.Context) (int, error) {
	if !i.alive() {
		return 0, errGlosGone
	}
	r, err := i.query.do(ctx, "stats")
	if err != nil {
		return 0, err
	}
	m := glosStatsPID.FindStringSubmatch(r)
	if m == nil {
		return 0, errors.New("apksim: stats named no process id")
	}
	pid, _ := strconv.Atoi(m[1])
	// The launcher can have gone while the reply was on its way.
	if pid <= 0 || !i.alive() || !pidAlive(pid) {
		return 0, errGlosGone
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	switch {
	case i.bootPID == 0:
		i.bootPID = pid
	case pid != i.lastPID && !i.restarted:
		// What the file was at boot decides whether the new process runs it.
		// Only the change of process asks: a file replaced under a process
		// that ran the boot file is not its code.
		i.restarted = i.apkStat != nil && i.apkReplaced()
	}
	if pid != i.lastPID {
		// A window seen in another process says nothing of this one.
		i.seen = ""
	}
	i.lastPID = pid
	return pid, nil
}

// declared is what the APK declared at boot, or nothing once the process
// running the app is not the one that booted and the file is not the one it
// read. pid is 0 when it could not be read, which counts as not the same.
func (i *glosInstance) declared(pid int) target.InstalledApp {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.restarted || (pid == 0 && i.apkStat != nil && i.apkReplaced()) {
		return target.InstalledApp{}
	}
	return i.apk
}

// apkReplaced reports whether the file is not the one read at boot.
func (i *glosInstance) apkReplaced() bool {
	now, err := os.Stat(i.apkPath)
	return err != nil || !sameAPK(i.apkStat, now)
}
