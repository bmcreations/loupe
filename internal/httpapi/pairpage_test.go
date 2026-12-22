package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestPairPageNeedsNoCredential(t *testing.T) {
	_, h := pairingServer(t)
	rec := pdo(h, call{method: http.MethodGet, path: "/pair?target=avd:Pixel"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /pair = %d", rec.Code)
	}
	if rec.Result().Cookies() != nil && len(rec.Result().Cookies()) > 0 {
		t.Error("the page alone set a cookie")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'sha256-", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	// The query is the visitor's: it must not be written into the page.
	if strings.Contains(rec.Body.String(), "avd:Pixel") {
		t.Error("the page echoes the query")
	}
	if rec := pdo(h, call{method: http.MethodPost, path: "/pair"}); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /pair = %d, want 405", rec.Code)
	}
	// Only the page itself is open.
	for _, p := range []string{"/pair/", "/pair/x", "/", "/api/pairings"} {
		if rec := pdo(h, call{method: http.MethodGet, path: p}); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with no credential = %d, want 401", p, rec.Code)
		}
	}
}

// The page's own requests: a code minted with canPair makes a browser session
// that can mint in turn, once.
func TestPairPageCodeSignsABrowserIn(t *testing.T) {
	_, h := pairingServer(t)
	code := mintCode(t, h, master, `{"canPair":true}`)
	redeem := call{method: http.MethodPost, path: "/api/pair", body: `{"code":"` + code.Code + `","kind":"browser"}`, origin: "http://example.com"}
	rec := pdo(h, redeem)
	if rec.Code != http.StatusNoContent || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("redeem = %d %s", rec.Code, rec.Body)
	}
	auth := decode[AuthResponse](t, pdo(h, call{method: http.MethodGet, path: "/api/auth", cookie: rec.Result().Cookies()[0]}))
	if auth.Method != "session" || !auth.CanPair {
		t.Errorf("auth = %+v", auth)
	}
	if rec := pdo(h, redeem); rec.Code != http.StatusUnauthorized {
		t.Errorf("second redeem = %d, want 401", rec.Code)
	}
}
