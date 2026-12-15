package target

import (
	"context"
)

// AppInfo is implemented by targets that can report what is on screen right
// now. Synthetic cannot, so this is deliberately not part of Target.
type AppInfo interface {
	ForegroundApp(ctx context.Context) (*App, error)
}

// AppLister is implemented by targets that can list the apps installed on
// them, for a picker that launches one by package. Only apksim implements
// it so far.
type AppLister interface {
	// InstalledApps lists the installed apps, sorted by package, and an
	// empty slice when there are none.
	InstalledApps(ctx context.Context) ([]InstalledApp, error)
}

// InstalledApp is one installed app. Label and the versions are filled when
// the target records them. Launchable says whether the app has an activity a
// launch by package alone can start.
type InstalledApp struct {
	Package     string `json:"package"`
	Label       string `json:"label,omitempty"`
	VersionName string `json:"versionName,omitempty"`
	VersionCode int    `json:"versionCode,omitempty"`
	Launchable  bool   `json:"launchable"`
}

// AppPIDFinder is implemented by targets that can name a running app's
// process ID, looked up on the target itself rather than on the host, so
// two simulators running the same app are never confused.
type AppPIDFinder interface {
	// AppPID is app's process ID: an Android package's main process, or
	// an iOS simulator bundle's. It wraps ErrBadLaunchName for a name that
	// failed its pattern check, with nothing sent to the target, and
	// ErrAppNotRunning when the app has no process.
	AppPID(ctx context.Context, app string) (int, error)
}

// AppRunningChecker is a target that can tell whether an app is running
// without naming its process: a physical iPhone, which reports a process
// by its executable's path rather than by the bundle.
type AppRunningChecker interface {
	AppRunning(ctx context.Context, app string) (bool, error)
}

// App describes the foreground activity. Label and an icon are left out of
// v1 -- the spec records the icon as a follow-up and the client shows a
// letter tile instead. VersionName, VersionCode, PID and APKPath are filled
// on a best-effort basis: only the resumed activity is required to build an
// App at all.
//
// An App with an empty Package is a target that is up with no app running:
// an apksim simulator before its first launch. Android devices answer an
// error instead when no activity is resumed.
type App struct {
	Package     string `json:"package"`
	Activity    string `json:"activity"`
	VersionName string `json:"versionName,omitempty"`
	VersionCode int    `json:"versionCode,omitempty"`
	PID         int    `json:"pid,omitempty"`
	APKPath     string `json:"apkPath,omitempty"`
}
