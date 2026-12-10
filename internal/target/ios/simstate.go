package ios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// A boot or Open re-reads the simulator's state instead of trusting the
// 5s listing, so one shut down outside loupe is booted at once. The probe only
// ever demotes: simctl reports Booted about 1.5s before SpringBoard is up, so
// promotion stays with `bootstatus -b` and the listing.
const (
	// simProbeTimeout is 9x the slowest probe measured (115ms) and shorter
	// than the fastest boot (1.96s), so a hung probe cannot outlive a boot.
	simProbeTimeout = time.Second
	// simSettlePoll is how often a boot waits on a Shutting Down simulator.
	simSettlePoll = 100 * time.Millisecond
	// simSettleMax is 3x the longest shutdown measured (3.2s).
	simSettleMax = 10 * time.Second
)

// simProbeReuse is how long a probe taken by RefreshState can serve the Boot
// that follows it. A var so a test can keep it from expiring on a slow machine.
var simProbeReuse = 250 * time.Millisecond

// simStateFrom reads one simulator's state out of `simctl list -j devices
// <udid>`. The JSON starts at the first brace and anything after it is
// ignored, since the hook returns stderr mixed into stdout. An unknown UDID
// answers with empty lists, which is an error here.
func simStateFrom(out []byte, udid string) (string, error) {
	i := bytes.IndexByte(out, '{')
	if i < 0 {
		return "", errors.New("simctl list: no JSON in output")
	}
	var doc struct {
		Devices map[string][]struct {
			UDID  string `json:"udid"`
			State string `json:"state"`
		} `json:"devices"`
	}
	if err := json.NewDecoder(bytes.NewReader(out[i:])).Decode(&doc); err != nil {
		return "", fmt.Errorf("simctl list: %w", err)
	}
	for _, devs := range doc.Devices {
		for _, d := range devs {
			if d.UDID == udid {
				if d.State == "" {
					return "", fmt.Errorf("simctl list: %s has no state", udid)
				}
				return d.State, nil
			}
		}
	}
	return "", fmt.Errorf("simctl list: %s not listed", udid)
}

// probeState asks simctl for this simulator's state, about 0.1s.
func (s *Simulator) probeState(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, simProbeTimeout)
	defer cancel()
	udid := s.UDID()
	out, err := simctl(ctx, "list", "-j", "devices", udid)
	if err != nil {
		return "", fmt.Errorf("simctl list: %v", err)
	}
	return simStateFrom(out, udid)
}

func (s *Simulator) emit(rec map[string]any) {
	if s.trace != nil {
		s.trace(rec)
	}
}

// freshState probes and applies the answer. A failed probe leaves a trace
// record and returns "", and callers go on with the cached flag. Callers hold
// bootMu.
func (s *Simulator) freshState(ctx context.Context) string {
	began := time.Now()
	state, err := s.probeState(ctx)
	took := time.Since(began).Milliseconds()
	if err != nil {
		s.emit(map[string]any{"kind": "simulator", "action": "probe", "target": s.ID(), "error": err.Error(), "tookMs": took})
		return ""
	}
	s.applyState(state, took)
	return state
}

// applyState folds a probed state into what this target believes. It writes
// down, never up: Booted from a probe changes nothing. Callers hold bootMu.
func (s *Simulator) applyState(state string, tookMs int64) {
	if state != "Booted" && s.booted.Load() {
		s.markDown(state)
		s.emit(map[string]any{
			"kind": "simulator", "action": "probe", "target": s.ID(),
			"from": "Booted", "to": state, "tookMs": tookMs,
		})
	}
	// prepareSlim only runs on Shutdown, and a cached Shutting Down would skip it.
	if state == "Shutdown" && !s.booted.Load() {
		s.setState("Shutdown")
	}
}

// liveState is the state ensureBooted decides on: the probe RefreshState just
// took if it is younger than simProbeReuse, else a new one. A stored probe
// serves one boot. Callers hold bootMu.
func (s *Simulator) liveState(ctx context.Context) string {
	if s.probedState != "" && time.Since(s.probedAt) < simProbeReuse {
		state := s.probedState
		s.probedState = ""
		// A listing may have been applied since the probe was taken.
		s.applyState(state, 0)
		return state
	}
	s.probedState = ""
	return s.freshState(ctx)
}

// markDown records that the simulator is no longer up and stops its input
// helper before returning. Unlike setBooted(false) the close is synchronous:
// this runs outside the manager's lock, and a close left running could kill
// the helper the boot starts next.
func (s *Simulator) markDown(state string) {
	s.setState(state)
	if s.booted.Swap(false) {
		s.hingeSent.reset()
		s.input().close()
	}
}

func (s *Simulator) setState(state string) {
	s.mu.Lock()
	s.info.State = state
	s.mu.Unlock()
}

// RefreshState implements target.StateRefresher: it re-reads the state once, so
// the boot handler answers from a live flag. A boot already running has just
// probed, so it is left alone.
func (s *Simulator) RefreshState(ctx context.Context) {
	if !s.bootMu.TryLock() {
		return
	}
	defer s.bootMu.Unlock()
	s.probedState = s.freshState(ctx)
	s.probedAt = time.Now()
}

// settleShutdown waits out a Shutting Down simulator, which simctl will not
// boot, and returns the state it left. A probe that fails or a shutdown that
// outlasts simSettleMax returns Shutdown and lets `simctl boot` say what it
// finds. Callers hold bootMu.
func (s *Simulator) settleShutdown(ctx context.Context) (string, error) {
	began := time.Now()
	state := "Shutting Down"
	for state == "Shutting Down" {
		if time.Since(began) >= simSettleMax {
			state = "Shutdown"
			break
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("boot %s: still shutting down: %w", s.Label(), ctx.Err())
		case <-time.After(simSettlePoll):
		}
		next, err := s.probeState(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("boot %s: still shutting down: %w", s.Label(), ctx.Err())
			}
			state = "Shutdown"
			break
		}
		state = next
	}
	s.setState(state)
	s.emit(map[string]any{
		"kind": "simulator", "action": "settle", "target": s.ID(),
		"waitedMs": time.Since(began).Milliseconds(), "state": state,
	})
	return state, nil
}
