package httpapi

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/quic-go/quic-go"
)

// parityLifeTarget is a race-safe virtual device stub for peer lifecycle tests
// where concurrent pollers read BootsOnOpen while Boot/Stop flip it.
type parityLifeTarget struct {
	describingTarget
	boots     atomic.Bool
	stops     atomic.Int32
	warmSaves atomic.Int32
}

func newParityLifeTarget(id string, stopped bool) *parityLifeTarget {
	t := &parityLifeTarget{describingTarget: describingTarget{id: id}}
	t.boots.Store(stopped)
	return t
}

func (p *parityLifeTarget) BootsOnOpen() bool { return p.boots.Load() }

func (p *parityLifeTarget) Boot(context.Context) error {
	p.boots.Store(false)
	return nil
}

func (p *parityLifeTarget) SaveWarm(context.Context) error {
	p.warmSaves.Add(1)
	return nil
}

func (p *parityLifeTarget) Stop(context.Context) error {
	p.stops.Add(1)
	p.boots.Store(true)
	return nil
}

// startLifeQUICOwner starts a real HTTPS + raw-QUIC owner hosting t so tests
// can exercise hub->owner shutdown guards and explicit Start end to end.
func startLifeQUICOwner(t *testing.T, tgt target.Target) *quicOwner {
	t.Helper()
	cert := testCert(t)
	l, pc := listenSamePort(t)
	m := NewManager(target.Options{})
	m.Register(tgt)
	o := &quicOwner{Server: &Server{mgr: m, claims: newClaimBook(nil), txns: newTxnStore(nil), token: "tok"}}

	ts := httptest.NewUnstartedServer(o.Handler())
	ts.Listener.Close()
	ts.Listener = l
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	o.url = ts.URL
	o.ts = ts

	ln, err := quic.ListenEarly(pc, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{session.QUICALPN}},
		&quic.Config{EnableStreamResetPartialDelivery: true, InitialPacketSize: 1200})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		_ = pc.Close()
		o.dropConns()
		m.Shutdown()
	})
	go func() {
		for {
			qc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			o.mu.Lock()
			o.conns = append(o.conns, qc)
			o.mu.Unlock()
			go o.Server.ServeQUIC(qc)
		}
	}()
	return o
}

// TestPeerExplicitStartWithinGraceLiftsOwnerGuardAndPreservesOrdinaryReconnect
// verifies that an immediate explicit Start within the 10s shutDownGrace lifts
// both hub and owner guards via one-shot QUICOpen.Start propagation, while
// ordinary reconnects remain blocked by hub and owner guards alike.
func TestPeerExplicitStartWithinGraceLiftsOwnerGuardAndPreservesOrdinaryReconnect(t *testing.T) {
	avd := newParityLifeTarget("avd:Pixel", false)
	o := startLifeQUICOwner(t, avd)
	h := quicHub(t)
	if w := h.add(t, "mb", o.url, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	eventually(t, "mb/avd:Pixel listed", func() bool { return find(h.targets(t, ""), "mb/avd:Pixel") != nil })

	// 1. Shut down through hub: arms the 10s shutDownGrace guard on BOTH hub and owner.
	if w := h.do(http.MethodPost, "/api/devices/shutdown?target=mb/avd:Pixel", ""); w.Code != http.StatusOK {
		t.Fatalf("shutdown = %d %s", w.Code, w.Body)
	}

	// 2. Ordinary reconnect without start=1 within 10s is refused by hub guard.
	if b := wsFirstByte(t, h.Server, "target=mb/avd:Pixel"); b != session.MsgEnded {
		t.Fatalf("ordinary /ws reconnect after hub shutdown: first byte %#x, want MsgEnded", b)
	}

	// 3. Ordinary reconnect without start=1 when ONLY owner guard is armed
	//    (simulated by lifting hub guard alone) must still be refused by owner.
	h.mgr.ClearShutDown("mb/avd:Pixel")
	if b := wsFirstByte(t, h.Server, "target=mb/avd:Pixel"); b != session.MsgEnded {
		t.Fatalf("ordinary /ws reconnect with owner guard armed: first byte %#x, want MsgEnded", b)
	}
	if _, live := o.mgr.Session("avd:Pixel"); live {
		t.Fatal("ordinary reconnect without start=1 opened a session on owner")
	}

	// 4. Immediate explicit Start (?start=1) within 10s lifts both hub and owner guards.
	h.mgr.FinishEnded("mb/avd:Pixel", h.mgr.EndSession("mb/avd:Pixel", "shutDown"))
	if b := wsFirstByte(t, h.Server, "target=mb/avd:Pixel&start=1"); b != session.MsgInit {
		t.Fatalf("explicit /ws start=1 within 10s after shutdown: first byte %#x, want MsgInit", b)
	}

	// 5. Explicit Start is one-shot: after shutting down again on the owner directly
	//    (no hub guard), an ordinary reconnect without start=1 is refused by owner.
	h.mgr.EndSession("mb/avd:Pixel", "test")
	o.mgr.FinishEnded("avd:Pixel", o.mgr.EndSession("avd:Pixel", "shutDown"))
	if b := wsFirstByte(t, h.Server, "target=mb/avd:Pixel"); b != session.MsgEnded {
		t.Fatalf("ordinary /ws reconnect after prior explicit Start: first byte %#x, want MsgEnded", b)
	}

	// 6. Raw QUIC explicit Start (QUICOpen.Start=true) lifts owner guard within 10s,
	//    while raw QUIC ordinary reconnect (QUICOpen.Start=false) is refused.
	if ae := quicOpenThrough(t, h.Server, session.QUICOpen{Target: "mb/avd:Pixel", Proto: "1", Start: false}); ae == nil || uint64(ae.ErrorCode) != session.QUICCloseEnded || ae.ErrorMessage != "shutDown" {
		t.Fatalf("ordinary QUIC reconnect = %v, want QUICCloseEnded shutDown", ae)
	}
	if ae := quicOpenThrough(t, h.Server, session.QUICOpen{Target: "mb/avd:Pixel", Proto: "1", Start: true}); ae != nil {
		t.Fatalf("explicit QUIC Start=true within 10s = %v, want nil (opened)", ae)
	}

	// 7. While a hub shutdown is in flight (lifeBegin), ?start=1 stays refused.
	h.mgr.FinishEnded("mb/avd:Pixel", h.mgr.EndSession("mb/avd:Pixel", "shutDown"))
	if !h.Server.lifeBegin("mb/avd:Pixel") {
		t.Fatal("lifeBegin")
	}
	t.Cleanup(func() { h.Server.lifeEnd("mb/avd:Pixel") })
	if b := wsFirstByte(t, h.Server, "target=mb/avd:Pixel&start=1"); b != session.MsgEnded {
		t.Fatalf("start=1 while hub shutdown is in flight: first byte %#x, want MsgEnded", b)
	}
}

// TestPeerSyncBootThenImmediateShutdownWithDelayedPoll verifies that a sync
// peer boot followed immediately by shutdown does not false-422 while async
// PollNow is delayed or overwritten by a stale poll, while preserving 422
// refusals for genuinely stopped targets and destructive reset/delete actions.
func TestPeerSyncBootThenImmediateShutdownWithDelayedPoll(t *testing.T) {
	// Disable periodic polling so tests control exactly when polls resolve.
	defer peer.SetTimings(time.Hour, time.Hour, time.Hour)()

	ownerMgr := NewManager(target.Options{})
	sim := newParityLifeTarget("sim:UDID-1", true)
	avd := newParityLifeTarget("avd:Pixel", true)
	ownerMgr.Register(sim)
	ownerMgr.Register(avd)
	t.Cleanup(ownerMgr.Shutdown)
	owner := NewServer(ownerMgr, fstest.MapFS{}, nil)
	owner.SetToken("tok")

	var mu sync.Mutex
	var blockTargets chan struct{}
	var ownerHopTargetHits atomic.Int32
	var ownerResetHits atomic.Int32
	var ownerDeleteHits atomic.Int32

	ts := startTLS(t, "", testCert(t), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/targets":
			if r.Header.Get(HeaderPeerHop) == "1" {
				ownerHopTargetHits.Add(1)
			}
			mu.Lock()
			gate := blockTargets
			mu.Unlock()
			if gate != nil {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
		case r.URL.Path == "/api/devices/reset":
			ownerResetHits.Add(1)
		case r.URL.Path == "/api/devices" && r.Method == http.MethodDelete:
			ownerDeleteHits.Add(1)
		}
		owner.Handler().ServeHTTP(w, r)
	}))

	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	eventually(t, "stopped targets listed", func() bool {
		rows := h.targets(t, "")
		s := find(rows, "mb/sim:UDID-1")
		a := find(rows, "mb/avd:Pixel")
		return s != nil && s.BootsOnOpen && a != nil && a.BootsOnOpen
	})

	// 1. Block async /api/targets polls completely, sync-boot sim:UDID-1, and
	//    immediately shut it down. Must succeed without waiting for PollNow.
	gate := make(chan struct{})
	mu.Lock()
	blockTargets = gate
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		g := blockTargets
		blockTargets = nil
		mu.Unlock()
		if g != nil {
			close(g)
		}
	})

	if w := h.do(http.MethodPost, "/api/devices/boot?target=mb/sim:UDID-1", ""); w.Code != http.StatusOK {
		t.Fatalf("sync boot = %d %s", w.Code, w.Body)
	}
	if row := find(h.targets(t, ""), "mb/sim:UDID-1"); row == nil || row.BootsOnOpen {
		t.Fatalf("hub cached row right after sync boot = %+v, want BootsOnOpen=false", row)
	}
	if w := h.do(http.MethodPost, "/api/devices/shutdown?target=mb/sim:UDID-1", ""); w.Code != http.StatusOK {
		t.Fatalf("immediate shutdown with delayed poll = %d %s, want 200", w.Code, w.Body)
	}
	if row := find(h.targets(t, ""), "mb/sim:UDID-1"); row == nil || !row.BootsOnOpen {
		t.Fatalf("hub cached row right after shutdown = %+v, want BootsOnOpen=true", row)
	}
	if ownerHopTargetHits.Load() != 0 {
		t.Fatalf("sync boot + immediate shutdown unexpectedly revalidated /api/targets %d times", ownerHopTargetHits.Load())
	}

	// Unblock /api/targets for revalidation scenarios.
	mu.Lock()
	blockTargets = nil
	mu.Unlock()
	close(gate)

	// 2. Stale poll overwrite / out-of-band boot: owner has sim:UDID-1 running,
	//    while hub's cached row still says BootsOnOpen=true. Hub must revalidate
	//    with owner and succeed rather than returning a false 422.
	sim.boots.Store(false)
	staleSim, _ := h.mgr.Info(context.Background(), "mb/sim:UDID-1")
	staleSim.BootsOnOpen = true
	h.mgr.UpdatePeerRow(staleSim)
	revalBefore := ownerHopTargetHits.Load()
	if w := h.do(http.MethodPost, "/api/devices/shutdown?target=mb/sim:UDID-1", ""); w.Code != http.StatusOK {
		t.Fatalf("shutdown with stale cached row = %d %s, want 200", w.Code, w.Body)
	}
	if ownerHopTargetHits.Load() <= revalBefore {
		t.Fatalf("expected stale cached row shutdown to revalidate /api/targets on owner")
	}

	// 3. Same revalidation for AVD save+shutdown when cached row is stale stopped.
	avd.boots.Store(false)
	staleAVD, _ := h.mgr.Info(context.Background(), "mb/avd:Pixel")
	staleAVD.BootsOnOpen = true
	h.mgr.UpdatePeerRow(staleAVD)
	if w := h.do(http.MethodPost, "/api/devices/shutdown?target=mb/avd:Pixel&save=1", ""); w.Code != http.StatusOK {
		t.Fatalf("save+shutdown with stale cached row = %d %s, want 200", w.Code, w.Body)
	}
	if avd.warmSaves.Load() != 1 || avd.stops.Load() != 1 {
		t.Fatalf("owner avd warmSaves=%d stops=%d, want 1 and 1", avd.warmSaves.Load(), avd.stops.Load())
	}

	// 4. Genuinely stopped target still returns 422 notSupported after revalidation.
	if w := h.do(http.MethodPost, "/api/devices/shutdown?target=mb/sim:UDID-1", ""); w.Code != http.StatusUnprocessableEntity || errCode(t, w) != ErrCodeNotSupported {
		t.Fatalf("shutdown on genuinely stopped peer = %d %s, want 422 notSupported", w.Code, w.Body)
	}

	// 5. Destructive actions (reset, delete) remain 422 notSupported locally and
	//    never call the owner's /api/targets, /api/devices/reset, or DELETE /api/devices.
	hopBefore := ownerHopTargetHits.Load()
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/devices/reset?target=mb/avd:Pixel"},
		{http.MethodDelete, "/api/devices?target=mb/avd:Pixel"},
		{http.MethodDelete, "/api/devices?target=mb/sim:UDID-1"},
	} {
		w := h.do(tc.method, tc.path, "")
		if w.Code != http.StatusUnprocessableEntity || errCode(t, w) != ErrCodeNotSupported {
			t.Errorf("%s %s = %d %s, want 422 notSupported", tc.method, tc.path, w.Code, w.Body)
		}
	}
	if ownerResetHits.Load() != 0 || ownerDeleteHits.Load() != 0 {
		t.Errorf("destructive peer action reached owner: reset=%d delete=%d", ownerResetHits.Load(), ownerDeleteHits.Load())
	}
	if ownerHopTargetHits.Load() != hopBefore {
		t.Errorf("destructive peer action revalidated /api/targets on owner: before=%d after=%d", hopBefore, ownerHopTargetHits.Load())
	}
}
