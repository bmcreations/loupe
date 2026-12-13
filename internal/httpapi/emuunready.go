package httpapi

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

const (
	// unreadyNoteAfter is when an emulator that adb lists as not ready starts
	// saying so in boot status, its row and a boot error. Traced boots took 31s
	// at most.
	unreadyNoteAfter = android.UnreadyNoteAfter
	// unreadyStopAfter is when loupe stops such an emulator itself, when
	// nothing is using it. It must outlast the longest wait a boot allows
	// (bootWaitMax), or a slow first boot would be killed under its own caller.
	unreadyStopAfter = 20 * time.Minute
)

// The process table, the fresh probe and the stop are vars so a test can
// answer them without a real emulator.
var (
	runningAVDs  = android.RunningAVDs
	unreadyProbe = func(ctx context.Context, e *android.Emulator) target.BootStatus { return e.BootStatus(ctx) }
	unreadyStop  = func(ctx context.Context, e *android.Emulator) error { return e.Stop(ctx) }
)

// unreadyADB reports whether state is one adb gives a device that is there
// but not usable. "device" is ready, and a serial adb does not list says
// nothing about the emulator.
func unreadyADB(state string) bool { return android.UnreadyADB(state) }

// checkUnready is one pass over the AVDs whose emulator process is alive
// while adb lists it as offline: a wedged emulator that nothing else times,
// since SyncDevices never attaches it and pauseIdle skips an unattached one.
// It marks each such emulator, so boot status, its row and a boot error can
// say how long it has been like that, and past unreadyStopAfter stops one
// that nothing is using. It judges nothing until a SyncDevices has run, nor
// while adb is down, so -no-adb or a failed discovery never marks or stops
// anything.
func (m *Manager) checkUnready(ctx context.Context, now time.Time) {
	m.mu.Lock()
	judge := !m.adbSynced.IsZero() && m.adbDown == ""
	states := maps.Clone(m.adbStates)
	shutdown := m.emulatorShutdown
	var ems []*android.Emulator
	for _, t := range m.targets {
		if e, ok := t.(*android.Emulator); ok {
			ems = append(ems, e)
		}
	}
	m.mu.Unlock()
	if len(ems) == 0 {
		return
	}
	if !judge {
		for _, e := range ems {
			e.NoteReady()
		}
		return
	}
	pctx, cancel := context.WithTimeout(ctx, pauseBudget)
	procs := runningAVDs(pctx)
	cancel()
	for _, e := range ems {
		r, running := procs[e.AVD()]
		if !running {
			// Gone: its mark, and the error that came with it, are history.
			if d, _, _ := e.UnreadyFor(now); d > 0 {
				m.clearLastErr(e.ID())
			}
			e.NoteReady()
			continue
		}
		// A paused VM answers adb with nothing, and loupe paused it.
		if e.Paused() {
			e.NoteReady()
			continue
		}
		serial := e.Serial()
		if serial == "" {
			serial = e.BootingAs()
		}
		if serial == "" && r.Port != 0 {
			serial = fmt.Sprintf("emulator-%d", r.Port)
		}
		state, listed := states[serial]
		if serial == "" || !listed || !unreadyADB(state) {
			e.NoteReady()
			continue
		}
		e.NoteUnready(now, r.PID, state)
		if d, _, _ := e.UnreadyFor(now); d >= unreadyStopAfter {
			m.stopUnready(ctx, e, r, shutdown, now)
		}
	}
}

// stopUnready shuts down an emulator that has been unready for
// unreadyStopAfter. It is the idle shutdown's own rule: only one the idle
// shutdown would stop, so one with a window, a session, a live claim or a
// lifecycle action in flight is reported and left. It takes no snapshot and
// resets nothing; a wedged emulator has nothing worth saving, and it stops
// through Stop, which falls back to the process.
func (m *Manager) stopUnready(ctx context.Context, e *android.Emulator, r android.RunningAVD, shutdown time.Duration, now time.Time) {
	id := e.ID()
	if shutdown <= 0 || !r.Headless || e.InUse() || m.isClaimed(id) {
		return
	}
	armed, ok := m.armIdleStop(id)
	if !ok {
		return
	}
	// The reservation reads the claims under the lock a claim is taken
	// under: a claim through any server either landed first and refuses
	// this, or is refused (409 busy) until the stop ends.
	unreserve, ok := m.reserveStop(id)
	if !ok {
		m.ClearEnded(id, armed)
		m.lifeEnd(id)
		return
	}
	defer func() {
		m.ClearEnded(id, armed)
		m.lifeEnd(id)
		unreserve()
	}()
	// Without a reserver, a claim may have landed between the check and the
	// guard.
	if m.isClaimed(id) {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, deviceLifeTimeout)
	defer cancel()
	// Ask again before acting: the pass read adb a moment ago, and the
	// emulator may have finished booting, been restarted or been stopped.
	// The mark must be about the process just probed: a replacement under
	// the same name starts its own clock.
	st := unreadyProbe(sctx, e)
	d, markedPID, _ := e.UnreadyFor(now)
	// adb itself says the serial is ready or not there: the stretch the mark
	// counts is over. Left standing, a later offline tick would carry the old
	// start and stop the emulator moments after it went offline again, not
	// unreadyStopAfter after. A listing that failed (ADBState "") says
	// nothing and leaves the mark.
	if st.ADBState == "device" || st.ADBState == "absent" {
		e.NoteReady()
		return
	}
	if !st.ProcessAlive || st.PID != markedPID || st.PID != r.PID || st.State == "up" || !unreadyADB(st.ADBState) || d < unreadyStopAfter {
		return
	}
	// The probe can take seconds: what let the stop through is checked again
	// at the moment of acting.
	if !m.unreadyStopAllowed(e) {
		return
	}
	began := time.Now()
	err := unreadyStop(sctx, e)
	rec := map[string]any{
		"kind": "emulator", "action": "offline-stop", "avd": e.AVD(), "serial": st.Serial,
		"pid": st.PID, "adbState": st.ADBState, "unreadySec": int(d.Seconds()),
		"tookMs": time.Since(began).Milliseconds(),
	}
	if err != nil {
		rec["err"] = err.Error()
	}
	m.trace.Record(rec)
	// Success clears the error naming the dead emulator; failure waits a
	// full period before trying again.
	if err == nil {
		m.clearLastErr(id)
	}
	e.NoteReady()
}

// unreadyStopAllowed is the shutdown rule read once more under the lock:
// the idle shutdown is still on, adb still answers, and nothing has opened a
// session, taken a claim or put the emulator to use since the pass began.
func (m *Manager) unreadyStopAllowed(e *android.Emulator) bool {
	id := e.ID()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, open := m.sessions[id]; open {
		return false
	}
	if m.claimed != nil && m.claimed(id) {
		return false
	}
	return m.emulatorShutdown > 0 && m.adbDown == "" && !e.InUse() && !e.Paused()
}

// isClaimed reports whether an agent holds a live claim on id.
func (m *Manager) isClaimed(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.claimed != nil && m.claimed(id)
}
