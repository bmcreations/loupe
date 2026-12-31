package target

import "context"

// PreviewHost is a target /api/preview can prepare a build on. It reports
// which run of the device is up and the signals a readiness sample reads.
// The view tree comes from Inspector.
type PreviewHost interface {
	// BootSeq names the current run of the device: 0 while it is stopped,
	// and a new value for every boot, so a stop between two reads shows.
	BootSeq() uint64
	// EnginePIDs lists the device's engine processes from the process table.
	// It is the expensive read.
	EnginePIDs() ([]int, error)
	// EngineUp reports whether the current run's engine accepts commands.
	// Nothing is sent to it before then.
	EngineUp() bool
	// AppWindow reads the engine's windows and reports the shown window of
	// pkg with the most finished draws. Only a window whose activity belongs
	// to pkg counts; there is no fallback to the last launch sent.
	AppWindow(ctx context.Context, pkg string) (AppWindow, error)
	// FatalLogged reports whether the engine's log buffer holds a FATAL
	// EXCEPTION line from AndroidRuntime.
	FatalLogged(ctx context.Context) (bool, error)
}

// AppWindow is one package's window as PreviewHost.AppWindow found it.
type AppWindow struct {
	Shown         bool
	DrawsFinished int
}

// ReadyHost is a target that can say when an app a launch started is ready:
// what ready=1 on /api/install and a launch's "ready" need. A target that
// does not implement it answers 501 readyUnsupported, before anything is
// installed or launched. Inspector supplies the tree.
//
// Every method reports only what the platform itself says. One that cannot
// tell returns an error or the zero answer, which the server counts as not
// ready; it never infers a signal from another one. Each call is bounded by
// ctx, which carries what is left of the deadline, and sends the app no input.
type ReadyHost interface {
	Inspector
	// CheckReady is why this target can never wait, such as a phone reached
	// only over Wi-Fi. It is asked before anything is sent to the device and
	// must not launch, install or wait for anything.
	CheckReady(ctx context.Context) error
	// FrontApp is the bundle id or package of the app in front, or "" when
	// the platform does not name it. It is not AppInfo's
	// ForegroundApp, which resolves more than the name.
	FrontApp(ctx context.Context) (string, error)
	// AppAlive is false, with a nil error, only when the process the launch
	// started is gone. pid is the launch's, or 0 where it was not reported.
	// pkg is from the request or the installed file: validate it and quote it
	// before it reaches a device shell.
	AppAlive(ctx context.Context, pkg string, pid int) (bool, error)
}

// DrawnHost is a ReadyHost that can also say a launched app drew a frame.
// It is for Android; an iOS adapter implements ReadyHost only.
type DrawnHost interface {
	ReadyHost
	// WatchDraw prepares to date frames on the device's clock. The launch
	// takes the final reading at dispatch when AtLaunch is set. If either
	// read fails, even on a timeout, the draw stays required and unproven.
	WatchDraw(ctx context.Context, pkg string) (DrawWatch, error)
}

// DrawWatch is what WatchDraw saw of an app before its launch.
type DrawWatch struct {
	// Cold is no process of the package when the launch was about to be sent.
	Cold bool
	// AtLaunch, when set, binds this watch to the launch context. The
	// launcher reports the outcome of the device clock read at dispatch
	// before it returns. A missing report counts as a failed baseline.
	AtLaunch func(ctx context.Context, report func(error)) context.Context
	// Fresh reports whether a window owned by the launched package completed
	// a frame after dispatch. It does not count frames of a process stopped
	// since. An error from it counts as no new frame. Nil, with a nil error
	// from WatchDraw, only where this device or this app's renderer is shown to
	// have no frame source to read: drawn is then omitted as noFrameSource. A
	// read that failed is WatchDraw's error, never a nil Fresh.
	Fresh func(ctx context.Context, pid int) (bool, error)
}
