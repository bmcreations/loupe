package apksim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

var _ target.PreviewHost = (*Target)(nil)

// bootSeqs numbers runs across every simulator, so a run's number is never
// reused, even by another simulator's run.
var bootSeqs atomic.Uint64

func nextBootSeq() uint64 { return bootSeqs.Add(1) }

// previewFatalLines is how much of the log buffer the fatal check reads.
const previewFatalLines = 500

// BootSeq implements target.PreviewHost: the current run's number, 0 when no
// run exists.
func (a *Target) BootSeq() uint64 {
	if run := a.proc.current(); run != nil {
		return run.seq
	}
	return 0
}

// EnginePIDs implements target.PreviewHost from the process table.
func (a *Target) EnginePIDs() ([]int, error) {
	scan, err := a.proc.scanEngines()
	if err != nil {
		return nil, err
	}
	return scan.own, nil
}

// EngineUp implements target.PreviewHost.
func (a *Target) EngineUp() bool {
	run := a.proc.current()
	return run != nil && !a.proc.engineUp(run).IsZero()
}

// AppWindow implements target.PreviewHost from `windows`. Detached, as
// ForegroundApp's read is: once sent, the connection's own 2 s deadline
// bounds it, and a caller that leaves mid-reply does not drop the connection
// input and video share.
func (a *Target) AppWindow(ctx context.Context, pkg string) (target.AppWindow, error) {
	defer a.begin()()
	ctl, err := a.ctl()
	if err != nil {
		return target.AppWindow{}, err
	}
	out, err := ctl.DoDetached(ctx, "windows")
	if err != nil {
		return target.AppWindow{}, fmt.Errorf("apksim %s: windows: %w", a.name, err)
	}
	return appWindowDraws(out, pkg, func(class string) string {
		if app := a.appOfClass(class); app != nil {
			return app.Package
		}
		return ""
	}), nil
}

// appWindowDraws finds pkg's shown windows in a `windows` reply and keeps the
// highest drawsFinished among them. A window's activity is "pkg/class" or a
// bare class, which classPkg maps to the package that lists it. A window with
// no activity, such as the status bar, belongs to no package.
func appWindowDraws(out []byte, pkg string, classPkg func(string) string) target.AppWindow {
	var w apksimWindows
	if pkg == "" || json.Unmarshal(out, &w) != nil {
		return target.AppWindow{}
	}
	var found target.AppWindow
	for _, win := range w.Windows {
		if win.Activity == nil || *win.Activity == "" || win.Shown == nil || !*win.Shown {
			continue
		}
		owner := ""
		if app := appOf(*win.Activity); app != nil {
			owner = app.Package
		} else if classPkg != nil {
			owner = classPkg(*win.Activity)
		}
		if owner != pkg {
			continue
		}
		found.Shown = true
		if win.DrawsFinished != nil && *win.DrawsFinished > found.DrawsFinished {
			found.DrawsFinished = *win.DrawsFinished
		}
	}
	return found
}

// FatalLogged implements target.PreviewHost from the engine's log buffer,
// read as /api/logcat reads it.
func (a *Target) FatalLogged(ctx context.Context) (bool, error) {
	raw, err := a.logcatRaw(ctx, previewFatalLines)
	if err != nil {
		return false, err
	}
	return hasFatalLine(raw), nil
}

func (a *Target) logcatRaw(ctx context.Context, lines int) ([]byte, error) {
	if a.proc.Status().State != "running" {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, a.name)
	}
	return a.do(ctx, fmt.Sprintf("logcat -d -t %d", lines))
}

// hasFatalLine reports whether a threadtime buffer holds a line tagged
// AndroidRuntime whose message starts a FATAL EXCEPTION.
func hasFatalLine(raw []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		l := android.ParseThreadtime(sc.Bytes())
		if l.Continues || !bytes.Contains(l.Message, []byte("FATAL EXCEPTION")) {
			continue
		}
		for _, tag := range l.Tags {
			if tag == "AndroidRuntime" {
				return true
			}
		}
	}
	return false
}
