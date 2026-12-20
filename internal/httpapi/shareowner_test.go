package httpapi

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// shareFixtureAt is newShareFixture on a sessions file of the test's
// choosing, so a second server can start on it as a restart would.
func shareFixtureAt(t *testing.T, path string, touches *atomic.Int32) *shareFixture {
	t.Helper()
	if touches == nil {
		touches = &atomic.Int32{}
	}
	m := NewManager(target.Options{})
	m.Register(&shareTarget{id: "dev", touches: touches})
	tw, err := trace.Open(filepath.Join(t.TempDir(), "trace.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })
	s := &Server{mgr: m, token: "secret", claims: newClaimBook(nil), trace: tw}
	if err := s.SetSessionsPath(path); err != nil {
		t.Fatal(err)
	}
	return &shareFixture{s: s, h: s.Handler(), touches: touches}
}

// heldShare is an owner connection open on a test server.
type heldShare struct {
	ShareResponse
	lines *bufio.Scanner
	close func()
}

// fastBeat shortens the owner connection's heartbeat for one test.
func fastBeat(t *testing.T) {
	t.Helper()
	old := shareHoldBeat
	shareHoldBeat = 50 * time.Millisecond
	t.Cleanup(func() { shareHoldBeat = old })
}

// hold opens a held share on a real listener, so closing the connection is
// a real disconnect.
func hold(t *testing.T, ts *httptest.Server, body string) heldShare {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/shares", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", master)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		resp.Body.Close()
		t.Fatalf("held POST = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	h := heldShare{lines: bufio.NewScanner(resp.Body)}
	h.close = func() { resp.Body.Close(); tr.CloseIdleConnections() }
	t.Cleanup(h.close)
	if !h.lines.Scan() {
		t.Fatalf("no first line: %v", h.lines.Err())
	}
	if err := json.Unmarshal(h.lines.Bytes(), &h.ShareResponse); err != nil || h.ID == "" {
		t.Fatalf("first line %q: %v", h.lines.Bytes(), err)
	}
	return h
}

// next reads the owner connection's next line, or reports its end.
func (h heldShare) next(t *testing.T) (ShareHoldEvent, bool) {
	t.Helper()
	got := make(chan ShareHoldEvent, 1)
	ok := make(chan bool, 1)
	go func() {
		if !h.lines.Scan() {
			ok <- false
			return
		}
		var ev ShareHoldEvent
		if err := json.Unmarshal(h.lines.Bytes(), &ev); err != nil {
			t.Errorf("line %q: %v", h.lines.Bytes(), err)
		}
		got <- ev
		ok <- true
	}()
	select {
	case more := <-ok:
		if !more {
			return ShareHoldEvent{}, false
		}
		return <-got, true
	case <-time.After(5 * time.Second):
		t.Fatal("no line from the owner connection in 5s")
		return ShareHoldEvent{}, false
	}
}

// redeemBrowser redeems a share's browser code through its edge, as the
// guest's browser does, and returns the session cookie.
func redeemBrowser(t *testing.T, f *shareFixture, sh ShareResponse) *http.Cookie {
	t.Helper()
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/pair", header: map[string]string{HeaderShare: sh.ID},
		body: `{"code":"` + sh.Code + `","kind":"browser"}`})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("redeem: %d %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

// asGuest is a request with the guest's cookie through the share's edge.
func asGuest(f *shareFixture, sh ShareResponse, cookie *http.Cookie) int {
	return pdo(f.h, call{method: http.MethodGet, path: "/api/targets", header: map[string]string{HeaderShare: sh.ID}, cookie: cookie}).Code
}

func asAgent(f *shareFixture, token string) int {
	return pdo(f.h, call{method: http.MethodGet, path: "/api/targets", auth: "Bearer " + token}).Code
}

// viewer runs a stream for cred on dev until the share ends it or the
// guest leaves (closing conn).
func viewer(t *testing.T, f *shareFixture, cred credential) (conn *leavingConn, done chan struct{}) {
	t.Helper()
	sess, err := f.s.mgr.Acquire(t.Context(), "dev")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.End("test") })
	conn = &leavingConn{recordingConn{fakeConn: fakeConn{name: "guest"}, closed: make(chan struct{})}}
	done = make(chan struct{})
	go func() {
		f.s.serveViewerFor(cred, "dev", sess, conn, session.ViewerOptions{Local: true, Acks: true})
		close(done)
	}()
	return conn, done
}

// leavingConn is a guest's connection: once closed, as when the guest
// leaves, every send fails, as a real transport's would.
type leavingConn struct{ recordingConn }

func (c *leavingConn) gone() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *leavingConn) SendFrame(m session.OutMsg, deadline time.Time) error {
	if c.gone() {
		return io.EOF
	}
	return nil
}

func (c *leavingConn) SendControl(b []byte) error {
	if c.gone() {
		return io.EOF
	}
	return c.recordingConn.SendControl(b)
}

func (c *leavingConn) Keepalive() error {
	if c.gone() {
		return io.EOF
	}
	return nil
}

func within(t *testing.T, done chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s still running after %v", what, d)
	}
}

// A guest who disconnects keeps the share: the same redeemed browser
// session reconnects and streams again. The owner's connection closing
// then ends everything at once: the stream, the browser session and the
// agent token.
func TestAHeldShareLivesExactlyAsLongAsItsOwnersConnection(t *testing.T) {
	fastBeat(t)
	f := newShareFixture(t)
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close) // after the owner connections close
	sh := hold(t, ts, `{"target":"dev","agent":true,"hold":true}`)
	cookie := redeemBrowser(t, f, sh.ShareResponse)
	guest := scopedCred(t, f, cookie.Value)

	conn, done := viewer(t, f, guest)
	waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })
	_ = conn.Close() // the guest leaves
	within(t, done, 3*time.Second, "the guest's viewer")
	// Several beats pass with no guest.
	for range 4 {
		if ev, ok := sh.next(t); !ok || ev.Event != holdAlive {
			t.Fatalf("owner connection after the guest left: %+v %v", ev, ok)
		}
	}
	if code := asGuest(f, sh.ShareResponse, cookie); code != http.StatusOK {
		t.Fatalf("the same browser session after its guest left: %d", code)
	}
	again := scopedCred(t, f, cookie.Value)
	if again.session.ID != guest.session.ID {
		t.Fatalf("reconnected as %s, want the redeemed session %s", again.session.ID, guest.session.ID)
	}
	_, done = viewer(t, f, again)
	waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })

	began := time.Now()
	sh.close() // the owner's connection drops
	within(t, done, 2*time.Second, "the reconnected viewer")
	waitShare(t, func() bool { return asAgent(f, sh.AgentToken) == http.StatusUnauthorized })
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the share ended %v after its owner left, want 2s", took)
	}
	if code := asGuest(f, sh.ShareResponse, cookie); code != http.StatusUnauthorized {
		t.Fatalf("the browser session after the owner left: %d", code)
	}
	row, _ := f.s.pairing.Get(sh.ID)
	if row.RevokedAt == nil {
		t.Fatal("the share is not revoked")
	}
}

// A DELETE or the deadline, while held, sends the owner an ended line and
// closes the connection.
func TestAHeldShareTellsItsOwnerHowItEnded(t *testing.T) {
	fastBeat(t)
	for _, via := range []string{"revoke", "deadline"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			ts := httptest.NewServer(f.h)
			t.Cleanup(ts.Close) // after the owner connections close
			body := `{"target":"dev","agent":true,"hold":true}`
			if via == "deadline" {
				body = `{"target":"dev","agent":true,"hold":true,"ttlSeconds":1}`
			}
			sh := hold(t, ts, body)
			if via == "revoke" {
				if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
					t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
				}
			}
			for {
				ev, ok := sh.next(t)
				if !ok {
					t.Fatal("connection closed with no ended line")
				}
				if ev.Event == holdEnded {
					if ev.Why != via {
						t.Fatalf("ended why = %q, want %q", ev.Why, via)
					}
					break
				}
			}
			if _, ok := sh.next(t); ok {
				t.Fatal("a line after ended")
			}
			if asAgent(f, sh.AgentToken) != http.StatusUnauthorized {
				t.Fatal("agent token still works")
			}
		})
	}
}

// The heartbeat can see a share past its deadline before the deadline
// timer tells the owner connection. It still says "deadline". Disarming
// the timer makes the heartbeat the only one that can see the end.
func TestAHeldShareSeenPastItsDeadlineByTheHeartbeatSaysDeadline(t *testing.T) {
	fastBeat(t)
	f := newShareFixture(t)
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close) // after the owner connections close
	sh := hold(t, ts, `{"target":"dev","agent":true,"hold":true,"ttlSeconds":1}`)
	f.s.shares.disarm(sh.ID)
	for {
		ev, ok := sh.next(t)
		if !ok {
			t.Fatal("connection closed with no ended line")
		}
		if ev.Event == holdEnded {
			if ev.Why != "deadline" {
				t.Fatalf("ended why = %q, want %q", ev.Why, "deadline")
			}
			break
		}
	}
	if _, ok := sh.next(t); ok {
		t.Fatal("a line after ended")
	}
}

// The deadline timer and a revoke both tell the owner connection, and the
// first notice wins. The owner still hears the cause the row's revoke stamp
// gives: a revoke stamped before the deadline is "revoke" even when the
// timer's notice comes first, and one stamped at the deadline or after it is
// "deadline". The test sends the notice itself and finishes well inside the
// default heartbeat interval, and the store's clock stands in for waiting out
// the deadline.
func TestAHeldShareNoticeTakesItsCauseFromTheRevokeStamp(t *testing.T) {
	for _, c := range []struct {
		name         string
		atDeadline   bool
		notice, want string
	}{
		{"revoked early, the timer's notice first", false, "deadline", "revoke"},
		{"revoked at the deadline, the revoke's notice first", true, "revoke", "deadline"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newShareFixture(t)
			ts := httptest.NewServer(f.h)
			t.Cleanup(ts.Close) // after the owner connections close
			sh := hold(t, ts, `{"target":"dev","agent":true,"hold":true}`)
			if c.atDeadline {
				row, _ := f.s.pairing.Get(sh.ID)
				deadline := row.ExpiresAt
				if row.Scope.NotAfter.Before(deadline) {
					deadline = row.Scope.NotAfter
				}
				f.s.pairing.SetClock(func() time.Time { return deadline })
			}
			if revoked, ok, err := f.s.pairing.RevokeNow(sh.ID); !ok || err != nil || !containsID(revoked, sh.ID) {
				t.Fatalf("revoke stamp: %v %v %v", revoked, ok, err)
			}
			f.s.endShare(sh.ID, c.notice)
			for {
				ev, ok := sh.next(t)
				if !ok {
					t.Fatal("connection closed with no ended line")
				}
				if ev.Event == holdEnded {
					if ev.Why != c.want {
						t.Fatalf("ended why = %q, want %q", ev.Why, c.want)
					}
					break
				}
			}
			if _, ok := sh.next(t); ok {
				t.Fatal("a line after ended")
			}
		})
	}
}

// The cause the heartbeat reports comes from the row, not from when the
// heartbeat looked.
func TestAHeldShareEndCauseComesFromTheRow(t *testing.T) {
	deadline := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	before, after := deadline.Add(-time.Minute), deadline.Add(time.Minute)
	share := func(revokedAt *time.Time) pairing.Session {
		return pairing.Session{ExpiresAt: deadline, RevokedAt: revokedAt,
			Scope: &pairing.Scope{NotAfter: deadline}}
	}
	early, at := deadline.Add(-30*time.Second), deadline
	cases := []struct {
		name string
		row  pairing.Session
		ok   bool
		now  time.Time
		want string
	}{
		{"revoked, seen before the deadline", share(&early), true, before, "revoke"},
		{"revoked early, seen after the deadline", share(&early), true, after, "revoke"},
		{"revoked after the deadline", share(&after), true, after, "deadline"},
		{"revoked at the deadline, seen before it", share(&at), true, before, "deadline"},
		{"past the deadline", share(nil), true, after, "deadline"},
		{"past the scope's deadline before ExpiresAt", pairing.Session{
			ExpiresAt: after.Add(time.Hour), Scope: &pairing.Scope{NotAfter: deadline}}, true, after, "deadline"},
		{"revoked after the scope's deadline before ExpiresAt", pairing.Session{
			ExpiresAt: after.Add(time.Hour), RevokedAt: &after, Scope: &pairing.Scope{NotAfter: deadline}}, true, after, "deadline"},
		{"row gone before the deadline", pairing.Session{}, false, before, "revoke"},
		{"row gone after the deadline", pairing.Session{}, false, after, "deadline"},
	}
	for _, c := range cases {
		if got := heldEndCause(c.row, c.ok, deadline, c.now); got != c.want {
			t.Errorf("%s: cause = %q, want %q", c.name, got, c.want)
		}
	}

	notices := []struct {
		name, notice string
		row          pairing.Session
		ok           bool
		want         string
	}{
		{"timer first after an early revoke", "deadline", share(&early), true, "revoke"},
		{"revoke first, stamped at the deadline", "revoke", share(&at), true, "deadline"},
		{"revoke first, stamped after the deadline", "revoke", share(&after), true, "deadline"},
		{"revoke, stamped early", "revoke", share(&early), true, "revoke"},
		{"timer, not revoked", "deadline", share(nil), true, "deadline"},
		{"timer, row gone", "deadline", pairing.Session{}, false, "deadline"},
		{"revoke, row gone", "revoke", pairing.Session{}, false, "revoke"},
		{"another cause stands", "owner", share(&early), true, "owner"},
	}
	for _, c := range notices {
		if got := noticedEndCause(c.notice, c.row, c.ok); got != c.want {
			t.Errorf("notice %s: cause = %q, want %q", c.name, got, c.want)
		}
	}
}

// A restart cannot carry an owner connection over, so it revokes every
// held share and its credentials; a share made without hold keeps living
// to its deadline, as before.
func TestARestartEndsHeldSharesOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	f := shareFixtureAt(t, path, nil)
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close) // after the owner connections close
	held := hold(t, ts, `{"target":"dev","agent":true,"hold":true}`)
	cookie := redeemBrowser(t, f, held.ShareResponse)
	plain := f.create(t, `{"target":"dev","agent":true}`)

	// The process dies with the connection still open: nothing ran on the
	// way out. The next start reads the same sessions file.
	f2 := shareFixtureAt(t, path, f.touches)
	if code := asAgent(f2, held.AgentToken); code != http.StatusUnauthorized {
		t.Fatalf("held share's agent token after a restart: %d", code)
	}
	if code := asGuest(f2, held.ShareResponse, cookie); code != http.StatusUnauthorized {
		t.Fatalf("held share's browser session after a restart: %d", code)
	}
	if code := asAgent(f2, plain.AgentToken); code != http.StatusOK {
		t.Fatalf("unheld share's agent token after a restart: %d", code)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), held.AgentToken) || strings.Contains(string(b), "lsn_") {
		t.Fatal("sessions.json holds a token")
	}
	// Re-sharing works on the new server.
	ts2 := httptest.NewServer(f2.h)
	t.Cleanup(ts2.Close)
	again := hold(t, ts2, `{"target":"dev","agent":true,"hold":true}`)
	if asAgent(f2, again.AgentToken) != http.StatusOK {
		t.Fatal("a new share after the restart does not work")
	}
}

// A graceful shutdown ends every owner connection, which revokes the
// share, and refuses new held shares.
func TestShutdownEndsHeldShares(t *testing.T) {
	f := newShareFixture(t)
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close) // after the owner connections close
	sh := hold(t, ts, `{"target":"dev","agent":true,"hold":true}`)
	_, done := viewer(t, f, scopedCred(t, f, sh.AgentToken))
	waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })
	f.s.EndShareHolds()
	if _, ok := sh.next(t); ok {
		t.Fatal("owner connection still open after shutdown")
	}
	within(t, done, 2*time.Second, "the share's stream")
	if asAgent(f, sh.AgentToken) != http.StatusUnauthorized {
		t.Fatal("agent token works after shutdown")
	}
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/shares", body: `{"target":"dev","agent":true,"hold":true}`, auth: master})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("held share during shutdown: %d %s", rec.Code, rec.Body)
	}
	var live int
	for _, row := range f.s.pairing.Shares() {
		if row.Live(time.Now()) {
			live++
		}
	}
	if live != 0 {
		t.Fatalf("%d live shares after shutdown", live)
	}
}
