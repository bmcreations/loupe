package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
)

// gateTarget is a target whose device takes a touch only when the test lets
// it: the first touch blocks on gate, so later ones queue behind it.
type gateTarget struct {
	shareTarget
	gate    chan struct{}
	entered atomic.Int32
	downs   atomic.Int32
}

func (g *gateTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	return &gateStream{shareStream: shareStream{stubStream: stubStream{frames: make(chan target.Frame)}, touches: g.touches}, g: g}, nil
}

type gateStream struct {
	shareStream
	g *gateTarget
}

func (s *gateStream) Touch(t target.Touch) error {
	s.g.entered.Add(1)
	<-s.g.gate
	// The viewer lifts a finger it leaves down on its way out; that up is
	// the device's safety, not queued input, so only downs are counted.
	if t.Action == target.TouchDown {
		s.g.downs.Add(1)
	}
	return s.shareStream.Touch(t)
}

// runGatedViewer serves a viewer for cred on a gated target that sends
// touches touch messages, and waits for the first to reach the device.
func runGatedViewer(t *testing.T, f *shareFixture, g *gateTarget, cred credential, touches int) (sess *session.Session, done chan struct{}) {
	t.Helper()
	sess, err := f.s.mgr.Acquire(t.Context(), g.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.End("test") })
	msgs := make([][]byte, touches)
	for i := range msgs {
		msgs[i] = touchMsg()
	}
	conn := &scriptConn{
		recordingConn: recordingConn{fakeConn: fakeConn{name: "script"}, closed: make(chan struct{})},
		msgs:          msgs,
	}
	done = make(chan struct{})
	go func() {
		f.s.serveViewerFor(cred, g.id, sess, conn, session.ViewerOptions{Local: true, Acks: true})
		close(done)
	}()
	waitShare(t, func() bool { return g.entered.Load() == 1 })
	return sess, done
}

func newGate(f *shareFixture, id string) *gateTarget {
	g := &gateTarget{shareTarget: shareTarget{id: id, touches: &atomic.Int32{}}, gate: make(chan struct{})}
	f.s.mgr.Register(g)
	return g
}

func scopedCred(t *testing.T, f *shareFixture, token string) credential {
	t.Helper()
	row, ok := f.s.pairing.Authenticate(token)
	if !ok {
		t.Fatal("agent token")
	}
	return credential{method: credSession, session: &row}
}

// Input a share's viewer queued behind a slow device never reaches it once
// the share ends: on a revoke, and on a deadline whose end has not even run
// yet, since the check is the store's, made right before each message.
func TestAShareEndingDropsItsQueuedInput(t *testing.T) {
	for _, via := range []string{"revoke", "deadline-before-end-runs"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			g := newGate(f, "gated")
			body := `{"target":"gated","agent":true}`
			if via != "revoke" {
				body = `{"target":"gated","agent":true,"ttlSeconds":1}`
			}
			sh := f.create(t, body)
			_, done := runGatedViewer(t, f, g, scopedCred(t, f, sh.AgentToken), 5)
			if via == "revoke" {
				if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
					t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
				}
			} else {
				// The deadline timer is stopped, so nothing but the
				// store's own clock says the share is over.
				f.s.shares.disarm(sh.ID)
				time.Sleep(time.Until(sh.NotAfter) + 50*time.Millisecond)
				if f.s.shares.open(sh.ID) != 1 {
					t.Fatal("the stream was ended; this case is the check before dispatch alone")
				}
			}
			time.Sleep(50 * time.Millisecond)
			close(g.gate)
			if via != "revoke" {
				// Ends the stream so the viewer returns.
				f.s.endShare(sh.ID, "deadline")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("viewer still running")
			}
			if got := g.downs.Load(); got != 1 {
				t.Fatalf("touch downs reaching the device = %d, want only the one already there", got)
			}
		})
	}
}

// The owner's queued input is all sent, as before.
func TestTheOwnersQueuedInputStillReachesTheDevice(t *testing.T) {
	f := newShareFixture(t)
	g := newGate(f, "gated")
	sess, done := runGatedViewer(t, f, g, credential{method: credMaster}, 5)
	close(g.gate)
	waitShare(t, func() bool { return g.downs.Load() == 5 })
	_ = sess.End("test")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer still running")
	}
}

// hangTarget is a target whose open waits until its context ends or the
// test lets it go: the open in progress a share's end must cancel.
type hangTarget struct {
	shareTarget
	release   chan struct{}
	entered   atomic.Int32
	cancelled atomic.Int32
}

func (h *hangTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	h.entered.Add(1)
	select {
	case <-ctx.Done():
		h.cancelled.Add(1)
		return nil, ctx.Err()
	case <-h.release:
		return h.shareTarget.Open(ctx, opts)
	case <-time.After(3 * time.Second):
		// Never cancelled: give up so the test fails instead of hanging.
		return nil, errors.New("open was never cancelled")
	}
}

func newHang(f *shareFixture) *hangTarget {
	h := &hangTarget{shareTarget: shareTarget{id: "hang", touches: &atomic.Int32{}}, release: make(chan struct{})}
	f.s.mgr.Register(h)
	return h
}

// endWhileOpening ends sh the way named once the target's open is under
// way.
func endWhileOpening(t *testing.T, f *shareFixture, h *hangTarget, sh ShareResponse, via string) {
	t.Helper()
	waitShare(t, func() bool { return h.entered.Load() == 1 })
	if f.s.shares.running(sh.ID) != 1 {
		t.Errorf("setup tracked for the share = %d, want 1", f.s.shares.running(sh.ID))
	}
	if via == "revoke" {
		pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
	}
}

func hangBody(via string) string {
	if via == "deadline" {
		return `{"target":"hang","agent":true,"ttlSeconds":1}`
	}
	return `{"target":"hang","agent":true}`
}

// A share that ends while its /ws open is still waiting on the target
// cancels that open, and the client hears shareEnded.
func TestAShareEndingCancelsItsWebSocketOpen(t *testing.T) {
	for _, via := range []string{"revoke", "deadline"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			h := newHang(f)
			sh := f.create(t, hangBody(via))
			srv := httptest.NewServer(f.h)
			defer srv.Close()
			go endWhileOpening(t, f, h, sh, via)
			conn, br, status := wsOpen(t, srv.Listener.Addr().String(), "", "Bearer "+sh.AgentToken)
			_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
			if !strings.Contains(status, "101") {
				t.Fatalf("status %q", status)
			}
			if ended, _ := wsUntilEnded(t, br); ended != `{"reason":"shareEnded"}` {
				t.Fatalf("ended %q, want shareEnded", ended)
			}
			if h.cancelled.Load() != 1 {
				t.Fatal("the target's open was not cancelled")
			}
			waitShare(t, func() bool { return f.s.shares.running(sh.ID) == 0 })
			f.s.mgr.mu.Lock()
			_, left := f.s.mgr.sessions["hang"]
			f.s.mgr.mu.Unlock()
			if left {
				t.Fatal("a session was left open")
			}
		})
	}
}

// The same over raw QUIC.
func TestAShareEndingCancelsItsQUICOpen(t *testing.T) {
	f := newShareFixture(t)
	h := newHang(f)
	sh := f.create(t, hangBody("revoke"))
	go endWhileOpening(t, f, h, sh, "revoke")
	ae := quicOpenThrough(t, f.s, session.QUICOpen{Target: "hang", Token: sh.AgentToken})
	if ae == nil || uint64(ae.ErrorCode) != session.QUICCloseEnded || ae.ErrorMessage != session.EndedShareEnded {
		t.Fatalf("QUIC close %v, want ended shareEnded", ae)
	}
	if h.cancelled.Load() != 1 {
		t.Fatal("the target's open was not cancelled")
	}
	waitShare(t, func() bool { return f.s.shares.running(sh.ID) == 0 })
}

// The owner's open is not tracked and outlives any share's end.
func TestAShareEndingLeavesTheOwnersOpenAlone(t *testing.T) {
	f := newShareFixture(t)
	h := newHang(f)
	sh := f.create(t, hangBody("revoke"))
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	got := make(chan byte, 1)
	go func() {
		_, br, _ := wsOpen(t, srv.Listener.Addr().String(), "target=hang", "Bearer secret")
		_, p, err := wsFrame(br)
		if err != nil || len(p) == 0 {
			got <- 0
			return
		}
		got <- p[0]
	}()
	waitShare(t, func() bool { return h.entered.Load() == 1 })
	pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
	time.Sleep(100 * time.Millisecond)
	close(h.release)
	if b := <-got; b != session.MsgInit {
		t.Fatalf("owner first byte %#x, want MsgInit", b)
	}
	if h.cancelled.Load() != 0 {
		t.Fatal("the owner's open was cancelled")
	}
}

// The setup context a WebTransport open waits on for its control stream
// ends with the share, with errSessionEnded as its cause; one made after the
// share ended is ended already.
func TestAShareSetupContextEndsWithTheShare(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	cred := scopedCred(t, f, sh.AgentToken)
	ctx, done := f.s.scopedSetup(t.Context(), cred)
	defer done()
	if ctx.Err() != nil {
		t.Fatal("a live share's setup started ended")
	}
	pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("setup context outlived the share")
	}
	if !setupEnded(ctx) {
		t.Fatalf("cause %v, want errSessionEnded", context.Cause(ctx))
	}
	late, lateDone := f.s.scopedSetup(t.Context(), cred)
	defer lateDone()
	if !setupEnded(late) {
		t.Fatal("a setup after the end started live")
	}
	if _, err := f.s.acquireFor(late, cred, "dev"); endedReason(err) != session.EndedShareEnded {
		t.Fatalf("acquire after the end: %v", err)
	}
	owner, ownerDone := f.s.scopedSetup(t.Context(), credential{method: credMaster})
	defer ownerDone()
	if owner != t.Context() {
		t.Fatal("the owner's setup context was wrapped")
	}
}

// stopsAfterCheckTarget answers the share's running check as running, and
// stops the moment it has: the shutdown lands between that check and the
// open. Its Open does what the platforms do under their lifecycle lock:
// refuse a running-only open of a stopped target, and boot one otherwise.
type stopsAfterCheckTarget struct {
	shareTarget
	mu      sync.Mutex
	stopped bool
	boots   atomic.Int32
	marked  atomic.Int32
}

func (b *stopsAfterCheckTarget) BootsOnOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	was := b.stopped
	b.stopped = true
	return was
}

func (b *stopsAfterCheckTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if target.RunningOnly(ctx) {
		b.marked.Add(1)
	}
	if b.stopped {
		if target.RunningOnly(ctx) {
			return nil, fmt.Errorf("%s: %w", b.id, target.ErrNotRunning)
		}
		b.boots.Add(1)
		b.stopped = false
	}
	return b.shareTarget.Open(ctx, opts)
}

// A target that stops after the share's check and before its open is
// refused by the open itself, as shutDown, over /ws and raw QUIC: nothing is
// booted. The owner's open of the same stopped target still boots it.
func TestAShareNeverBootsATargetThatStopsAfterTheCheck(t *testing.T) {
	f := newShareFixture(t)
	bt := &stopsAfterCheckTarget{shareTarget: shareTarget{id: "racy", touches: &atomic.Int32{}}}
	f.s.mgr.Register(bt)
	sh := f.create(t, `{"target":"racy","agent":true}`)
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	conn, br, status := wsOpen(t, addr, "", "Bearer "+sh.AgentToken)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if !strings.Contains(status, "101") {
		t.Fatalf("share /ws status %q", status)
	}
	if ended, _ := wsUntilEnded(t, br); ended != `{"reason":"shutDown"}` {
		t.Fatalf("share /ws ended %q, want shutDown", ended)
	}
	bt.mu.Lock()
	bt.stopped = false // running again for the check, to stop after it
	bt.mu.Unlock()
	ae := quicOpenThrough(t, f.s, session.QUICOpen{Target: "racy", Token: sh.AgentToken, Start: true})
	if ae == nil || uint64(ae.ErrorCode) != session.QUICCloseEnded {
		t.Fatalf("share QUIC: %v, want ended", ae)
	}
	if n := bt.boots.Load(); n != 0 {
		t.Fatalf("boots through the share = %d, want none", n)
	}
	if n := bt.marked.Load(); n != 2 {
		t.Fatalf("running-only opens = %d, want 2", n)
	}

	_, br, status = wsOpen(t, addr, "target=racy", "Bearer secret")
	if !strings.Contains(status, "101") {
		t.Fatalf("owner /ws status %q", status)
	}
	if b := wsFirst(t, br); b != session.MsgInit {
		t.Fatalf("owner first byte %#x, want MsgInit", b)
	}
	if n := bt.boots.Load(); n != 1 {
		t.Fatalf("owner boots = %d, want 1", n)
	}
	if n := bt.marked.Load(); n != 2 {
		t.Fatal("the owner's open was marked running-only")
	}
}
