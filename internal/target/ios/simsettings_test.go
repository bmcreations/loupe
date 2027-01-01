package ios

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// fakeSimUI stands in for simctl's ui and status_bar verbs on one
// simulator, starting at large, light, with no status bar override. Every
// write is recorded in writes; a verb in fail ("content_size", "appearance",
// "status_bar") answers an error for that many writes, then succeeds.
type fakeSimUI struct {
	mu          sync.Mutex
	contentSize string
	appearance  string
	pinned      bool
	writes      []string
	fail        map[string]int
}

func stubSimUI(t *testing.T) *fakeSimUI {
	t.Helper()
	f := &fakeSimUI{contentSize: "large", appearance: "light", fail: map[string]int{}}
	bg.Wait()
	simctl = f.run
	t.Cleanup(restoreSimctl)
	return f
}

func (f *fakeSimUI) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case len(args) == 3 && args[0] == "ui":
		switch args[2] {
		case "content_size":
			return []byte(f.contentSize + "\n"), nil
		case "appearance":
			return []byte(f.appearance + "\n"), nil
		}
	case len(args) == 4 && args[0] == "ui":
		f.writes = append(f.writes, strings.Join(args, " "))
		if f.fail[args[2]] > 0 {
			f.fail[args[2]]--
			return []byte("An error was encountered processing the command"), errExit
		}
		switch args[2] {
		case "content_size":
			f.contentSize = args[3]
		case "appearance":
			f.appearance = args[3]
		}
		return nil, nil
	case len(args) == 3 && args[0] == "status_bar" && args[2] == "list":
		out := "Current Status Bar Overrides:\n=============================\n"
		if f.pinned {
			out += "Time: 9:41\nBattery: State: Charged, Level: 100\n"
		}
		return []byte(out), nil
	case len(args) >= 3 && args[0] == "status_bar":
		f.writes = append(f.writes, strings.Join(args, " "))
		if f.fail["status_bar"] > 0 {
			f.fail["status_bar"]--
			return []byte("An error was encountered processing the command"), errExit
		}
		f.pinned = args[2] == "override"
		return nil, nil
	}
	return []byte("unexpected simctl " + strings.Join(args, " ")), errExit
}

func (f *fakeSimUI) state() (string, string, bool, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.contentSize, f.appearance, f.pinned, slices.Clone(f.writes)
}

func bootedPhone() *Simulator {
	return NewSimulator(SimInfo{UDID: "U1", Name: "iPhone 17", State: "Booted"}, "")
}

func settingByID(settings []target.Setting, id string) (target.Setting, bool) {
	for _, s := range settings {
		if s.ID == id {
			return s, true
		}
	}
	return target.Setting{}, false
}

func TestPhoneSimulatorReportsDisplaySettings(t *testing.T) {
	f := stubSimUI(t)
	f.contentSize, f.appearance, f.pinned = "accessibility-extra-extra-extra-large", "dark", true
	s := bootedPhone()
	if !s.HasSettings(t.Context()) {
		t.Fatal("a booted phone simulator has no settings")
	}
	got, err := s.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if ids := simDisplayIDs(simDisplayFields); len(got) != len(ids)+1 || got[len(ids)].ID != "offline" {
		t.Fatalf("Settings = %+v, want only %v", got, ids)
	}
	for id, want := range map[string]any{
		"contentSize": "accessibility-extra-extra-extra-large", "darkMode": true, "pinnedStatusBar": true,
	} {
		row, ok := settingByID(got, id)
		if !ok || row.Value != want || !row.Supported || row.Applies != "immediately" {
			t.Errorf("%s = %+v, want value %v, supported", id, row, want)
		}
	}
	if row, _ := settingByID(got, "contentSize"); row.Type != target.SettingEnum || !slices.Equal(row.Options, simContentSizes) {
		t.Errorf("contentSize = %+v, want an enum of %v", row, simContentSizes)
	}
	if row, _ := settingByID(got, "darkMode"); row.Type != target.SettingBool {
		t.Errorf("darkMode type = %q, want bool", row.Type)
	}
}

func TestPhoneSimulatorAppliesDisplaySettings(t *testing.T) {
	f := stubSimUI(t)
	s := bootedPhone()
	failed, notRestored, err := s.ApplySettings(t.Context(), map[string]any{
		"contentSize": "extra-extra-extra-large", "darkMode": true, "pinnedStatusBar": true,
	})
	if err != nil || failed != nil || notRestored != nil {
		t.Fatalf("apply: failed %v, notRestored %v, %v", failed, notRestored, err)
	}
	size, look, pinned, writes := f.state()
	if size != "extra-extra-extra-large" || look != "dark" || !pinned {
		t.Errorf("state = %q, %q, pinned %v", size, look, pinned)
	}
	if len(writes) != 3 || writes[0] != "ui U1 content_size extra-extra-extra-large" || writes[1] != "ui U1 appearance dark" ||
		!strings.HasPrefix(writes[2], "status_bar U1 override --time 9:41") {
		t.Errorf("writes = %q", writes)
	}
	if _, _, err := s.ApplySettings(t.Context(), map[string]any{"pinnedStatusBar": false, "darkMode": false}); err != nil {
		t.Fatal(err)
	}
	if _, look, pinned, writes := f.state(); look != "light" || pinned || writes[len(writes)-1] != "status_bar U1 clear" {
		t.Errorf("after unpinning: %q, pinned %v, writes %q", look, pinned, writes)
	}
}

func TestPhoneSimulatorRefusesABadDisplayValueBeforeWriting(t *testing.T) {
	f := stubSimUI(t)
	s := bootedPhone()
	for _, changes := range []map[string]any{
		{"contentSize": "huge"},
		{"contentSize": 3},
		{"darkMode": "yes"},
		{"pinnedStatusBar": 1},
		{"darkMode": true, "contentSize": "huge"},
		{"fontScale": 1.3},
		{"posture": "closed"},
	} {
		if _, _, err := s.ApplySettings(t.Context(), changes); !errors.Is(err, target.ErrInvalidSetting) {
			t.Errorf("%v = %v, want ErrInvalidSetting", changes, err)
		}
	}
	if _, _, _, writes := f.state(); writes != nil {
		t.Errorf("refused changes wrote %q", writes)
	}
}

// A failed write rolls back what this call already changed, and names the
// failed setting and every one after it.
func TestPhoneSimulatorRollsBackDisplaySettingsOnFailure(t *testing.T) {
	f := stubSimUI(t)
	f.fail["appearance"] = 1
	s := bootedPhone()
	failed, notRestored, err := s.ApplySettings(t.Context(), map[string]any{
		"contentSize": "accessibility-medium", "darkMode": true, "pinnedStatusBar": true,
	})
	if err == nil || errors.Is(err, target.ErrInvalidSetting) {
		t.Fatalf("err = %v, want a write failure", err)
	}
	if !slices.Equal(failed, []string{"darkMode", "pinnedStatusBar"}) || notRestored != nil {
		t.Errorf("failed %v, notRestored %v", failed, notRestored)
	}
	size, _, pinned, writes := f.state()
	if size != "large" || pinned {
		t.Errorf("after rollback: contentSize %q, pinned %v; writes %q", size, pinned, writes)
	}
	if writes[len(writes)-1] != "ui U1 content_size large" {
		t.Errorf("last write = %q, want contentSize restored", writes[len(writes)-1])
	}
}

// One read simctl refuses leaves that row unsupported with the reason; the
// others still answer.
func TestPhoneSimulatorReportsAFailedReadOnItsRowOnly(t *testing.T) {
	f := stubSimUI(t)
	simctl = func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 3 && args[2] == "appearance" {
			return []byte("Invalid device state"), errExit
		}
		return f.run(ctx, args...)
	}
	got, err := bootedPhone().Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := settingByID(got, "darkMode"); row.Supported || !strings.Contains(row.Reason, "Invalid device state") {
		t.Errorf("darkMode = %+v, want unsupported with simctl's reason", row)
	} else if !row.Unread {
		t.Error("darkMode's failed read is not marked unread, so a restore would drop its original")
	}
	if row, _ := settingByID(got, "contentSize"); !row.Supported || row.Value != "large" || row.Unread {
		t.Errorf("contentSize = %+v", row)
	}
}

// simctl prints "unknown" when it could not detect the value and
// "unsupported" when the runtime has no such setting. Only the first is
// worth reading again.
func TestPhoneSimulatorTellsAnUnknownValueFromAnUnsupportedSetting(t *testing.T) {
	for word, unread := range map[string]bool{"unknown": true, "unrecognized response": true, "": true, "unsupported": false} {
		t.Run("simctl prints "+strconv.Quote(word), func(t *testing.T) {
			f := stubSimUI(t)
			f.appearance, f.contentSize = word, word
			got, err := bootedPhone().Settings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"darkMode", "contentSize"} {
				row, _ := settingByID(got, id)
				if row.Supported || row.Reason == "" || row.Unread != unread {
					t.Errorf("%s = %+v, want unsupported with a reason and unread %v", id, row, unread)
				}
			}
			if row, _ := settingByID(got, "pinnedStatusBar"); !row.Supported || row.Unread {
				t.Errorf("pinnedStatusBar = %+v", row)
			}
		})
	}
}

func TestShutDownPhoneSimulatorHasNoSettings(t *testing.T) {
	stubSimUI(t)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone 17", State: "Shutdown"}, "")
	if s.HasSettings(t.Context()) {
		t.Fatal("a shut-down simulator claimed device settings")
	}
	if _, _, err := s.ApplySettings(t.Context(), map[string]any{"darkMode": true}); !errors.Is(err, target.ErrInvalidSetting) {
		t.Fatalf("darkMode on a shut-down simulator = %v, want ErrInvalidSetting", err)
	}
}

func TestSettingsRestoreRetriesLeaveSimulatorIdle(t *testing.T) {
	for _, mode := range []string{"unread", "write failed", "viewer"} {
		t.Run(mode, func(t *testing.T) {
			newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			f := stubSimUI(t)
			s := NewSimulator(SimInfo{UDID: udidA, Name: "iPhone 17", State: "Booted"}, "")
			ctx := target.WithSettingsRestore(t.Context())
			f.appearance = "unknown"
			if mode != "unread" {
				f.appearance = "dark"
				f.fail["appearance"] = 4
			}
			for i := 0; i < 2; i++ {
				rows, err := s.Settings(ctx)
				if err != nil {
					t.Fatal(err)
				}
				dark, _ := settingByID(rows, "darkMode")
				if mode == "unread" {
					if !dark.Unread {
						t.Fatal("expected failed read")
					}
				} else {
					if _, _, err := s.ApplySettings(ctx, map[string]any{"darkMode": false}); err == nil {
						t.Fatal("write unexpectedly succeeded")
					}
				}
				if mode == "viewer" && i == 0 {
					if _, err := s.Settings(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			elapsed, ok := s.IdleFor(time.Now())
			if !ok || (elapsed < time.Minute) != (mode == "viewer") {
				t.Fatalf("after two retries idle=%v, ok=%v", elapsed, ok)
			}
			if mode != "viewer" {
				mustFreeze(t, udidA, minute)
				if _, err := s.Settings(ctx); !errors.Is(err, ErrNotThawed) || !s.Paused() {
					t.Fatalf("retry on frozen simulator: %v", err)
				}
				unlock, err := lockSim(t.Context(), udidA)
				if err != nil {
					t.Fatal(err)
				}
				release, _, ok, err := reserveStop(t.Context(), udidA, minute)
				unlock()
				if !ok || err != nil {
					t.Fatalf("idle shutdown reservation: %v, %v", ok, err)
				}
				release()
			}
		})
	}
}

func TestConcurrentViewerStampSurvivesSettingsRestore(t *testing.T) {
	readyToFreeze(t, udidA, 100)
	f := stubSimUI(t)
	s := NewSimulator(SimInfo{UDID: udidA, Name: "iPhone 17", State: "Booted"}, "")
	reading, resume := make(chan struct{}), make(chan struct{})
	simctl = func(ctx context.Context, args ...string) ([]byte, error) {
		if target.RestoringSettings(ctx) && args[2] == "appearance" {
			close(reading)
			<-resume
		}
		return f.run(ctx, args...)
	}
	done := make(chan error, 1)
	go func() { _, err := s.Settings(target.WithSettingsRestore(t.Context())); done <- err }()
	select {
	case <-reading:
		// The viewer's own call stamps use while the retry is in flight.
		s.MarkUsed()
	case err := <-done:
		t.Fatalf("restore missed the display read: %v", err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if elapsed, ok := s.IdleFor(time.Now()); !ok || elapsed >= time.Minute {
		t.Fatalf("viewer stamp lost: %v, %v", elapsed, ok)
	}
}
