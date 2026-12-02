package target

import (
	"context"
)

// AppInfo is implemented by targets that can report what is on screen right
// now. Synthetic cannot, so this is deliberately not part of Target.
type AppInfo interface {
	ForegroundApp(ctx context.Context) (*App, error)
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
type App struct {
	Package     string `json:"package"`
	Activity    string `json:"activity"`
	VersionName string `json:"versionName,omitempty"`
	VersionCode int    `json:"versionCode,omitempty"`
	PID         int    `json:"pid,omitempty"`
	APKPath     string `json:"apkPath,omitempty"`
}
