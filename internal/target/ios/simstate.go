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
	out, err := simctlListSeam(ctx, "-j", "devices", udid)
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

// generation is how many listings Update has applied.
func (s *Simulator) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// probeAndApply probes and applies the answer, and returns "" when the probe
// failed (a trace record says so) or a listing landed during it twice running;
// callers go on with the cached flag. A listing that lands mid-probe is newer
// than the answer, so it wins and the probe is repeated once. It also returns
// the listing count the answer was read at. Callers hold probeMu, so probes
// are serialized.
func (s *Simulator) probeAndApply(ctx context.Context) (string, uint64) {
	for range 2 {
		gen := s.generation()
		began := time.Now()
		state, err := s.probeState(ctx)
		took := time.Since(began).Milliseconds()
		if err != nil {
			s.emit(map[string]any{"kind": "simulator", "action": "probe", "target": s.ID(), "error": err.Error(), "tookMs": took})
			return "", 0
		}
		if s.applyState(state, gen, began, took) {
			return state, gen
		}
	}
	return "", 0
}

// applyState folds a probed state, read from began when the listing count was gen, into
// what this target believes, and reports false if a listing has landed since.
// It writes down, never up: Booted from a probe changes nothing. The check and
// the write share s.mu with Update, so a probe cannot overwrite a newer listing.
func (s *Simulator) applyState(state string, gen uint64, began time.Time, tookMs int64) bool {
	in := s.input() // before s.mu: the first call reads the UDID under it
	s.mu.Lock()
	if s.gen != gen {
		s.mu.Unlock()
		return false
	}
	demote := state != "Booted" && s.booted.Load()
	var stale uint64
	if demote {
		s.info.State = state
		s.booted.Store(false)
		// Under s.mu, so a booted listing and a helper after this one are newer.
		stale = in.invalidate()
	} else if state == "Shutdown" && !s.booted.Load() {
		// prepareSlim only runs on Shutdown, and a cached Shutting Down would skip it.
		s.info.State = "Shutdown"
	}
	s.mu.Unlock()
	s.boot.sawShutdown(state, began)
	if demote {
		s.hingeSent.reset()
		// Async: a swipe in flight holds the helper's lock for seconds, and the
		// shutdown is already known. A helper started after the demotion is spared.
		in.closeBefore(stale)
		// A listing after this one sees no edge, so the thaw starts here.
		udid := s.UDID()
		goBG(func() { Forget(context.Background(), udid) })
		s.emit(map[string]any{
			"kind": "simulator", "action": "probe", "target": s.ID(),
			"from": "Booted", "to": state, "tookMs": tookMs,
		})
	}
	return true
}

// liveState is the state ensureBooted decides on: the probe RefreshState just
// took if it is younger than simProbeReuse and no listing has landed since,
// else a new one. A stored probe serves one boot. Callers hold bootMu.
func (s *Simulator) liveState(ctx context.Context) string {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	state, at, gen := s.probedState, s.probedAt, s.probedGen
	s.probedState = ""
	if state != "" && time.Since(at) < simProbeReuse && gen == s.generation() {
		return state
	}
	state, _ = s.probeAndApply(ctx)
	return state
}

// RefreshState implements target.StateRefresher: it re-reads the state once, so
// the boot handler answers from a live flag. It waits for a probe already
// running and then probes again, since that one's answer is already applied
// and a boot in flight can leave the flag down for seconds. It never takes
// bootMu, so it does not wait out a boot.
func (s *Simulator) RefreshState(ctx context.Context) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	state, gen := s.probeAndApply(ctx)
	s.probedState, s.probedAt, s.probedGen = state, time.Now(), gen
}

// settleShutdown waits out a Shutting Down simulator, which simctl will not
// boot, and returns the state it left. A probe that fails or a shutdown that
// outlasts simSettleMax returns Shutdown and lets `simctl boot` say what it
// finds. Callers hold bootMu.
func (s *Simulator) settleShutdown(ctx context.Context) (string, error) {
	began := time.Now()
	gen := s.generation()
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
	// A listing that landed meanwhile is newer than this.
	s.mu.Lock()
	if s.gen == gen {
		s.info.State = state
	}
	s.mu.Unlock()
	s.emit(map[string]any{
		"kind": "simulator", "action": "settle", "target": s.ID(),
		"waitedMs": time.Since(began).Milliseconds(), "state": state,
	})
	return state, nil
}
