package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
)

// endShareVia ends sh the way named: "revoke" deletes it now, "deadline"
// waits for its own ttl to run out.
func endShareVia(t *testing.T, f *shareFixture, sh ShareResponse, via string) {
	t.Helper()
	if via == "deadline" {
		return
	}
	if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
}

// shareBody is a share's create body; a deadline one lives a second.
func shareBody(via string) string {
	if via == "deadline" {
		return `{"target":"dev","agent":true,"ttlSeconds":1}`
	}
	return `{"target":"dev","agent":true}`
}

// endedBy is when an ended share's running requests must have returned by.
func endedBy(sh ShareResponse, via string, began time.Time) time.Time {
	if via == "deadline" {
		return sh.NotAfter.Add(2 * time.Second)
	}
	return began.Add(2 * time.Second)
}

func queuedFor(b *claimBook, id, session string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, q := range b.queues[id] {
		if q.session == session && q.gone.IsZero() {
			return true
		}
	}
	return false
}

// A share that ends while its claim waits in line ends the wait at once,
// leaves no place in line behind, and is granted nothing when the claim it
// waited for ends afterwards.
func TestAShareEndingEndsItsClaimWait(t *testing.T) {
	for _, via := range []string{"revoke", "deadline"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			owner := map[string]string{HeaderAgent: "owner", HeaderSession: "owner"}
			if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims?target=dev", auth: master, header: owner}); rec.Code != http.StatusOK {
				t.Fatalf("owner claim: %d %s", rec.Code, rec.Body)
			}
			sh := f.create(t, shareBody(via))
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- pdo(f.h, call{method: http.MethodPost, path: "/api/claims?wait=30s", auth: "Bearer " + sh.AgentToken})
			}()
			waitShare(t, func() bool { return queuedFor(f.s.claims, "dev", sh.ID) })
			if n := f.s.shares.running(sh.ID); n != 1 {
				t.Fatalf("running requests for the share = %d, want the wait", n)
			}
			began := time.Now()
			endShareVia(t, f, sh, via)
			select {
			case rec := <-done:
				if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), errSessionEnded.Error()) {
					t.Fatalf("wait after the end: %d %s, want 401 share ended", rec.Code, rec.Body)
				}
				if late := time.Since(endedBy(sh, via, began)); late > 0 {
					t.Fatalf("wait returned %v past its bound", late)
				}
			case <-time.After(time.Until(endedBy(sh, via, began))):
				t.Fatal("the wait ran on after the share ended")
			}
			waitShare(t, func() bool { return f.s.shares.running(sh.ID) == 0 })
			if queuedFor(f.s.claims, "dev", sh.ID) {
				t.Fatal("the ended share kept its place in line")
			}
			// The claim it waited for ends: nobody is granted it.
			if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/claims?target=dev", auth: master, header: owner}); rec.Code != http.StatusNoContent {
				t.Fatalf("owner release: %d %s", rec.Code, rec.Body)
			}
			if f.s.claims.has("dev") {
				t.Fatalf("dev was granted after the share ended: %+v", f.s.claims.list())
			}
			// A request already past authentication when the share ended
			// takes nothing either.
			if got, holder, err := f.s.claims.take("dev", "share", sh.ID, ""); got != nil || holder != nil || !errors.Is(err, errSessionEnded) {
				t.Fatalf("take for the ended share: got %+v holder %+v err %v, want errSessionEnded", got, holder, err)
			}
			if _, _, reason, err := f.s.claims.wait(context.Background(), "dev", "share", sh.ID, "", time.Second); err == nil && reason != waitShareEnded {
				t.Fatalf("wait for the ended share: reason %q err %v", reason, err)
			}
			if f.s.claims.has("dev") {
				t.Fatal("the ended share took dev")
			}
		})
	}
}

// A sequence running when its share ends stops: its wait step returns, no
// later step reaches the device, and the claim the share held is released.
func TestAShareEndingStopsARunningSequence(t *testing.T) {
	for _, via := range []string{"revoke", "deadline"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			sh := f.create(t, shareBody(via))
			auth := "Bearer " + sh.AgentToken
			if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims", auth: auth}); rec.Code != http.StatusOK {
				t.Fatalf("share claim: %d %s", rec.Code, rec.Body)
			}
			before := f.touches.Load()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- pdo(f.h, call{method: http.MethodPost, path: "/api/sequence", auth: auth,
					body: `{"steps":[{"action":"wait","ms":20000},{"action":"tap","x":5,"y":5},{"action":"tap","x":6,"y":6}]}`})
			}()
			waitShare(t, func() bool { return f.s.shares.running(sh.ID) == 1 })
			began := time.Now()
			endShareVia(t, f, sh, via)
			select {
			case rec := <-done:
				if strings.Contains(rec.Body.String(), `"ok":true`) {
					t.Fatalf("sequence finished as if the share were live: %d %s", rec.Code, rec.Body)
				}
			case <-time.After(time.Until(endedBy(sh, via, began))):
				t.Fatal("the sequence ran on after the share ended")
			}
			if got := f.touches.Load(); got != before {
				t.Fatalf("touches after the end = %d, want %d", got, before)
			}
			if f.s.claims.has("dev") {
				t.Fatalf("the share's claim outlived it: %+v", f.s.claims.list())
			}
			if n := f.s.shares.running(sh.ID); n != 0 {
				t.Fatalf("running requests after the end = %d", n)
			}
		})
	}
}

// A request its share's end cut short answers 401. The handlers write
// nothing once their context is cancelled, which net/http sends as an empty
// 200: a claim granted, or a step that ran. The requests are cancelled here
// without the share being barred, the gap a revoke has between the two.
func TestARequestCutShortByItsShareEndingIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"claim wait", "/api/claims?wait=30s", ""},
		{"input wait", "/api/input", `{"action":"wait","ms":20000}`},
		{"sequence", "/api/sequence", `{"steps":[{"action":"wait","ms":20000},{"action":"tap","x":5,"y":5}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShareFixture(t)
			claimWait := strings.HasPrefix(tc.path, "/api/claims")
			if claimWait {
				owner := map[string]string{HeaderAgent: "owner", HeaderSession: "owner"}
				if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims?target=dev", auth: master, header: owner}); rec.Code != http.StatusOK {
					t.Fatalf("owner claim: %d %s", rec.Code, rec.Body)
				}
			}
			sh := f.create(t, shareBody("revoke"))
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- pdo(f.h, call{method: http.MethodPost, path: tc.path, auth: "Bearer " + sh.AgentToken, body: tc.body})
			}()
			waitShare(t, func() bool {
				return f.s.shares.running(sh.ID) == 1 && (!claimWait || queuedFor(f.s.claims, "dev", sh.ID))
			})
			f.s.shares.cancelWhere(func(_, share string) bool { return share == sh.ID })
			select {
			case rec := <-done:
				if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), errSessionEnded.Error()) {
					t.Fatalf("got %d %q, want 401 share ended", rec.Code, rec.Body)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the request ran on after its share ended")
			}
		})
	}
}

// endingTarget ends its share's requests as its screen is looked at, so the
// step doing the looking is always the one cut short.
type endingTarget struct {
	matchTarget
	end func()
}

func (f *endingTarget) Inspect(ctx context.Context) (*target.UI, error) {
	f.end()
	return f.matchTarget.Inspect(ctx)
}

// A match its share's end cuts short is not answered as found, and the
// step it was for does not reach the device.
func TestAMatchCutShortByItsShareEndingIsRefused(t *testing.T) {
	const step = `{"action":%q,"match":{"text":"Back","waitMs":5000}}`
	for _, tc := range []struct{ name, path, action, wrap, node string }{
		{"held wait", "/api/input", "wait", "%s", "desc"},
		{"wait that misses", "/api/input", "wait", "%s", "none"},
		{"settling tap", "/api/input", "tap", "%s", "text"},
		{"sequence ending in a held wait", "/api/sequence", "wait", `{"steps":[%s]}`, "desc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShareFixture(t)
			ui := emptyScreen()
			n := &target.Node{Bounds: [4]int{0, 0, 100, 100}, Center: [2]int{50, 50}, Clickable: true}
			switch tc.node {
			case "desc":
				n.Desc = "Back"
			case "text":
				n.Text = "Back"
			}
			ui.Root.Children = []*target.Node{n}
			et := &endingTarget{matchTarget: matchTarget{
				fakeAgentTarget: fakeAgentTarget{id: "ending", screenW: 1080, screenH: 2400}, uis: []*target.UI{ui}}}
			f.s.mgr.Register(et)
			sh := f.create(t, `{"target":"ending","agent":true}`)
			et.end = func() {
				f.s.shares.cancelWhere(func(_, share string) bool { return share == sh.ID })
			}
			f.s.inputs.touchTap("ending", time.Now(), 50, 50)
			body := fmt.Sprintf(tc.wrap, fmt.Sprintf(step, tc.action))
			rec := pdo(f.h, call{method: http.MethodPost, path: tc.path, auth: "Bearer " + sh.AgentToken, body: body})
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), errSessionEnded.Error()) {
				t.Errorf("got %d %q, want 401 share ended", rec.Code, rec.Body)
			}
			if len(et.taps) != 0 {
				t.Errorf("taps = %v after the share ended, want none", et.taps)
			}
		})
	}
}

// A claim granted just before its guest was signed out is not reported as
// held, and is not left behind: revoking one guest's session leaves the
// share, so nothing else releases it. One another guest of the share has
// renewed since stays theirs.
func TestAClaimGrantedAsItsShareEndsIsRefused(t *testing.T) {
	t.Run("released", func(t *testing.T) { claimAsShareEnds(t, false) })
	t.Run("renewed", func(t *testing.T) { claimAsShareEnds(t, true) })
}

func claimAsShareEnds(t *testing.T, renewed bool) {
	f := newShareFixture(t)
	got, _, err := f.s.claims.take("dev", "guest", "share", "")
	if err != nil || got == nil {
		t.Fatalf("take: %v %v", got, err)
	}
	if renewed {
		if again, _, err := f.s.claims.take("dev", "guest", "share", ""); err != nil || again == nil {
			t.Fatalf("renew: %v %v", again, err)
		}
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errSessionEnded)
	w := httptest.NewRecorder()
	f.s.claimTaken(w, httptest.NewRequest(http.MethodPost, "/api/claims?target=dev", nil).WithContext(ctx), "dev", got)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), errSessionEnded.Error()) {
		t.Fatalf("got %d %q, want 401 share ended", w.Code, w.Body)
	}
	if held := f.s.claims.has("dev"); held != renewed {
		t.Fatalf("claim held = %v after the 401, want %v", held, renewed)
	}
}

// A release the claims lock refuses when a share ends is retried until it
// goes through, and the share stays barred meanwhile.
func TestAShareReleaseIsRetriedWhileTheLockIsBusy(t *testing.T) {
	f := newShareFixture(t)
	dir := t.TempDir()
	book := newClaimBook(nil)
	book.self = ":18450"
	shared := filepath.Join(dir, "cache", "claims.json")
	if err := book.loadClaims(filepath.Join(dir, "config", "claims.json"), shared); err != nil {
		t.Fatal(err)
	}
	f.s.claims = book
	shortLockWait(t, 50*time.Millisecond)
	old := shareReleaseRetry
	shareReleaseRetry = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, time.Second}
	t.Cleanup(func() { shareReleaseRetry = old })

	const share = "shr_test"
	if _, holder, err := book.take("avd:x", "share", share, ""); holder != nil || err != nil {
		t.Fatalf("take: holder %+v err %v", holder, err)
	}
	unlock := holdClaimLock(t, shared)
	f.s.endShare(share, "revoke")
	if !book.has("avd:x") {
		t.Fatal("released through a held lock")
	}
	if _, _, err := book.take("avd:y", "share", share, ""); !errors.Is(err, errSessionEnded) {
		t.Fatalf("take for the ended share while the lock is held: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	unlock()
	waitShare(t, func() bool { return !book.has("avd:x") })
	waitShare(t, func() bool {
		f.s.shares.mu.Lock()
		defer f.s.shares.mu.Unlock()
		return !f.s.shares.retrying[share]
	})
}

// bootTarget is a target that boots on open while stopped, and counts its
// opens and state refreshes.
type bootTarget struct {
	shareTarget
	stopped             atomic.Bool
	opens, refreshes    atomic.Int32
	stoppedAfterRefresh atomic.Bool
}

func (b *bootTarget) BootsOnOpen() bool { return b.stopped.Load() }
func (b *bootTarget) RefreshState(context.Context) {
	b.refreshes.Add(1)
	if b.stoppedAfterRefresh.Load() {
		b.stopped.Store(true)
	}
}
func (b *bootTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	b.opens.Add(1)
	b.stopped.Store(false)
	return b.shareTarget.Open(ctx, opts)
}

var (
	_ target.Booter         = (*bootTarget)(nil)
	_ target.StateRefresher = (*bootTarget)(nil)
)

// A share never boots its target: a stopped one is refused over /ws and raw
// QUIC as a shut-down target is, without opening it, even though the share
// was made while it ran. The owner's open still boots it.
func TestAShareNeverBootsAStoppedTarget(t *testing.T) {
	f := newShareFixture(t)
	bt := &bootTarget{shareTarget: shareTarget{id: "boots", touches: &atomic.Int32{}}}
	f.s.mgr.Register(bt)
	sh := f.create(t, `{"target":"boots","agent":true}`)
	bt.stopped.Store(true)
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	_, br, status := wsOpen(t, addr, "", "Bearer "+sh.AgentToken)
	if !strings.Contains(status, "101") {
		t.Fatalf("share /ws status %q", status)
	}
	if ended, _ := wsUntilEnded(t, br); ended != `{"reason":"shutDown"}` {
		t.Fatalf("share /ws on a stopped target ended %q, want shutDown", ended)
	}
	ae := quicOpenThrough(t, f.s, session.QUICOpen{Target: "boots", Token: sh.AgentToken, Start: true})
	if ae == nil || uint64(ae.ErrorCode) != session.QUICCloseEnded {
		t.Fatalf("share QUIC on a stopped target: %v, want ended", ae)
	}
	if n := bt.opens.Load(); n != 0 {
		t.Fatalf("opens through the share = %d, want none", n)
	}
	if bt.refreshes.Load() == 0 {
		t.Fatal("the target's state was not read again before refusing")
	}

	// A target the listing still calls running, which turns out stopped
	// when read again, is refused too.
	bt.stopped.Store(false)
	bt.stoppedAfterRefresh.Store(true)
	_, br, _ = wsOpen(t, addr, "", "Bearer "+sh.AgentToken)
	if ended, _ := wsUntilEnded(t, br); ended != `{"reason":"shutDown"}` {
		t.Fatalf("share /ws on a stale-running target ended %q, want shutDown", ended)
	}
	if n := bt.opens.Load(); n != 0 {
		t.Fatalf("opens through the share = %d, want none", n)
	}
	bt.stoppedAfterRefresh.Store(false)

	// The owner's open boots it, as before.
	_, br, status = wsOpen(t, addr, "target=boots", "Bearer secret")
	if !strings.Contains(status, "101") {
		t.Fatalf("owner /ws status %q", status)
	}
	if b := wsFirst(t, br); b != session.MsgInit {
		t.Fatalf("owner first byte %#x, want MsgInit", b)
	}
	if n := bt.opens.Load(); n != 1 {
		t.Fatalf("owner opens = %d, want 1", n)
	}
	if n := bt.refreshes.Load(); n != 3 {
		t.Fatalf("refreshes = %d, want 3, one per share attempt: the owner's open reads no state", n)
	}

	// Running now, the share streams it.
	_, br, status = wsOpen(t, addr, "", "Bearer "+sh.AgentToken)
	if !strings.Contains(status, "101") {
		t.Fatalf("share /ws on the running target %q", status)
	}
	if b := wsFirst(t, br); b != session.MsgInit {
		t.Fatalf("share first byte on the running target %#x, want MsgInit", b)
	}
}
