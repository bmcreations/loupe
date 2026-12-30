package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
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

// keepSession leaves a browser that is already signed in as it was, without
// spending the code. Anyone else redeems as before.
func TestPairKeepSession(t *testing.T) {
	_, h := pairingServer(t)
	body := func(code, kind string) string {
		return `{"code":"` + code + `","kind":"` + kind + `","keepSession":true}`
	}
	post := func(body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return pdo(h, call{method: http.MethodPost, path: "/api/pair", body: body, cookie: cookie, origin: "http://example.com"})
	}
	first := post(body(mintCode(t, h, master, `{}`).Code, "browser"), nil)
	if first.Code != http.StatusNoContent || len(first.Result().Cookies()) != 1 {
		t.Fatalf("a browser with no session: %d %s", first.Code, first.Body)
	}
	mine := first.Result().Cookies()[0]
	code := mintCode(t, h, master, `{}`).Code
	for name, c := range map[string]*http.Cookie{"session": mine, "master": {Name: tokenCookie, Value: strings.TrimPrefix(master, "Bearer ")}} {
		rec := post(body(code, "browser"), c)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		for _, set := range rec.Result().Cookies() {
			if set.Name == mine.Name && set.Value != mine.Value {
				t.Errorf("%s: the session was replaced", name)
			}
		}
	}
	// A dead cookie is no session, and the code was not spent above.
	if rec := post(body(code, "browser"), &http.Cookie{Name: mine.Name, Value: "lsn_gone"}); rec.Code != http.StatusNoContent || len(rec.Result().Cookies()) != 1 {
		t.Errorf("a dead session: %d %s", rec.Code, rec.Body)
	}
	// Only a browser's exchange can be left unspent.
	if rec := post(body(mintCode(t, h, master, `{}`).Code, "bearer"), mine); rec.Code != http.StatusCreated {
		t.Errorf("bearer: %d %s", rec.Code, rec.Body)
	}
}

// pageScript runs the page's script in node, with the browser mocked.
const pageScript = `
const run = async (script, url, status) => {
  const u = new URL(url), log = [], msg = {textContent: ""};
  const location = {search: u.search, hash: u.hash, pathname: u.pathname, replace: (to) => log.push(["open", to])};
  const history = {replaceState: (a, b, to) => { location.hash = ""; log.push(["clear", to]); }};
  const fetch = async (to, o) => { log.push(["fetch", to, o.method, JSON.parse(o.body)]); if (!status) throw new Error(); return {ok: status < 300, status}; };
  new Function("location", "history", "document", "fetch", script)(location, history, {getElementById: () => msg}, fetch);
  await new Promise((r) => setTimeout(r, 5));
  return {log, msg: msg.textContent};
};
let input = ""; process.stdin.on("data", (d) => input += d).on("end", async () => {
  const q = JSON.parse(input); console.log(JSON.stringify(await run(q.script, q.url, q.status)));
});`

func TestCodePageScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := func(targets []string, keep bool) string {
		rec := httptest.NewRecorder()
		ServeCodePage(rec, targets, keep, "Opening")
		_, s, _ := strings.Cut(rec.Body.String(), "<script>")
		s, _, _ = strings.Cut(s, "</script>")
		return s
	}
	redeem := func(keep string) string {
		return `["fetch","/api/pair","POST",{"code":"K7QM-4XHT","kind":"browser","keepSession":` + keep + `}]`
	}
	rec := httptest.NewRecorder()
	(&Server{}).handlePairPage(rec, httptest.NewRequest(http.MethodGet, "/pair?embed=1", nil))
	_, embed, _ := strings.Cut(rec.Body.String(), "<script>")
	embed, _, _ = strings.Cut(embed, "</script>")
	const redeemEmbed = `["fetch","/api/pair","POST",{"code":"K7QM-4XHT","kind":"embed","keepSession":true}]`
	for _, c := range []struct {
		name, script, url string
		status            int
		log, msg          string
	}{
		{"signs in and opens the targets", page(nil, true), "http://h/pair?target=avd:a%26b&target=//evil.example#code=K7QM-4XHT", 204,
			`[["clear","/pair"],` + redeem("true") + `,["open","/?target=avd%3Aa%26b&target=%2F%2Fevil.example"]]`, ""},
		{"no targets", page(nil, true), "http://h/pair#code=K7QM-4XHT", 204, `[["clear","/pair"],` + redeem("true") + `,["open","/"]]`, ""},
		{"a share's own target wins", page([]string{"</script>x"}, false), "http://h/share?target=other#code=K7QM-4XHT", 204,
			`[["clear","/share"],` + redeem("false") + `,["open","/?target=%3C%2Fscript%3Ex"]]`, ""},
		{"no code", page(nil, true), "http://h/pair", 204, `[["clear","/pair"]]`, "no code"},
		{"cut off", page(nil, true), "http://h/pair#code=K7QM-4XHT%", 204, `[["clear","/pair"]]`, "no code"},
		{"spent", page(nil, true), "http://h/pair#code=K7QM-4XHT", 401, `[["clear","/pair"],` + redeem("true") + `]`, "signed in to a share"},
		{"spent share", page([]string{"a"}, false), "http://h/share#code=K7QM-4XHT", 401, `[["clear","/share"],` + redeem("false") + `]`, "already used"},
		{"limited", page(nil, true), "http://h/pair#code=K7QM-4XHT", 429, `[["clear","/pair"],` + redeem("true") + `]`, "Too many"},
		{"embed", embed, "http://h/pair?embed=1&follow=active&target=avd:a%26b&target=second#code=K7QM-4XHT", 204,
			`[["clear","/pair?embed=1&follow=active&target=avd:a%26b&target=second"],` + redeemEmbed + `,["open","/?embed=1&follow=active&target=avd%3Aa%26b"]]`, ""},
		{"embed, no target", embed, "http://h/pair?embed=1&follow=session:x%26target%3Dy#code=K7QM-4XHT", 204,
			`[["clear","/pair?embed=1&follow=session:x%26target%3Dy"],` + redeemEmbed + `,["open","/?embed=1&follow=session%3Ax%26target%3Dy"]]`, ""},
		{"embed, spent", embed, "http://h/pair?embed=1#code=K7QM-4XHT", 401, `[["clear","/pair?embed=1"],` + redeemEmbed + `]`, "Open the view again"},
		{"embed, no code", embed, "http://h/pair?embed=1&target=a", 204, `[["clear","/pair?embed=1&target=a"]]`, "no code"},
		{"down", page(nil, true), "http://h/pair#code=K7QM-4XHT", 0, `[["clear","/pair"],` + redeem("true") + `]`, "Could not reach"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in, _ := json.Marshal(map[string]any{"script": c.script, "url": c.url, "status": c.status})
			cmd := exec.Command(node, "-e", pageScript)
			cmd.Stdin = strings.NewReader(string(in))
			raw, err := cmd.CombinedOutput()
			var got struct {
				Log json.RawMessage
				Msg string
			}
			if err != nil || json.Unmarshal(raw, &got) != nil {
				t.Fatalf("node: %v\n%s", err, raw)
			}
			if string(got.Log) != c.log {
				t.Errorf("did:\n%s\nwant:\n%s", got.Log, c.log)
			}
			if (c.msg == "") != (got.Msg == "") || !strings.Contains(got.Msg, c.msg) {
				t.Errorf("says %q, want %q", got.Msg, c.msg)
			}
		})
	}
}
