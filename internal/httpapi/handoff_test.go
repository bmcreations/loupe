package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandoffAddsTargetsInOrderAndKeepsTheToken(t *testing.T) {
	s := &Server{}
	s.SetHandoffURL("https://mac.example.ts.net:18456/?token=abc")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/handoff?target=avd:Pixel&target=sim:X&target=avd:Pixel", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got HandoffResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := "https://mac.example.ts.net:18456/?target=avd%3APixel&target=sim%3AX&token=abc"
	if got.URL != want {
		t.Fatalf("url = %q, want %q", got.URL, want)
	}
}

func TestHandoffWithoutAnAddressIsNotFound(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/handoff?target=a", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}

func TestHandoffRefusesMoreThanFourTargets(t *testing.T) {
	s := &Server{}
	s.SetHandoffURL("https://h:1/")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/handoff?target=a&target=b&target=c&target=d&target=e", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rec.Code)
	}
}

// A session never gets the master token: it would still work after the
// session was revoked. One that may pair devices gets a one-use code instead,
// for a browser session that ends with its own.
func TestHandoffGivesASessionNoToken(t *testing.T) {
	s, h := pairingServer(t)
	s.SetHandoffURL("https://mac.example:18456/?token=secret")
	const path = "/api/handoff?target=avd:Pixel&target=sim:X"
	get := func(auth string) HandoffResponse {
		t.Helper()
		rec := pdo(h, call{method: http.MethodGet, path: path, auth: auth})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/handoff = %d %s", rec.Code, rec.Body)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Error("the link may be cached")
		}
		return decode[HandoffResponse](t, rec)
	}

	if got := get(master); got.URL != "https://mac.example:18456/?target=avd%3APixel&target=sim%3AX&token=secret" || got.ExpiresAt != nil {
		t.Errorf("master: %+v", got)
	}

	plain := pairBearer(t, h, mintCode(t, h, master, `{}`).Code)
	if got := get("Bearer " + plain.Token); got.URL != "https://mac.example:18456/?target=avd%3APixel&target=sim%3AX" || got.ExpiresAt != nil {
		t.Errorf("a session that can't pair: %+v", got)
	}
	if codes := s.pairing.Codes(); len(codes) != 0 {
		t.Errorf("a session that can't pair minted %+v", codes)
	}

	pairer := pairBearer(t, h, mintCode(t, h, master, `{"canPair":true}`).Code)
	got := get("Bearer " + pairer.Token)
	link, code, ok := strings.Cut(got.URL, "#code=")
	if !ok || link != "https://mac.example:18456/pair?target=avd%3APixel&target=sim%3AX" || got.ExpiresAt == nil {
		t.Fatalf("a session that can pair: %+v", got)
	}
	redeem := call{method: http.MethodPost, path: "/api/pair", body: `{"code":"` + code + `","kind":"browser","keepSession":true}`, origin: "http://example.com"}
	rec := pdo(h, redeem)
	if rec.Code != http.StatusNoContent || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("redeem = %d %s", rec.Code, rec.Body)
	}
	browser := call{method: http.MethodGet, path: "/api/auth", cookie: rec.Result().Cookies()[0]}
	if a := decode[AuthResponse](t, pdo(h, browser)); a.Method != "session" || a.CanPair || a.Session.Parent != pairer.ID {
		t.Errorf("the browser's session = %+v", a)
	}
	if rec := pdo(h, redeem); rec.Code != http.StatusUnauthorized {
		t.Errorf("second redeem = %d, want 401", rec.Code)
	}

	unused := get("Bearer " + pairer.Token)
	if rec := pdo(h, call{method: http.MethodDelete, path: "/api/sessions/" + pairer.ID, auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if a := decode[AuthResponse](t, pdo(h, browser)); a.Method != "none" {
		t.Errorf("the browser is still signed in after the revoke: %+v", a)
	}
	_, code, _ = strings.Cut(unused.URL, "#code=")
	redeem.body = `{"code":"` + code + `","kind":"browser"}`
	if rec := pdo(h, redeem); rec.Code != http.StatusUnauthorized {
		t.Errorf("a link from before the revoke = %d, want 401", rec.Code)
	}
}

// A refused request leaves no code behind.
func TestHandoffRefusalMintsNothing(t *testing.T) {
	s, h := pairingServer(t)
	pairer := pairBearer(t, h, mintCode(t, h, master, `{"canPair":true}`).Code)
	auth := "Bearer " + pairer.Token
	if rec := pdo(h, call{method: http.MethodGet, path: "/api/handoff?target=a", auth: auth}); rec.Code != http.StatusNotFound {
		t.Errorf("no address = %d, want 404", rec.Code)
	}
	s.SetHandoffURL("https://h:1/?token=secret")
	if rec := pdo(h, call{method: http.MethodGet, path: "/api/handoff?target=a&target=b&target=c&target=d&target=e", auth: auth}); rec.Code != http.StatusBadRequest {
		t.Errorf("five targets = %d, want 400", rec.Code)
	}
	if codes := s.pairing.Codes(); len(codes) != 0 {
		t.Errorf("minted %+v", codes)
	}
}

// url.Parse's error quotes the URL it was given, and that one has the token.
func TestHandoffErrorHidesTheToken(t *testing.T) {
	s, h := pairingServer(t)
	s.SetHandoffURL("https://mac.example:https/?token=secret")
	plain := pairBearer(t, h, mintCode(t, h, master, `{}`).Code)
	rec := pdo(h, call{method: http.MethodGet, path: "/api/handoff", auth: "Bearer " + plain.Token})
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("a bad address = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("the refusal may be cached")
	}
}

// Only a GET the caller could read mints a code.
func TestHandoffMintsOnlyForAReader(t *testing.T) {
	s, h := pairingServer(t)
	s.SetHandoffURL("https://h:1/?token=secret")
	pairer := pairBearer(t, h, mintCode(t, h, master, `{"canPair":true}`).Code)
	for _, tc := range []struct {
		method, site string
		want, codes  int
	}{
		{http.MethodHead, "", http.StatusOK, 0},
		{http.MethodGet, "same-site", http.StatusForbidden, 0},
		{http.MethodGet, "cross-site", http.StatusForbidden, 0},
		{http.MethodGet, "same-origin", http.StatusOK, 1},
		{http.MethodGet, "none", http.StatusOK, 2},
	} {
		req := httptest.NewRequest(tc.method, "/api/handoff", nil)
		req.Header.Set("Authorization", "Bearer "+pairer.Token)
		if tc.site != "" {
			req.Header.Set("Sec-Fetch-Site", tc.site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if codes := len(s.pairing.Codes()); rec.Code != tc.want || codes != tc.codes {
			t.Errorf("%s from %q = %d with %d codes, want %d with %d", tc.method, tc.site, rec.Code, codes, tc.want, tc.codes)
		}
	}
}
