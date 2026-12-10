package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

var scopedIDs = []string{"contentSize", "darkMode", "pinnedStatusBar"}

// scopedSim is a target with a simulator's three claim-scoped settings,
// whose values change when ApplySettings succeeds.
type scopedSim struct {
	stubTarget
	mu       sync.Mutex
	values   map[string]any
	applies  int
	applyErr error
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

func TestADroppedTargetsSettingsAreForgotten(t *testing.T) {
	s, dev, _ := restoreServer(t)
	mustClaim(t, s, holderA)
	putScoped(t, s, holderA, `{"darkMode":true}`)

	s.mgr.Unregister("sim1")
	s.claims.drop("sim1", "deleted")

	waitUntil(t, "the record to go", func() bool { return s.restores.entry("sim1") == nil })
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
	s.restores.setEntry("sim:GONE", &settingsEntry{holder: "claude/sess_a", rows: map[string]*settingsRow{}})

	s.settleSettings("sim:GONE")

	if n := scans.Load(); n != 0 {
		t.Errorf("simctl listed %d times while the ledger lock was held, want 0", n)
	}
	if s.restores.entry("sim:GONE") != nil {
		t.Error("the gone simulator's record is still kept")
	}
}
