package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

var scopedIDs = []string{"contentSize", "darkMode", "pinnedStatusBar"}

// scopedSim is a target with a simulator's three claim-scoped settings,
// whose values change when ApplySettings succeeds.
type scopedSim struct {
	stubTarget
	mu          sync.Mutex
	values      map[string]any
	applies     int
	applyErr    error
	beforeApply func()
}

func (d *scopedSim) ID() string                    { return "sim1" }
func (d *scopedSim) Label() string                 { return "sim1" }
func (d *scopedSim) ClaimScopedSettings() []string { return scopedIDs }

func (d *scopedSim) Settings(context.Context) ([]target.Setting, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rows := make([]target.Setting, 0, len(scopedIDs))
	for _, id := range scopedIDs {
		rows = append(rows, target.Setting{ID: id, Value: d.values[id], Supported: true})
	}
	return rows, nil
}

func (d *scopedSim) ApplySettings(_ context.Context, changes map[string]any) ([]string, []string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.beforeApply != nil {
		d.beforeApply()
	}
	d.applies++
	if d.applyErr != nil {
		return []string{"contentSize"}, nil, d.applyErr
	}
	for k, v := range changes {
		d.values[k] = v
	}
	return nil, nil, nil
}

func (d *scopedSim) get(id string) any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.values[id]
}

func (d *scopedSim) set(id string, v any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.values[id] = v
}

func (d *scopedSim) applyCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.applies
}

// restoreServer has sim1 registered at large, light and no status bar
// override, the claim book's ended hook wired as NewServer wires it, and a
// clock the test moves. The clock is atomic because a lapse's restore reads
// it from its own goroutine.
func restoreServer(t *testing.T) (*Server, *scopedSim, func(time.Duration)) {
	t.Helper()
	dev := &scopedSim{values: map[string]any{"contentSize": "large", "darkMode": false, "pinnedStatusBar": false}}
	m := NewManager(target.Options{})
	m.Register(dev)
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	s.claims.ended = s.settleSettingsLater
	var now atomic.Int64
	now.Store(time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC).UnixNano())
	s.claims.now = func() time.Time { return time.Unix(0, now.Load()).UTC() }
	return s, dev, func(d time.Duration) { now.Add(int64(d)) }
}

var (
	holderA = map[string]string{HeaderAgent: "claude", HeaderSession: "sess_a"}
	holderB = map[string]string{HeaderAgent: "claude", HeaderSession: "sess_b"}
)

func putScoped(t *testing.T, s *Server, hdr map[string]string, changes string) int {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/api/settings?target=sim1", strings.NewReader(`{"changes":`+changes+`}`))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	s.handleSettings(w, r)
	return w.Code
}

func mustClaim(t *testing.T, s *Server, hdr map[string]string) {
	t.Helper()
	if w := claimReq(s, http.MethodPost, "target=sim1", "", hdr); w.Code != http.StatusOK {
		t.Fatalf("claim = %d: %s", w.Code, w.Body.String())
	}
}

func mustRelease(t *testing.T, s *Server, hdr map[string]string) {
	t.Helper()
	if w := claimReq(s, http.MethodDelete, "target=sim1", "", hdr); w.Code != http.StatusNoContent {
		t.Fatalf("release = %d: %s", w.Code, w.Body.String())
	}
}

func TestReleasePutsClaimScopedSettingsBackBeforeAnswering(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	if code := putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large","darkMode":true,"pinnedStatusBar":true}`); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	if dev.get("contentSize") != "accessibility-extra-extra-extra-large" || dev.get("darkMode") != true {
		t.Fatalf("the change didn't take: %v", dev.values)
	}

	mustRelease(t, s, holderA)

	for id, want := range map[string]any{"contentSize": "large", "darkMode": false, "pinnedStatusBar": false} {
		if got := dev.get(id); got != want {
			t.Errorf("%s = %v after release, want %v", id, got, want)
		}
	}
}

func TestRestoreUsesTheValueFromBeforeTheClaimsFirstChange(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large"}`)
	putScoped(t, s, holderA, `{"contentSize":"accessibility-medium"}`)

	mustRelease(t, s, holderA)

	if got := dev.get("contentSize"); got != "large" {
		t.Errorf("contentSize = %v, want large, its value before the claim", got)
	}
}

func TestRestoreLeavesASettingChangedSinceTheClaimSetIt(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large","darkMode":true}`)
	dev.set("contentSize", "small") // a person, in the Simulator's own Settings

	mustRelease(t, s, holderA)

	if got := dev.get("contentSize"); got != "small" {
		t.Errorf("contentSize = %v, want small, the person's change", got)
	}
	if got := dev.get("darkMode"); got != false {
		t.Errorf("darkMode = %v, want false, put back", got)
	}
}

func TestANewClaimAfterALapseStartsFromTheSettingsBeforeIt(t *testing.T) {
	s, dev, advance := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large"}`)
	advance(claimLease + time.Second)

	mustClaim(t, s, holderB)

	if got := dev.get("contentSize"); got != "large" {
		t.Errorf("contentSize = %v when the next claim answered, want large", got)
	}
}

func TestALapsedClaimsSettingsComeBackOnTheirOwn(t *testing.T) {
	s, dev, advance := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"darkMode":true}`)
	advance(claimLease + time.Second)

	s.claims.list() // any call that reads the book notices the lapse

	waitUntil(t, "darkMode to come back", func() bool { return dev.get("darkMode") == false })
}

func TestADroppedTargetsSettingsExpireAfterSevenDays(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"darkMode":true}`)

	s.mgr.Unregister("sim1")
	s.claims.drop("sim1", "deleted")

	s.settleSettings("sim1")
	all, _ := s.restores.read()
	e, ok := all["sim1"]
	if !ok {
		t.Fatal("dropped a recent original")
	}
	e.Updated = time.Now().Add(-7 * 24 * time.Hour)
	if err := s.restores.store("sim1", e); err != nil {
		t.Fatal(err)
	}
	s.settleSettings("sim1")
	if all, _ := s.restores.read(); len(all) != 0 {
		t.Fatal("kept an expired record")
	}
	if n := dev.applyCount(); n != 1 {
		t.Errorf("ApplySettings ran %d times, want only the claim's own change", n)
	}
}

func TestAChangeMadeWithoutTheClaimStays(t *testing.T) {
	s, dev, _ := restoreServer(t)
	if code := putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large"}`); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	mustClaim(t, s, holderA)
	mustRelease(t, s, holderA)

	if got := dev.get("contentSize"); got != "accessibility-extra-extra-extra-large" {
		t.Errorf("contentSize = %v, want the change made before the claim to stay", got)
	}
}

func TestAFailedChangeLeavesNothingToPutBack(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	dev.applyErr = errors.New("simctl failed")
	if code := putScoped(t, s, holderA, `{"contentSize":"accessibility-extra-extra-extra-large"}`); code != http.StatusConflict {
		t.Fatalf("put = %d, want 409", code)
	}
	dev.applyErr = nil

	mustRelease(t, s, holderA)

	if n := dev.applyCount(); n != 1 {
		t.Errorf("ApplySettings ran %d times, want only the failed change", n)
	}
}

func TestARenewedClaimKeepsItsSettings(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"darkMode":true}`)

	mustClaim(t, s, holderA)

	if got := dev.get("darkMode"); got != true {
		t.Errorf("darkMode = %v after the holder renewed its claim, want true", got)
	}
}

func TestAReleaseThroughAnotherServerPutsSettingsBack(t *testing.T) {
	s, dev, _ := restoreServer(t)
	here, there, _, _ := twoServers(t)
	here.ended = s.settleSettingsLater
	s.claims = here
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"darkMode":true}`)

	if _, _, released, _ := there.release("sim1", "claude", "sess_a", false); !released {
		t.Fatal("the release through the other server didn't take")
	}
	s.claims.list() // this server reads the other's write

	waitUntil(t, "darkMode to come back", func() bool { return dev.get("darkMode") == false })
}

// Putting settings back runs with the target's ledger lock held, so it must
// not list simctl for a sim: id that is gone: a listing takes up to 5s, and
// every settings change on that target would wait it out.
func TestRestoringAGoneSimulatorsSettingsDoesNotListSimctl(t *testing.T) {
	m := NewManager(target.Options{})
	var scans atomic.Int32
	m.SetSimulatorRescan(func() { scans.Add(1) })
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	s.restores.store("sim:GONE", settingsEntry{Rows: map[string]settingsRow{"darkMode@": {ID: "darkMode"}}})

	s.settleSettings("sim:GONE")

	if n := scans.Load(); n != 0 {
		t.Errorf("simctl listed %d times while the ledger lock was held, want 0", n)
	}
	if all, _ := s.restores.read(); len(all) != 0 {
		t.Error("the gone simulator's record is still kept")
	}
}

func TestSettingsRestoreAcrossRestart(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "claims.json")
			s, dev, _ := restoreServer(t)
			if err := s.SetClaimsPaths("", path, "one"); err != nil {
				t.Fatal(err)
			}
			mustClaim(t, s, holderA)
			dev.beforeApply = func() {
				all, err := s.restores.read()
				row := all["sim1"].Rows[rowKey("darkMode", "")]
				if err != nil || row.Before != false || row.Last != true {
					t.Fatalf("ledger before ApplySettings: %+v, %v", row, err)
				}
			}
			if code := putScoped(t, s, holderA, `{"darkMode":true,"contentSize":"medium"}`); code != 200 {
				t.Fatal(code)
			}
			dev.beforeApply = nil
			dev.set("contentSize", "small")
			next, _, advance := restoreServer(t)
			next.mgr = s.mgr
			if !live {
				advance(claimLease + time.Second)
			}
			if err := next.SetClaimsPaths("", path, "two"); err != nil {
				t.Fatal(err)
			}
			if live {
				if dev.get("darkMode") != true {
					t.Fatal("restart restored a live claim")
				}
				mustRelease(t, next, holderA)
			} else {
				waitUntil(t, "startup restore", func() bool { all, _ := next.restores.read(); return len(all) == 0 && dev.get("darkMode") == false })
			}
			if dev.get("darkMode") != false || dev.get("contentSize") != "small" {
				t.Fatal("restart lost the original or overwrote a later edit")
			}
			info, err := os.Stat(filepath.Join(dir, "settings-restore.json"))
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("ledger = %v, %v", info, err)
			}
		})
	}
}

func TestKeepAndViewerSupersedeEarlierClaimChange(t *testing.T) {
	for _, viewer := range []bool{false, true} {
		t.Run(fmt.Sprintf("viewer=%v", viewer), func(t *testing.T) {
			s, dev, _ := restoreServer(t)
			mustClaim(t, s, holderA)
			putScoped(t, s, holderA, `{"darkMode":true,"contentSize":"medium"}`)
			if viewer {
				_, sess, id := heldSession(t)
				s.mgr.sessions["sim1"] = sess
				headers := map[string]string{HeaderViewer: strconv.FormatUint(id, 10), HeaderAgent: "claude", HeaderSession: "sess_a"}
				if code := putScoped(t, s, headers, `{"darkMode":true,"pinnedStatusBar":true}`); code != 200 {
					t.Fatal(code)
				}
			} else {
				r := httptest.NewRequest("PUT", "/api/settings?target=sim1", strings.NewReader(`{"changes":{"darkMode":true,"pinnedStatusBar":true},"keep":["darkMode","pinnedStatusBar"]}`))
				for k, v := range holderA {
					r.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				s.handleSettings(w, r)
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
			}
			mustRelease(t, s, holderA)
			if dev.get("darkMode") != true || dev.get("pinnedStatusBar") != true || dev.get("contentSize") != "large" {
				t.Error("keep or viewer change was undone, or unrelated row was kept")
			}
		})
	}
}

func TestLedgerMustBeDurableBeforeChangingDevice(t *testing.T) {
	s, dev, _ := restoreServer(t)
	dir := t.TempDir()
	if err := s.SetClaimsPaths("", filepath.Join(dir, "claims.json"), "one"); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, s, holderA)
	if err := os.Mkdir(filepath.Join(dir, "settings-restore.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if code := putScoped(t, s, holderA, `{"darkMode":true}`); code < 500 || dev.applyCount() != 0 {
		t.Fatalf("PUT = %d, writes = %d", code, dev.applyCount())
	}
}

type settingsAVD struct {
	*lifeTarget
	dev        *scopedSim
	darkAtSave any
}

func (a *settingsAVD) Settings(ctx context.Context) ([]target.Setting, error) {
	return a.dev.Settings(ctx)
}
func (a *settingsAVD) ApplySettings(ctx context.Context, changes map[string]any) ([]string, []string, error) {
	return a.dev.ApplySettings(ctx, changes)
}
func (a *settingsAVD) ClaimScopedSettings() []string { return scopedIDs }
func (a *settingsAVD) SaveWarm(ctx context.Context) error {
	a.darkAtSave = a.dev.get("darkMode")
	return a.lifeTarget.SaveWarm(ctx)
}
func (a *settingsAVD) SaveState(ctx context.Context) (bool, error) {
	a.darkAtSave = a.dev.get("darkMode")
	return a.lifeTarget.SaveState(ctx)
}

func TestRestoreBeforeShutdownSave(t *testing.T) {
	for _, suffix := range []string{"", "&save=1"} {
		for _, fail := range []bool{true, false} {
			t.Run(fmt.Sprintf("keepState%v/fail%v", suffix, fail), func(t *testing.T) {
				s, lt := newLifeServer(t, "avd:a", nil)
				_, dev, _ := restoreServer(t)
				dev.set("darkMode", true)
				a := &settingsAVD{lifeTarget: lt, dev: dev}
				s.mgr.Register(a)
				s.claims = newClaimBook(nil)
				if w := claimReq(s, "POST", "target=avd:a", "", holderA); w.Code != 200 {
					t.Fatal(w.Body.String())
				}
				since, _ := s.claims.heldSince("avd:a", "s:sess_a")
				if err := s.restores.store("avd:a", settingsEntry{Holder: "s:sess_a", Since: since, Rows: map[string]settingsRow{"darkMode@": {ID: "darkMode", Before: false, Last: true}}}); err != nil {
					t.Fatal(err)
				}
				if fail {
					dev.applyErr = errors.New("device refused")
				}
				r := httptest.NewRequest("POST", "/api/devices/shutdown?target=avd:a"+suffix, nil)
				for k, v := range holderA {
					r.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				s.handleDeviceShutdown(w, r)
				all, _ := s.restores.read()
				if fail {
					wantCode, wantStops := 502, int32(0)
					if suffix == "" {
						wantCode, wantStops = 200, 1
						if !strings.Contains(w.Body.String(), "saveSkipped") {
							t.Errorf("missing save warning: %s", w.Body.String())
						}
					}
					if w.Code != wantCode || a.darkAtSave != nil || len(all) != 1 || lt.stops.Load() != wantStops {
						t.Fatalf("failed restore: %d, saved=%v, ledger=%v", w.Code, a.darkAtSave, all)
					}
				} else if w.Code != 200 || a.darkAtSave != false || len(all) != 0 {
					t.Fatalf("shutdown: %s, saved=%v, ledger=%v", w.Body.String(), a.darkAtSave, all)
				}
			})
		}
	}
}

// retrySim's darkMode can read unsupported or refuse a write. While unread is
// set, the read of unreadID fails the way a simulator's does when simctl
// errors: no value, unsupported, marked unread.
type retrySim struct {
	*scopedSim
	unsupported bool
	refused     bool
	unreadID    string
	unread      atomic.Bool
}

func (d *retrySim) Settings(ctx context.Context) ([]target.Setting, error) {
	rows, err := d.scopedSim.Settings(ctx)
	for i := range rows {
		if rows[i].ID == "darkMode" {
			rows[i].Supported = !d.unsupported
		}
		if rows[i].ID == d.unreadID && d.unread.Load() {
			rows[i] = target.Setting{ID: rows[i].ID, Unread: true, Reason: "simctl ui: exit status 1"}
		}
	}
	return rows, err
}

func (d *retrySim) ApplySettings(ctx context.Context, changes map[string]any) ([]string, []string, error) {
	if _, ok := changes["darkMode"]; ok && d.refused {
		return nil, nil, errors.New("try again")
	}
	return d.scopedSim.ApplySettings(ctx, changes)
}

func TestRestoreFailureIsLocalToTheRow(t *testing.T) {
	for _, unsupported := range []bool{true, false} {
		t.Run(fmt.Sprintf("unsupported=%v", unsupported), func(t *testing.T) {
			s, dev, _ := restoreServer(t)
			d := &retrySim{scopedSim: dev, unsupported: unsupported, refused: true}
			s.mgr.Register(d)
			dev.set("darkMode", true)
			s.restores.store("sim1", orphanEntry())
			mustClaim(t, s, holderB)
			if code := putScoped(t, s, holderB, `{"contentSize":"medium"}`); code != 200 {
				t.Fatalf("unrelated PUT: %d", code)
			}
			all, _ := s.restores.read()
			_, pending := all["sim1"].Rows["darkMode@"]
			if pending == unsupported {
				t.Fatalf("pending=%v, unsupported=%v", pending, unsupported)
			}
			d.refused = false
			mustRelease(t, s, holderB)
			if dev.get("contentSize") != "large" || dev.get("darkMode") != unsupported {
				t.Fatal("lost the retry or the new claim's original")
			}
		})
	}
}

// unreadServer is restoreServer with holder A's claim having set contentSize
// to medium and darkMode to true, and the read of id failing since.
func unreadServer(t *testing.T, id string) (*Server, *retrySim) {
	t.Helper()
	s, dev, _ := restoreServer(t)
	d := &retrySim{scopedSim: dev, unreadID: id}
	s.mgr.Register(d)
	mustClaim(t, s, holderA)
	if code := putScoped(t, s, holderA, `{"contentSize":"medium","darkMode":true}`); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	d.unread.Store(true)
	return s, d
}

func pendingRows(t *testing.T, s *Server) map[string]settingsRow {
	t.Helper()
	all, err := s.restores.read()
	if err != nil {
		t.Fatal(err)
	}
	return all["sim1"].Rows
}

// A read that fails says nothing about the setting. Its original stays in
// the ledger for the next pass, and the rows that did read go back now.
func TestAFailedReadKeepsTheOriginalForRetry(t *testing.T) {
	s, d := unreadServer(t, "darkMode")

	mustRelease(t, s, holderA)

	if got := d.get("contentSize"); got != "large" {
		t.Errorf("contentSize = %v, want large: the unread row held back one that read fine", got)
	}
	want := settingsRow{ID: "darkMode", Before: false, Last: true}
	rows := pendingRows(t, s)
	if got, ok := rows["darkMode@"]; !ok || !reflect.DeepEqual(got, want) || len(rows) != 1 {
		t.Fatalf("ledger after the failed read = %+v, want only darkMode's original %+v", rows, want)
	}

	// Still unreadable: an absent value is not a person's change.
	s.settleSettings("sim1")
	if got, ok := pendingRows(t, s)["darkMode@"]; !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("a second failed read cleared the original: %+v", pendingRows(t, s))
	}
	if got := d.get("darkMode"); got != true {
		t.Fatalf("darkMode = %v before it could be read", got)
	}

	d.unread.Store(false)
	s.settleSettings("sim1")
	if got := d.get("darkMode"); got != false {
		t.Errorf("darkMode = %v after the read came back, want false, its value before the claim", got)
	}
	if rows := pendingRows(t, s); len(rows) != 0 {
		t.Errorf("ledger after the retry = %+v, want empty", rows)
	}
}

// The original a failed read left waiting is put back only if the device
// still shows what the claim set. A person who changed it meanwhile, on the
// device or in a viewer, keeps their value.
func TestAPersonsChangeWhileARestoreWaitsOnAReadIsKept(t *testing.T) {
	edits := map[string]func(*testing.T, *Server, *retrySim){
		"on the device": func(_ *testing.T, _ *Server, d *retrySim) {
			d.set("contentSize", "small")
		},
		"in a viewer": func(t *testing.T, s *Server, _ *retrySim) {
			_, sess, id := heldSession(t)
			s.mgr.sessions["sim1"] = sess
			viewer := map[string]string{HeaderViewer: strconv.FormatUint(id, 10)}
			if code := putScoped(t, s, viewer, `{"contentSize":"small"}`); code != http.StatusOK {
				t.Fatalf("viewer put = %d", code)
			}
		},
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			s, d := unreadServer(t, "contentSize")
			mustRelease(t, s, holderA)
			if _, ok := pendingRows(t, s)["contentSize@"]; !ok || d.get("contentSize") != "medium" {
				t.Fatalf("contentSize's original is not waiting: %+v, device %v", pendingRows(t, s), d.get("contentSize"))
			}
			if got := d.get("darkMode"); got != false {
				t.Fatalf("darkMode = %v, want false, put back at the release", got)
			}

			d.unread.Store(false)
			edit(t, s, d)
			s.settleSettings("sim1")

			if got := d.get("contentSize"); got != "small" {
				t.Errorf("contentSize = %v, want small, the person's change", got)
			}
			if rows := pendingRows(t, s); len(rows) != 0 {
				t.Errorf("ledger = %+v, want empty", rows)
			}
		})
	}
}

func orphanEntry() settingsEntry {
	return settingsEntry{Holder: "old", Updated: time.Now(), Rows: map[string]settingsRow{"darkMode@": {ID: "darkMode", Before: false, Last: true}}}
}

func TestRestoreAfterOfflineRestart(t *testing.T) {
	for _, action := range []string{"boot", "delete"} {
		t.Run(action, func(t *testing.T) {
			s, lt := newLifeServer(t, "avd:a", nil)
			_, dev, _ := restoreServer(t)
			dev.set("darkMode", true)
			lt.boots, lt.bootUp = true, true
			s.claims = newClaimBook(nil)
			s.mgr.Register(&settingsAVD{lifeTarget: lt, dev: dev})
			s.restores.store("avd:a", orphanEntry())
			if err := s.startSettingsRestore(); err != nil {
				t.Fatal(err)
			}
			if dev.get("darkMode") != true {
				t.Fatal("read stopped target")
			}
			var w *httptest.ResponseRecorder
			if action == "boot" {
				w = doRecord(s, http.MethodPost, "/api/devices/boot?target=avd:a", nil)
				if dev.get("darkMode") != false {
					t.Errorf("boot did not retry: %s", w.Body.String())
				}
			} else {
				w = doRecord(s, http.MethodDelete, "/api/devices?target=avd:a", nil)
			}
			if all, _ := s.restores.read(); len(all) != 0 || w.Code >= 300 {
				t.Fatalf("%d %s: ledger %v", w.Code, w.Body.String(), all)
			}
		})
	}
}

type sleepingTarget struct {
	*scopedSim
	paused  atomic.Bool
	checked atomic.Bool
}

func (d *sleepingTarget) Paused() bool { d.checked.Store(true); return d.paused.Load() }

func TestSettingsRetryDoesNotWakeAnIdleGuest(t *testing.T) {
	s, dev, _ := restoreServer(t)
	d := &sleepingTarget{scopedSim: dev}
	s.mgr.Register(d)
	d.paused.Store(true)
	dev.set("darkMode", true)
	if err := s.restores.store("sim1", orphanEntry()); err != nil {
		t.Fatal(err)
	}
	if err := s.startSettingsRestore(); err != nil {
		t.Fatal(err)
	}
	// The retry must leave paused guests alone until the next real wake.
	if !d.checked.Load() || dev.get("darkMode") != true || len(pendingRows(t, s)) != 1 {
		t.Fatal("paused guest was touched")
	}
	d.paused.Store(false)
	s.settingsReady("sim1")
	if dev.get("darkMode") != false || len(pendingRows(t, s)) != 0 {
		t.Fatal("no retry on wake")
	}
}

func TestSecondClaimDuringUnreadRestore(t *testing.T) {
	s, d := unreadServer(t, "darkMode")
	mustRelease(t, s, holderA)
	mustClaim(t, s, holderB)
	if code := putScoped(t, s, holderB, `{"contentSize":"small"}`); code != 200 {
		t.Fatal(code)
	}
	d.unread.Store(false)
	s.settleSettings("sim1")
	if d.get("contentSize") != "small" || len(pendingRows(t, s)) != 2 {
		t.Fatal("retry disturbed second claim")
	}
	mustRelease(t, s, holderB)
	if d.get("darkMode") != false || d.get("contentSize") != "large" || len(pendingRows(t, s)) != 0 {
		t.Fatal("originals lost on second release")
	}
}

type conditionAVD struct {
	*settingsAVD
	order        []string
	refuse       bool
	failAirplane bool
	suspended    bool
}

func (a *conditionAVD) ClaimScopedSettings() []string {
	return new(android.Emulator).ClaimScopedSettings()
}
func (a *conditionAVD) Settings(context.Context) ([]target.Setting, error) {
	var rows []target.Setting
	for _, id := range []string{"wifi", "airplaneMode", "batteryLevel"} {
		rows = append(rows, target.Setting{ID: id, Value: a.dev.get(id), Supported: true, WiFiDisabledByAirplaneMode: id == "wifi" && a.suspended})
	}
	return rows, nil
}
func (a *conditionAVD) ApplySettings(ctx context.Context, changes map[string]any) ([]string, []string, error) {
	for id := range changes {
		a.order = append(a.order, id)
		if id == "batteryLevel" && a.refuse {
			return []string{id}, nil, errors.New("KO: refused")
		}
		if id == "airplaneMode" {
			if a.failAirplane {
				return []string{id}, nil, errors.New("airplane restore failed")
			}
			if changes[id] == true && a.dev.get("wifi") == true {
				a.suspended = true
				a.dev.set("wifi", false)
			} else if changes[id] == false && a.suspended {
				a.dev.set("wifi", true)
				a.suspended = false
			}
		}
	}
	// Android applies the explicit Wi-Fi choice after airplane mode.
	if _, changed := changes["wifi"]; changed {
		a.suspended = false
	}
	return a.dev.ApplySettings(ctx, changes)
}

func TestEmulatorConditionsBeforeSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		for _, suffix := range []string{"", "&save=1"} {
			s, lt := newLifeServer(t, "avd:a", nil)
			_, dev, _ := restoreServer(t)
			a := &conditionAVD{settingsAVD: &settingsAVD{lifeTarget: lt, dev: dev}}
			s.mgr.Register(a)
			s.claims = newClaimBook(nil)
			if w := claimReq(s, "POST", "target=avd:a", "", holderA); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			dev.set("wifi", true)
			dev.set("airplaneMode", false)
			dev.set("batteryLevel", 100.0)
			request := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				for k, v := range holderA {
					r.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				if method == "PUT" {
					s.handleSettings(w, r)
				} else {
					s.handleDeviceShutdown(w, r)
				}
				return w
			}
			if w := request("PUT", "/api/settings?target=avd:a", `{"changes":{"airplaneMode":true,"wifi":false,"batteryLevel":10}}`); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			a.order = nil
			a.refuse = fail
			w := request("POST", "/api/devices/shutdown?target=avd:a"+suffix, "")
			if len(a.order) != 3 || a.order[0] != "airplaneMode" || dev.get("wifi") != true || dev.get("airplaneMode") != false {
				t.Fatalf("restore order %v, shutdown %s", a.order, w.Body.String())
			}
			if fail {
				if a.darkAtSave != nil || !strings.Contains(w.Body.String(), "KO") || (suffix != "" && w.Code != 502) || (suffix == "" && !strings.Contains(w.Body.String(), "saveSkipped")) {
					t.Fatalf("saved %v, response %d %s", a.darkAtSave, w.Code, w.Body.String())
				}
			} else if w.Code != 200 || a.darkAtSave == nil || dev.get("batteryLevel") != 100.0 {
				t.Fatalf("saved %v, response %d %s", a.darkAtSave, w.Code, w.Body.String())
			}
		}
	}
}

func TestEmulatorConditionsDistinguishSuspendedWiFiFromManualOff(t *testing.T) {
	for _, suspended := range []bool{false, true} {
		s, dev, _ := restoreServer(t)
		dev.set("airplaneMode", true)
		dev.set("wifi", false)
		dev.set("batteryLevel", 52.0)
		a := &conditionAVD{settingsAVD: &settingsAVD{dev: dev}, suspended: suspended}
		e := settingsEntry{Rows: map[string]settingsRow{
			"airplaneMode@": {ID: "airplaneMode", Before: false, Last: true},
			"wifi@":         {ID: "wifi", Before: false, Last: true},
			"batteryLevel@": {ID: "batteryLevel", Before: 100.0, Last: 19.0},
		}}
		if err := s.restoreSettings("avd:a", a, e); err != nil {
			t.Fatal(err)
		}
		if dev.get("wifi") != false || dev.get("batteryLevel") != 52.0 || slices.Contains(a.order, "wifi") != suspended {
			t.Fatalf("suspended %v: writes %v, wifi %v, level %v", suspended, a.order, dev.get("wifi"), dev.get("batteryLevel"))
		}
	}
}

func TestEmulatorConditionsSeparateRequests(t *testing.T) {
	for _, initiallyOn := range []bool{true, false} {
		s, lt := newLifeServer(t, "avd:a", nil)
		_, dev, _ := restoreServer(t)
		a := &conditionAVD{settingsAVD: &settingsAVD{lifeTarget: lt, dev: dev}}
		s.mgr.Register(a)
		s.claims = newClaimBook(nil)
		s.claims.ended = s.settleSettingsLater
		if w := claimReq(s, "POST", "target=avd:a", "", holderA); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		dev.set("wifi", initiallyOn)
		dev.set("airplaneMode", false)
		put := func(body string) {
			t.Helper()
			r := httptest.NewRequest("PUT", "/api/settings?target=avd:a", strings.NewReader(body))
			for k, v := range holderA {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			s.handleSettings(w, r)
			if w.Code != 200 {
				t.Fatal(w.Body.String())
			}
		}
		if !initiallyOn {
			put(`{"changes":{"wifi":true}}`)
		}
		put(`{"changes":{"airplaneMode":true}}`)
		if !a.suspended {
			t.Fatal("expected suspended Wi-Fi")
		}
		put(`{"changes":{"wifi":true}}`)
		if w := claimReq(s, "DELETE", "target=avd:a", "", holderA); w.Code != 204 {
			t.Fatal(w.Body.String())
		}
		if dev.get("wifi") != initiallyOn || dev.get("airplaneMode") != false {
			t.Errorf("original Wi-Fi %v, restored %v, airplane %v", initiallyOn, dev.get("wifi"), dev.get("airplaneMode"))
		}
	}
}

func TestEmulatorConditionsAirplaneFailureKeepsSuspendedWiFi(t *testing.T) {
	s, dev, _ := restoreServer(t)
	dev.set("airplaneMode", true)
	dev.set("wifi", false)
	a := &conditionAVD{settingsAVD: &settingsAVD{dev: dev}, suspended: true, failAirplane: true}
	e := settingsEntry{Rows: map[string]settingsRow{
		"airplaneMode@": {ID: "airplaneMode", Before: false, Last: true},
		"wifi@":         {ID: "wifi", Before: false, Last: true},
	}}
	if err := s.restoreSettings("avd:a", a, e); err == nil || len(e.Rows) != 2 || slices.Contains(a.order, "wifi") {
		t.Fatalf("failed restore %v, pending %v writes %v", err, e.Rows, a.order)
	}
	a.failAirplane = false
	if err := s.restoreSettings("avd:a", a, e); err != nil || len(e.Rows) != 0 || dev.get("wifi") != false || dev.get("airplaneMode") != false {
		t.Fatalf("retry %v, pending %v, Wi-Fi %v, airplane %v", err, e.Rows, dev.get("wifi"), dev.get("airplaneMode"))
	}
}
