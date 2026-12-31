package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

func scopedPair(t *testing.T, f *shareFixture, kind, perm, fields string) PairResponse {
	t.Helper()
	rec := pdo(f.h, call{method: "POST", path: "/api/pairings/scoped", auth: master, body: fmt.Sprintf(`{"kind":%q,"perm":%q,%s}`, kind, perm, fields)})
	if rec.Code != 201 {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	code := decode[PairingResponse](t, rec)
	if kind == "agent" {
		kind = "bearer"
	} else if !strings.Contains(rec.Body.String(), "relay") {
		t.Fatal("missing peer relay warning")
	}
	rec = pdo(f.h, call{method: "POST", path: "/api/pair", body: fmt.Sprintf(`{"code":%q,"kind":%q}`, code.Code, kind)})
	if rec.Code != 201 {
		t.Fatalf("redeem: %d %s", rec.Code, rec.Body)
	}
	return decode[PairResponse](t, rec)
}

func TestScopedTokenRoutes(t *testing.T) {
	f := newShareFixture(t)
	develop := map[string]bool{
		"GET /api/borrow": true, "POST /api/borrow": true, "POST /api/return": true,
		"GET /api/devices/boot": true, "POST /api/devices/boot": true, "POST /api/devices/shutdown": true,
		"GET /api/logcat": true, "GET /api/settings": true, "PUT /api/settings": true,
		"POST /api/record": true, "GET /api/record": true, "GET /api/record/": true, "DELETE /api/record/": true, "POST /api/record/": true,
	}
	for _, perm := range []string{"view", "control", "develop"} {
		for _, noInstall := range []bool{false, true} {
			row := scopedPair(t, f, "agent", perm, fmt.Sprintf(`"targets":["dev"],"noInstall":%t`, noInstall))
			var c credential
			var uri string
			h := f.s.authed(probeHandler(&c, &uri))
			for _, rt := range Routes() {
				key := rt.Method + " " + rt.Path
				want := shareAllowed[key] && key != "POST /api/pair" && (perm != "view" || !shareControlOnly[key]) ||
					perm == "develop" && (develop[key] || !noInstall && rt.Path == "/api/install")
				rec := pdo(h, call{method: rt.Method, path: rt.Path, auth: "Bearer " + row.Token})
				if (rec.Code == http.StatusTeapot) != want || !want && !isOutsideScope(rec) {
					t.Errorf("%s noInstall=%t %s: %d, want reached=%t", perm, noInstall, key, rec.Code, want)
				}
			}
		}
	}
}

func TestScopedTokenBoundaries(t *testing.T) {
	f := newShareFixture(t)
	attachedEmulator(f.s.mgr, android.ADB{}, "Handset_1", "emulator-5554")
	for _, kind := range []string{"peer", "agent"} {
		row := scopedPair(t, f, kind, "develop", `"targets":["dev"],"prefixes":["avd:Handset_"]`)
		auth := "Bearer " + row.Token
		var c credential
		var uri string
		h := f.s.authed(probeHandler(&c, &uri))
		for _, id := range []string{"emulator-5554", "avd:Handset_1", "dev", "AVD:Handset_1", "avd:handset_1", "other", "dev&target=other", ""} {
			want := id == "dev" || id == "emulator-5554" || id == "avd:Handset_1"
			rec := pdo(h, call{method: "GET", path: "/api/ui?target=" + id, auth: auth})
			if (rec.Code == 418) != want || id == "emulator-5554" && !strings.Contains(uri, "avd%3AHandset_1") {
				t.Errorf("id %q: %d %s", id, rec.Code, uri)
			}
		}
		for _, p := range []string{"/api/install?launch=1", "/api/devices/shutdown?save=1", relayHardwarePath + "?", "/api/preview?", "/api/drop?", "/api/preview/start?"} {
			if rec := pdo(f.h, call{method: "POST", path: p + "&target=dev", auth: auth}); !isOutsideScope(rec) {
				t.Errorf("%s: %d", p, rec.Code)
			}
		}
		for _, action := range []string{"launch", "terminate", "openURL", "answer", "reclaim", "keypad"} {
			body := fmt.Sprintf(`{"action":%q}`, action)
			switch action {
			case "launch", "terminate":
				body = fmt.Sprintf(`{"action":%q,"package":"com.example"}`, action)
			case "openURL":
				body = `{"action":"openURL","url":"https://example.com"}`
			case "answer":
				body = `{"action":"answer","prompt":"p_1","choice":"allow"}`
			}
			if rec := pdo(f.h, call{method: "POST", path: "/api/input?target=dev", body: body, auth: auth}); !isOutsideScope(rec) {
				t.Errorf("%s: %d %s", action, rec.Code, rec.Body)
			}
		}
		sess, ok := f.s.pairing.Authenticate(row.Token)
		if !ok || sess.Agent != (kind == "agent") || sess.CanPair || sess.Scope == nil || sess.Scope.Target != "" {
			t.Fatal("wrong session")
		}
		ttl := 24 * time.Hour
		if kind == "peer" {
			ttl *= 30
		}
		if diff := time.Until(sess.ExpiresAt); diff > ttl || diff < ttl-time.Minute {
			t.Errorf("ttl %v", diff)
		}
	}
}

func TestScopedTokenMint(t *testing.T) {
	f := newShareFixture(t)
	for _, prefix := range []string{"sim:", "ios:", "avd:", "avd:abc", "", "a", "AVD:", "ios:abc", "sim:a", "avd:ab", "avd:ab ", "avd:../"} {
		rec := pdo(f.h, call{method: "POST", path: "/api/pairings/scoped", auth: master, body: fmt.Sprintf(`{"kind":"agent","perm":"view","prefixes":[%q]}`, prefix)})
		valid := prefix == "sim:" || prefix == "ios:" || prefix == "avd:" || prefix == "avd:abc"
		if valid && rec.Code != 201 || !valid && rec.Code != 400 {
			t.Errorf("%q: %d", prefix, rec.Code)
		}
	}
	plain := pairBearer(t, f.h, mintCode(t, f.h, master, `{"canPair":true}`).Code)
	for _, extra := range []string{`"ttlSeconds":2592001`, `"ttlSeconds":-1`, `"disposableOnly":true`, `"bad":1`, `"prefixes":[` + strings.Repeat(`"sim:",`, 31) + `"sim:"]`} {
		rec := pdo(f.h, call{method: "POST", path: "/api/pairings/scoped", auth: master, body: `{"kind":"agent","perm":"view","targets":["dev"],` + extra + "}"})
		if rec.Code != 400 {
			t.Errorf("invalid mint: %d", rec.Code)
		}
	}
	if rec := pdo(f.h, call{method: "POST", path: "/api/pairings/scoped", auth: "Bearer " + plain.Token, body: `{"kind":"peer","perm":"control","targets":["dev"]}`}); rec.Code != 403 {
		t.Errorf("non-master: %d", rec.Code)
	}
}

func TestScopedTokenShutdownNeverSaves(t *testing.T) {
	f := newShareFixture(t)
	lt := &lifeTarget{describingTarget: describingTarget{id: "avd:test"}}
	f.s.mgr.Register(lt)
	row := scopedPair(t, f, "agent", "develop", `"targets":["avd:test"]`)
	rec := pdo(f.h, call{method: "POST", path: "/api/devices/shutdown", auth: "Bearer " + row.Token})
	if rec.Code != 200 || lt.stops.Load() != 1 || lt.saves.Load() != 0 || lt.warmSaves.Load() != 0 {
		t.Fatalf("shutdown: %d %s, stops=%d saves=%d", rec.Code, rec.Body, lt.stops.Load(), lt.saves.Load())
	}
}

func TestScopedTokenFiltersRecordingsAndClaims(t *testing.T) {
	f := newShareFixture(t)
	_, _, st := newRecordServer(t, nil)
	f.s.SetRecordings(st)
	f.s.mgr.Register(&recordTarget{})
	row := scopedPair(t, f, "agent", "develop", `"targets":["dev","rec"]`)
	auth := "Bearer " + row.Token
	for _, id := range []string{"dev", "rec"} {
		rec := pdo(f.h, call{method: "POST", path: "/api/claims?target=" + id, auth: auth, header: map[string]string{HeaderSession: "someone"}, body: `{"session":"another"}`})
		if rec.Code != 200 {
			t.Fatalf("claim: %d %s", rec.Code, rec.Body)
		}
	}
	claims := decode[[]ClaimInfo](t, pdo(f.h, call{method: "GET", path: "/api/claims", auth: auth}))
	if len(claims) != 2 || claims[0].Session != row.ID || claims[1].Session != row.ID {
		t.Fatal("claims not pinned to token")
	}
	rec := pdo(f.h, call{method: "POST", path: "/api/record?target=rec", auth: auth})
	if rec.Code != 201 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	id := decode[RecordStartResponse](t, rec).ID
	other := scopedPair(t, f, "agent", "develop", `"targets":["other"]`)
	for _, p := range []struct{ method, suffix string }{{"GET", ""}, {"GET", ".mp4"}, {"GET", "/frames"}, {"DELETE", ""}, {"POST", "/stop"}} {
		if rec := pdo(f.h, call{method: p.method, path: "/api/record/" + id + p.suffix, auth: "Bearer " + other.Token}); !isOutsideScope(rec) {
			t.Errorf("record %v: %d", p, rec.Code)
		}
	}
	for token, want := range map[string]int{row.Token: 1, other.Token: 0} {
		list := decode[RecordListResponse](t, pdo(f.h, call{method: "GET", path: "/api/record", auth: "Bearer " + token}))
		if len(list) != want {
			t.Errorf("recordings: %d want %d", len(list), want)
		}
	}
	if rec := pdo(f.h, call{method: "POST", path: "/api/record/" + id + "/stop", auth: auth}); rec.Code != 200 {
		t.Errorf("stop: %d %s", rec.Code, rec.Body)
	}
	if rec := pdo(f.h, call{method: "DELETE", path: "/api/sessions/" + row.ID, auth: master}); rec.Code != 200 || len(f.s.claims.list()) != 0 {
		t.Fatal("revoked token kept claims")
	}
	if rec := pdo(f.h, call{method: "GET", path: "/api/targets", auth: auth}); rec.Code != 401 {
		t.Errorf("revoked token: %d", rec.Code)
	}
}

func TestScopedTokenNoInstallAPKSim(t *testing.T) {
	f := newShareFixture(t)
	for _, id := range []string{"apksim:test", "glos:test"} {
		f.s.mgr.Register(&lifeTarget{describingTarget: describingTarget{id: id}})
		row := scopedPair(t, f, "agent", "develop", fmt.Sprintf(`"targets":[%q],"noInstall":true`, id))
		for _, p := range []string{"/api/devices/boot", "/api/devices/shutdown", "/api/devices", "/api/install", "/api/preview", "/api/preview/start", "/api/drop", "/api/record"} {
			rec := pdo(f.h, call{method: "POST", path: p + "?target=" + id, auth: "Bearer " + row.Token})
			if !isOutsideScope(rec) {
				t.Errorf("%s: %s %d", id, p, rec.Code)
			}
		}
	}
}
