package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/tunnel"
	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
	"github.com/coder/websocket"
)

func TestPickShareTarget(t *testing.T) {
	row := func(id string, ok bool, server string) httpapi.TargetInfo {
		return httpapi.TargetInfo{ID: id, Available: ok, Server: server}
	}
	noise := []httpapi.TargetInfo{row("peer/dev", true, "peer"), row("offline", false, "")}
	// A registered AVD that is not running: opening it would boot it.
	stopped := httpapi.TargetInfo{ID: "avd:Pixel", Available: true, BootsOnOpen: true}
	cases := []struct {
		name  string
		named string
		rows  []httpapi.TargetInfo
		want  string
		list  []string
	}{
		{"zero", "", noise, "", []string{}},
		{"one", "", append([]httpapi.TargetInfo{row("synthetic", true, "")}, noise...), "synthetic", nil},
		{"two", "", append([]httpapi.TargetInfo{row("b", true, ""), row("a", true, "")}, noise...), "", []string{"a", "b"}},
		{"named", "", append([]httpapi.TargetInfo{row("b", true, ""), row("a", true, "")}, noise...), "", nil},
		{"named down", "offline", noise, "", []string{}},
		{"named peer", "peer/dev", noise, "", []string{}},
		{"named typo", "sim:ABD", append([]httpapi.TargetInfo{row("sim:ABC", true, "")}, noise...), "", []string{"sim:ABC"}},
		{"stopped avd", "", append([]httpapi.TargetInfo{row("synthetic", true, ""), stopped}, noise...), "synthetic", nil},
		{"named stopped avd", "avd:Pixel", append([]httpapi.TargetInfo{row("synthetic", true, ""), stopped}, noise...), "", []string{"synthetic"}},
	}
	for _, c := range cases {
		if c.name == "named" {
			c.named, c.want = "a", "a"
		}
		t.Run(c.name, func(t *testing.T) {
			got, err := pickShareTarget(c.named, c.rows)
			var choice *targetChoiceError
			if c.list != nil {
				if !errors.As(err, &choice) || strings.Join(choice.Targets, ",") != strings.Join(c.list, ",") || choice.Named != c.named {
					t.Fatalf("got %q %v, want the list %v", got, err, c.list)
				}
				if c.named != "" && !strings.Contains(err.Error(), strconv.Quote(c.named)) {
					t.Fatalf("error does not name %q: %v", c.named, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q %v, want %q", got, err, c.want)
			}
		})
	}
}

func TestCheckShareTTL(t *testing.T) {
	for d, ok := range map[time.Duration]bool{
		0: true, time.Second: true, 3 * time.Second: true, 24 * time.Hour: true,
		500 * time.Millisecond: false, 1500 * time.Millisecond: false, 24*time.Hour + time.Second: false, -time.Second: false,
	} {
		got, err := checkShareTTL(d)
		if ok != (err == nil) {
			t.Errorf("%v: %v", d, err)
		}
		if d == 0 && got != time.Hour {
			t.Errorf("default %v, want 1h", got)
		}
	}
}

// edge reaches a share the way a visitor does: through the fake
// Cloudflare edge to the fake cloudflared's forwarder, Host kept as the
// public name.
type edge struct {
	base string
	host string
	tr   http.RoundTripper
}

func newEdge(fake *tunneltest.Fake, publicURL string) *edge {
	u, _ := url.Parse(publicURL)
	return &edge{base: publicURL, host: u.Host, tr: fake.Client().Transport}
}

func (e *edge) do(t *testing.T, method, path string, hdr map[string]string, body string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.base+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	c := &http.Client{Transport: e.tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// redeem opens the link the way /share's script does and answers the
// session cookie.
func (e *edge) redeem(t *testing.T, link string) string {
	t.Helper()
	i := strings.Index(link, "#code=")
	if i < 0 || !strings.HasPrefix(link, e.base+"/share#code=") {
		t.Fatalf("link %q", link)
	}
	code, _ := url.QueryUnescape(link[i+len("#code="):])
	if st, _, _ := e.do(t, "GET", "/share", nil, ""); st != 200 {
		t.Fatalf("/share: %d", st)
	}
	body, _ := json.Marshal(map[string]string{"code": code, "kind": "browser"})
	st, h, raw := e.do(t, "POST", "/api/pair", map[string]string{"Origin": "https://" + e.host}, string(body))
	if st != http.StatusNoContent {
		t.Fatalf("redeem: %d %s", st, raw)
	}
	var cookie *http.Cookie
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == "loupe_session" {
			cookie = c
		}
	}
	if cookie == nil || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie %+v, want Secure, HttpOnly, SameSite=Strict", cookie)
	}
	if st, _, _ := e.do(t, "POST", "/api/pair", map[string]string{"Origin": "https://" + e.host}, string(body)); st == http.StatusNoContent {
		t.Fatal("the code redeemed twice")
	}
	return "loupe_session=" + cookie.Value
}

func (e *edge) ws(t *testing.T, ctx context.Context, path string, hdr map[string]string) *websocket.Conn {
	t.Helper()
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	c, resp, err := websocket.Dial(ctx, "wss://"+e.host+path, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: e.tr}, HTTPHeader: h,
	})
	if err != nil {
		st := 0
		if resp != nil {
			st = resp.StatusCode
		}
		t.Fatalf("ws %s: %d %v", path, st, err)
	}
	c.SetReadLimit(64 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func readUntilFrame(t *testing.T, ctx context.Context, c *websocket.Conn) {
	t.Helper()
	for {
		_, p, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("no frame before the stream ended: %v", err)
		}
		if len(p) > 0 && p[0] == session.MsgFrame {
			return
		}
	}
}

// readUntilEnded reads until the stream closes and answers MsgEnded's body
// and when the stream closed.
func readUntilEnded(ctx context.Context, c *websocket.Conn) (string, time.Time) {
	var ended string
	for {
		_, p, err := c.Read(ctx)
		if err != nil {
			return ended, time.Now()
		}
		if len(p) > 0 && p[0] == session.MsgEnded {
			ended = string(p[1:])
		}
	}
}

func shareByID(t *testing.T, s *testServer, id string) httpapi.ShareInfo {
	t.Helper()
	st, raw := s.master(t, "GET", "/api/shares", nil)
	if st != 200 {
		t.Fatalf("/api/shares: %d %s", st, raw)
	}
	var all []httpapi.ShareInfo
	_ = json.Unmarshal(raw, &all)
	for _, sh := range all {
		if sh.ID == id {
			return sh
		}
	}
	t.Fatalf("share %s not listed", id)
	return httpapi.ShareInfo{}
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake cloudflared %d still running", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// snapshotFiles reads every regular file under dir, for the leak check:
// cloudflared's log lives only while the share runs.
func snapshotFiles(dir string, into *bytes.Buffer) {
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && info.Size() < 8<<20 {
			if b, err := os.ReadFile(p); err == nil {
				into.WriteString("\n== " + p + "\n")
				into.Write(b)
			}
		}
		return nil
	})
}

func checkNoMaster(t *testing.T, corpus map[string]string) {
	t.Helper()
	for name, s := range corpus {
		if strings.Contains(s, testMaster) {
			t.Errorf("the master token is in %s", name)
		}
	}
}

// checkFakeRecord asserts what cloudflared was started with: the share
// listener as its origin, never the server, and nothing in its environment
// but PATH, HOME and TMPDIR.
func checkFakeRecord(t *testing.T, fake *tunneltest.Fake, s *testServer) tunneltest.Record {
	t.Helper()
	recs, err := fake.Records()
	if err != nil || len(recs) != 1 {
		t.Fatalf("records %v %v, want one attempt", recs, err)
	}
	r := recs[0]
	var origin string
	for i, a := range r.Args {
		if a == "--url" && i+1 < len(r.Args) {
			origin = r.Args[i+1]
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		t.Fatalf("cloudflared --url %q, want the loopback share listener", origin)
	}
	_, serverPort, _ := net.SplitHostPort(s.Addr)
	if u.Port() == serverPort || u.Port() == strconv.Itoa(tunnel.LoupePort) {
		t.Fatalf("cloudflared points at the server (%s)", origin)
	}
	for _, kv := range r.Env {
		k, _, _ := strings.Cut(kv, "=")
		if k != "PATH" && k != "HOME" && k != "TMPDIR" {
			t.Errorf("cloudflared's environment carries %s", k)
		}
	}
	return r
}

// TestShareCLILifecycle is acceptance check 2 over the CLI: frames stream
// through the tunnel, and the deadline, Ctrl-C and `loupe sessions revoke`
// each end the stream with shareEnded inside 2s, leave /api/ui answering
// 401 and stop cloudflared. It is also checks 1 and 4: what cloudflared was
// started with, and no master token in anything the run wrote.
func TestShareCLILifecycle(t *testing.T) {
	for _, mode := range []string{"deadline", "sigint", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			s := startTestServer(t)
			fake := newFake(t, tunneltest.Behavior{})
			tmp := t.TempDir()
			png := filepath.Join(tmp, "qr.png")
			var args []string
			switch mode {
			case "deadline":
				// Flags after the target, as the plan writes it.
				args = []string{"synthetic", "-for", "3s", "-url", s.URL}
			case "sigint":
				// No target: the only one is picked.
				args = []string{"-url", s.URL, "-label", "cli", "-png", png}
			case "revoke":
				args = []string{"-url", s.URL, "-no-agent", "synthetic", "-label", "rev"}
			}
			cli := runShareCLI(t, fake, tmp, args...)
			sharing := cli.waitLine(t, "sharing  ", 30*time.Second)
			link := strings.TrimSpace(strings.TrimPrefix(cli.waitLine(t, "link:", 5*time.Second), "link:"))
			var agentLine string
			if mode != "revoke" {
				agentLine = cli.waitLine(t, "agent:", 5*time.Second)
			}
			cli.waitLine(t, "revoke:", 5*time.Second)
			id := strings.Fields(sharing)[1]
			if !strings.HasPrefix(id, "shr_") || !strings.Contains(sharing, " synthetic ") || !strings.Contains(sharing, " control ") {
				t.Fatalf("sharing line %q", sharing)
			}
			publicURL := link[:strings.Index(link, "/share#")]
			e := newEdge(fake, publicURL)

			var logs bytes.Buffer
			snapshotFiles(tmp, &logs)
			if !strings.Contains(logs.String(), "Registered tunnel connection") {
				t.Fatalf("no cloudflared log under TMPDIR while the share runs")
			}

			cookie := e.redeem(t, link)
			if st, _, raw := e.do(t, "GET", "/api/auth", map[string]string{"Cookie": cookie, "Origin": "https://" + e.host}, ""); st != 200 || !bytes.Contains(raw, []byte(`"share":"`+id+`"`)) {
				t.Fatalf("/api/auth: %d %s", st, raw)
			}
			// The master token, sent through the tunnel any of three ways,
			// never reaches the server.
			for _, hdr := range []map[string]string{
				{"Authorization": "Bearer " + testMaster},
				{"Cookie": "loupe_token=" + testMaster},
			} {
				if st, _, _ := e.do(t, "GET", "/api/ui?target=synthetic", hdr, ""); st != http.StatusUnauthorized {
					t.Errorf("master via %v: %d, want 401", hdr, st)
				}
			}
			if st, _, _ := e.do(t, "GET", "/api/ui?target=synthetic&token="+testMaster, nil, ""); st != http.StatusUnauthorized {
				t.Errorf("master via ?token=: %d, want 401", st)
			}
			var agentToken string
			if agentLine != "" {
				agentToken = strings.Fields(strings.TrimPrefix(agentLine, "agent:"))[1]
				agentToken = strings.TrimPrefix(agentToken, "LOUPE_TOKEN=")
				if !strings.HasPrefix(agentToken, "lsn_") {
					t.Fatalf("agent line %q", agentLine)
				}
				if st, _, raw := e.do(t, "GET", "/api/targets", map[string]string{"Authorization": "Bearer " + agentToken}, ""); st != 200 || !bytes.Contains(raw, []byte(`"synthetic"`)) {
					t.Fatalf("agent /api/targets: %d %s", st, raw)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ws := e.ws(t, ctx, "/ws?target=synthetic", map[string]string{"Cookie": cookie, "Origin": "https://" + e.host})
			readUntilFrame(t, ctx, ws)

			// The cloudflared log again, now that the master token has been
			// sent through the tunnel: it is gone once the run ends.
			logs.Reset()
			snapshotFiles(tmp, &logs)

			var began time.Time
			var revokeOut string
			switch mode {
			case "deadline":
				began = shareByID(t, s, id).NotAfter
			case "sigint":
				began = time.Now()
				_ = cli.cmd.Process.Signal(os.Interrupt)
			case "revoke":
				began = time.Now()
				rv := runShareCLI(t, nil, t.TempDir(), "sessions", "-url", s.URL, "revoke", id)
				if code := rv.wait(t, 10*time.Second); code != 0 {
					t.Fatalf("loupe sessions revoke: %d %s", code, rv.stderr)
				}
				revokeOut = rv.stdout.String() + rv.stderr.String()
			}
			ended, closed := readUntilEnded(ctx, ws)
			if ended != `{"reason":"shareEnded"}` {
				t.Fatalf("MsgEnded %q after %v; share stderr %s", ended, closed.Sub(began), cli.stderr)
			}
			if d := closed.Sub(began); d > 2*time.Second {
				t.Fatalf("stream closed %v after the end, want under 2s", d)
			}
			if code := cli.wait(t, 10*time.Second); code != 0 {
				t.Fatalf("loupe share exited %d\n%s", code, cli.stderr)
			}
			if !strings.Contains(cli.stderr.String(), "share "+id+" ended") {
				t.Errorf("stderr %q", cli.stderr)
			}
			if sh := shareByID(t, s, id); sh.Live {
				t.Fatal("share still live after the CLI exited")
			}
			// /api/ui answers 401 for both of the share's credentials.
			req, _ := http.NewRequest("GET", s.URL+"/api/ui?target=synthetic", nil)
			req.Header.Set("Cookie", cookie)
			req.Header.Set("Origin", s.URL)
			if resp, err := insecureClient().Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("/api/ui with the share's cookie after the end: %v %v", resp, err)
			} else {
				resp.Body.Close()
			}
			if agentToken != "" {
				if st, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+agentToken, nil); st != http.StatusUnauthorized {
					t.Fatalf("/api/ui with the agent token after the end: %d", st)
				}
			}
			if mode == "sigint" {
				if fi, err := os.Stat(png); err != nil || fi.Size() == 0 {
					t.Errorf("-png wrote nothing: %v", err)
				}
			}

			rec := checkFakeRecord(t, fake, s)
			waitGone(t, rec.PID)

			trace, _ := os.ReadFile(s.Trace)
			var fakeFiles bytes.Buffer
			snapshotFiles(fake.Dir, &fakeFiles)
			checkNoMaster(t, map[string]string{
				"share stdout": cli.stdout.String(), "share stderr": cli.stderr.String(),
				"server stdout": s.stdout.String(), "server stderr": s.stderr.String(),
				"trace": string(trace), "fake cloudflared records": fakeFiles.String(),
				"cloudflared log": logs.String(), "revoke output": revokeOut,
				"agent block": agentLine,
			})
		})
	}
}

// startTestShare starts a share in this process against s, through a fake
// cloudflared.
func startTestShare(t *testing.T, s *testServer, opts shareOptions) (*runningShare, *tunneltest.Fake) {
	t.Helper()
	fake := newFake(t, tunneltest.Behavior{})
	opts.Server, opts.Token = s.URL, testMaster
	opts.Tunnel = tunnel.Config{Binary: fake.Binary, HTTPClient: fake.Client(), Dir: t.TempDir()}
	if opts.PollEvery == 0 {
		opts.PollEvery = 200 * time.Millisecond
	}
	rs, err := startShare(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rs.Stop)
	return rs, fake
}

// TestShareScopeRefusals is acceptance check 3: through the listener, and
// with the same scoped token straight to the server, everything outside the
// share is refused. The owner's master token keeps every route meanwhile.
func TestShareScopeRefusals(t *testing.T) {
	s := startTestServer(t)
	rs, fake := startTestShare(t, s, shareOptions{Label: "scope"})
	d := rs.Details
	if d.Target != "synthetic" || d.Perm != "control" || !strings.HasPrefix(d.AgentToken, "lsn_") {
		t.Fatalf("details %+v", d)
	}
	e := newEdge(fake, d.PublicURL)
	agent := map[string]string{"Authorization": "Bearer " + d.AgentToken}

	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/install", ""}, {"GET", "/api/clipboard?target=synthetic", ""},
		{"POST", "/api/clipboard?target=synthetic", `{"text":"x"}`}, {"POST", "/api/pairings", `{}`},
		{"GET", "/api/pairings", ""}, {"POST", "/api/devices/boot?target=synthetic", ""},
		{"GET", "/api/shares", ""}, {"POST", "/api/shares", `{"target":"synthetic"}`}, {"GET", "/api/sessions", ""},
		{"GET", "/wt", ""},
	} {
		if st, _, _ := e.do(t, c.method, c.path, agent, c.body); st != http.StatusNotFound {
			t.Errorf("listener %s %s: %d, want 404", c.method, c.path, st)
		}
	}
	// target=other is the server's own refusal, through the listener.
	for _, p := range []string{"/api/ui?target=other", "/api/screenshot?target=other", "/api/ui?target=synthetic&target=other"} {
		if st, _, raw := e.do(t, "GET", p, agent, ""); st != http.StatusForbidden {
			t.Errorf("listener %s: %d %s, want 403", p, st, raw)
		}
	}
	// A visitor naming another share is still bound to this one.
	if st, _, _ := e.do(t, "GET", "/api/targets", map[string]string{"Authorization": "Bearer " + d.AgentToken, httpapi.HeaderShare: "shr_other"}, ""); st != 200 {
		t.Errorf("own token with a forged %s: %d, want 200", httpapi.HeaderShare, st)
	}
	// Only this share's credentials get through: another share's agent
	// token and an unscoped session are refused at the listener's binding.
	var other httpapi.ShareResponse
	if st, raw := s.master(t, "POST", "/api/shares", httpapi.ShareRequest{Target: "synthetic", Perm: "control", TTLSeconds: 600, Agent: true}); st/100 != 2 || json.Unmarshal(raw, &other) != nil || other.AgentToken == "" {
		t.Fatalf("second share: %d %s", st, raw)
	}
	var code httpapi.PairingResponse
	if st, raw := s.master(t, "POST", "/api/pairings", httpapi.PairingRequest{Label: "unscoped"}); st/100 != 2 || json.Unmarshal(raw, &code) != nil {
		t.Fatalf("pairing code: %d %s", st, raw)
	}
	var unscoped httpapi.PairResponse
	if st, raw := direct(t, s.URL, "POST", "/api/pair", "", httpapi.PairRequest{Code: code.Code, Kind: "bearer"}); st/100 != 2 || json.Unmarshal(raw, &unscoped) != nil || !strings.HasPrefix(unscoped.Token, "lsn_") {
		t.Fatalf("unscoped session: %d %s", st, raw)
	}
	for name, tok := range map[string]string{"another share's agent token": other.AgentToken, "an unscoped session": unscoped.Token} {
		if st, _, _ := e.do(t, "GET", "/api/targets", map[string]string{"Authorization": "Bearer " + tok}, ""); st != http.StatusUnauthorized {
			t.Errorf("listener with %s: %d, want 401", name, st)
		}
		if st, _ := direct(t, s.URL, "GET", "/api/targets", "Bearer "+tok, nil); st != 200 {
			t.Errorf("%s straight to the server: %d, want 200", name, st)
		}
	}
	if st, _ := s.master(t, "DELETE", "/api/shares/"+other.ID, nil); st != 200 {
		t.Errorf("revoking the second share: %d", st)
	}
	// A control share takes input.
	if st, _, raw := e.do(t, "POST", "/api/input?target=synthetic", agent, `{"action":"tap","x":1,"y":1}`); st == http.StatusUnauthorized || st == http.StatusForbidden || st == http.StatusNotFound {
		t.Errorf("control input: %d %s", st, raw)
	}

	// The same scoped token, straight to the server.
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/install"}, {"GET", "/api/clipboard?target=synthetic"}, {"POST", "/api/pairings"},
		{"POST", "/api/devices/boot?target=synthetic"}, {"GET", "/api/ui?target=other"}, {"GET", "/api/shares"},
	} {
		if st, raw := direct(t, s.URL, c.method, c.path, "Bearer "+d.AgentToken, nil); st != http.StatusForbidden {
			t.Errorf("direct %s %s: %d %s, want 403", c.method, c.path, st, raw)
		}
	}
	// The owner keeps everything while the share runs.
	for _, p := range []string{"/api/sessions", "/api/shares", "/api/targets", "/api/pairings"} {
		if st, raw := s.master(t, "GET", p, nil); st != 200 {
			t.Errorf("master %s during a share: %d %s", p, st, raw)
		}
	}

	// The remote agent's setup works: `loupe ui` and `loupe targets` with
	// LOUPE_TOKEN set to the agent token and -url at the listener, which is
	// what the tunnel's public URL reaches.
	t.Setenv("LOUPE_TOKEN", d.AgentToken)
	for _, argv := range [][]string{{"targets", "-server", rs.ln.Origin()}, {"claim", d.Target, "-server", rs.ln.Origin()}, {"release", d.Target, "-server", rs.ln.Origin()}} {
		cmd, rest, ok := resolveCLICommand(argv)
		if !ok {
			t.Fatalf("no CLI command %v", argv)
		}
		var code int
		var out string
		errOut := captureStderr(t, func() { code, out = captureStdout(t, func() int { return runCLI(cmd, rest) }) })
		if code != 0 {
			t.Errorf("loupe %v with the agent token: exit %d, stderr %q", argv, code, errOut)
		}
		if !strings.Contains(out, "synthetic") && argv[0] == "targets" {
			t.Errorf("loupe targets: %q", out)
		}
	}

	// `loupe sessions` shows the share's scope.
	t.Setenv("LOUPE_TOKEN", testMaster)
	c, err := newAdminClient(s.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	_, out := captureStdout(t, func() int { return listSessions(c) })
	if !strings.Contains(out, "SCOPE") || !strings.Contains(out, "control synthetic") {
		t.Errorf("loupe sessions:\n%s", out)
	}
}

func TestShareViewOnlyRefusesInput(t *testing.T) {
	s := startTestServer(t)
	rs, fake := startTestShare(t, s, shareOptions{ViewOnly: true})
	if rs.Details.Perm != "view" {
		t.Fatalf("perm %q", rs.Details.Perm)
	}
	e := newEdge(fake, rs.Details.PublicURL)
	agent := map[string]string{"Authorization": "Bearer " + rs.Details.AgentToken}
	if st, _, raw := e.do(t, "POST", "/api/input?target=synthetic", agent, `{"action":"tap","x":1,"y":1}`); st != http.StatusForbidden {
		t.Errorf("view-only input: %d %s, want 403", st, raw)
	}
	if st, _, _ := e.do(t, "GET", "/api/targets", agent, ""); st != 200 {
		t.Errorf("view-only targets: %d", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws := e.ws(t, ctx, "/ws?target=synthetic", agent)
	readUntilFrame(t, ctx, ws)
	if n := rs.Streams(); n != 1 {
		t.Errorf("streams %d", n)
	}
	began := time.Now()
	rs.Stop()
	ended, closed := readUntilEnded(ctx, ws)
	if ended != `{"reason":"shareEnded"}` || closed.Sub(began) > 2*time.Second {
		t.Fatalf("Stop: ended %q after %v", ended, closed.Sub(began))
	}
	if rs.Reason() != "stopped" {
		t.Fatalf("reason %q", rs.Reason())
	}
}

// A tunnel that never comes up leaves no share minted and nothing running.
func TestShareTunnelFailureMintsNothing(t *testing.T) {
	s := startTestServer(t)
	fake := newFake(t, tunneltest.Behavior{Exit: true})
	_, err := startShare(context.Background(), shareOptions{
		Server: s.URL, Token: testMaster,
		Tunnel: tunnel.Config{Binary: fake.Binary, HTTPClient: fake.Client(), Dir: t.TempDir(), Attempts: 1},
	})
	if err == nil {
		t.Fatal("started without a tunnel")
	}
	if strings.Contains(err.Error(), testMaster) {
		t.Fatal("the error carries the master token")
	}
	st, raw := s.master(t, "GET", "/api/shares", nil)
	var all []httpapi.ShareInfo
	_ = json.Unmarshal(raw, &all)
	if st != 200 || len(all) != 0 {
		t.Fatalf("shares after a failed start: %d %s", st, raw)
	}
}

// stubTargets is a server that lists the given targets and records any
// attempt to mint a share.
func stubTargets(t *testing.T, rows []httpapi.TargetInfo) (*httptest.Server, *int) {
	minted := new(int)
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/targets":
			_ = json.NewEncoder(w).Encode(rows)
		case "/api/shares":
			mu.Lock()
			*minted++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, minted
}

// TestShareCLISelection is acceptance check 5 (the one-target case is
// TestShareCLILifecycle/sigint), plus the -for bounds and a missing
// cloudflared.
func TestShareCLISelection(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the CLI")
	}
	noise := []httpapi.TargetInfo{{ID: "peer/x", Available: true, Server: "peer"}, {ID: "gone", Available: false}}
	two := append([]httpapi.TargetInfo{{ID: "emulator-5554", Available: true}, {ID: "sim:ABC", Available: true}}, noise...)
	for name, rows := range map[string][]httpapi.TargetInfo{"zero": noise, "two": two} {
		t.Run(name, func(t *testing.T) {
			srv, minted := stubTargets(t, rows)
			cli := runShareCLI(t, nil, t.TempDir(), "-url", srv.URL)
			if code := cli.wait(t, 10*time.Second); code != 2 {
				t.Fatalf("exit %d, want 2\n%s", code, cli.stderr)
			}
			errOut := cli.stderr.String()
			if name == "two" {
				for _, want := range []string{"loupe share emulator-5554", "loupe share sim:ABC"} {
					if !strings.Contains(errOut, want) {
						t.Errorf("stderr lacks %q:\n%s", want, errOut)
					}
				}
			} else if !strings.Contains(errOut, "no target to share") {
				t.Errorf("stderr:\n%s", errOut)
			}
			if strings.Contains(errOut, "peer/x") || strings.Contains(errOut, "share gone") {
				t.Errorf("listed a peer or unavailable target:\n%s", errOut)
			}
			if *minted != 0 {
				t.Fatal("minted a share")
			}
		})
	}
	for _, f := range []string{"25h", "500ms", "0.5s"} {
		t.Run("for="+f, func(t *testing.T) {
			srv, minted := stubTargets(t, two)
			t.Cleanup(func() {
				if *minted != 0 {
					t.Error("minted a share")
				}
			})
			cli := runShareCLI(t, nil, t.TempDir(), "-url", srv.URL, "-for", f, "synthetic")
			if code := cli.wait(t, 10*time.Second); code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
		})
	}
	// A typo in the target is refused from the server's own rows before
	// cloudflared runs or a share is minted, with the real ids to pick from.
	t.Run("typo", func(t *testing.T) {
		srv, minted := stubTargets(t, two)
		fake := newFake(t, tunneltest.Behavior{})
		cli := runShareCLI(t, fake, t.TempDir(), "-url", srv.URL, "sim:ABD")
		if code := cli.wait(t, 10*time.Second); code != 2 {
			t.Fatalf("exit %d, want 2\n%s", code, cli.stderr)
		}
		errOut := cli.stderr.String()
		for _, want := range []string{`"sim:ABD"`, "loupe share emulator-5554", "loupe share sim:ABC"} {
			if !strings.Contains(errOut, want) {
				t.Errorf("stderr lacks %q:\n%s", want, errOut)
			}
		}
		if strings.Contains(errOut, "peer/x") || strings.Contains(errOut, "share gone") {
			t.Errorf("listed a peer or unavailable target:\n%s", errOut)
		}
		if recs, _ := fake.Records(); len(recs) != 0 {
			t.Fatalf("cloudflared ran %d times for a typo", len(recs))
		}
		if *minted != 0 {
			t.Fatal("minted a share for a typo")
		}
	})
	// A stopped AVD is not offered, named or not, so nothing starts for it.
	t.Run("stopped avd", func(t *testing.T) {
		srv, minted := stubTargets(t, append([]httpapi.TargetInfo{{ID: "avd:Pixel", Available: true, BootsOnOpen: true}}, noise...))
		fake := newFake(t, tunneltest.Behavior{})
		for _, args := range [][]string{{"-url", srv.URL}, {"-url", srv.URL, "avd:Pixel"}} {
			cli := runShareCLI(t, fake, t.TempDir(), args...)
			if code := cli.wait(t, 10*time.Second); code != 2 {
				t.Fatalf("%v: exit %d, want 2\n%s", args, code, cli.stderr)
			}
			if strings.Contains(cli.stderr.String(), "loupe share avd:Pixel") {
				t.Errorf("offered the stopped AVD:\n%s", cli.stderr)
			}
		}
		if recs, _ := fake.Records(); len(recs) != 0 {
			t.Fatalf("cloudflared ran %d times for a stopped AVD", len(recs))
		}
		if *minted != 0 {
			t.Fatal("minted a share for a stopped AVD")
		}
	})
	t.Run("no cloudflared", func(t *testing.T) {
		srv, minted := stubTargets(t, two)
		cli := runShareCLI(t, nil, t.TempDir(), "-url", srv.URL, "sim:ABC")
		if code := cli.wait(t, 10*time.Second); code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
		if !strings.Contains(cli.stderr.String(), "brew install cloudflared") {
			t.Errorf("stderr:\n%s", cli.stderr)
		}
		if *minted != 0 {
			t.Fatal("minted a share without a tunnel")
		}
	})
	t.Run("stop with none live", func(t *testing.T) {
		s := startTestServer(t)
		cli := runShareCLI(t, nil, t.TempDir(), "stop", "-url", s.URL)
		if code := cli.wait(t, 10*time.Second); code != 0 || !strings.Contains(cli.stdout.String(), "no live shares") {
			t.Fatalf("exit %d: %s %s", code, cli.stdout, cli.stderr)
		}
	})
}

// TestShareStopEndsTheRunningShare: `loupe share stop` with no id revokes
// the only live share, and the foreground share sees it and exits.
func TestShareStopEndsTheRunningShare(t *testing.T) {
	s := startTestServer(t)
	rs, _ := startTestShare(t, s, shareOptions{NoAgent: true})
	if rs.Details.AgentToken != "" {
		t.Fatal("-no-agent minted an agent token")
	}
	cli := runShareCLI(t, nil, t.TempDir(), "stop", "-url", s.URL)
	if code := cli.wait(t, 10*time.Second); code != 0 || !strings.Contains(cli.stdout.String(), rs.Details.ID) {
		t.Fatalf("exit %d: %s %s", code, cli.stdout, cli.stderr)
	}
	select {
	case <-rs.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the running share did not see the revoke")
	}
	if rs.Reason() != "revoked" {
		t.Fatalf("reason %q", rs.Reason())
	}
}
