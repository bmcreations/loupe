package apksim

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// apksimLaunchControlWait is how long a launch waits for a running engine to
// accept on its control socket before it is refused.
var apksimLaunchControlWait = 5 * time.Second

const apksimLaunchPoll = 50 * time.Millisecond

// ErrLaunchRefused is a launch loupe did not attempt because it could
// have started a second engine for the simulator. Such an error also wraps
// target.ErrNoControl, which the API answers with 501.
var ErrLaunchRefused = errors.New("apksim: launch refused")

type apksimLaunchRefusal struct{ why string }

func (e *apksimLaunchRefusal) Error() string { return e.why }

func (e *apksimLaunchRefusal) Unwrap() []error {
	return []error{ErrLaunchRefused, target.ErrNoControl}
}

func refuseApksimLaunch(format string, args ...any) error {
	return &apksimLaunchRefusal{why: fmt.Sprintf(format, args...) +
		" A simulator runs one engine, and one app, at a time; shutting it down and booting it again clears this."}
}

// apksimLaunchState is one simulator's launch bookkeeping.
type apksimLaunchState struct {
	turn chan struct{} // held by the one launch in progress

	mu sync.Mutex
	// lost is the run whose adb launch failed without am refusing it.
	lost *apksimRun
	// sentRun and sent are the last component a launch sent and the run it
	// was sent to. ForegroundApp names it while the engine cannot say which
	// app it runs.
	sentRun *apksimRun
	sent    string
}

// send records that a launch of component is going to run's engine. It is
// recorded before the launch goes out, so ForegroundApp can name the app
// while the engine it starts cannot yet. undo puts back what send replaced,
// for a launch known not to have started; it does nothing once a later send
// replaced this one.
func (st *apksimLaunchState) send(run *apksimRun, component string) (undo func()) {
	st.mu.Lock()
	prevRun, prev := st.sentRun, st.sent
	st.sentRun, st.sent = run, component
	st.mu.Unlock()
	return func() {
		st.mu.Lock()
		if st.sentRun == run && st.sent == component {
			st.sentRun, st.sent = prevRun, prev
		}
		st.mu.Unlock()
	}
}

// lastSent is the component last sent to run, or "" when none was.
func (st *apksimLaunchState) lastSent(run *apksimRun) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sentRun != run {
		return ""
	}
	return st.sent
}

// apksimLaunchStates holds an apksimLaunchState per *Process. It is
// keyed by the process and not kept on the Target because a scan can build a
// second Target for a simulator, and both share the process.
var apksimLaunchStates sync.Map

func apksimLaunchStateOf(p *Process) *apksimLaunchState {
	if st, ok := apksimLaunchStates.Load(p); ok {
		return st.(*apksimLaunchState)
	}
	st, _ := apksimLaunchStates.LoadOrStore(p, &apksimLaunchState{turn: make(chan struct{}, 1)})
	return st.(*apksimLaunchState)
}

func (st *apksimLaunchState) lostRun() *apksimRun {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lost
}

func (st *apksimLaunchState) lose(run *apksimRun) {
	st.mu.Lock()
	st.lost = run
	st.mu.Unlock()
}

// found records that run's engine shows, which is the end of an adb launch
// that was lost while starting it.
func (st *apksimLaunchState) found(run *apksimRun) {
	st.mu.Lock()
	if st.lost == run {
		st.lost = nil
	}
	st.mu.Unlock()
}

// Launch implements target.Launcher with `am start -n pkg/activity`. Which
// way the command goes depends on whether the simulator's engine runs,
// because the engine starts with the first app and serves one control
// connection at a time:
//
//   - No engine: `adb shell am start`, the path Install takes. There is no
//     control.sock to send to yet, and adbd starts the engine.
//   - One engine: over loupe's own control connection. adbd relays an adb
//     launch to the engine over control.sock too, where it waits behind the
//     connection loupe holds; the adb call hung for 30 s and adbd then
//     started a second engine, with no control socket, that took the screen.
//
// So adb is used only while the process table shows no engine of this
// simulator, one launch runs at a time, and a launch that failed over control
// is not tried again through adb. An adb launch that failed without am's
// "Error:" line may still be starting the engine, so until one shows, or the
// simulator boots again, further launches are refused. Refusals are
// ErrLaunchRefused. The adb launch ends with the simulator's adbd, so
// a stop does not wait for it.
//
// CheckLaunch has limited both names to package and class characters. adb
// gets the component through android.ShellQuote; the engine splits a control command
// on spaces and gets it bare.
//
// With no activity, the launcher activity comes from the simulator's
// packages.json (see launcherActivity), because `cmd package
// resolve-activity` is broken on apksim.
//
// No -W is sent and no pidof asked, neither of which has been checked on
// apksim, so the result names the component asked for and no pid.
func (a *Target) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := a.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	defer a.begin()()
	st := apksimLaunchStateOf(a.proc)
	select {
	case st.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-st.turn }()

	run := a.proc.current()
	if run == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, a.name)
	}
	if activity == "" {
		var err error
		if activity, err = a.launcherActivity(app); err != nil {
			return nil, err
		}
	}
	component := app + "/" + activity
	// A failed read is not read as "no engine": that would send the launch
	// to adb with an engine possibly running.
	scan, err := a.proc.scanEngines()
	if err != nil {
		return nil, fmt.Errorf("am start %s: %w", component, err)
	}
	switch n := len(scan.own); {
	case n > 1:
		return nil, refuseApksimLaunch("apksim %s runs %d engines (pids %v), and the one on its control socket may not be the one on screen.",
			a.name, n, scan.own)
	case n == 1:
		st.found(run)
		return a.launchOverControl(ctx, run, scan.own[0], component)
	}
	if st.lostRun() == run {
		return nil, refuseApksimLaunch("apksim %s: an adb launch failed without am refusing it and may still be starting the engine, so a second adb launch could start another. A launch goes through once the engine is up.",
			a.name)
	}
	return a.launchOverADB(ctx, st, run, component)
}

// launchOverControl sends the launch to the running engine, once. A request
// the engine did not answer in time may or may not have started the
// activity; it is reported and not sent again.
func (a *Target) launchOverControl(ctx context.Context, run *apksimRun, pid int, component string) (*target.LaunchResult, error) {
	ctl, err := a.ctl()
	if err != nil {
		return nil, err
	}
	// The engine's process shows before its socket accepts.
	for deadline := time.Now().Add(apksimLaunchControlWait); a.proc.engineUp(run).IsZero(); {
		if a.proc.current() != run {
			return nil, fmt.Errorf("%w: %s", ErrNotRunning, a.name)
		}
		if !time.Now().Before(deadline) {
			return nil, refuseApksimLaunch("apksim %s: its engine (pid %d) did not accept on its control socket within %s, so nothing can be launched in it, and an adb launch could start a second engine.",
				a.name, pid, apksimLaunchControlWait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(apksimLaunchPoll):
		}
	}
	undo := apksimLaunchStateOf(a.proc).send(run, component)
	out, err := ctl.Do(ctx, "am start -n "+component)
	var reply *ReplyError
	if errors.As(err, &reply) {
		// The form of a failed am's reply has not been captured. If am's
		// own Error line is in it, map it the way adb's output maps.
		if _, msg, ok := strings.Cut(reply.Line, "Error:"); ok {
			undo()
			_, err := android.ParseAm(component, "Error:"+msg, nil)
			return nil, err
		}
	}
	if err != nil {
		// A request that went out may have started the activity, so only
		// one that never did gives the record back.
		if notSent(err) {
			undo()
		}
		return nil, fmt.Errorf("am start %s over the control connection: %w", component, err)
	}
	res, err := android.ParseAmStarting(component, string(out), nil)
	if err != nil && amRefused(string(out)) {
		undo()
	}
	return res, err
}

// launchOverADB is the first launch, which starts the engine. adbd sends the
// engine two requests over control.sock while it does, so loupe's own
// requests wait until adb returns: one that connected between the two would
// hold the socket and leave adbd waiting.
func (a *Target) launchOverADB(ctx context.Context, st *apksimLaunchState, run *apksimRun, component string) (*target.LaunchResult, error) {
	d, err := a.adbDevice()
	if err != nil {
		return nil, err
	}
	if ctl, err := a.ctl(); err == nil {
		release, err := ctl.Hold(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	// teardown closes the control connection, which waits for the turn held
	// here, so adb must not outlive the simulator's adbd.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-run.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	undo := st.send(run, component)
	out, err := a.rt.cfg.ADB.Shell(ctx, d.Info().Serial, "am", "start", "-n", android.ShellQuote(component))
	res, err := android.ParseAmStarting(component, out, err)
	if err != nil {
		if amRefused(out) {
			undo() // am said the launch did not happen
		} else {
			st.lose(run)
		}
	}
	return res, err
}

// amRefused reports whether out holds am's "Error:" line, its answer that
// the launch did not happen, so the launch is over whatever adb's exit says.
// Any other failed launch is not known to be over: am prints its Starting
// line before it fails, so that line followed by adb failing, or by
// nothing, does not say whether the engine is still starting, and neither
// does empty output with exit 0.
func amRefused(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Error:") {
			return true
		}
	}
	return false
}
