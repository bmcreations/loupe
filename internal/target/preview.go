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
