package ios

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// A simulator's one device setting is posture, and only on a device type
// with two panels, the iPhone Duo. simcap folds it the way Device Hub's hinge
// slider does, through CoreDevice, and reads the posture back from which
// panel is lit: the outer one is closed, the inner one opened.
//
// The lit panel only says folded or not: the inner one is lit from about
// 90 degrees up, and at 120 from either end. So halfOpened is read back from
// the angle as well: an inner panel lit with the hinge short of flat
// (simReportedPosture). Before this server has sent an angle it cannot tell
// half open from open, and reads opened.
//
// hingeAngle sends any angle, 0-180, for a slider. simcap's hinge is a
// one-way HID report with nothing to read back, so the angle a GET reports
// is the last one this server sent (simHinge), checked against the lit
// panel; see hingeReadback.

var (
	_ target.DeviceSettings = (*Simulator)(nil)
	_ target.SettingsGate   = (*Simulator)(nil)
)

// simPostureOptions are the postures a Duo can be put in, and the hinge
// angle each sends.
var simPostureOptions = []string{"closed", "halfOpened", "opened"}

var simHingeDegrees = map[string]int{"closed": 0, "halfOpened": 120, "opened": 180}

// simFlatFrom is the angle from which an open Duo reads opened, not
// halfOpened.
const simFlatFrom = 160

// simReportedPosture is the posture a GET reports for the lit panel's
// posture and the hinge angle, when the angle is known.
func simReportedPosture(lit string, deg float64, known bool) string {
	if lit == "opened" && known && deg < simFlatFrom {
		return "halfOpened"
	}
	return lit
}

// simLitPosture is the posture the lit panel reads once the hinge is at
// want's angle.
func simLitPosture(want string) string {
	if want == "halfOpened" {
		return "opened"
	}
	return want
}

// simPostureSettle bounds the wait for the lit panel to follow the hinge.
// A fold and an unfold each took about a second on loupe-duo.
const simPostureSettle = 4 * time.Second

// HasSettings reports whether the simulator is booted. Every booted
// simulator has the display settings (simsettings.go); posture and
// hingeAngle also need two panels (hasTwoPanels).
func (s *Simulator) HasSettings(ctx context.Context) bool {
	return s.requireBooted() == nil
}

// hasTwoPanels reports whether the simulator is booted and has two panels.
// The panel count comes from the device type and is read once. Only a
// simulator that would not thaw is an error; any other failed read counts
// as one panel.
func (s *Simulator) hasTwoPanels(ctx context.Context) (bool, error) {
	if s.requireBooted() != nil {
		return false, nil
	}
	if n := s.panels.Load(); n > 0 {
		return n >= 2, nil
	}
	out, err := s.input().do(ctx, 0, "panels")
	if errors.Is(err, ErrNotThawed) {
		return false, err
	}
	if err != nil {
		return false, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n <= 0 {
		// An older simcap answers err for an unknown command; nothing is
		// cached so a rebuilt one is asked again.
		return false, nil
	}
	s.panels.Store(int32(n))
	return n >= 2, nil
}

// readPosture asks simcap which posture the lit panel means. simcap answers
// none until CoreDevice has reported a lit panel, one half-second poll after
// the input process starts on a quiet Mac. A second was not enough with the
// load average at 370: the first read of a fresh process answered none.
func (s *Simulator) readPosture(ctx context.Context) (string, error) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		out, err := s.input().do(ctx, 0, "posture")
		if err != nil {
			return "", err
		}
		if out != "none" || time.Now().After(deadline) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// simHinge is the last hinge angle this server sent a simulator, and when.
type simHinge struct {
	mu  sync.Mutex
	set bool
	deg int
	at  time.Time
}

func (h *simHinge) record(deg int) {
	h.mu.Lock()
	h.set, h.deg, h.at = true, deg, time.Now()
	h.mu.Unlock()
}

// reset forgets the last angle, for a reboot or a hinge moved elsewhere.
func (h *simHinge) reset() {
	h.mu.Lock()
	h.set = false
	h.mu.Unlock()
}

func (h *simHinge) last() (deg int, at time.Time, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deg, h.at, h.set
}

// simPanelContradicts reports whether a lit panel cannot go with a hinge
// angle. On the iPhone Duo simulator the panel is not a function of the
// angle: it has hysteresis and depends on the path. Sweeps there read
// closed at 90 (coming down from 180 to 40, then up), and opened at 30
// (coming down by 5s from 180) and at 20 (coming up from 10), but a jump
// from 180 to 30 or 28 closed it. Neither panel was seen outside these
// bounds: closed at 100 or more coming up from 0, opened at 10 or less.
// Only those ends say the hinge moved some other way.
func simPanelContradicts(posture string, deg int) bool {
	switch posture {
	case "closed":
		return deg >= simOpenedAbove
	case "opened":
		return deg <= simClosedBelow
	}
	return false
}

const (
	simOpenedAbove = 135
	simClosedBelow = 5
)

// simSettlingPanel is the lit panel's posture as a GET counts it. Taking the
// Duo's hinge off flat lit the cover for about a second before the inner
// panel came back, for a jump or a sweep, to 150 or to 120. So while a write
// of simInnerLitFrom or more is settling, a cover reading is that blip and
// counts as the inner panel. Once settled, or for a smaller angle, which can
// leave the cover lit for good, the panel stands.
func simSettlingPanel(lit string, deg int, at time.Time, sent bool, now time.Time) string {
	if lit == "closed" && sent && deg >= simInnerLitFrom && now.Sub(at) < simPostureSettle {
		return "opened"
	}
	return lit
}

// simInnerLitFrom is the smallest angle that lit the inner panel whichever
// way the hinge came from (90 and 120 did, from shut and from flat; 60 from
// shut left the cover lit).
const simInnerLitFrom = 90

// hingeReadback is the angle a GET reports, given the posture the lit panel
// reads. The last angle sent stands unless the panel contradicts it
// (simPanelContradicts) once simPostureSettle has passed since it was sent,
// which means the hinge was moved some other way: Device Hub, or another
// server. Then, and before anything was sent, the angle is the one that
// posture sends. ok is false when there is neither.
func hingeReadback(posture string, deg int, at time.Time, sent bool, now time.Time) (float64, bool) {
	if sent && (!simPanelContradicts(posture, deg) || now.Sub(at) < simPostureSettle) {
		return float64(deg), true
	}
	if d, known := simHingeDegrees[posture]; known {
		return float64(d), true
	}
	return 0, false
}

// Settings implements DeviceSettings: posture and hingeAngle on a simulator
// with two panels, then the display settings every booted simulator has.
func (s *Simulator) Settings(ctx context.Context) ([]target.Setting, error) {
	if !s.HasSettings(ctx) {
		return nil, nil
	}
	// Offline restores use their saved package. Probing the panels through
	// simInput would count an automatic retry as a person's activity.
	if target.RestoringSettings(ctx) {
		return s.displaySettings(ctx)
	}
	var out []target.Setting
	two, err := s.hasTwoPanels(ctx)
	if err != nil {
		return nil, err
	}
	if two {
		posture, err := s.postureSettings(ctx)
		if err != nil {
			return nil, err
		}
		out = posture
	}
	display, err := s.displaySettings(ctx)
	if err != nil {
		return nil, err
	}
	return append(append(out, display...), s.offlineSetting(ctx)), nil
}

// postureSettings reads posture and, when it is known, hingeAngle.
func (s *Simulator) postureSettings(ctx context.Context) ([]target.Setting, error) {
	p, err := s.readPosture(ctx)
	if err != nil {
		return nil, err
	}
	if p == "none" {
		p = ""
	}
	deg, at, sent := s.hingeSent.last()
	now := time.Now()
	p = simSettlingPanel(p, deg, at, sent, now)
	d, known := hingeReadback(p, deg, at, sent, now)
	out := []target.Setting{{
		ID: "posture", Type: target.SettingEnum, Value: simReportedPosture(p, d, known), Options: simPostureOptions,
		Supported: true, Applies: "immediately",
	}}
	if known {
		out = append(out, target.HingeSetting(d))
	}
	// Once the panel has said the hinge moved elsewhere, the stored angle
	// is forgotten. Kept, it would come back as soon as the hinge moved
	// again to a panel that no longer contradicts it.
	if sent && simPanelContradicts(p, deg) && now.Sub(at) >= simPostureSettle {
		s.hingeSent.reset()
	}
	return out, nil
}

// ApplySettings implements DeviceSettings. Display settings run first, in
// simDisplayFields order, and posture or hingeAngle last: a hinge move has
// no clean undo, so nothing runs after it that could need one. A posture
// change returns once the lit panel has followed the hinge, so a GET
// straight after reads the new posture. A hingeAngle change returns once
// simcap has sent it, without that wait, because a slider sends one per tick.
func (s *Simulator) ApplySettings(ctx context.Context, changes map[string]any) (failed, notRestored []string, err error) {
	failed, notRestored, _, err = s.ApplyOfflineSettings(ctx, changes, "", func(ctx context.Context, pkg string) error {
		_, err := s.LaunchWith(ctx, pkg, "", nil)
		return err
	})
	return
}

// ApplyOfflineSettings pins the app to the package read before the ledger
// write. Report the relaunch to this request only.
func (s *Simulator) ApplyOfflineSettings(ctx context.Context, changes map[string]any, pkg string, launch target.OfflineLaunch) (failed, notRestored []string, relaunched bool, err error) {
	failed, notRestored, err = s.applySettings(ctx, changes, pkg, launch, &relaunched)
	return
}

func (s *Simulator) applySettings(ctx context.Context, changes map[string]any, pkg string, launch target.OfflineLaunch, relaunched *bool) (failed, notRestored []string, err error) {
	if len(changes) == 0 {
		return nil, nil, fmt.Errorf("%w: no changes given", target.ErrInvalidSetting)
	}
	if err := target.RejectPostureWithHinge(changes); err != nil {
		return nil, nil, err
	}
	var want string
	hinge := -1
	display := map[string]any{}
	for id, v := range changes {
		switch id {
		case "offline":
			if err := validateSimBool(v); err != nil {
				return nil, nil, fmt.Errorf("%w: offline: %s", target.ErrInvalidSetting, err)
			}
		case "posture":
			str, ok := v.(string)
			if _, known := simHingeDegrees[str]; !ok || !known {
				return nil, nil, fmt.Errorf("%w: posture: %v is not one of %v", target.ErrInvalidSetting, v, simPostureOptions)
			}
			want = str
		case target.HingeAngleID:
			deg, err := target.ParseHingeAngle(v)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %s", target.ErrInvalidSetting, err)
			}
			hinge = deg
		default:
			f, ok := simDisplayFieldByID(id)
			if !ok {
				return nil, nil, fmt.Errorf("%w: unknown setting %q", target.ErrInvalidSetting, id)
			}
			if err := f.validate(v); err != nil {
				return nil, nil, fmt.Errorf("%w: %s: %s", target.ErrInvalidSetting, id, err)
			}
			display[id] = v
		}
	}
	if !s.HasSettings(ctx) {
		if target.RestoringSettings(ctx) {
			return nil, nil, fmt.Errorf("%w: %s shut down during restore", target.ErrDeviceUnreachable, s.Label())
		}
		return nil, nil, fmt.Errorf("%w: %s is not booted", target.ErrInvalidSetting, s.Label())
	}
	moveHinge := want != "" || hinge >= 0
	if moveHinge {
		two, err := s.hasTwoPanels(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !two {
			return nil, nil, fmt.Errorf("%w: %s has one panel", target.ErrInvalidSetting, s.Label())
		}
	}
	hingeID := target.HingeAngleID
	if want != "" {
		hingeID = "posture"
	}
	on, offline := changes["offline"].(bool)
	var app target.Setting
	if offline {
		app = s.offlineSetting(ctx)
		if !app.Supported {
			return nil, nil, fmt.Errorf("%w: offline: %s", target.ErrInvalidSetting, app.Reason)
		}
		if pkg != "" && app.Package != pkg {
			return nil, nil, fmt.Errorf("%w: foreground app changed", target.ErrInvalidSetting)
		}
	}
	var done []simDisplayChange
	if len(display) > 0 {
		var failed, notRestored []string
		failed, notRestored, done, err = s.applyDisplaySettings(ctx, display)
		if err != nil {
			if offline {
				failed = append(failed, "offline")
			}
			if moveHinge {
				failed = append(failed, hingeID)
			}
			return failed, notRestored, err
		}
	}
	if offline {
		*relaunched, err = s.setOffline(ctx, app, on, launch)
		if err != nil {
			failed = []string{"offline"}
			if moveHinge {
				failed = append(failed, hingeID)
			}
			return failed, s.rollbackDisplay(ctx, done), err
		}
	}
	if !moveHinge {
		return nil, nil, nil
	}
	if err := s.applyHinge(ctx, want, hinge); err != nil {
		notRestored = s.rollbackDisplay(ctx, done)
		if offline {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), simSettingsRollbackTimeout)
			defer cancel()
			if _, e := s.RestoreOffline(rollback, app.Package, app.Value, on); e != nil {
				notRestored = append(notRestored, "offline")
			}
		}
		return []string{hingeID}, notRestored, err
	}
	return nil, nil, nil
}

// applyHinge sends hinge, or want's angle when hinge is negative.
func (s *Simulator) applyHinge(ctx context.Context, want string, hinge int) error {
	if hinge >= 0 {
		_, err := s.hinge.Set(ctx, hinge, s.sendHinge)
		return err
	}
	// The posture goes through the same coalescer as hingeAngle, settle wait
	// and all, so a slider angle queued behind it waits for it, and one
	// queued before it is replaced by it. A posture replaced by a newer
	// angle answers as a replaced angle does: with that angle's write.
	_, err := s.hinge.Set(ctx, simHingeDegrees[want], func(ctx context.Context, deg int) error {
		return s.setPosture(ctx, want, deg)
	})
	return err
}

// WriteHingeAngle implements HingeWriter.
func (s *Simulator) WriteHingeAngle(ctx context.Context, v any) (int, error) {
	deg, err := target.ParseHingeAngle(v)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", target.ErrInvalidSetting, err)
	}
	two, err := s.hasTwoPanels(ctx)
	if err != nil {
		return 0, err
	}
	if !two {
		return 0, fmt.Errorf("%w: %s has one panel", target.ErrInvalidSetting, s.Label())
	}
	return s.hinge.Set(ctx, deg, s.sendHinge)
}

// setPosture sends a posture's angle and waits for the lit panel to follow.
func (s *Simulator) setPosture(ctx context.Context, want string, deg int) error {
	if err := s.sendHinge(ctx, deg); err != nil {
		return err
	}
	want = simLitPosture(want)
	deadline := time.Now().Add(simPostureSettle)
	for {
		got, err := s.readPosture(ctx)
		if err != nil {
			return err
		}
		if got == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("posture: still %s %s after the hinge moved", got, simPostureSettle)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// sendHinge moves the hinge and records the angle for hingeReadback. An
// input process on the legacy route opens CoreDevice for the hinge alone,
// which simcap gives ten seconds.
func (s *Simulator) sendHinge(ctx context.Context, deg int) error {
	if _, err := s.input().do(ctx, target.SimHingeOpen, "hinge %d", deg); err != nil {
		return err
	}
	s.hingeSent.record(deg)
	return nil
}
