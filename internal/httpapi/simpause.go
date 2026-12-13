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
// its idle clock. It does nothing for any other target.
func (m *Manager) WakeSimulator(ctx context.Context, id string) {
	m.mu.Lock()
	sim, ok := m.targets[id].(*ios.Simulator)
	m.mu.Unlock()
	if ok {
		_ = ios.Wake(ctx, sim.UDID())
	}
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

// simStillIdle repeats the pass's checks on id: no session, claim or hands-off
// mark, and, unless the caller's own idle shutdown holds id, no shutdown or
// boot running here. A claim or a session also stamps a use, which the
// simulator's own checks see.
func (m *Manager) simStillIdle(id string, ownStop bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, open := m.sessions[id]; open {
		return false
	}
	if m.claimed != nil && m.claimed(id) {
		return false
	}
	if m.handsOff != nil && m.handsOff(id) {
		return false
	}
	if ownStop {
		return true
	}
	ended, ok := m.shutAt[id]
	return !(ok && ended.pending) && !m.lifeBusy[id]
}

// pauseIdleSimulators is one pass over simulators. Each one with a session
// (viewers and recordings) or a claim, from this server, is stamped used, so
// a server that freezes sees the use whichever server it came through; that
// runs even with both settings at 0. A simulator is frozen or shut down only
// when it is not hands off and has no shutdown or boot running here; the
// rest of the rules (booted slim by loupe, no call or log follow in flight,
// no Simulator.app, no Device Hub) are checked under the simulator's lock.
func (m *Manager) pauseIdleSimulators(ctx context.Context) {
	m.mu.Lock()
	pause, shutdown := m.simulatorPause, m.simulatorShutdown
	var candidates []*ios.Simulator
	for id, t := range m.targets {
		sim, ok := t.(*ios.Simulator)
		if !ok || !sim.Info().Booted() {
			continue
		}
		if _, open := m.sessions[id]; open {
			sim.MarkUsed()
			continue
		}
		if m.claimed != nil && m.claimed(id) {
			sim.MarkUsed()
			continue
		}
		if m.handsOff != nil && m.handsOff(id) {
			continue
		}
		if ended, ok := m.shutAt[id]; (ok && ended.pending) || m.lifeBusy[id] {
			continue
		}
		candidates = append(candidates, sim)
	}
	m.mu.Unlock()
	// A tree left stopped with no marker is a freeze that crashed.
	sctx, cancel := context.WithTimeout(ctx, pauseBudget)
	ios.SweepStopped(sctx)
	cancel()
	if pause <= 0 && shutdown <= 0 {
		return
	}
	now := time.Now()
	for _, sim := range candidates {
		idle, ok := sim.IdleFor(now)
		if !ok {
			continue
		}
		switch {
		case shutdown > 0 && idle >= shutdown:
			m.stopIdleSimulator(ctx, sim, shutdown)
		case pause > 0 && idle >= pause && !sim.Paused():
			id := sim.ID()
			pctx, cancel := context.WithTimeout(ctx, pauseBudget)
			freezeSim(pctx, sim, pause, func() bool { return m.simStillIdle(id, false) })
			cancel()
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
