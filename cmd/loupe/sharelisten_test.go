package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/web"
	"github.com/coder/websocket"
)

// recordingUpstream stands in for the loupe server and keeps every request
// the listener forwarded.
type recordingUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []*http.Request
}

func newRecordingUpstream(t *testing.T) *recordingUpstream {
	u := &recordingUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, r.Clone(context.Background()))
		u.mu.Unlock()
		if r.URL.Path == "/ws" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			ctx := r.Context()
			for ctx.Err() == nil {
				if err := c.Write(ctx, websocket.MessageBinary, []byte{0x02, 1, 2, 3}); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *recordingUpstream) requests() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.seen...)
}

func newTestListener(t *testing.T, upstream string) *shareListener {
	t.Helper()
	u, _ := url.Parse(upstream)
	l, err := newShareListener(u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

const testPublicHost = "fake-1-1.trycloudflare.com"

func listenerDo(t *testing.T, l *shareListener, method, target string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, l.Origin()+target, strings.NewReader(""))
	req.Host = testPublicHost
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func TestShareListenerAnswersOnlyHealthBeforeItIsBound(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	if r := listenerDo(t, l, "GET", "/healthz", nil); r.StatusCode != 200 {
		t.Fatalf("/healthz before bind: %d", r.StatusCode)
	}
	for _, p := range []string{"/api/ui", "/share", "/", "/ws"} {
		if r := listenerDo(t, l, "GET", p, nil); r.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s before bind: %d, want 503", p, r.StatusCode)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("%d requests reached the server before the share existed", n)
	}
}

func TestShareListenerForwardsBoundAndStripsTheMasterToken(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", "synthetic")

	r := listenerDo(t, l, "GET", "/api/ui?target=synthetic&token=MASTER", map[string]string{
		"Authorization":        "Bearer MASTER",
		"Cookie":               "loupe_token=MASTER; loupe_session=lsn_keep",
		httpapi.HeaderShare:    "shr_someone_else",
		"X-Forwarded-For":      "10.0.0.1",
		"X-Forwarded-Proto":    "http",
		"Forwarded":            "for=10.0.0.1",
		"X-Real-IP":            "10.0.0.1",
		"Tailscale-User-Login": "owner@example.com",
		"Cf-Connecting-Ip":     "203.0.113.7",
		"X-Loupe-Session":      "claude",
	})
	if r.StatusCode != 200 {
		t.Fatalf("status %d", r.StatusCode)
	}
	reqs := up.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d forwarded", len(reqs))
	}
	got := reqs[0]
	if got.Host != testPublicHost {
		t.Errorf("Host %q, want the public host %q", got.Host, testPublicHost)
	}
	if v := got.Header.Values(httpapi.HeaderShare); len(v) != 1 || v[0] != "shr_ours" {
		t.Errorf("%s %v, want only shr_ours", httpapi.HeaderShare, v)
	}
	if got.URL.Query().Has("token") || strings.Contains(got.URL.RawQuery, "MASTER") {
		t.Errorf("query still carries the token: %q", got.URL.RawQuery)
	}
	if got.URL.Query().Get("target") != "synthetic" {
		t.Errorf("target lost: %q", got.URL.RawQuery)
	}
	if a := got.Header.Get("Authorization"); a != "" {
		t.Errorf("Authorization forwarded: %q", a)
	}
	if c := got.Header.Get("Cookie"); strings.Contains(c, "MASTER") || !strings.Contains(c, "loupe_session=lsn_keep") {
		t.Errorf("Cookie %q, want only the session cookie", c)
	}
	for k, want := range map[string]string{
		"X-Forwarded-Proto": "https", "X-Forwarded-For": "203.0.113.7", "Cf-Connecting-Ip": "203.0.113.7",
		"X-Forwarded-Host": testPublicHost, "Forwarded": "", "X-Real-Ip": "", "Tailscale-User-Login": "", "X-Loupe-Session": "",
	} {
		if v := got.Header.Values(k); (want == "" && len(v) != 0) || (want != "" && (len(v) != 1 || v[0] != want)) {
			t.Errorf("%s %v, want %q", k, v, want)
		}
	}
	for _, v := range got.Header {
		for _, s := range v {
			if strings.Contains(s, "MASTER") {
				t.Errorf("a header still carries the token: %q", s)
			}
		}
	}

	// A session bearer passes; the server checks it belongs to the share.
	listenerDo(t, l, "GET", "/api/targets", map[string]string{"Authorization": "Bearer lsn_agent"})
	if reqs := up.requests(); reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer lsn_agent" {
		t.Errorf("session bearer dropped")
	}
}

func TestShareListenerRefusesEverythingOffItsList(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", "synthetic")
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/install"}, {"GET", "/api/clipboard"}, {"POST", "/api/clipboard"},
		{"POST", "/api/pairings"}, {"GET", "/api/pairings"}, {"POST", "/api/devices/boot"},
		{"GET", "/api/shares"}, {"POST", "/api/shares"}, {"DELETE", "/api/shares/shr_ours"},
		{"GET", "/api/sessions"}, {"DELETE", "/api/sessions/shr_ours"}, {"GET", "/wt"}, {"GET", "/pair"},
		{"GET", "/api/logcat"}, {"GET", "/api/files"}, {"POST", "/api/record/start"},
		{"GET", "/api/ext/x"}, {"GET", "/api/handoff"}, {"POST", "/api/ui"}, {"GET", "/api/input"},
		{"GET", "/api/../api/install"}, {"GET", "/api/ui/"}, {"GET", "/secret.txt"}, {"GET", "/api/flags"},
		{"POST", "/api/devices/shutdown"}, {"POST", "/api/devices/reset"}, {"PUT", "/api/claims"},
	} {
		if r := listenerDo(t, l, c.method, c.path, nil); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, r.StatusCode)
		}
	}
	if n := len(up.requests()); n != 0 {
		t.Fatalf("%d refused requests reached the server", n)
	}
}

// Every file the web client loads at startup is on the list, so a link
// opens the viewer rather than a page of 404s.
func TestShareListenerAllowsTheClientsAssets(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", "synthetic")
	idx, err := fs.ReadFile(web.FS, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	app, err := fs.ReadFile(web.FS, "app.js")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{"/": true}
	for _, m := range regexp.MustCompile(`(?:src|href)="(/[^"?#]*)`).FindAllStringSubmatch(string(idx), -1) {
		paths[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`(?:from\s+|import\s*\(\s*)["']\./([^"'?]+)`).FindAllStringSubmatch(string(app), -1) {
		paths["/"+m[1]] = true
	}
	if len(paths) < 10 {
		t.Fatalf("found only %d asset paths; the scan is broken", len(paths))
	}
	for p := range paths {
		if !l.shareRoute("GET", p) {
			t.Errorf("%s is not on the listener's list", p)
		}
	}
}

func TestShareListenerLimitsPairingPerVisitor(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", "synthetic")
	for i := 1; i <= ipPairPerMinute+1; i++ {
		r := listenerDo(t, l, "POST", "/api/pair", map[string]string{"Cf-Connecting-Ip": "198.51.100.1"})
		if i <= ipPairPerMinute && r.StatusCode != 200 {
			t.Fatalf("try %d: %d", i, r.StatusCode)
		}
		if i > ipPairPerMinute && r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("try %d: %d, want 429", i, r.StatusCode)
		}
	}
	if r := listenerDo(t, l, "POST", "/api/pair", map[string]string{"Cf-Connecting-Ip": "198.51.100.2"}); r.StatusCode != 200 {
		t.Fatalf("another visitor: %d", r.StatusCode)
	}
	if r := listenerDo(t, l, "GET", "/api/targets", map[string]string{"Cf-Connecting-Ip": "198.51.100.1"}); r.StatusCode != 200 {
		t.Fatalf("other routes for the limited visitor: %d", r.StatusCode)
	}
}

func TestIPLimiterForgetsAndStaysBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newIPLimiter()
	l.now = func() time.Time { return now }
	for i := 0; i < ipLimiterMax; i++ {
		if !l.allow(strings.Repeat("x", 1)+string(rune(i+0x100)), false) {
			t.Fatalf("visitor %d refused", i)
		}
	}
	if l.allow("one-too-many", false) {
		t.Fatal("a visitor past the bound was let in while the others are fresh")
	}
	now = now.Add(time.Minute)
	if !l.allow("one-too-many", false) {
		t.Fatal("old visitors were not forgotten after a quiet minute")
	}
	if len(l.seen) > ipLimiterMax {
		t.Fatalf("%d visitors held", len(l.seen))
	}
}

func TestSharePageRedeemsFromTheFragment(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", `syn</script>"x`)
	req, _ := http.NewRequest("GET", l.Origin()+"/share", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for k, want := range map[string]string{"Cache-Control": "no-store", "Referrer-Policy": "no-referrer"} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s %q, want %q", k, got, want)
		}
	}
	m := regexp.MustCompile(`(?s)<script>(.*)</script>`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no script in %s", body)
	}
	sum := sha256.Sum256(m[1])
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP %q does not pin the script", csp)
	}
	if strings.Contains(string(m[1]), "</script>") {
		t.Errorf("the target broke out of the script: %s", m[1])
	}
	for _, want := range []string{"history.replaceState", `kind: "browser"`, "/api/pair"} {
		if !strings.Contains(string(m[1]), want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if len(up.requests()) != 0 {
		t.Fatal("the page was fetched from the server")
	}
}

func TestShareListenerCloseEndsUpgradedStreams(t *testing.T) {
	up := newRecordingUpstream(t)
	l := newTestListener(t, up.srv.URL)
	l.Bind("shr_ours", "synthetic")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(l.Origin(), "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, p, err := c.Read(ctx); err != nil || p[0] != 0x02 {
		t.Fatalf("first message %v %v", p, err)
	}
	if n := l.Streams(); n != 1 {
		t.Fatalf("streams %d", n)
	}
	began := time.Now()
	_ = l.Close()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			break
		}
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("stream outlived Close by %v", d)
	}
	if r, err := http.Get(l.Origin() + "/healthz"); err == nil {
		r.Body.Close()
		t.Fatal("listener still answers after Close")
	}
}
