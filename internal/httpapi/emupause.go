package httpapi

import (
	"context"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

// pauseCheckEvery is how often idle emulators are looked for. It adds at
// most that much to the idle setting, which is minutes.
const pauseCheckEvery = 30 * time.Second

// pauseBudget bounds one `avd stop`, and the process-table read before it.
const pauseBudget = 10 * time.Second

// SetEmulatorPause sets how long a headless emulator goes unused before it
// is paused, or 0 for never. The loop reads it on each pass, so it applies
// to emulators already running.
func (m *Manager) SetEmulatorPause(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emulatorPause = d
}

// SetClaimed sets the check for a live claim on a target.
func (m *Manager) SetClaimed(f func(id string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.claimed = f
}

// useClaims wires the Manager to the claims book every server on the machine
// shares: a claim holds an emulator off the idle clock, an automatic stop
// reserves its target in the book, and an open is refused while any server
// stops the target.
func (m *Manager) useClaims(b *claimBook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.claimed = b.held
	m.stopReserver = func(id string) (func(), error) { return b.reserveStop(id, stopOpts) }
	m.stopping = b.isStopping
}

// reserveStop reserves id for an automatic stop, or reports false when it
// may not stop it now: a claim holds it, another stop runs, or the claims
// lock is busy. The next pass tries again. With no reserver set it reserves
// nothing and goes ahead. Called without mu held.
func (m *Manager) reserveStop(id string) (release func(), ok bool) {
	m.mu.Lock()
	f := m.stopReserver
	m.mu.Unlock()
	if f == nil {
		return func() {}, true
	}
	release, err := f(id)
	if err != nil {
		return nil, false
	}
	return release, true
}

// WakeEmulator resumes the emulator behind id if it is paused and restarts
// its idle clock. It does nothing for any other target.
func (m *Manager) WakeEmulator(ctx context.Context, id string) {
	t, ok := m.TargetContext(ctx, id)
	if !ok {
		return
	}
	if e, ok := t.(*android.Emulator); ok {
		_ = e.Resume(ctx)
	}
}

// SetEmulatorShutdown sets how long a headless emulator goes unused before
// it is shut down, or 0 for never. Like the pause, it applies at once.
func (m *Manager) SetEmulatorShutdown(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emulatorShutdown = d
}

// PauseIdleEmulators pauses idle headless emulators, and shuts down ones
// idle for longer, until ctx ends. Each pass does the same for simulators
// (simpause.go).
func (m *Manager) PauseIdleEmulators(ctx context.Context) {
	t := time.NewTicker(pauseCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.idleTick(ctx, time.Now())
			m.pauseIdleSimulators(ctx)
		}
	}
}

// idleTick is one pass of both timers: the idle pause and shutdown, then the
// unready watchdog. The watchdog is not inside pauseIdle, which returns early
// with both settings at 0: the unready report must still run then.
func (m *Manager) idleTick(ctx context.Context, now time.Time) {
	m.pauseIdle(ctx)
	m.checkUnready(ctx, now)
}

// pauseIdle is one pass. An emulator is paused or shut down only when it
// runs headless, so one with its window on the Mac, which someone may be
// looking at, never is; when no session is open on it, which covers viewers
// and recordings; when no agent holds a claim on it; when adb lists it as
// ready, or loupe paused it; and when nothing else has reached it for the setting. An
// emulator with a session has its clock restarted instead, so nothing
// happens to it the moment the session closes. Both settings count from the
// last use, so a paused emulator keeps ageing towards the shutdown.
func (m *Manager) pauseIdle(ctx context.Context) {
	m.mu.Lock()
	pause, shutdown := m.emulatorPause, m.emulatorShutdown
	var candidates []*android.Emulator
	for id, t := range m.targets {
		e, ok := t.(*android.Emulator)
		if !ok || e.Serial() == "" {
			continue
		}
		if _, open := m.sessions[id]; open {
			e.MarkUsed()
			continue
		}
		// An agent's claim holds the emulator awake: its raw adb install or
		// shell reaches the device without passing through loupe, and hangs
		// on a paused VM. Like a session, it restarts the clock, so the
		// pause comes a full period after the claim lapses.
		if m.claimed != nil && m.claimed(id) {
			e.MarkUsed()
			continue
		}
		// A shutdown or delete in flight is about to kill it anyway.
		if ended, ok := m.shutAt[id]; ok && ended.pending {
			continue
		}
		// One adb lists as not ready is checkUnready's. Paused here it would
		// lose its unready mark, and stopped here it would be saved first,
		// which writes a wedged guest over loupe-warm. Its idle clock keeps
		// running, so it is paused as usual once adb lists it as ready. A VM
		// loupe paused can be listed the same way without being wedged, and
		// keeps ageing towards the shutdown.
		if unreadyADB(m.adbStates[e.Serial()]) && !e.Paused() {
			continue
		}
		candidates = append(candidates, e)
	}
	m.mu.Unlock()
	if (pause <= 0 && shutdown <= 0) || len(candidates) == 0 {
		return
	}
	now := time.Now()
	var toStop, toPause []*android.Emulator
	for _, e := range candidates {
		if e.InUse() {
			continue
		}
		idle := e.IdleFor(now)
		switch {
		case shutdown > 0 && idle >= shutdown:
			toStop = append(toStop, e)
		case pause > 0 && idle >= pause && !e.Paused():
			toPause = append(toPause, e)
		}
	}
	if len(toStop) == 0 && len(toPause) == 0 {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, pauseBudget)
	headless := headlessAVDs(pctx)
	for _, e := range toPause {
		if !headless[e.AVD()] {
			continue
		}
		// A claim taken since the candidates were picked, here or through
		// another server, holds the emulator awake.
		if m.isClaimed(e.ID()) {
			continue
		}
		// PauseIfIdle checks again under the lock a wake takes, so a call
		// that arrived since the check above is not paused under.
		_, _ = e.PauseIfIdle(pctx, pause)
	}
	cancel()
	for _, e := range toStop {
		if headless[e.AVD()] {
			m.stopIdle(ctx, e, shutdown)
		}
	}
}

// stopIdle shuts down one idle emulator. It claims the target as a picker
// Shut Down does, so the two cannot stop it at once, and arms the reopen
// guard so an open during the kill is refused rather than booting into it.
// The guard is lifted as soon as the stop returns: its grace is there to
// turn away a viewer reconnecting after a shutdown, and an idle emulator had
// no viewer, so the next open boots it from its snapshot.
func (m *Manager) stopIdle(ctx context.Context, e *android.Emulator, idle time.Duration) {
	id := e.ID()
	armed, ok := m.armIdleStop(id)
	if !ok {
		return
	}
	// The reservation reads the claims under the lock a claim is taken
	// under, so a claim through any server either lands first and stops
	// this, or is refused until the stop ends.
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
	sctx, cancel := context.WithTimeout(ctx, deviceLifeTimeout)
	defer cancel()
	// StopIfIdle checks again under the lock a wake takes.
	if stopped, err := e.StopIfIdle(sctx, idle); stopped && err == nil {
		m.clearLastErr(id)
	}
}

// armIdleStop claims the target and arms its reopen guard, in the same
// critical section that checks nothing has opened it since the pass looked:
// no session, no shutdown or delete running, no guard already set.
func (m *Manager) armIdleStop(id string) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, open := m.sessions[id]; open {
		return time.Time{}, false
	}
	now := time.Now()
	if ended, ok := m.shutAt[id]; ok {
		// A guard still pending or inside its grace refuses; one that has
		// expired is stale bookkeeping and is replaced.
		if ended.refuses(now) {
			return time.Time{}, false
		}
		delete(m.shutAt, id)
	}
	if m.lifeBusy[id] {
		return time.Time{}, false
	}
	m.lifeBusy[id] = true
	m.shutAt[id] = endedAt{armed: now, at: now, reason: "shutDown", pending: true}
	return now, true
}
