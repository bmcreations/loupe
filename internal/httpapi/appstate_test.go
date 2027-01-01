package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func TestAppStateRefusals(t *testing.T) {
	m := NewManager(target.Options{})
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	sim := bootedSim(t, m, "APP-STATE")
	phone := ios.NewDevice(ios.DeviceInfo{UDID: "PHONE"})
	device := android.NewDevice(android.ADB{}, android.DeviceInfo{Serial: "phone"}, "", "")
	m.Register(phone)
	m.Register(device)
	for _, path := range []string{"/api/privacy", "/api/app/clear"} {
		if _, ok := scopedRoute("POST", path); ok {
			t.Fatal(path)
		}
		call := func(id, body string, code int, reason string) {
			t.Helper()
			r := httptest.NewRequest("POST", path+"?target="+id+"&package=dev.example.test", strings.NewReader(body))
			for k, v := range holderB {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			if path == "/api/privacy" {
				s.handlePrivacy(w, r)
			} else {
				s.handleAppClear(w, r)
			}
			if w.Code != code || !strings.Contains(w.Body.String(), reason) {
				t.Errorf("%s %s: %d %s", path, id, w.Code, w.Body.String())
			}
		}
		body := `{"confirm":"dev.example.test"}`
		if path == "/api/privacy" {
			body = `{"package":"dev.example.test","action":"grant","service":"photos"}`
		} else {
			call(sim.ID(), `{"confirm":"dev.example.other"}`, 400, "confirm")
			call(sim.ID(), body+"{}", 400, "")
		}
		for _, id := range []string{phone.ID(), device.ID()} {
			call(id, body, 403, "physicalDevice")
		}
		call(sim.ID(), body, 409, "claimRequired")
		if got := claimReq(s, "POST", "target="+sim.ID(), "", holderA); got.Code != 200 {
			t.Fatal(got.Body)
		}
		call(sim.ID(), body, 409, "claimedBy")
		claimReq(s, "DELETE", "target="+sim.ID(), "", holderA)
	}
}

type privacySim struct {
	*scopedSim
	state   map[string]string
	readErr map[string]error
	writes  []string
}

func (d *privacySim) PrivacyState(_ context.Context, pkg, service string) (string, error) {
	if err := d.readErr[service+"@"+pkg]; err != nil {
		return "", err
	}
	if v := d.state[service+"@"+pkg]; v != "" {
		return v, nil
	}
	return "reset", nil
}
func (d *privacySim) SetPrivacy(_ context.Context, pkg, service, action string) error {
	d.writes = append(d.writes, action+" "+service+" "+pkg)
	if service != "location" && service != "location-always" {
		d.state[service+"@"+pkg] = action
	}
	return nil
}

func TestPrivacyLedger(t *testing.T) {
	s, sim, _ := restoreServer(t)
	d := &privacySim{scopedSim: sim, state: map[string]string{"photos@dev.one": "revoke"}}
	s.mgr = NewManager(target.Options{})
	s.mgr.Register(d)
	s.restores.path = filepath.Join(t.TempDir(), "ledger")
	mustClaim(t, s, holderA)
	key := callerKey(holderA[HeaderAgent], holderA[HeaderSession])
	since, _ := s.claims.heldSince("sim1", key)
	change := func(pkg, service, action string) PrivacyResponse {
		res, err := s.changePrivacy(t.Context(), d, "sim1", key, since, PrivacyRequest{Package: pkg, Service: service, Action: action})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	change("dev.one", "photos", "reset")
	change("dev.one", "photos", "grant")
	change("dev.two", "photos", "grant")
	change("dev.two", "microphone", "grant")
	d.state["microphone@dev.two"] = "revoke"
	if res := change("dev.two", "location-always", "grant"); strings.Join(res.NotRestored, ",") != "location" {
		t.Fatal(res)
	}
	mustRelease(t, s, holderA)
	if d.state["photos@dev.one"] != "revoke" || d.state["photos@dev.two"] != "reset" || d.state["microphone@dev.two"] != "revoke" || !slices.Contains(d.writes, "reset location dev.two") {
		t.Fatal(d.state, d.writes)
	}
	if rows, err := s.restores.read(); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestPrivacyAfterLaterLimitedChoice(t *testing.T) {
	s, sim, _ := restoreServer(t)
	d := &privacySim{scopedSim: sim, state: map[string]string{"photos@dev.one": "grant"}, readErr: map[string]error{}}
	s.mgr = NewManager(target.Options{})
	s.mgr.Register(d)
	change := func(holder map[string]string, service, action string) error {
		key := callerKey(holder[HeaderAgent], holder[HeaderSession])
		since, _ := s.claims.heldSince("sim1", key)
		_, err := s.changePrivacy(t.Context(), d, "sim1", key, since, PrivacyRequest{Package: "dev.one", Service: service, Action: action})
		return err
	}
	mustClaim(t, s, holderA)
	if err := change(holderA, "photos", "reset"); err != nil {
		t.Fatal(err)
	}
	if err := change(holderA, "microphone", "grant"); err != nil {
		t.Fatal(err)
	}
	d.state["photos@dev.one"] = "limited"
	d.readErr["photos@dev.one"] = ios.ErrUnsupportedPrivacyDecision
	d.readErr["microphone@dev.one"] = errors.New("TCC temporarily unavailable")
	mustRelease(t, s, holderA)
	rows, err := s.restores.read()
	if err != nil || len(rows["sim1"].Rows) != 1 || rows["sim1"].Rows["privacy.microphone@dev.one"].Last != "grant" {
		t.Fatal(rows, err)
	}
	mustClaim(t, s, holderB)
	if err := change(holderB, "photos", "grant"); !errors.Is(err, ios.ErrUnsupportedPrivacyDecision) {
		t.Fatal(err)
	}
	if err := change(holderB, "calendar", "grant"); err != nil {
		t.Fatal(err)
	}
	delete(d.readErr, "microphone@dev.one")
	mustRelease(t, s, holderB)
	if len(d.writes) != 5 || d.state["photos@dev.one"] != "limited" || d.state["calendar@dev.one"] != "reset" || d.state["microphone@dev.one"] != "reset" {
		t.Fatal(d.writes, d.state)
	}
	if rows, err := s.restores.read(); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}
