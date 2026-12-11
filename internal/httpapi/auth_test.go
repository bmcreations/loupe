package httpapi

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// authTestServer builds a Server with the middleware under test wrapped around
// a handler that reports whether it ran.
func authTestServer(token string) (*Server, http.Handler, *bool) {
	s := &Server{token: token}
	reached := new(bool)
	h := s.authed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusOK)
	}))
	return s, h, reached
}

func TestAuthRejectsARequestWithNoToken(t *testing.T) {
	_, h, reached := authTestServer("secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if *reached {
		t.Error("the handler ran for an unauthenticated request")
	}
}

func TestAuthAcceptsBearerCookieAndQuery(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*http.Request)
	}{
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret") }},
		{"cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"}) }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "token=secret" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, h, reached := authTestServer("secret")
			// An API path, so the query case is not redirected away.
			r := httptest.NewRequest(http.MethodGet, "/api/targets", nil)
			c.mut(r)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if !*reached {
				t.Errorf("a valid %s token did not reach the handler (status %d)", c.name, rec.Code)
			}
		})
	}
}

func TestAuthRejectsAWrongToken(t *testing.T) {
	for _, bad := range []string{"", "wrong", "secre", "secrett", "SECRET"} {
		_, h, reached := authTestServer("secret")
		r := httptest.NewRequest(http.MethodGet, "/api/targets", nil)
		r.Header.Set("Authorization", "Bearer "+bad)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if *reached {
			t.Errorf("token %q was accepted", bad)
		}
	}
}

// TestAuthStripsTheTokenFromABrowserURL covers the leak: a token left in the
// address bar goes into history, and into the Referer of anything the page
// later fetches.
func TestAuthStripsTheTokenFromABrowserURL(t *testing.T) {
	_, h, _ := authTestServer("secret")
	r := httptest.NewRequest(http.MethodGet, "/?token=secret&transport=ws", nil)
	r.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("Location: %v", err)
	}
	if loc.Query().Has("token") {
		t.Errorf("Location %q still carries the token", loc)
	}
	// Everything else on the URL has to survive, or ?transport=ws stops being
	// a way to compare the transports.
	if loc.Query().Get("transport") != "ws" {
		t.Errorf("Location %q dropped the other query parameters", loc)
	}

	cookie := rec.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, tokenCookie+"=secret") {
		t.Errorf("Set-Cookie = %q, want the token", cookie)
	}
	if !strings.Contains(cookie, "SameSite=Strict") {
		t.Errorf("Set-Cookie = %q, want SameSite=Strict: /api/input drives a "+
			"real device, so a cross-site request must not carry the cookie", cookie)
	}
	if !strings.Contains(cookie, "Secure") {
		t.Errorf("Set-Cookie = %q, want Secure over TLS", cookie)
	}
}

// TestAuthDoesNotRedirectTheTransportEndpoints is the one that would fail
// silently in a browser. WebTransport sends no cookies, so /wt must be allowed
// to authenticate by query string on every connect; redirecting it would strip
// the only credential it has, and a 303 is not something a WebTransport client
// follows -- it would surface as trap 11's symptom, a transport that fails
// with nothing in the log.
func TestAuthDoesNotRedirectTheTransportEndpoints(t *testing.T) {
	for _, path := range []string{"/wt", "/ws", "/api/ui"} {
		_, h, reached := authTestServer("secret")
		r := httptest.NewRequest(http.MethodGet, path+"?target=x&token=secret", nil)
		r.TLS = &tls.ConnectionState{}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		if rec.Code == http.StatusSeeOther {
			t.Errorf("%s was redirected; the token it needs would be stripped", path)
		}
		if !*reached {
			t.Errorf("%s did not reach the handler (status %d)", path, rec.Code)
		}
	}
}

// TestAuthCookieIsNotSecureWithoutTLS guards a lockout rather than a leak: a
// Secure cookie is discarded on a plain-http origin, and since the redirect
// removes the token from the URL, the next request would carry neither.
func TestAuthCookieIsNotSecureWithoutTLS(t *testing.T) {
	_, h, _ := authTestServer("secret")
	r := httptest.NewRequest(http.MethodGet, "/?token=secret", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	if strings.Contains(rec.Header().Get("Set-Cookie"), "Secure") {
		t.Errorf("Set-Cookie = %q, want no Secure over plain http", rec.Header().Get("Set-Cookie"))
	}
}

func TestAuthLeavesHealthzOpen(t *testing.T) {
	// The supervisor polls it to decide whether the process came up, and it
	// has no way to learn the token.
	_, h, reached := authTestServer("secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !*reached {
		t.Errorf("/healthz was gated (status %d)", rec.Code)
	}
}

func TestNoTokenDisablesTheCheck(t *testing.T) {
	_, h, reached := authTestServer("")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/input?target=x", nil))
	if !*reached {
		t.Errorf("-no-auth did not pass the request through (status %d)", rec.Code)
	}
}

func TestNewTokenIsUnpredictable(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		tok := NewToken()
		if len(tok) != 64 {
			t.Fatalf("token %q is %d chars, want 64 hex", tok, len(tok))
		}
		if seen[tok] {
			t.Fatal("NewToken repeated a value")
		}
		seen[tok] = true
	}
}

// cookieRequest is a request a browser would send from a page that already
// holds the cookie. httptest's Host is example.com, so "https://example.com"
// is its own origin once TLS is set.
func cookieRequest(method, path, origin string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.TLS = &tls.ConnectionState{}
	r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}

// TestAuthRefusesTheCookieFromAnotherOrigin covers what SameSite cannot: a
// site is scheme and registrable domain, so a page on another port of the same
// host is same-site and the browser attaches the cookie to its requests.
func TestAuthRefusesTheCookieFromAnotherOrigin(t *testing.T) {
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/input?target=x"},
		{http.MethodGet, "/ws?target=x"},
		{http.MethodConnect, "/wt?target=x"},
	} {
		for _, origin := range []string{
			"https://example.com:8443",
			"http://example.com",
			"https://evil.example",
			"null",
		} {
			_, h, reached := authTestServer("secret")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, cookieRequest(c.method, c.path, origin))

			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s from %s: status = %d, want 403", c.method, c.path, origin, rec.Code)
			}
			if *reached {
				t.Errorf("%s %s from %s reached the handler", c.method, c.path, origin)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s %s from %s: Content-Type = %q, want application/json", c.method, c.path, origin, ct)
			}
		}
	}
}

func TestAuthAcceptsTheCookieFromItsOwnOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://example.com",
		"https://EXAMPLE.com:443",
		// The native Mac app's URLSession sends no Origin at all.
		"",
	} {
		_, h, reached := authTestServer("secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, cookieRequest(http.MethodPost, "/api/input?target=x", origin))
		if !*reached {
			t.Errorf("Origin %q: same-origin cookie request was refused (status %d)", origin, rec.Code)
		}
	}

	// Over plain http the page's origin is http://, with its port.
	_, h, reached := authTestServer("secret")
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18472/api/input?target=x", nil)
	r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
	r.Header.Set("Origin", "http://127.0.0.1:18472")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if !*reached {
		t.Error("a plain-http same-origin cookie request was refused")
	}
}

// TestAuthIgnoresOriginForAnExplicitToken: a page on another origin cannot
// know the token, so a request that presents it was not forged by one.
func TestAuthIgnoresOriginForAnExplicitToken(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*http.Request)
	}{
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret") }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "target=x&token=secret" }},
		{"cookie and bearer", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
			r.Header.Set("Authorization", "Bearer secret")
		}},
	}
	for _, c := range cases {
		_, h, reached := authTestServer("secret")
		r := httptest.NewRequest(http.MethodPost, "/api/input?target=x", nil)
		r.TLS = &tls.ConnectionState{}
		r.Header.Set("Origin", "https://example.com:8443")
		c.mut(r)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if !*reached {
			t.Errorf("%s with a foreign Origin was refused (status %d)", c.name, rec.Code)
		}
	}
}

// TestAuthSetsNoReferrer: the token rides in the first URL a phone opens, and
// in the /wt URL, so no response may let a link carry it out as a Referer.
func TestAuthSetsNoReferrer(t *testing.T) {
	cases := map[string]*http.Request{
		"401":      httptest.NewRequest(http.MethodGet, "/", nil),
		"healthz":  httptest.NewRequest(http.MethodGet, "/healthz", nil),
		"redirect": httptest.NewRequest(http.MethodGet, "/?token=secret", nil),
		"authed":   httptest.NewRequest(http.MethodGet, "/api/targets?token=secret", nil),
		"403":      cookieRequest(http.MethodPost, "/api/input", "https://example.com:8443"),
	}
	for name, r := range cases {
		_, h, _ := authTestServer("secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s: Referrer-Policy = %q, want no-referrer", name, got)
		}
	}
	_, h, _ := authTestServer("")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("-no-auth: Referrer-Policy = %q, want no-referrer", got)
	}
}

func TestAuthHonorsLoopbackForwardedHTTPSOnly(t *testing.T) {
	// A TLS-terminating proxy on loopback (cloudflared, tailscale serve)
	// forwards https requests to 127.0.0.1 with X-Forwarded-Proto: https.
	for _, remote := range []string{"127.0.0.1:54321", "[::1]:54321"} {
		_, h, reached := authTestServer("secret")
		r := httptest.NewRequest(http.MethodPost, "http://demo.trycloudflare.com/api/input?target=x", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Origin", "https://demo.trycloudflare.com")
		r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if !*reached {
			t.Errorf("loopback %s forwarded https: refused (status %d)", remote, rec.Code)
		}

		// ?token= over loopback forwarded https sets Secure on the cookie.
		_, h2, _ := authTestServer("secret")
		r2 := httptest.NewRequest(http.MethodGet, "http://demo.trycloudflare.com/?token=secret", nil)
		r2.RemoteAddr = remote
		r2.Header.Set("X-Forwarded-Proto", "https")
		rec2 := httptest.NewRecorder()
		h2.ServeHTTP(rec2, r2)
		if !strings.Contains(rec2.Header().Get("Set-Cookie"), "Secure") {
			t.Errorf("loopback %s forwarded https: Set-Cookie = %q, want Secure", remote, rec2.Header().Get("Set-Cookie"))
		}
	}

	// Mismatched host or scheme downgrade behind a loopback proxy still fails.
	for _, badOrigin := range []string{"https://evil.example", "http://demo.trycloudflare.com"} {
		_, h, reached := authTestServer("secret")
		r := httptest.NewRequest(http.MethodPost, "http://demo.trycloudflare.com/api/input?target=x", nil)
		r.RemoteAddr = "127.0.0.1:54321"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Origin", badOrigin)
		r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || *reached {
			t.Errorf("origin %q: status %d reached=%v, want 403", badOrigin, rec.Code, *reached)
		}
	}

	// Non-loopback peers cannot spoof X-Forwarded-Proto: https.
	_, h, reached := authTestServer("secret")
	r := httptest.NewRequest(http.MethodPost, "http://demo.trycloudflare.com/api/input?target=x", nil)
	r.RemoteAddr = "203.0.113.10:54321"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("Origin", "https://demo.trycloudflare.com")
	r.AddCookie(&http.Cookie{Name: tokenCookie, Value: "secret"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || *reached {
		t.Errorf("non-loopback spoofed X-Forwarded-Proto: status %d reached=%v, want 403", rec.Code, *reached)
	}
}

func TestAuthServesTokenPromptForBrowserNavigations(t *testing.T) {
	_, h, reached := authTestServer("secret")
	r := httptest.NewRequest(http.MethodGet, "/?target=sim:ABC-123&transport=ws", nil)
	r.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	if rec.Code != http.StatusUnauthorized || *reached {
		t.Fatalf("status=%d reached=%v, want 401 and handler not reached", rec.Code, *reached)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<form method="GET" action="/">`,
		`name="target" value="sim:ABC-123"`,
		`name="transport" value="ws"`,
		`name="token" type="password"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("prompt HTML missing %q", want)
		}
	}

	// Wrong token shows an error without echoing the rejected value, and escapes target.
	r2 := httptest.NewRequest(http.MethodGet, "/?target=%3Cscript%3E&token=wrongsecret", nil)
	r2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, r2)
	body2 := rec2.Body.String()
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status=%d, want 401", rec2.Code)
	}
	if !strings.Contains(body2, "rejected") {
		t.Error("wrong token prompt missing rejection notice")
	}
	if strings.Contains(body2, "wrongsecret") {
		t.Error("wrong token prompt echoed the submitted token")
	}
	if strings.Contains(body2, "<script>") {
		t.Error("prompt HTML did not escape target query value")
	}

	// API paths never return the HTML prompt even if Accept includes text/html.
	r3 := httptest.NewRequest(http.MethodGet, "/api/targets", nil)
	r3.Header.Set("Accept", "text/html")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, r3)
	if ct := rec3.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/html") {
		t.Errorf("/api/targets returned text/html (%q)", ct)
	}
}
