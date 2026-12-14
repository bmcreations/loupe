package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
	"github.com/coder/websocket"
)

// cliShare is what a running `loupe share` printed.
type cliShare struct {
	id, link, agentToken string
	e                    *edge
}

func readCLIShare(t *testing.T, cli *shareCLI, fake *tunneltest.Fake) cliShare {
	t.Helper()
	sharing := cli.waitLine(t, "sharing  ", 30*time.Second)
	link := strings.TrimSpace(strings.TrimPrefix(cli.waitLine(t, "link:", 5*time.Second), "link:"))
	agentLine := cli.waitLine(t, "agent:", 5*time.Second)
	cli.waitLine(t, "revoke:", 5*time.Second)
	tok := strings.TrimPrefix(strings.Fields(strings.TrimPrefix(agentLine, "agent:"))[1], "LOUPE_TOKEN=")
	if !strings.HasPrefix(tok, "lsn_") {
		t.Fatalf("agent line %q", agentLine)
	}
	return cliShare{id: strings.Fields(sharing)[1], link: link, agentToken: tok,
		e: newEdge(fake, link[:strings.Index(link, "/share#")])}
}

// directWS opens a stream straight to the server, not through the tunnel,
// with the share's agent token: a direct credential.
func directWS(t *testing.T, ctx context.Context, s *testServer, token string) *websocket.Conn {
	t.Helper()
	c, resp, err := websocket.Dial(ctx, "ws://"+s.Addr+"/ws?target=synthetic", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		st := 0
		if resp != nil {
			st = resp.StatusCode
		}
		t.Fatalf("direct ws: %d %v", st, err)
	}
	c.SetReadLimit(64 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

// cookieStatus is /api/ui with the guest's browser session, straight to
// the server.
func cookieStatus(t *testing.T, s *testServer, cookie string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", s.URL+"/api/ui?target=synthetic", nil)
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Origin", s.URL)
	resp, err := insecureClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

type streamEnd struct {
	ended string
	at    time.Time
}

func watchEnd(ctx context.Context, c *websocket.Conn) chan streamEnd {
	ch := make(chan streamEnd, 1)
	go func() {
		ended, at := readUntilEnded(ctx, c)
		ch <- streamEnd{ended, at}
	}()
	return ch
}

// A guest who leaves keeps the share, and the same redeemed browser
// session streams again. Killing `loupe share` outright, so nothing of its
// teardown runs, still ends the share within 2s: the guest's stream, a
// direct stream on the agent token, and both credentials.
func TestShareCLIOwnerLossEndsEverything(t *testing.T) {
	s := startTestServer(t)
	fake := newFake(t, tunneltest.Behavior{})
	tmp := t.TempDir()
	cli := runShareCLI(t, fake, tmp, "-url", s.URL, "synthetic", "-label", "owner-loss")
	sh := readCLIShare(t, cli, fake)
	cookie := sh.e.redeem(t, sh.link)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	browser := map[string]string{"Cookie": cookie, "Origin": "https://" + sh.e.host}

	first := sh.e.ws(t, ctx, "/ws?target=synthetic", browser)
	readUntilFrame(t, ctx, first)
	_ = first.Close(websocket.StatusNormalClosure, "guest left")
	// Longer than a heartbeat, with no guest connected.
	time.Sleep(3 * time.Second)
	if !shareByID(t, s, sh.id).Live {
		t.Fatal("the share ended when its guest left")
	}
	// The synthetic target has no tree, so 501: past auth, which is the point.
	if st := cookieStatus(t, s, cookie); st == http.StatusUnauthorized || st == http.StatusForbidden {
		t.Fatalf("the browser session after its guest left: %d", st)
	}
	// The same session, not a new redeem: the code is spent (redeem checked).
	guest := sh.e.ws(t, ctx, "/ws?target=synthetic", browser)
	readUntilFrame(t, ctx, guest)
	agent := directWS(t, ctx, s, sh.agentToken)
	readUntilFrame(t, ctx, agent)
	guestEnd, agentEnd := watchEnd(ctx, guest), watchEnd(ctx, agent)

	began := time.Now()
	if err := cli.cmd.Process.Kill(); err != nil { // no teardown runs
		t.Fatal(err)
	}
	// The guest's stream runs through the CLI's loopback listener, so it
	// drops with the process; the direct one has only the server to end it.
	for name, ch := range map[string]chan streamEnd{"guest": guestEnd, "direct agent": agentEnd} {
		r := <-ch
		if took := r.at.Sub(began); took > 2*time.Second {
			t.Errorf("%s stream closed %v after the owner died, want 2s", name, took)
		}
		if name == "direct agent" && r.ended != `{"reason":"shareEnded"}` {
			t.Errorf("%s stream ended %q, want shareEnded", name, r.ended)
		}
	}
	if st, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+sh.agentToken, nil); st != http.StatusUnauthorized {
		t.Errorf("agent token after the owner died: %d", st)
	}
	if st := cookieStatus(t, s, cookie); st != http.StatusUnauthorized {
		t.Errorf("browser session after the owner died: %d", st)
	}
	if shareByID(t, s, sh.id).Live {
		t.Error("share live after the owner died")
	}
	if code := cli.wait(t, 5*time.Second); code != -1 && code != 137 {
		t.Logf("killed share exited %d", code)
	}
	trace, _ := os.ReadFile(s.Trace)
	checkNoMaster(t, map[string]string{"share stdout": cli.stdout.String(), "share stderr": cli.stderr.String(),
		"server stdout": s.stdout.String(), "server stderr": s.stderr.String(), "trace": string(trace)})
	if strings.Contains(string(trace), sh.agentToken) {
		t.Error("the trace holds the agent token")
	}
}

// A server restart, abrupt or graceful, ends a running share for good: the
// CLI says so and exits 1 asking for a new share, and the restarted server
// refuses the share's credentials and lists it ended.
func TestShareCLIServerRestartEndsTheShare(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			s := startTestServer(t)
			fake := newFake(t, tunneltest.Behavior{})
			cli := runShareCLI(t, fake, t.TempDir(), "-url", s.URL, "synthetic", "-label", "restart")
			sh := readCLIShare(t, cli, fake)
			cookie := sh.e.redeem(t, sh.link)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			agent := directWS(t, ctx, s, sh.agentToken)
			readUntilFrame(t, ctx, agent)

			s.restart(t, sig)
			if code := cli.wait(t, 20*time.Second); code != 1 {
				t.Fatalf("share exited %d after a restart, want 1\nstderr:\n%s", code, cli.stderr)
			}
			stderr := cli.stderr.String()
			if !strings.Contains(stderr, "share "+sh.id+" ended: ") || !strings.Contains(stderr, "run `loupe share` again") {
				t.Errorf("stderr %q, want the end and how to share again", stderr)
			}
			if st, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+sh.agentToken, nil); st != http.StatusUnauthorized {
				t.Errorf("agent token after the restart: %d", st)
			}
			if st := cookieStatus(t, s, cookie); st != http.StatusUnauthorized {
				t.Errorf("browser session after the restart: %d", st)
			}
			if shareByID(t, s, sh.id).Live {
				t.Error("share live after the restart")
			}
			recs, _ := fake.Records()
			for _, r := range recs {
				waitGone(t, r.PID)
			}
			trace, _ := os.ReadFile(s.Trace)
			checkNoMaster(t, map[string]string{"share stdout": cli.stdout.String(), "share stderr": stderr,
				"server stdout": s.stdout.String(), "server stderr": s.stderr.String(), "trace": string(trace)})
		})
	}
}

// Killing `loupe mcp` outright ends the share it holds, within 2s.
func TestMCPShareToolEndsWhenKilled(t *testing.T) {
	s := startTestServer(t)
	fake := newFake(t, tunneltest.Behavior{})
	m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
	st := startOwnerShare(t, m, map[string]any{"for": "5m"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	agent := directWS(t, ctx, s, st.Agent.Token)
	readUntilFrame(t, ctx, agent)
	end := watchEnd(ctx, agent)
	began := time.Now()
	if err := m.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	r := <-end
	if took := r.at.Sub(began); took > 2*time.Second || r.ended != `{"reason":"shareEnded"}` {
		t.Fatalf("direct stream ended %q %v after loupe mcp died", r.ended, took)
	}
	if code, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+st.Agent.Token, nil); code != http.StatusUnauthorized {
		t.Errorf("agent token after loupe mcp died: %d", code)
	}
	if shareByID(t, s, st.ID).Live {
		t.Error("share live after loupe mcp died")
	}
}

// A stop whose revoke the server holds still ends the share at once, by
// the owner connection, and answers as an error, since it cannot confirm
// the revoke, not as a clean stop.
func TestMCPShareStopReportsAnUnconfirmedRevoke(t *testing.T) {
	s := startTestServer(t)
	proxy, stall, _ := stallingServer(t, s)
	fake := newFake(t, tunneltest.Behavior{})
	m := startMCPChild(t, testMaster, fake, "-url", proxy.URL, "-share")
	st := startOwnerShare(t, m, map[string]any{"for": "5m"})
	stall.Store(2)
	began := time.Now()
	out, isErr := m.call("share", map[string]any{"action": "stop"})
	if !isErr || !strings.Contains(out, "could not confirm share "+st.ID+" was revoked") || !strings.Contains(out, `"running":false`) {
		t.Fatalf("stop answered %v %s", isErr, out)
	}
	if strings.Contains(out, testMaster) || strings.Contains(out, st.Agent.Token) {
		t.Fatal("stop's answer carries a secret")
	}
	if took := time.Since(began); took > shareRevokeWait+shareConfirmWait+3*time.Second {
		t.Errorf("stop took %v", took)
	}
	if shareByID(t, s, st.ID).Live {
		t.Error("share live after stop: the owner connection did not end it")
	}
	if code, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+st.Agent.Token, nil); code != http.StatusUnauthorized {
		t.Errorf("agent token after stop: %d", code)
	}
}

// A server restart ends the share loupe mcp holds: status says so with the
// way back, the tunnel goes, the old token is refused, and the same child
// starts a new share.
func TestMCPShareToolAfterAServerRestart(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			s := startTestServer(t)
			fake := newFake(t, tunneltest.Behavior{})
			m := startMCPChild(t, testMaster, fake, "-url", s.URL, "-share")
			st := startOwnerShare(t, m, map[string]any{"for": "5m"})
			s.restart(t, sig)

			var out string
			deadline := time.Now().Add(15 * time.Second)
			for {
				out, _ = m.call("share", map[string]any{"action": "status"})
				if strings.Contains(out, `"running":false`) || time.Now().After(deadline) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !strings.Contains(out, `"running":false`) || !strings.Contains(out, "run `loupe share` again") {
				t.Fatalf("status after the restart: %s", out)
			}
			if strings.Contains(out, testMaster) || strings.Contains(out, st.Agent.Token) {
				t.Fatal("status carries a secret")
			}
			recs, _ := fake.Records()
			for _, r := range recs {
				waitGone(t, r.PID)
			}
			if code, _ := direct(t, s.URL, "GET", "/api/ui?target=synthetic", "Bearer "+st.Agent.Token, nil); code != http.StatusUnauthorized {
				t.Errorf("old agent token after the restart: %d", code)
			}
			again := startOwnerShare(t, m, map[string]any{"for": "5m"})
			if again.ID == st.ID {
				t.Errorf("the new share reuses %s", st.ID)
			}
			if !shareByID(t, s, again.ID).Live {
				t.Error("the new share is not live")
			}
			if out, isErr := m.call("share", map[string]any{"action": "stop"}); isErr {
				t.Errorf("stop of the new share: %s", out)
			}
			checkNoLiveShares(t, s)
		})
	}
}
