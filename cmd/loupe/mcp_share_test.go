package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/mcpserver"
	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
)

// mcpChild is `loupe mcp` run as a child of the test binary, spoken to over
// its stdin and stdout as an MCP client would.
type mcpChild struct {
	t      *testing.T
	cmd    *exec.Cmd
	in     io.WriteCloser
	stderr *lockedBuffer
	nextID int

	mu      sync.Mutex
	answers map[string]chan json.RawMessage
	done    chan struct{}
	code    int
}

// startMCPChild runs `loupe mcp args...` with token as LOUPE_TOKEN, and with
// the fake cloudflared first on PATH when fake is set, then initializes it.
func startMCPChild(t *testing.T, token string, fake *tunneltest.Fake, args ...string) *mcpChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(append([]string{"mcp"}, args...))
	tmp := t.TempDir()
	m := &mcpChild{t: t, stderr: &lockedBuffer{}, nextID: 1, answers: map[string]chan json.RawMessage{}, done: make(chan struct{})}
	m.cmd = exec.Command(exe)
	env := []string{envHelper + "=share", envArgs + "=" + string(a), "HOME=" + tmp, "TMPDIR=" + tmp, "LOUPE_TOKEN=" + token}
	if fake != nil {
		env = append(env, envFakeDir+"="+fake.Dir, "PATH="+fake.Dir+":/usr/bin:/bin")
	} else {
		env = append(env, "PATH=/usr/bin:/bin")
	}
	m.cmd.Env = env
	m.cmd.Stderr = m.stderr
	m.in, _ = m.cmd.StdinPipe()
	out, _ := m.cmd.StdoutPipe()
	if err := m.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			var msg struct {
				ID json.RawMessage `json:"id"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil || len(msg.ID) == 0 {
				continue
			}
			m.mu.Lock()
			ch := m.answers[string(msg.ID)]
			m.mu.Unlock()
			if ch != nil {
				ch <- append(json.RawMessage(nil), sc.Bytes()...)
			}
		}
	}()
	go func() {
		_ = m.cmd.Wait()
		m.code = m.cmd.ProcessState.ExitCode()
		close(m.done)
	}()
	t.Cleanup(func() {
		_ = m.cmd.Process.Kill()
		<-m.done
	})
	m.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "share-test", "version": "0"}})
	m.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return m
}

func (m *mcpChild) send(line string) {
	m.t.Helper()
	if _, err := io.WriteString(m.in, line+"\n"); err != nil {
		m.t.Fatalf("writing to loupe mcp: %v; stderr %s", err, m.stderr)
	}
}

// rpc sends one request and answers its whole response line.
func (m *mcpChild) rpc(method string, params any) json.RawMessage {
	m.t.Helper()
	return m.await(method, m.request(method, params))
}

// request sends one request without waiting; await reads its answer, so
// calls can overlap.
func (m *mcpChild) request(method string, params any) chan json.RawMessage {
	m.t.Helper()
	m.mu.Lock()
	id := m.nextID
	m.nextID++
	ch := make(chan json.RawMessage, 1)
	m.answers[fmt.Sprint(id)] = ch
	m.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	m.send(string(b))
	return ch
}

func (m *mcpChild) await(method string, ch chan json.RawMessage) json.RawMessage {
	m.t.Helper()
	select {
	case line := <-ch:
		return line
	case <-m.done:
		m.t.Fatalf("loupe mcp exited %d before answering %s; stderr %s", m.code, method, m.stderr)
	case <-time.After(30 * time.Second):
		m.t.Fatalf("no answer to %s; stderr %s", method, m.stderr)
	}
	return nil
}

func (m *mcpChild) tools() []string {
	m.t.Helper()
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	line := m.rpc("tools/list", map[string]any{})
	if err := json.Unmarshal(line, &resp); err != nil {
		m.t.Fatalf("tools/list: %s", line)
	}
	var names []string
	for _, tl := range resp.Result.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

// call runs a tool and answers its text and whether it was an error. A
// protocol error (an unknown tool) counts as an error too.
func (m *mcpChild) call(name string, args map[string]any) (string, bool) {
	m.t.Helper()
	return m.toolResult(name, m.rpc("tools/call", map[string]any{"name": name, "arguments": args}))
}

// startCall sends a tools/call without waiting for it; pass the channel to
// toolResult(name, m.await(...)) for the answer.
func (m *mcpChild) startCall(name string, args map[string]any) chan json.RawMessage {
	m.t.Helper()
	return m.request("tools/call", map[string]any{"name": name, "arguments": args})
}

func (m *mcpChild) toolResult(name string, line json.RawMessage) (string, bool) {
	m.t.Helper()
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		m.t.Fatalf("tools/call %s: %s", name, line)
	}
	if resp.Error != nil {
		return resp.Error.Message, true
	}
	var b strings.Builder
	for _, c := range resp.Result.Content {
		b.WriteString(c.Text)
	}
	return b.String(), resp.Result.IsError
}

// wait answers the exit code once the child exits by itself.
func (m *mcpChild) wait(d time.Duration) int {
	m.t.Helper()
	select {
	case <-m.done:
		return m.code
	case <-time.After(d):
		m.t.Fatalf("loupe mcp still running after %v; stderr %s", d, m.stderr)
		return -1
	}
}

// recordingProxy forwards to origin and keeps every request path, so a test
// can say what a client asked for.
func recordingProxy(t *testing.T, origin string) (*httptest.Server, func() []string) {
	t.Helper()
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// TestShareRemoteMCP is the remote agent's side over the printed setup:
// `loupe mcp -url <public URL>` with LOUPE_TOKEN, here against the share
// listener the tunnel would reach. The tool list is exactly the share's,
// every listed tool works with no target named (with and without -target),
// nothing polls /api/flags, and no output carries a token.
func TestShareRemoteMCP(t *testing.T) {
	s := startTestServer(t)
	for _, tc := range []struct {
		name     string
		viewOnly bool
		target   bool
	}{{"control", false, false}, {"control-target", false, true}, {"view", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			rs, _ := startTestShare(t, s, shareOptions{ViewOnly: tc.viewOnly})
			proxy, seen := recordingProxy(t, rs.ln.Origin())
			args := []string{"-url", proxy.URL}
			if tc.target {
				args = append(args, "-target", rs.Details.Target)
			}
			m := startMCPChild(t, rs.Details.AgentToken, nil, args...)

			perm := "control"
			if tc.viewOnly {
				perm = "view"
			}
			if got, want := m.tools(), mcpserver.ScopedToolNames(perm); !slices.Equal(got, want) {
				t.Fatalf("tools/list = %v, want %v", got, want)
			}
			calls := []struct {
				name string
				args map[string]any
			}{
				{"targets", map[string]any{}},
				{"ui", map[string]any{"interactive": true}},
				{"screenshot", map[string]any{}},
			}
			if !tc.viewOnly {
				calls = append(calls, []struct {
					name string
					args map[string]any
				}{
					{"claim", map[string]any{}},
					{"point", map[string]any{"x": 10, "y": 10}},
					{"tap", map[string]any{"x": 10, "y": 10}},
					{"long_press", map[string]any{"x": 10, "y": 10, "ms": 50}},
					{"swipe", map[string]any{"x": 10, "y": 10, "x2": 20, "y2": 40, "ms": 50}},
					{"key", map[string]any{"keycode": 4}},
					{"button", map[string]any{"button": "back"}},
					{"type_text", map[string]any{"text": "hi"}},
					{"scroll", map[string]any{"direction": "down", "max": 1}},
					{"sequence", map[string]any{"steps": []any{map[string]any{"action": "tap", "x": 5, "y": 5}}}},
					{"release", map[string]any{}},
				}...)
			}
			// The synthetic target has no screen or input, so a call that
			// reaches it answers 501; a share refusal would be 401, 403 or
			// the listener's 404.
			for _, c := range calls {
				if out, isErr := m.call(c.name, c.args); isErr && !strings.HasPrefix(out, "501: ") {
					t.Errorf("%s through the share: %s", c.name, out)
				}
			}
			// Outside the share: unknown on this server.
			if out, isErr := m.call("launch", map[string]any{"pkg": "x"}); !isErr {
				t.Errorf("launch answered: %s", out)
			}
			time.Sleep(300 * time.Millisecond)
			for _, req := range seen() {
				if strings.Contains(req, "/api/flags") {
					t.Errorf("the scoped client asked for %s", req)
				}
			}
			_ = m.in.Close()
			if code := m.wait(10 * time.Second); code != 0 {
				t.Errorf("loupe mcp exited %d; stderr %s", code, m.stderr)
			}
			log := m.stderr.String()
			checkNoMaster(t, map[string]string{"loupe mcp stderr": log})
			if strings.Contains(log, rs.Details.AgentToken) {
				t.Error("loupe mcp printed the agent token")
			}
		})
	}
}

// A share's token that stops working (revoked here) makes loupe mcp exit
// with a reason rather than serve a tool list the server refuses.
func TestShareRemoteMCPRevokedToken(t *testing.T) {
	s := startTestServer(t)
	rs, _ := startTestShare(t, s, shareOptions{})
	tok := rs.Details.AgentToken
	rs.Stop()
	exe, _ := os.Executable()
	a, _ := json.Marshal([]string{"mcp", "-url", s.URL})
	cmd := exec.Command(exe)
	tmp := t.TempDir()
	cmd.Env = []string{envHelper + "=share", envArgs + "=" + string(a), "HOME=" + tmp, "TMPDIR=" + tmp, "PATH=/usr/bin:/bin", "LOUPE_TOKEN=" + tok}
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	cmd.Stdin = strings.NewReader("")
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("exit %v, want 1; stderr %s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "did not accept the token") || strings.Contains(stderr.String(), tok) {
		t.Fatalf("stderr %q", stderr.String())
	}
}

type mcpShareStart struct {
	ID        string    `json:"id"`
	Target    string    `json:"target"`
	Perm      string    `json:"perm"`
	NotAfter  time.Time `json:"notAfter"`
	Link      string    `json:"link"`
	PublicURL string    `json:"publicUrl"`
	Agent     *struct {
		Token string `json:"token"`
		Setup string `json:"setup"`
	} `json:"agent"`
}

func startOwnerShare(t *testing.T, m *mcpChild, args map[string]any) mcpShareStart {
	t.Helper()
	args["action"] = "start"
	out, isErr := m.call("share", args)
	if isErr {
		t.Fatalf("share start: %s; stderr %s", out, m.stderr)
	}
	var st mcpShareStart
	if err := json.Unmarshal([]byte(out), &st); err != nil || !strings.HasPrefix(st.ID, "shr_") {
		t.Fatalf("share start answered %s", out)
	}
	return st
}

// TestMCPShareToolOptIn: the owner's loupe mcp has no share tool unless
// -share is passed.
func TestMCPShareToolOptIn(t *testing.T) {
	s := startTestServer(t)
	m := startMCPChild(t, testMaster, nil, "-url", s.URL)
	names := m.tools()
	if slices.Contains(names, "share") {
		t.Fatal("share listed without -share")
	}
	if !slices.Contains(names, "launch") || !slices.Contains(names, "flags") {
		t.Fatalf("the owner's tool list lost tools: %v", names)
	}
	if out, isErr := m.call("share", map[string]any{"action": "status"}); !isErr {
		t.Fatalf("share answered without -share: %s", out)
	}
}

// TestMCPShareTool is the owner's share tool end to end, against the
// isolated server and the fake cloudflared: defaults, one share at a time,
// status without secrets, stop, and every way the process can end taking
// the share and cloudflared with it.
func TestMCPShareTool(t *testing.T) {
	s := startTestServer(t)
	fake := newFake(t, tunneltest.Behavior{})
	m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
	if !slices.Contains(m.tools(), "share") {
		t.Fatal("no share tool with -share")
	}
	if out, isErr := m.call("share", map[string]any{"action": "status"}); isErr || !strings.Contains(out, `"running":false`) {
		t.Fatalf("status before start: %s", out)
	}
	for _, bad := range []map[string]any{
		{"action": "start", "for": "25h"},
		{"action": "start", "for": "soon"},
		{"action": "start", "target": "not-a-device"},
		{"action": "pause"},
	} {
		if out, isErr := m.call("share", bad); !isErr {
			t.Errorf("share %v answered %s", bad, out)
		}
	}

	// Defaults: the one target, control, 1h, an agent token.
	start := time.Now()
	st := startOwnerShare(t, m, map[string]any{})
	if st.Target != "synthetic" || st.Perm != "control" || st.Agent == nil || !strings.HasPrefix(st.Agent.Token, "lsn_") ||
		!strings.Contains(st.Link, "/share#code=") || !strings.Contains(st.Agent.Setup, "loupe mcp -url "+st.PublicURL+" -target synthetic") {
		t.Fatalf("defaults: %+v", st)
	}
	if d := st.NotAfter.Sub(start); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("default deadline %v from now, want 1h", d)
	}
	if out, isErr := m.call("share", map[string]any{"action": "start"}); !isErr || !strings.Contains(out, st.ID) {
		t.Errorf("second start: %s", out)
	}
	out, isErr := m.call("share", map[string]any{"action": "status"})
	if isErr || !strings.Contains(out, `"running":true`) || !strings.Contains(out, st.ID) {
		t.Fatalf("status: %s", out)
	}
	code := st.Link[strings.Index(st.Link, "#code=")+len("#code="):]
	if strings.Contains(out, st.Agent.Token) || strings.Contains(out, code) || strings.Contains(out, "/share#") {
		t.Errorf("status repeats a secret: %s", out)
	}
	if !shareByID(t, s, st.ID).Live {
		t.Fatal("share not live on the server")
	}
	out, isErr = m.call("share", map[string]any{"action": "stop"})
	if isErr || !strings.Contains(out, `"running":false`) || !strings.Contains(out, `"ended":"stopped"`) {
		t.Fatalf("stop: %s", out)
	}
	if shareByID(t, s, st.ID).Live {
		t.Fatal("share live after stop")
	}
	// A named target that is not running is refused by the server after
	// the tunnel is up, so that attempt left a record too.
	recs, _ := fake.Records()
	for _, r := range recs {
		waitGone(t, r.PID)
	}

	// View-only covers the agent too, and no_agent mints none.
	view := startOwnerShare(t, m, map[string]any{"view_only": true, "no_agent": true, "for": "10m", "label": "mcp"})
	if view.Perm != "view" || view.Agent != nil {
		t.Fatalf("view-only, no agent: %+v", view)
	}
	if d := time.Until(view.NotAfter); d < 9*time.Minute || d > 11*time.Minute {
		t.Errorf("for 10m: deadline %v away", d)
	}
	agentView := startOwnerShareAfterStop(t, m, map[string]any{"view_only": true})
	st2, raw := direct(t, s.URL, "POST", "/api/input?target=synthetic", "Bearer "+agentView.Agent.Token, map[string]any{"action": "tap", "x": 1, "y": 1})
	if st2 != http.StatusForbidden {
		t.Errorf("view-only agent token posted input: %d %s", st2, raw)
	}

	// Stdin closing ends loupe mcp, and the share with it.
	_ = m.in.Close()
	if c := m.wait(15 * time.Second); c != 0 {
		t.Errorf("exit %d after stdin EOF; stderr %s", c, m.stderr)
	}
	if shareByID(t, s, agentView.ID).Live {
		t.Error("share live after loupe mcp exited")
	}
	recs, _ = fake.Records()
	for _, r := range recs {
		waitGone(t, r.PID)
	}
	log := m.stderr.String()
	checkNoMaster(t, map[string]string{"loupe mcp stderr": log})
	for _, tok := range []string{st.Agent.Token, agentView.Agent.Token, code} {
		if strings.Contains(log, tok) {
			t.Error("loupe mcp's stderr carries a share secret")
		}
	}
}

// startOwnerShareAfterStop stops the running share, then starts another.
func startOwnerShareAfterStop(t *testing.T, m *mcpChild, args map[string]any) mcpShareStart {
	t.Helper()
	if out, isErr := m.call("share", map[string]any{"action": "stop"}); isErr {
		t.Fatalf("stop: %s", out)
	}
	return startOwnerShare(t, m, args)
}

// A signal ends loupe mcp the way a closing terminal does, and the share
// goes with it.
func TestMCPShareToolEndsOnSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			s := startTestServer(t)
			fake := newFake(t, tunneltest.Behavior{})
			m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
			st := startOwnerShare(t, m, map[string]any{"for": "5m"})
			if err := m.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			m.wait(15 * time.Second)
			if shareByID(t, s, st.ID).Live {
				t.Errorf("share live after %v", sig)
			}
			recs, _ := fake.Records()
			for _, r := range recs {
				waitGone(t, r.PID)
			}
		})
	}
}

// Stdin closing while a start is still bringing the tunnel up aborts it:
// loupe mcp exits, cloudflared goes, and no share is left live.
func TestMCPShareToolExitDuringStart(t *testing.T) {
	s := startTestServer(t)
	// The fake prints a URL but never registers, so the start hangs.
	fake := newFake(t, tunneltest.Behavior{NoRegister: true})
	m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
	m.send(`{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"share","arguments":{"action":"start"}}}`)
	deadline := time.Now().Add(15 * time.Second)
	var recs []tunneltest.Record
	for len(recs) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("cloudflared never started; stderr %s", m.stderr)
		}
		time.Sleep(50 * time.Millisecond)
		recs, _ = fake.Records()
	}
	_ = m.in.Close()
	if c := m.wait(15 * time.Second); c != 0 {
		t.Errorf("exit %d; stderr %s", c, m.stderr)
	}
	recs, _ = fake.Records()
	for _, r := range recs {
		waitGone(t, r.PID)
	}
	st, raw := s.master(t, "GET", "/api/shares", nil)
	var all []httpapi.ShareInfo
	if st != 200 || json.Unmarshal(raw, &all) != nil {
		t.Fatalf("/api/shares: %d %s", st, raw)
	}
	for _, sh := range all {
		if sh.Live {
			t.Errorf("share %s live after loupe mcp exited", sh.ID)
		}
	}
}

// stop while a start is still bringing the tunnel up cancels that start and
// answers only once it has given up: the start errors without a link, and
// no share is left live or published after stop said it stopped.
func TestMCPShareToolStopDuringStart(t *testing.T) {
	s := startTestServer(t)
	// The fake prints a URL but never registers, so the start hangs until
	// it is cancelled.
	fake := newFake(t, tunneltest.Behavior{NoRegister: true})
	m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
	start := m.startCall("share", map[string]any{"action": "start"})
	deadline := time.Now().Add(15 * time.Second)
	for recs, _ := fake.Records(); len(recs) == 0; recs, _ = fake.Records() {
		if time.Now().After(deadline) {
			t.Fatalf("cloudflared never started; stderr %s", m.stderr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop := m.startCall("share", map[string]any{"action": "stop"})
	stopText, stopErr := m.toolResult("stop", m.await("stop", stop))
	// stop waits for the start, so the start's answer is already sent.
	select {
	case line := <-start:
		text, isErr := m.toolResult("start", line)
		if !isErr || !strings.Contains(text, "stopped while it was starting") {
			t.Errorf("start during stop: error %v, %s", isErr, text)
		}
		if strings.Contains(text, "/share#code=") || strings.Contains(text, "lsn_") {
			t.Error("cancelled start showed a link or token")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop answered before the pending start did")
	}
	var st mcpShareStatus
	if stopErr || json.Unmarshal([]byte(stopText), &st) != nil || st.Running || st.Ended != "stopped" {
		t.Fatalf("stop: error %v, %s", stopErr, stopText)
	}
	recs, _ := fake.Records()
	for _, r := range recs {
		waitGone(t, r.PID)
	}
	statusText, _ := m.call("share", map[string]any{"action": "status"})
	if json.Unmarshal([]byte(statusText), &st) != nil || st.Running {
		t.Errorf("status after stop: %s", statusText)
	}
	checkNoLiveShares(t, s)
}

// checkNoLiveShares fails the test for any share the server still serves.
func checkNoLiveShares(t *testing.T, s *testServer) {
	t.Helper()
	st, raw := s.master(t, "GET", "/api/shares", nil)
	var all []httpapi.ShareInfo
	if st != 200 || json.Unmarshal(raw, &all) != nil {
		t.Fatalf("/api/shares: %d %s", st, raw)
	}
	for _, sh := range all {
		if sh.Live {
			t.Errorf("share %s live after stop", sh.ID)
		}
	}
}

// A scoped token cannot start a share even with -share.
func TestMCPShareToolNotForScopedTokens(t *testing.T) {
	s := startTestServer(t)
	rs, _ := startTestShare(t, s, shareOptions{})
	m := startMCPChild(t, rs.Details.AgentToken, nil, "-url", rs.ln.Origin(), "-share")
	if slices.Contains(m.tools(), "share") {
		t.Fatal("share listed for a share's token")
	}
	if !strings.Contains(m.stderr.String(), "-share is ignored") {
		t.Errorf("stderr %q", m.stderr.String())
	}
}
