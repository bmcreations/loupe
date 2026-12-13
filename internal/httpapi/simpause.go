package httpapi

import (
	"context"
	"time"

	"github.com/bmcreations/loupe/internal/target/ios"
)

// SetSimulatorPause sets how long a simulator a loupe server booted slim
// goes unused before it is frozen, or 0 for never. The pass reads it each
// time, so it applies to simulators already running. At 0 this server still
// stamps uses, thaws before every call and sweeps, so it keeps up its side
// for another server that freezes.
func (m *Manager) SetSimulatorPause(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.simulatorPause = d
	ios.SetFreezeEnabled(d > 0)
}

// SetSimulatorShutdown sets how long such a simulator goes unused before it
// is shut down, or 0 for never.
func (m *Manager) SetSimulatorShutdown(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.simulatorShutdown = d
}

// SetHandsOff sets the check for a target the person marked hands off.
func (m *Manager) SetHandsOff(f func(id string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handsOff = f
}

// WakeSimulator thaws the simulator behind id if it is frozen and restarts
// its idle clock, failing with ios.ErrNotThawed when it stays stopped. It
// does nothing for any other target.
func (m *Manager) WakeSimulator(ctx context.Context, id string) error {
	m.mu.Lock()
	sim, ok := m.targets[id].(*ios.Simulator)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return ios.Wake(ctx, sim.UDID())
}

// freezeSim and stopSim are the pass's two actions, replaced in tests so
// the choice of simulator is checked without signalling any process. still
// repeats the pass's own checks after an action waits for a listing.
var (
	freezeSim = func(ctx context.Context, sim *ios.Simulator, idle time.Duration, still func() bool) {
		_, _ = sim.FreezeIfIdle(ctx, idle, still)
	}
	stopSim = func(ctx context.Context, sim *ios.Simulator, idle time.Duration, still func() bool) {
		_, _ = sim.StopIfIdle(ctx, idle, still)
	}
)

// simHoldStampEvery is how often a held simulator's use is stamped again:
// far under the shortest freeze (60 s), on its own clock so a slow pass or
// an Android stop never delays it.
var simHoldStampEvery = 10 * time.Second

// simPassBudget bounds one whole pass, sweep, freezes and shutdowns
// together. What it cuts short waits for the next pass.
const simPassBudget = deviceLifeTimeout

// WatchIdleSimulators stamps held simulators and runs the idle pass until
// ctx ends. main starts it only where simulators are discovered.
func (m *Manager) WatchIdleSimulators(ctx context.Context) {
	go func() {
		t := time.NewTicker(simHoldStampEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.stampHeldSimulators()
			}
		}
	}()
	t := time.NewTicker(pauseCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.pauseIdleSimulators(ctx)
		}
	}
}

// simHeld reports a session (viewers and recordings), a claim or the
// hands-off mark on id here. The caller holds m.mu.
func (m *Manager) simHeld(id string) bool {
	_, open := m.sessions[id]
	return open || (m.claimed != nil && m.claimed(id)) || (m.handsOff != nil && m.handsOff(id))
}

// stampHeldSimulators stamps every booted simulator held here as used, so
// a server that freezes sees the hold whichever server it is on, including
// a hands-off mark it cannot read. It runs with both settings at 0.
func (m *Manager) stampHeldSimulators() {
	m.mu.Lock()
	var held []*ios.Simulator
	for id, t := range m.targets {
		if sim, ok := t.(*ios.Simulator); ok && sim.Info().Booted() && m.simHeld(id) {
			held = append(held, sim)
		}
	}
	m.mu.Unlock()
	for _, sim := range held {
		sim.MarkUsed()
	}
}

// simStillIdle repeats the pass's checks on id: not held, and, unless the
// caller's own idle shutdown holds id, no shutdown or boot running here.
func (m *Manager) simStillIdle(id string, ownStop bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.simHeld(id) {
		return false
	}
	if ownStop {
		return true
	}
	ended, ok := m.shutAt[id]
	return !(ok && ended.pending) && !m.lifeBusy[id]
}

// pauseIdleSimulators is one pass over simulators, inside simPassBudget. It
// stamps held ones first. A simulator is frozen or shut down only when it
// is not held and has no shutdown or boot running here; the rest of the
// rules (booted slim by loupe, no call or log follow in flight, no
// Simulator.app, no Device Hub) are checked under the simulator's lock.
func (m *Manager) pauseIdleSimulators(ctx context.Context) {
	m.stampHeldSimulators()
	ctx, cancel := context.WithTimeout(ctx, simPassBudget)
	defer cancel()
	m.mu.Lock()
	pause, shutdown := m.simulatorPause, m.simulatorShutdown
	var candidates []*ios.Simulator
	for id, t := range m.targets {
		sim, ok := t.(*ios.Simulator)
		if !ok || !sim.Info().Booted() || m.simHeld(id) {
			continue
		}
		if ended, ok := m.shutAt[id]; (ok && ended.pending) || m.lifeBusy[id] {
			continue
		}
		candidates = append(candidates, sim)
	}
	m.mu.Unlock()
	// A tree left stopped with no marker is a freeze that crashed.
	sctx, scancel := context.WithTimeout(ctx, pauseBudget)
	ios.SweepStopped(sctx)
	scancel()
	if pause <= 0 && shutdown <= 0 {
		return
	}
	now := time.Now()
	for _, sim := range candidates {
		if ctx.Err() != nil {
			return
		}
		idle, ok := sim.IdleFor(now)
		if !ok {
			continue
		}
		switch {
		case shutdown > 0 && idle >= shutdown:
			m.stopIdleSimulator(ctx, sim, shutdown)
		case pause > 0 && idle >= pause && !sim.Paused():
			id := sim.ID()
			freezeSim(ctx, sim, pause, func() bool { return m.simStillIdle(id, false) })
		}
	}
}

// stopIdleSimulator shuts down one idle simulator, guarded as stopIdle
// guards an emulator's.
func (m *Manager) stopIdleSimulator(ctx context.Context, sim *ios.Simulator, idle time.Duration) {
	id := sim.ID()
	armed, ok := m.armIdleStop(id)
	if !ok {
		return
	}
	defer m.lifeEnd(id)
	defer m.ClearEnded(id, armed)
	sctx, cancel := context.WithTimeout(ctx, deviceLifeTimeout)
	defer cancel()
	stopSim(sctx, sim, idle, func() bool { return m.simStillIdle(id, true) })
}
