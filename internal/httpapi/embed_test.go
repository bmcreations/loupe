package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bmcreations/loupe/internal/config"
	"github.com/bmcreations/loupe/internal/pairing"
)

// What a browser says about a request, in the order Sec-Fetch-Site, -Mode and
// -Dest.
func fetchMeta(site, mode, dest string) map[string]string {
	return map[string]string{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": mode, "Sec-Fetch-Dest": dest}
}

// pageFetch is a request a page of loupe's own makes.
var pageFetch = fetchMeta("same-origin", "cors", "empty")

const ownOrigin = "http://example.com"

// openEmbed signs a view in and returns its cookie.
func openEmbed(t *testing.T, h http.Handler, label string) *http.Cookie {
	t.Helper()
	code := mintCode(t, h, master, `{"embedOnly":true,"ttlSeconds":120,"label":"`+label+`"}`).Code
	rec := pdo(h, call{method: http.MethodPost, path: "/api/pair", origin: ownOrigin, header: pageFetch,
		body: `{"kind":"embed","keepSession":true,"code":"` + code + `"}`})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/pair = %d %s", rec.Code, rec.Body)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != embedCookie {
		t.Fatalf("cookies = %v, want only %s", cookies, embedCookie)
	}
	return cookies[0]
}

func TestEmbedCookieListingAndRevoke(t *testing.T) {
	s, h := pairingServer(t)
	c := openEmbed(t, h, "view:claude:s1")
	if c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || !c.Partitioned ||
		c.SameSite != http.SameSiteNoneMode || c.MaxAge != 30*24*60*60 {
		t.Errorf("cookie = path %q domain %q secure %v httpOnly %v partitioned %v sameSite %v maxAge %d",
			c.Path, c.Domain, c.Secure, c.HttpOnly, c.Partitioned, c.SameSite, c.MaxAge)
	}

	// What `loupe sessions` prints.
	rows := decode[[]SessionInfo](t, pdo(h, call{method: http.MethodGet, path: "/api/sessions", auth: master}))
	if len(rows) != 1 || rows[0].Kind != pairing.KindEmbed || rows[0].Label != "view:claude:s1" {
		t.Fatalf("sessions = %+v, want one embed named view:claude:s1", rows)
	}

	get := call{method: http.MethodGet, path: "/api/targets", cookie: c, header: pageFetch}
	if rec := pdo(h, get); rec.Code != http.StatusOK {
		t.Fatalf("a signed-in view's fetch = %d %s", rec.Code, rec.Body)
	} else if n := len(rec.Result().Cookies()); n != 0 {
		t.Errorf("a cookie sent today was sent again (%d)", n)
	}
	// The cookie slides: one last sent over a day ago goes out again, as itself.
	s.cookieMu.Lock()
	delete(s.cookieSet, rows[0].ID)
	s.cookieMu.Unlock()
	again := pdo(h, get).Result().Cookies()
	if len(again) != 1 || again[0].Name != embedCookie || again[0].Value != c.Value || !again[0].Partitioned {
		t.Errorf("the stale cookie was not renewed: %d cookies", len(again))
	}

	if rec := pdo(h, call{method: http.MethodDelete, path: "/api/sessions/" + rows[0].ID, auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if rec := pdo(h, get); rec.Code != http.StatusUnauthorized {
		t.Errorf("after revoke = %d, want 401", rec.Code)
	}
}

func TestEmbedOnlyCodeOverHTTP(t *testing.T) {
	_, h := pairingServer(t)
	code := mintCode(t, h, master, `{"embedOnly":true}`).Code
	pair := func(kind, origin string) int {
		return pdo(h, call{method: http.MethodPost, path: "/api/pair", origin: origin,
			body: `{"kind":"` + kind + `","code":"` + code + `"}`}).Code
	}
	for _, kind := range []string{"browser", "bearer", "peer"} {
		if got := pair(kind, ""); got != http.StatusUnauthorized {
			t.Errorf("as %s = %d, want 401", kind, got)
		}
	}
	// It sets a cookie, so another site's page may not do it.
	if got := pair("embed", "https://evil.example"); got != http.StatusForbidden {
		t.Errorf("from another origin = %d, want 403", got)
	}
	if list := decode[[]PairingInfo](t, pdo(h, call{method: http.MethodGet, path: "/api/pairings", auth: master})); len(list) != 1 || !list[0].EmbedOnly {
		t.Errorf("pending codes = %+v, want one, embedOnly", list)
	}
	if got := pair("embed", ownOrigin); got != http.StatusNoContent {
		t.Errorf("as embed, after the refusals = %d, want 204", got)
	}
}

func TestEmbedOnlyCodesAreNarrowAndNeedAMinter(t *testing.T) {
	_, h := pairingServer(t)
	mintAs := func(body string, c call) int {
		c.method, c.path, c.body = http.MethodPost, "/api/pairings", body
		return pdo(h, c).Code
	}
	for _, body := range []string{`{"embedOnly":true,"canPair":true}`, `{"embedOnly":true,"agent":true}`} {
		if got := mintAs(body, call{auth: master}); got != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", body, got)
		}
	}
	if got := mintAs(`{"embedOnly":true}`, call{}); got != http.StatusUnauthorized {
		t.Errorf("no credential = %d, want 401", got)
	}
	if got := mintAs(`{"embedOnly":true}`, call{cookie: openEmbed(t, h, "v"), origin: ownOrigin, header: pageFetch}); got != http.StatusForbidden {
		t.Errorf("a view minting for another = %d, want 403", got)
	}
}

// TestEmbedCookieRequests is which requests the cookie counts on. Any site's
// request can carry it, so the table is most of what stands between a page the
// user visits and their devices.
func TestEmbedCookieRequests(t *testing.T) {
	s, _ := pairingServer(t)
	// The real server for the pairing, a bare handler behind authed for the
	// rest: /ws and /wt need a connection that a recorder is not.
	c := openEmbed(t, s.Handler(), "v")
	guarded := s.authed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	const in, out, foreign = http.StatusTeapot, http.StatusUnauthorized, http.StatusForbidden
	const evil = "https://evil.example"
	ws := func(h map[string]string) map[string]string {
		m := map[string]string{"Upgrade": "websocket", "Connection": "Upgrade",
			"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}
		for k, v := range h {
			m[k] = v
		}
		return m
	}
	for _, tc := range []struct {
		name, method, path, origin string
		header                     map[string]string
		want                       int
	}{
		{"page fetch", "GET", "/api/targets", "", pageFetch, in},
		{"page POST", "POST", "/api/input", ownOrigin, pageFetch, in},
		{"page script", "GET", "/app.js", "", fetchMeta("same-origin", "cors", "script"), in},
		{"after sign-in, framed", "GET", "/?embed=1", "", fetchMeta("same-origin", "navigate", "iframe"), in},
		{"framed by an editor", "GET", "/?embed=1", "", fetchMeta("cross-site", "navigate", "iframe"), in},
		{"typed", "GET", "/?embed=1", "", fetchMeta("none", "navigate", "document"), in},

		{"foreign POST", "POST", "/api/input", evil, fetchMeta("cross-site", "no-cors", "empty"), foreign},
		{"foreign POST, no metadata", "POST", "/api/input", evil, nil, foreign},
		{"foreign POST, opaque origin", "POST", "/api/input", "null", fetchMeta("cross-site", "no-cors", "empty"), foreign},
		{"another port", "POST", "/api/input", ownOrigin + ":3000", fetchMeta("same-site", "cors", "empty"), foreign},
		{"foreign form POST, no origin", "POST", "/", "", fetchMeta("cross-site", "navigate", "document"), out},
		{"foreign fetch, no origin", "GET", "/api/targets", "", fetchMeta("cross-site", "no-cors", "image"), out},
		// The API is no viewer page: only loupe's own page may open it in a frame.
		{"foreign frame on the API", "GET", "/api/targets", "", fetchMeta("cross-site", "navigate", "iframe"), out},
		{"own frame on the API", "GET", "/api/targets", "", fetchMeta("same-origin", "navigate", "iframe"), in},
		{"typed API address", "GET", "/api/targets", "", fetchMeta("none", "navigate", "document"), out},
		{"foreign object element", "GET", "/?embed=1", "", fetchMeta("cross-site", "navigate", "object"), out},
		{"same site, not same origin", "GET", "/api/targets", "", fetchMeta("same-site", "cors", "empty"), out},

		{"no metadata", "GET", "/api/targets", "", nil, out},
		{"no metadata, own origin", "POST", "/api/input", ownOrigin, nil, out},
		{"no metadata, page", "GET", "/?embed=1", "", nil, out},
		{"only the site", "GET", "/api/targets", "", map[string]string{"Sec-Fetch-Site": "same-origin"}, out},

		{"socket, no metadata", "GET", "/ws", ownOrigin, ws(nil), in},
		{"socket, metadata", "GET", "/ws", ownOrigin, ws(fetchMeta("same-origin", "websocket", "empty")), in},
		{"socket, no origin", "GET", "/ws", "", ws(nil), out},
		{"socket, no origin, metadata", "GET", "/ws", "", ws(fetchMeta("same-origin", "websocket", "empty")), out},
		{"socket, foreign", "GET", "/ws", evil, ws(nil), foreign},
		{"socket, foreign, metadata", "GET", "/ws", evil, ws(fetchMeta("cross-site", "websocket", "empty")), foreign},
		{"socket, cross-site metadata", "GET", "/ws", ownOrigin, ws(fetchMeta("cross-site", "websocket", "empty")), out},
		{"socket path, no upgrade", "GET", "/ws", ownOrigin, nil, out},
		{"socket, other upgrade", "GET", "/ws", ownOrigin, ws(map[string]string{"Upgrade": "h2c"}), out},
		{"socket, no connection", "GET", "/ws", ownOrigin, ws(map[string]string{"Connection": "keep-alive"}), out},
		{"socket, old version", "GET", "/ws", ownOrigin, ws(map[string]string{"Sec-WebSocket-Version": "8"}), out},
		{"socket, no key", "GET", "/ws", ownOrigin, ws(map[string]string{"Sec-WebSocket-Key": ""}), out},
		{"socket, short key", "GET", "/ws", ownOrigin, ws(map[string]string{"Sec-WebSocket-Key": "c2hvcnQ="}), out},
		{"socket, POST", "POST", "/ws", ownOrigin, ws(nil), out},
		{"socket headers elsewhere", "GET", "/api/targets", ownOrigin, ws(nil), out},

		{"webtransport", "CONNECT", "/wt", ownOrigin, pageFetch, out},
		{"webtransport, no origin", "GET", "/wt", "", pageFetch, out},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := pdo(guarded, call{method: tc.method, path: tc.path, origin: tc.origin, header: tc.header, cookie: c})
			if rec.Code != tc.want {
				t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
			}
		})
	}
}

// handleWS acquires the target before it upgrades, and acquiring can boot a
// device, so the cookie must not get a request that cannot upgrade that far.
func TestEmbedCookieNeedsAWholeUpgradeBeforeAcquiring(t *testing.T) {
	s, h := pairingServer(t)
	s.mgr.Register(&describingTarget{id: "avd:ws"})
	c := openEmbed(t, h, "v")
	open := func(drop string) (code, sessions int) {
		header := map[string]string{"Upgrade": "websocket", "Connection": "Upgrade",
			"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}
		delete(header, drop)
		code = pdo(h, call{method: http.MethodGet, path: "/ws?target=avd:ws", origin: ownOrigin, header: header, cookie: c}).Code
		s.mgr.mu.Lock()
		defer s.mgr.mu.Unlock()
		return code, len(s.mgr.sessions)
	}
	for _, drop := range []string{"Upgrade", "Connection", "Sec-WebSocket-Version", "Sec-WebSocket-Key"} {
		if code, n := open(drop); code != http.StatusUnauthorized || n != 0 {
			t.Errorf("without %s = %d with %d sessions, want 401 with none", drop, code, n)
		}
	}
	// The whole upgrade does reach the target, so the counts above mean something.
	if _, n := open(""); n != 1 {
		t.Errorf("a whole upgrade left %d sessions, want 1", n)
	}
}

// An embed's token counts only as its cookie, and only an embed's does there.
func TestEmbedTokenIsNoOtherCredential(t *testing.T) {
	s, h := pairingServer(t)
	c := openEmbed(t, h, "v")
	for name, tc := range map[string]call{
		"as bearer":          {auth: "Bearer " + c.Value},
		"as loupe_session":   {cookie: &http.Cookie{Name: sessionCookie, Value: c.Value}},
		"as the master's":    {cookie: &http.Cookie{Name: tokenCookie, Value: c.Value}},
		"master as an embed": {cookie: &http.Cookie{Name: embedCookie, Value: "secret"}},
	} {
		tc.method, tc.path, tc.header = http.MethodGet, "/api/targets", pageFetch
		if rec := pdo(h, tc); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, rec.Code)
		}
	}
	if s.sessionFromToken(c.Value) != nil {
		t.Error("QUIC's open message takes an embed's token")
	}
	code := mintCode(t, h, master, `{}`).Code
	phone := decode[PairResponse](t, pdo(h, call{method: http.MethodPost, path: "/api/pair", body: `{"kind":"bearer","code":"` + code + `"}`}))
	if rec := pdo(h, call{method: http.MethodGet, path: "/api/targets", header: pageFetch,
		cookie: &http.Cookie{Name: embedCookie, Value: phone.Token}}); rec.Code != http.StatusUnauthorized {
		t.Errorf("a phone's token as an embed = %d, want 401", rec.Code)
	}
}

func TestEmbedKeepSession(t *testing.T) {
	s, h := pairingServer(t)
	embed := openEmbed(t, h, "first")
	pair := func(kind, body string, keep string, c *http.Cookie) *httptest.ResponseRecorder {
		code := mintCode(t, h, master, body).Code
		return pdo(h, call{method: http.MethodPost, path: "/api/pair", origin: ownOrigin, header: pageFetch, cookie: c,
			body: `{"kind":"` + kind + `","keepSession":` + keep + `,"code":"` + code + `"}`})
	}
	browser := pair("browser", `{}`, "true", nil).Result().Cookies()
	if len(browser) != 1 || browser[0].Name != sessionCookie {
		t.Fatalf("browser cookies = %d", len(browser))
	}
	for _, tc := range []struct {
		name, kind, body, keep string
		cookie                 *http.Cookie
		set                    string // the cookie the exchange sets, "" when it keeps
	}{
		{"a live view keeps its session", "embed", `{"embedOnly":true}`, "true", embed, ""},
		{"so does a signed-in browser", "embed", `{"embedOnly":true}`, "true", browser[0], ""},
		{"and the master cookie", "embed", `{"embedOnly":true}`, "true", &http.Cookie{Name: tokenCookie, Value: "secret"}, ""},
		{"not without keepSession", "embed", `{"embedOnly":true}`, "false", embed, embedCookie},
		{"nor on a dead cookie", "embed", `{"embedOnly":true}`, "true", &http.Cookie{Name: embedCookie, Value: "lsn_gone"}, embedCookie},
		{"a view does not sign a browser in", "browser", `{}`, "true", embed, sessionCookie},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(s.pairing.Codes())
			rec := pair(tc.kind, tc.body, tc.keep, tc.cookie)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("= %d %s", rec.Code, rec.Body)
			}
			set := ""
			if cs := rec.Result().Cookies(); len(cs) > 0 {
				set = cs[0].Name
			}
			if set != tc.set {
				t.Errorf("set %q, want %q", set, tc.set)
			}
			if unspent := len(s.pairing.Codes()) > before; unspent != (tc.set == "") {
				t.Errorf("code left unspent = %v", unspent)
			}
		})
	}
}

func frameAncestorsOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	for _, d := range strings.Split(rec.Header().Get("Content-Security-Policy"), ";") {
		if d = strings.TrimSpace(d); strings.HasPrefix(d, "frame-ancestors ") {
			return d
		}
	}
	return ""
}

func TestFraming(t *testing.T) {
	const own, editors, none = "frame-ancestors 'self'", "frame-ancestors 'self' vscode-webview: vscode-file:", "frame-ancestors 'none'"
	s, h := pairingServer(t)
	s.web = fstest.MapFS{"index.html": {Data: []byte("<!DOCTYPE html>")}}
	check := func(path, auth, want string) {
		t.Helper()
		if got := frameAncestorsOf(t, pdo(h, call{method: http.MethodGet, path: path, auth: auth})); got != want {
			t.Errorf("GET %s (signed in: %v): %q, want %q", path, auth != "", got, want)
		}
	}
	check("/?embed=1&follow=active", master, editors)
	check("/", master, own)
	check("/?embed=0", master, own)
	check("/?embed=1", "", editors)
	check("/", "", own)
	check("/pair", "", none)
	check("/pair?target=embed=1", "", none)
	check("/pair?embed=1", "", editors)

	cfg := config.Default()
	cfg.EmbedAncestors = config.Ancestors{"https://editor.example"}
	s.cfg = NewConfigStore(filepath.Join(t.TempDir(), "config.json"), cfg, nil, cfg, func(config.Config) {})
	check("/?embed=1", master, own+" https://editor.example")
	check("/pair?embed=1", "", own+" https://editor.example")
	check("/", master, own)
	cfg.EmbedAncestors = config.Ancestors{}
	s.cfg = NewConfigStore(filepath.Join(t.TempDir(), "config.json"), cfg, nil, cfg, func(config.Config) {})
	check("/?embed=1", master, own)
}

// The policy admits one script by its hash, so a page whose script the hash
// does not name would load and do nothing.
func TestPairPagePolicyNamesItsScript(t *testing.T) {
	_, h := pairingServer(t)
	seen := map[string]bool{}
	for _, path := range []string{"/pair", "/pair?embed=1"} {
		rec := pdo(h, call{method: http.MethodGet, path: path})
		_, script, _ := strings.Cut(rec.Body.String(), "<script>")
		script, _, _ = strings.Cut(script, "</script>")
		sum := sha256.Sum256([]byte(script))
		hash := base64.StdEncoding.EncodeToString(sum[:])
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "'sha256-"+hash+"'") {
			t.Errorf("GET %s: the policy does not name the page's script", path)
		}
		seen[hash] = true
	}
	if len(seen) != 2 {
		t.Error("the embed's page runs the browser's script")
	}
}

// The form that takes the master token must not show inside another app.
func TestSignedOutEmbedOffersNoTokenForm(t *testing.T) {
	_, h := pairingServer(t)
	html := map[string]string{"Accept": "text/html"}
	rec := pdo(h, call{method: http.MethodGet, path: "/?embed=1", header: html})
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "<form") || strings.Contains(rec.Body.String(), "<input") {
		t.Errorf("signed-out embed = %d %q", rec.Code, rec.Body)
	}
	if rec := pdo(h, call{method: http.MethodGet, path: "/", header: html}); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "<form") {
		t.Errorf("signed-out browser = %d, want the token form", rec.Code)
	}
}

func TestEmbedCapabilitiesAreListed(t *testing.T) {
	for _, name := range []string{CapEmbed, CapEmbedOnlyCodes} {
		if !slices.Contains(Capabilities, name) {
			t.Errorf("capabilities lack %q", name)
		}
	}
}
