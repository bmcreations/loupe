package ios

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Every booted simulator has three display settings, set through `simctl ui`
// and `simctl status_bar`: the text size, the appearance, and a pinned status
// bar. They sit beside posture and hingeAngle, which only a Duo has.

// simContentSizes are the content size categories `simctl ui content_size`
// takes and prints, smallest first. They are passed to simctl as they are.
var simContentSizes = []string{
	"extra-small", "small", "medium", "large", "extra-large",
	"extra-extra-large", "extra-extra-extra-large",
	"accessibility-medium", "accessibility-large", "accessibility-extra-large",
	"accessibility-extra-extra-large", "accessibility-extra-extra-extra-large",
}

// simPinnedStatusBar is the override pinnedStatusBar sets: the time and the
// indicators a screenshot shows, held still so two captures line up.
var simPinnedStatusBar = []string{
	"--time", "9:41",
	"--dataNetwork", "wifi", "--wifiMode", "active", "--wifiBars", "3",
	"--cellularMode", "active", "--cellularBars", "4",
	"--batteryState", "charged", "--batteryLevel", "100",
}

// simSettingsRollbackTimeout bounds a rollback's own context, detached from
// the request's, for the same reason Android's rollbackTimeout does.
const simSettingsRollbackTimeout = 10 * time.Second

// simDisplayField is one row of simDisplayFields. read returns the raw word
// simctl printed, parse turns it into the reported value (ok false when
// simctl reported unknown or unsupported), write sets a validated value, and
// restore writes back a raw word read before a change.
type simDisplayField struct {
	id       string
	typ      target.SettingType
	options  []string
	read     func(ctx context.Context, udid string) (string, error)
	parse    func(raw string) (any, bool)
	validate func(v any) error
	write    func(ctx context.Context, udid string, v any) error
	restore  func(ctx context.Context, udid, raw string) error
}

// simDisplayFields is iterated in this order for the GET response and for
// the order ApplySettings applies changes in (and, in reverse, rolls them
// back).
var simDisplayFields = []simDisplayField{
	{
		id: "contentSize", typ: target.SettingEnum, options: simContentSizes,
		read:  func(ctx context.Context, udid string) (string, error) { return simUIRead(ctx, udid, "content_size") },
		parse: func(raw string) (any, bool) { return raw, slices.Contains(simContentSizes, raw) },
		validate: func(v any) error {
			if s, ok := v.(string); !ok || !slices.Contains(simContentSizes, s) {
				return fmt.Errorf("%v is not one of %v", v, simContentSizes)
			}
			return nil
		},
		write: func(ctx context.Context, udid string, v any) error {
			return simctlRun(ctx, udid, "ui", udid, "content_size", v.(string))
		},
		restore: func(ctx context.Context, udid, raw string) error {
			if !slices.Contains(simContentSizes, raw) {
				return fmt.Errorf("contentSize was %q, which simctl can't set", raw)
			}
			return simctlRun(ctx, udid, "ui", udid, "content_size", raw)
		},
	},
	{
		id: "darkMode", typ: target.SettingBool,
		read:     func(ctx context.Context, udid string) (string, error) { return simUIRead(ctx, udid, "appearance") },
		parse:    func(raw string) (any, bool) { return raw == "dark", raw == "dark" || raw == "light" },
		validate: validateSimBool,
		write: func(ctx context.Context, udid string, v any) error {
			return simctlRun(ctx, udid, "ui", udid, "appearance", simAppearance(v.(bool)))
		},
		restore: func(ctx context.Context, udid, raw string) error {
			if raw != "dark" && raw != "light" {
				return fmt.Errorf("appearance was %q, which simctl can't set", raw)
			}
			return simctlRun(ctx, udid, "ui", udid, "appearance", raw)
		},
	},
	{
		id: "pinnedStatusBar", typ: target.SettingBool,
		read:     simStatusBarRead,
		parse:    func(raw string) (any, bool) { return raw == "pinned", true },
		validate: validateSimBool,
		write: func(ctx context.Context, udid string, v any) error {
			return simStatusBarWrite(ctx, udid, v.(bool))
		},
		// An override found before the change comes back as loupe's own:
		// simctl lists an override's values but takes them only as flags,
		// and loupe doesn't parse that list.
		restore: func(ctx context.Context, udid, raw string) error {
			return simStatusBarWrite(ctx, udid, raw == "pinned")
		},
	},
}

// ClaimScopedSettings implements target.ClaimScopedSettings: the display
// settings, which a simulator keeps until something changes them back, so an
// agent's AX5 or dark mode would otherwise outlast its claim.
func (s *Simulator) ClaimScopedSettings() []string {
	return append(simDisplayIDs(simDisplayFields), "offline")
}

func simDisplayFieldByID(id string) (simDisplayField, bool) {
	for _, f := range simDisplayFields {
		if f.id == id {
			return f, true
		}
	}
	return simDisplayField{}, false
}

func validateSimBool(v any) error {
	if _, ok := v.(bool); !ok {
		return fmt.Errorf("want a bool, got %T", v)
	}
	return nil
}

func simAppearance(dark bool) string {
	if dark {
		return "dark"
	}
	return "light"
}

// simUIRead runs `simctl ui <udid> <option>` and returns the last line it
// printed, which is the value.
func simUIRead(ctx context.Context, udid, option string) (string, error) {
	out, err := simctlOn(ctx, udid, "ui", udid, option)
	if err != nil {
		return "", fmt.Errorf("simctl ui %s: %w: %s", option, err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1]), nil
}

func simctlRun(ctx context.Context, udid string, args ...string) error {
	out, err := simctlOn(ctx, udid, args...)
	if err != nil {
		return fmt.Errorf("simctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// simStatusBarRead answers "pinned" when the simulator has a status bar
// override and "" when it has none. `simctl status_bar list` prints a
// two-line header, then one line per overridden field.
func simStatusBarRead(ctx context.Context, udid string) (string, error) {
	out, err := simctlOn(ctx, udid, "status_bar", udid, "list")
	if err != nil {
		return "", fmt.Errorf("simctl status_bar list: %w: %s", err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Current Status Bar Overrides") || strings.Trim(line, "=") == "" {
			continue
		}
		return "pinned", nil
	}
	return "", nil
}

func simStatusBarWrite(ctx context.Context, udid string, pinned bool) error {
	if !pinned {
		return simctlRun(ctx, udid, "status_bar", udid, "clear")
	}
	return simctlRun(ctx, udid, append([]string{"status_bar", udid, "override"}, simPinnedStatusBar...)...)
}

// displaySettings reads each display setting. A read simctl refuses, or a
// value it reports as unknown or unsupported, gives that row supported false
// and the reason, so the other rows and posture still answer. Only a literal
// "unsupported" says the runtime has no such setting: a refused read, and
// "unknown", which simctl prints when it could not detect the value, are
// marked unread so a restore keeps the row's original for another pass. A
// simulator that would not thaw answers no row, so that error is returned
// instead.
func (s *Simulator) displaySettings(ctx context.Context) ([]target.Setting, error) {
	udid := s.UDID()
	out := make([]target.Setting, 0, len(simDisplayFields))
	for _, f := range simDisplayFields {
		row := target.Setting{ID: f.id, Type: f.typ, Options: f.options, Applies: "immediately"}
		raw, err := f.read(ctx, udid)
		switch {
		case errors.Is(err, ErrNotThawed):
			return nil, err
		case err != nil:
			row.Reason, row.Unread = err.Error(), true
		default:
			if v, ok := f.parse(raw); ok {
				row.Value, row.Supported = v, true
			} else {
				row.Reason = fmt.Sprintf("simctl reports %q", raw)
				row.Unread = raw != "unsupported"
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// simDisplayChange is the rollback record for one display setting already
// changed: the field and the raw word it read before the write.
type simDisplayChange struct {
	field simDisplayField
	raw   string
}

// applyDisplaySettings applies the display settings in changes in table
// order. On a failure it rolls back what it changed and names the failed
// setting and every one after it. Every value has been validated. done is
// what it changed, for a caller that has more to apply after it.
func (s *Simulator) applyDisplaySettings(ctx context.Context, changes map[string]any) (failed, notRestored []string, done []simDisplayChange, err error) {
	s.displayMu.Lock()
	defer s.displayMu.Unlock()
	udid := s.UDID()
	var order []simDisplayField
	for _, f := range simDisplayFields {
		if _, ok := changes[f.id]; ok {
			order = append(order, f)
		}
	}
	for i, f := range order {
		raw, rerr := f.read(ctx, udid)
		if rerr != nil {
			return simDisplayIDs(order[i:]), s.rollbackDisplay(ctx, done), nil, fmt.Errorf("%s: read current value: %w", f.id, rerr)
		}
		// Recorded before the write, as Android's are: a write simctl fails
		// partway may still have changed the device.
		done = append(done, simDisplayChange{field: f, raw: raw})
		if werr := f.write(ctx, udid, changes[f.id]); werr != nil {
			return simDisplayIDs(order[i:]), s.rollbackDisplay(ctx, done), nil, fmt.Errorf("%s: %w", f.id, werr)
		}
	}
	return nil, nil, done, nil
}

// rollbackDisplay restores done, most recent first, under its own context,
// and names each setting whose restore failed.
func (s *Simulator) rollbackDisplay(ctx context.Context, done []simDisplayChange) []string {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), simSettingsRollbackTimeout)
	defer cancel()
	udid := s.UDID()
	var notRestored []string
	for i := len(done) - 1; i >= 0; i-- {
		if err := done[i].field.restore(rctx, udid, done[i].raw); err != nil {
			notRestored = append(notRestored, done[i].field.id)
		}
	}
	return notRestored
}

func simDisplayIDs(fields []simDisplayField) []string {
	ids := make([]string, len(fields))
	for i, f := range fields {
		ids[i] = f.id
	}
	return ids
}
