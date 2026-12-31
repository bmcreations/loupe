package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// pairingOwnerServer builds an owner Server with real pairing sessions enabled.
func pairingOwnerServer(t *testing.T) (*Server, string) {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(&target.Synthetic{})
	s := NewServer(m, fstest.MapFS{}, nil)
	s.SetToken("master-tok")
	sessPath := filepath.Join(t.TempDir(), "sessions.json")
	if err := s.SetSessionsPath(sessPath); err != nil {
		t.Fatal(err)
	}
	_, rawCode, err := s.pairing.Mint(pairing.MintRequest{Parent: pairing.ParentMaster})
	if err != nil {
		t.Fatal(err)
	}
	return s, rawCode
}

func TestAddServerWithPairingCodeTOFUAndPersistence(t *testing.T) {
	owner, code := pairingOwnerServer(t)
	cert := testCert(t)
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	wantFP := peer.Fingerprint(leaf)

	var pairHits atomic.Int32
	ownerHandler := owner.Handler()
	ts := startTLS(t, "", cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/pair" {
			pairHits.Add(1)
		}
		ownerHandler.ServeHTTP(w, r)
	}))
	h := newHub(t)

	post := func(req ServerAddRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		return h.do(http.MethodPost, "/api/servers", string(b))
	}

	// 1. Self-signed peer without fingerprint -> 409 confirmFingerprint, code NOT spent.
	w := post(ServerAddRequest{Name: "macbook", URL: ts.URL, Code: code, Label: "Main Mac"})
	var er ErrorResponse
	_ = json.Unmarshal(w.Body.Bytes(), &er)
	if w.Code != http.StatusConflict || er.Code != ErrCodeConfirmFingerprint || er.Fingerprint != wantFP {
		t.Fatalf("without fp = %d %+v, want 409 confirmFingerprint %s", w.Code, er, wantFP)
	}
	if pairHits.Load() != 0 {
		t.Fatalf("POST /api/pair hit %d times before TOFU confirmation", pairHits.Load())
	}

	// 2. Wrong fingerprint -> 409 confirmFingerprint with real fp, code still NOT spent.
	w = post(ServerAddRequest{Name: "macbook", URL: ts.URL, Code: code, Label: "Main Mac", Fingerprint: strings.Repeat("0", 64)})
	er = ErrorResponse{}
	_ = json.Unmarshal(w.Body.Bytes(), &er)
	if w.Code != http.StatusConflict || er.Code != ErrCodeConfirmFingerprint || er.Fingerprint != wantFP {
		t.Fatalf("wrong fp = %d %+v, want 409 confirmFingerprint %s", w.Code, er, wantFP)
	}
	if pairHits.Load() != 0 {
		t.Fatalf("POST /api/pair hit %d times with wrong fingerprint", pairHits.Load())
	}

	// 3. Matching fingerprint -> redeems kind=peer, persists token+pin+sessionId (0600), returns 201.
	w = post(ServerAddRequest{Name: "macbook", URL: ts.URL, Code: code, Label: "Main Mac", Fingerprint: wantFP})
	if w.Code != http.StatusCreated {
		t.Fatalf("confirmed pair add = %d %s", w.Code, w.Body)
	}
	if pairHits.Load() != 1 {
		t.Fatalf("POST /api/pair hits = %d, want 1", pairHits.Load())
	}

	// Verify peer session created on owner with kind=peer.
	sessions := owner.pairing.Sessions()
	if len(sessions) != 1 || sessions[0].Kind != pairing.KindPeer || sessions[0].Label != "Main Mac" {
		t.Fatalf("owner sessions = %+v, want 1 peer session labeled Main Mac", sessions)
	}
	wantSessionID := sessions[0].ID

	// Verify servers.json persisted token + pin + sessionId with 0600 permissions, and no code.
	st, err := os.Stat(h.servers)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("servers.json stat = %v mode %v", err, st.Mode())
	}
	raw, err := os.ReadFile(h.servers)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), code) {
		t.Fatalf("servers.json leaked spent pairing code: %s", raw)
	}
	var disk struct {
		Servers []peer.Server `json:"servers"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil || len(disk.Servers) != 1 {
		t.Fatalf("servers.json = %s, err %v", raw, err)
	}
	if disk.Servers[0].Pin != wantFP || disk.Servers[0].SessionID != wantSessionID || !strings.HasPrefix(disk.Servers[0].Token, "lsn_") {
		t.Fatalf("persisted peer = %+v", disk.Servers[0])
	}

	// Peer targets appear on hub GET /api/targets.
	rows := h.targets(t, "")
	if find(rows, "macbook/synthetic") == nil {
		t.Fatalf("hub targets missing macbook/synthetic: %+v", rows)
	}

	// 4. DELETE /api/servers removes peer and best-effort revokes session on owner.
	if w := h.do(http.MethodDelete, "/api/servers?name=macbook", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	eventually(t, "owner session revoked on delete", func() bool {
		for _, s := range owner.pairing.Sessions() {
			if s.ID == wantSessionID {
				return s.RevokedAt != nil
			}
		}
		return true
	})
}

func TestDeleteServerOfflinePeerStillReturns204(t *testing.T) {
	owner, code := pairingOwnerServer(t)
	cert := testCert(t)
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	ts := startTLS(t, "", cert, owner.Handler())
	h := newHub(t)

	b, _ := json.Marshal(ServerAddRequest{Name: "mb", URL: ts.URL, Code: code, Fingerprint: peer.Fingerprint(leaf)})
	if w := h.do(http.MethodPost, "/api/servers", string(b)); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	// Take peer offline before delete.
	ts.Close()
	if w := h.do(http.MethodDelete, "/api/servers?name=mb", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete offline peer = %d %s, want 204", w.Code, w.Body)
	}
}

func TestAddServerAuthValidationAndPairErrors(t *testing.T) {
	owner, _ := pairingOwnerServer(t)
	cert := testCert(t)
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	fp := peer.Fingerprint(leaf)
	ts := startTLS(t, "", cert, owner.Handler())
	h := newHub(t)

	post := func(req ServerAddRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		return h.do(http.MethodPost, "/api/servers", string(b))
	}

	// Neither token nor code -> 400.
	if w := post(ServerAddRequest{Name: "a", URL: ts.URL}); w.Code != http.StatusBadRequest {
		t.Errorf("neither token nor code = %d %s, want 400", w.Code, w.Body)
	}
	// Both token and code -> 400.
	if w := post(ServerAddRequest{Name: "a", URL: ts.URL, Token: "t", Code: "ABCDEF"}); w.Code != http.StatusBadRequest {
		t.Errorf("both token and code = %d %s, want 400", w.Code, w.Body)
	}
	// Bad code -> 401; after 5 bad guesses -> 429 with Retry-After.
	for i := 0; i < 5; i++ {
		w := post(ServerAddRequest{Name: "a", URL: ts.URL, Code: "WRONG1", Fingerprint: fp})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("bad code attempt %d = %d %s, want 401", i+1, w.Code, w.Body)
		}
	}
	w := post(ServerAddRequest{Name: "a", URL: ts.URL, Code: "WRONG1", Fingerprint: fp})
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited = %d Retry-After=%q %s, want 429 with Retry-After", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

func TestAddServerRevokesOrphanSessionOnPostPairFailure(t *testing.T) {
	owner, code := pairingOwnerServer(t)
	cert := testCert(t)
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	ts := startTLS(t, "", cert, owner.Handler())
	h := newHub(t)

	// Force QUIC probe failure with UnsupportedProtocolError after POST /api/pair.
	h.peers.SetProbe(func(context.Context, peer.Server) error {
		return &peer.UnsupportedProtocolError{Server: "mb"}
	})
	b, _ := json.Marshal(ServerAddRequest{Name: "mb", URL: ts.URL, Code: code, Fingerprint: peer.Fingerprint(leaf)})
	w := h.do(http.MethodPost, "/api/servers", string(b))
	var er ErrorResponse
	_ = json.Unmarshal(w.Body.Bytes(), &er)
	if w.Code != http.StatusBadGateway || er.Code != ErrCodeUnsupportedProtocol {
		t.Fatalf("post-pair probe fail = %d %+v, want 502 unsupportedProtocol", w.Code, er)
	}
	// Newly minted peer session must have been revoked on the owner.
	for _, s := range owner.pairing.Sessions() {
		if s.RevokedAt == nil {
			t.Fatalf("orphan session survived post-pair failure: %+v", s)
		}
	}
}

func TestAddServerRejectsSelfPeer(t *testing.T) {
	cert := testCert(t)
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	h := newHub(t)
	h.SetToken("self-tok")
	ts := startTLS(t, "", cert, h.Handler())

	// Also confirm X-Loupe-Server-ID is present on /api/targets and /api/version.
	vreq := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	vreq.Header.Set("Authorization", "Bearer self-tok")
	vrec := httptest.NewRecorder()
	h.Handler().ServeHTTP(vrec, vreq)
	if vrec.Header().Get(HeaderServerID) != h.ServerID() {
		t.Fatalf("/api/version X-Loupe-Server-ID = %q, want %q", vrec.Header().Get(HeaderServerID), h.ServerID())
	}

	b, _ := json.Marshal(ServerAddRequest{Name: "myself", URL: ts.URL, Token: "self-tok", Fingerprint: peer.Fingerprint(leaf)})
	req := httptest.NewRequest(http.MethodPost, "/api/servers", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer self-tok")
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "own peer") {
		t.Fatalf("self-peer = %d %s, want 400 own peer", w.Code, w.Body)
	}
}

// peerLifeTarget wraps lifeTarget with an atomic boots flag so background peer
// polling (GET /api/targets calling BootsOnOpen) cannot race with Boot.
type peerLifeTarget struct {
	*lifeTarget
	boots   atomic.Bool
	bootUpF bool
}

func (p *peerLifeTarget) BootsOnOpen() bool { return p.boots.Load() }

func (p *peerLifeTarget) Boot(ctx context.Context) error {
	if p.bootUpF {
		p.boots.Store(false)
	}
	return p.lifeTarget.Boot(ctx)
}

func (p *peerLifeTarget) BootStatus(context.Context) target.BootStatus {
	return target.BootStatus{State: android.BootStateBooting, ProcessAlive: true, PID: 42}
}

func TestPeerBootShutdownAndDestructiveGuards(t *testing.T) {
	// Stand up an owner with a running AVD, a stopped simulator, and a claim book.
	ownerMgr := NewManager(target.Options{})
	avd := &peerLifeTarget{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: "avd:Pixel"}}}
	sim := &peerLifeTarget{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: "sim:UDID-1"}}, bootUpF: true}
	sim.boots.Store(true)
	ownerMgr.Register(avd)
	ownerMgr.Register(sim)
	t.Cleanup(ownerMgr.Shutdown)
	owner := NewServer(ownerMgr, fstest.MapFS{}, nil)
	owner.SetToken("tok")

	var endSeenBeforeOwner atomic.Bool
	var hubRef *hub

	// Wrap owner handler to inspect shutdown ordering and hop headers.
	var sawHop atomic.Bool
	ts := startTLS(t, "", testCert(t), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPeerHop) == "1" {
			sawHop.Store(true)
		}
		if r.URL.Path == "/api/devices/shutdown" && hubRef != nil {
			// By the time owner receives shutdown, hub's session must already be closed.
			if _, hasSess := hubRef.mgr.Session("mb/avd:Pixel"); !hasSess {
				endSeenBeforeOwner.Store(true)
			}
		}
		owner.Handler().ServeHTTP(w, r)
	}))

	h := newHub(t)
	hubRef = h
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	// Destructive peer actions: reset and delete must remain 422 notSupported.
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

	// GET /api/devices/boot forwards and returns BootStatus.
	if w := h.do(http.MethodGet, "/api/devices/boot?target=mb/avd:Pixel", ""); w.Code != http.StatusOK {
		t.Fatalf("GET boot status = %d %s", w.Code, w.Body)
	}
	if !sawHop.Load() {
		t.Error("expected X-Loupe-Peer-Hop: 1 on forwarded call")
	}

	// POST /api/devices/boot?wait=0 forwards and returns 202.
	sim.holdBoot = make(chan struct{})
	sim.bootEntered = make(chan struct{}, 1)
	w := h.do(http.MethodPost, "/api/devices/boot?target=mb/sim:UDID-1&wait=0", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("boot wait=0 = %d %s, want 202", w.Code, w.Body)
	}
	select {
	case <-sim.bootEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("background boot worker did not enter Boot")
	}
	close(sim.holdBoot)
	eventually(t, "background boot worker finished", func() bool {
		_, _, boots := ownerMgr.follow.watch()
		return len(boots) == 0
	})
	sim.holdBoot = nil
	sim.bootEntered = nil

	// Sync POST /api/devices/boot returns 200 with hub id and server rewritten.
	w = h.do(http.MethodPost, "/api/devices/boot?target=mb/sim:UDID-1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("sync boot = %d %s", w.Code, w.Body)
	}
	var booted TargetInfo
	_ = json.Unmarshal(w.Body.Bytes(), &booted)
	if booted.ID != "mb/sim:UDID-1" || booted.Server != "mb" {
		t.Fatalf("booted TargetInfo = %+v, want id=mb/sim:UDID-1 server=mb", booted)
	}

	// Boot timeout on owner passes through 504.
	sim.bootWaitsForCtx = true
	sim.bootErr = context.DeadlineExceeded
	w = h.do(http.MethodPost, "/api/devices/boot?target=mb/sim:UDID-1&wait=50ms", "")
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("boot timeout = %d %s, want 504", w.Code, w.Body)
	}
	sim.bootWaitsForCtx = false
	sim.bootErr = nil

	// Claim avd:Pixel on owner as agent "a"; another agent "b" gets 409 claimedBy on boot/shutdown,
	// while a human picker (no X-Loupe-Agent) overrides the claim and succeeds!
	if _, holder, err := owner.claims.take("avd:Pixel", "a", "sa", ""); holder != nil || err != nil {
		t.Fatalf("owner claim: %+v %v", holder, err)
	}
	reqB := httptest.NewRequest(http.MethodPost, "/api/devices/boot?target=mb/avd:Pixel", nil)
	reqB.Header.Set(HeaderAgent, "b")
	reqB.Header.Set(HeaderSession, "sb")
	wb := httptest.NewRecorder()
	h.h.ServeHTTP(wb, reqB)
	if wb.Code != http.StatusConflict || errCode(t, wb) != ErrCodeClaimed {
		t.Fatalf("other agent boot = %d %s, want 409 claimedBy", wb.Code, wb.Body)
	}

	// Open a fake stream on hub for mb/avd:Pixel to verify EndSession runs BEFORE owner shutdown.
	fakeDial := func(ctx context.Context, server, ownerID string, opts target.Options) (target.Stream, error) {
		return (&target.Synthetic{}).Open(ctx, opts)
	}
	h.mgr.SetPeerDialer(fakeDial)
	h.mgr.mu.Lock()
	h.mgr.targets["mb/avd:Pixel"] = target.NewPeerTarget("mb", "avd:Pixel", target.KindEmulator, "Pixel", fakeDial, h.mgr.peerCall)
	h.mgr.mu.Unlock()
	if _, err := h.mgr.Acquire(context.Background(), "mb/avd:Pixel"); err != nil {
		t.Fatalf("hub Acquire: %v", err)
	}

	// Human picker shutdown with save=1 (no agent header) overrides owner claim, closes hub session BEFORE calling owner, and rewrites TargetInfo.
	w = h.do(http.MethodPost, "/api/devices/shutdown?target=mb/avd:Pixel&save=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("human picker save+shutdown = %d %s", w.Code, w.Body)
	}
	if !endSeenBeforeOwner.Load() {
		t.Error("hub did not call EndSession before forwarding shutdown to owner")
	}
	if avd.warmSaves.Load() != 1 || avd.stops.Load() != 1 {
		t.Errorf("owner warmSaves=%d stops=%d, want 1 and 1", avd.warmSaves.Load(), avd.stops.Load())
	}
	var shut TargetInfo
	_ = json.Unmarshal(w.Body.Bytes(), &shut)
	if shut.ID != "mb/avd:Pixel" || shut.Server != "mb" {
		t.Fatalf("shutdown TargetInfo = %+v, want id=mb/avd:Pixel server=mb", shut)
	}

	// Owner shutdown failure lifts hub reopen guard (ClearEnded).
	avd.boots.Store(false)
	avd.stopErr = errors.New("stop boom")
	h.mgr.ClearShutDown("mb/avd:Pixel")
	w = h.do(http.MethodPost, "/api/devices/shutdown?target=mb/avd:Pixel", "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("failing shutdown = %d %s, want 502", w.Code, w.Body)
	}
	// Reopen guard must be cleared, so Acquire succeeds immediately without start=1.
	if _, err := h.mgr.Acquire(context.Background(), "mb/avd:Pixel"); err != nil {
		t.Fatalf("reopen guard not lifted after failed owner shutdown: %v", err)
	}
	h.mgr.EndSession("mb/avd:Pixel", "test")
}

func TestPeerInstallStreamingLargeBodyAndUninstall(t *testing.T) {
	const largeSize = 40 << 20 // 40 MiB (> 32 MiB callMaxBody)
	var seenQuery string
	var seenCT string
	var seenBytes int64
	var seenParts []string

	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc("/api/targets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"id":"avd:P","kind":"emulator","label":"P","available":true}]`)
	})
	ownerMux.HandleFunc("/api/install", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPeerHop) != "1" {
			http.Error(w, "missing hop", http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodDelete {
			writeJSON(w, http.StatusOK, UninstallResponse{
				Target:  r.URL.Query().Get("target"),
				OK:      true,
				Package: r.URL.Query().Get("package"),
			})
			return
		}
		seenQuery = r.URL.RawQuery
		seenCT = r.Header.Get("Content-Type")
		if strings.HasPrefix(seenCT, "multipart/") {
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var total int64
			var names []string
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				n, _ := io.Copy(io.Discard, p)
				total += n
				names = append(names, p.FileName())
			}
			seenBytes = total
			seenParts = names
			writeJSON(w, http.StatusUnprocessableEntity, InstallResponse{
				Target: r.URL.Query().Get("target"),
				Code:   "INSTALL_FAILED_VERSION_DOWNGRADE",
				Reason: "downgrade",
			})
			return
		}
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		seenBytes = n
		writeJSON(w, http.StatusOK, InstallResponse{
			Target: r.URL.Query().Get("target"),
			OK:     true,
			Bytes:  n,
		})
	})
	ts := startTLS(t, "", testCert(t), ownerMux)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	// 1. Raw 40 MiB streaming install (exceeds 32 MiB callMaxBody) + query flags + 200 rewrite.
	req := httptest.NewRequest(http.MethodPost, "/api/install?target=mb/avd:P&allowTest=1&downgrade=1&launch=1&timings=1", io.LimitReader(zeroReader{}, largeSize))
	req.ContentLength = largeSize
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("raw 40MiB install = %d %s", w.Code, w.Body)
	}
	if seenBytes != largeSize {
		t.Fatalf("owner received %d bytes, want %d", seenBytes, largeSize)
	}
	for _, want := range []string{"target=avd%3AP", "allowTest=1", "downgrade=1", "launch=1", "timings=1"} {
		if !strings.Contains(seenQuery, want) {
			t.Errorf("owner query %q missing %q", seenQuery, want)
		}
	}
	var ir InstallResponse
	_ = json.Unmarshal(w.Body.Bytes(), &ir)
	if ir.Target != "mb/avd:P" || !ir.OK {
		t.Fatalf("install response = %+v, want target=mb/avd:P ok=true", ir)
	}

	// 2. Multipart install -> 422 response rewrites target.
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("apk", "base.apk")
	_, _ = fw.Write([]byte("PK\x03\x04fake"))
	_ = mw.Close()
	mreq := httptest.NewRequest(http.MethodPost, "/api/install?target=mb/avd:P", &mpBuf)
	mreq.Header.Set("Content-Type", mw.FormDataContentType())
	mwRec := httptest.NewRecorder()
	h.h.ServeHTTP(mwRec, mreq)
	if mwRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("multipart 422 = %d %s", mwRec.Code, mwRec.Body)
	}
	if len(seenParts) != 1 || seenParts[0] != "base.apk" {
		t.Fatalf("multipart parts = %v", seenParts)
	}
	var ir422 InstallResponse
	_ = json.Unmarshal(mwRec.Body.Bytes(), &ir422)
	if ir422.Target != "mb/avd:P" || ir422.Code != "INSTALL_FAILED_VERSION_DOWNGRADE" {
		t.Fatalf("422 response = %+v", ir422)
	}

	// 3. DELETE /api/install forwards and rewrites target.
	dw := h.do(http.MethodDelete, "/api/install?target=mb/avd:P&package=com.example.app", "")
	if dw.Code != http.StatusOK {
		t.Fatalf("uninstall = %d %s", dw.Code, dw.Body)
	}
	var ur UninstallResponse
	_ = json.Unmarshal(dw.Body.Bytes(), &ur)
	if ur.Target != "mb/avd:P" || ur.Package != "com.example.app" || !ur.OK {
		t.Fatalf("uninstall response = %+v", ur)
	}
}

func TestPeerInstallUnknownLengthOverflowReturns413(t *testing.T) {
	origLimit := maxInstallBytes
	maxInstallBytes = 64 << 10 // 64 KiB for fast streaming overflow test
	t.Cleanup(func() { maxInstallBytes = origLimit })

	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc("/api/targets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"id":"avd:P","kind":"emulator","label":"P","available":true}]`)
	})
	ownerMux.HandleFunc("/api/install", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, InstallResponse{
			Target: r.URL.Query().Get("target"),
			OK:     true,
			Bytes:  n,
		})
	})
	ts := startTLS(t, "", testCert(t), ownerMux)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	// Unknown-length (ContentLength == -1) stream exceeding maxInstallBytes must
	// surface *http.MaxBytesError through peer.Client.DoStream and Server.peerStream
	// and answer 413 Request Entity Too Large (not 502 serverDown).
	overSize := maxInstallBytes + 32<<10
	req := httptest.NewRequest(http.MethodPost, "/api/install?target=mb/avd:P", io.LimitReader(zeroReader{}, overSize))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("unknown-length overflow = %d %s, want 413", w.Code, w.Body)
	}

	// Also confirm known-length overflow still returns 413 directly.
	knownReq := httptest.NewRequest(http.MethodPost, "/api/install?target=mb/avd:P", io.LimitReader(zeroReader{}, overSize))
	knownReq.ContentLength = overSize
	knownW := httptest.NewRecorder()
	h.h.ServeHTTP(knownW, knownReq)
	if knownW.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("known-length overflow = %d %s, want 413", knownW.Code, knownW.Body)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestPeerLaunchTerminateLogcatCrashesAndAuthAndLoops(t *testing.T) {
	var ownerAuthReject atomic.Bool
	var followCancelled atomic.Bool
	var lastInputBody []byte
	var mu sync.Mutex

	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc("/api/targets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"id":"sim:U1","kind":"simulator","label":"iPhone","available":true}]`)
	})
	ownerMux.HandleFunc("/api/input", func(w http.ResponseWriter, r *http.Request) {
		if ownerAuthReject.Load() {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastInputBody = b
		mu.Unlock()
		var req InputRequest
		_ = json.Unmarshal(b, &req)
		if req.Action == "launch" {
			writeJSON(w, http.StatusOK, InputResponse{OK: true, PID: 4242, Relaunched: req.Relaunch})
			return
		}
		writeJSON(w, http.StatusOK, InputResponse{OK: true})
	})
	ownerMux.HandleFunc("/api/logcat", func(w http.ResponseWriter, r *http.Request) {
		if ownerAuthReject.Load() {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Loupe-Pid", "999")
		w.Header().Set("X-Loupe-Package", "com.example.app")
		if r.URL.Query().Get("follow") == "1" {
			rc := http.NewResponseController(w)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "line1\n")
			_ = rc.Flush()
			<-r.Context().Done()
			followCancelled.Store(true)
			return
		}
		w.Header().Set(HeaderLogTruncated, "size")
		_, _ = io.WriteString(w, "dump-line tag="+r.URL.Query().Get("tag")+"\n")
	})
	const crashOK = "11111111-2222-3333-4444-555555555555"
	const crashMissing = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	ownerMux.HandleFunc("/api/crashes", func(w http.ResponseWriter, r *http.Request) {
		if ownerAuthReject.Load() {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, CrashList{
			Target:  r.URL.Query().Get("target"),
			Crashes: []target.CrashReport{{ID: crashOK, Process: "MyApp"}},
			Warning: "log skipped",
		})
	})
	ownerMux.HandleFunc("/api/crashes/", func(w http.ResponseWriter, r *http.Request) {
		if ownerAuthReject.Load() {
			http.Error(w, "revoked", http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/crashes/")
		if id == crashMissing {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "no crash report"})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "crash-body:"+id)
	})

	ts := startTLS(t, "", testCert(t), ownerMux)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	// 1. Launch with relaunch/args/env forwards and returns pid/relaunched.
	w := h.do(http.MethodPost, "/api/input?target=mb/sim:U1", `{"action":"launch","package":"com.example.app","relaunch":true,"args":["--debug"],"env":{"FOO":"1"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("launch = %d %s", w.Code, w.Body)
	}
	var lr InputResponse
	_ = json.Unmarshal(w.Body.Bytes(), &lr)
	if !lr.OK || lr.PID != 4242 || !lr.Relaunched {
		t.Fatalf("launch resp = %+v", lr)
	}
	mu.Lock()
	bodyStr := string(lastInputBody)
	mu.Unlock()
	if !strings.Contains(bodyStr, `"--debug"`) || !strings.Contains(bodyStr, `"FOO":"1"`) {
		t.Fatalf("forwarded launch body = %s", bodyStr)
	}

	// 2. Launch with `with` extensions returns 501 notSupported on peer target.
	w = h.do(http.MethodPost, "/api/input?target=mb/sim:U1", `{"action":"launch","package":"com.example.app","with":["ext"]}`)
	if w.Code != http.StatusNotImplemented || errCode(t, w) != ErrCodeNotSupported {
		t.Fatalf("launch with ext = %d %s, want 501 notSupported", w.Code, w.Body)
	}

	// 3. Terminate forwards cleanly.
	w = h.do(http.MethodPost, "/api/input?target=mb/sim:U1", `{"action":"terminate","package":"com.example.app"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("terminate = %d %s", w.Code, w.Body)
	}

	// 4. Logcat dump forwards query params + headers.
	w = h.do(http.MethodGet, "/api/logcat?target=mb/sim:U1&tag=MyTag", "")
	if w.Code != http.StatusOK ||
		w.Header().Get("X-Loupe-Pid") != "999" ||
		w.Header().Get("X-Loupe-Package") != "com.example.app" ||
		w.Header().Get(HeaderLogTruncated) != "size" ||
		!strings.Contains(w.Body.String(), "tag=MyTag") {
		t.Fatalf("logcat dump = %d hdr=%v body=%q", w.Code, w.Header(), w.Body.String())
	}

	// 5. Logcat follow streams incrementally and cancels owner when client disconnects.
	hubTS := httptest.NewServer(h.h)
	defer hubTS.Close()
	fctx, fcancel := context.WithCancel(context.Background())
	freq, _ := http.NewRequestWithContext(fctx, http.MethodGet, hubTS.URL+"/api/logcat?target=mb/sim:U1&follow=1", nil)
	fresp, err := http.DefaultClient.Do(freq)
	if err != nil {
		t.Fatalf("follow request: %v", err)
	}
	line, err := bufio.NewReader(fresp.Body).ReadString('\n')
	if err != nil || line != "line1\n" {
		t.Fatalf("follow first line = %q err=%v", line, err)
	}
	fcancel()
	_ = fresp.Body.Close()
	eventually(t, "owner follow cancelled on hub client disconnect", func() bool {
		return followCancelled.Load()
	})

	// 6. Crashes list rewrites target and preserves warning; crash item returns text/plain or 404.
	w = h.do(http.MethodGet, "/api/crashes?target=mb/sim:U1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("crashes = %d %s", w.Code, w.Body)
	}
	var cl CrashList
	_ = json.Unmarshal(w.Body.Bytes(), &cl)
	if cl.Target != "mb/sim:U1" || cl.Warning != "log skipped" || len(cl.Crashes) != 1 {
		t.Fatalf("crashes = %+v", cl)
	}
	w = h.do(http.MethodGet, "/api/crashes/"+crashOK+"?target=mb/sim:U1", "")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Body.String() != "crash-body:"+crashOK {
		t.Fatalf("crash item = %d ct=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	w = h.do(http.MethodGet, "/api/crashes/"+crashMissing+"?target=mb/sim:U1", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing crash = %d %s, want 404", w.Code, w.Body)
	}

	// 7. Loop prevention: X-Loupe-Peer-Hop: 1 hitting a PeerTarget -> 508 Loop Detected.
	loopReq := httptest.NewRequest(http.MethodGet, "/api/crashes?target=mb/sim:U1", nil)
	loopReq.Header.Set(HeaderPeerHop, "1")
	lw := httptest.NewRecorder()
	h.h.ServeHTTP(lw, loopReq)
	if lw.Code != http.StatusLoopDetected {
		t.Fatalf("peer hop loop = %d %s, want 508", lw.Code, lw.Body)
	}

	// 8. Owner ID containing '/' -> 400 Bad Request.
	h.mgr.mu.Lock()
	h.mgr.targets["mb/other/sim:X"] = target.NewPeerTarget("mb", "other/sim:X", target.KindSimulator, "Nested", nil, h.mgr.peerCall)
	h.mgr.mu.Unlock()
	if w := h.do(http.MethodGet, "/api/crashes?target=mb/other/sim:X", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("nested ownerID = %d %s, want 400", w.Code, w.Body)
	}

	// 9. Owner 401 maps to 502 peerAuthFailed (never 401!).
	ownerAuthReject.Store(true)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/input?target=mb/sim:U1", `{"action":"terminate","package":"com.example.app"}`},
		{http.MethodGet, "/api/logcat?target=mb/sim:U1", ""},
		{http.MethodGet, "/api/crashes?target=mb/sim:U1", ""},
		{http.MethodGet, "/api/crashes/" + crashOK + "?target=mb/sim:U1", ""},
	} {
		w := h.do(tc.method, tc.path, tc.body)
		if w.Code != http.StatusBadGateway || errCode(t, w) != ErrCodePeerAuthFailed {
			t.Errorf("owner 401 on %s %s = %d %s, want 502 %s", tc.method, tc.path, w.Code, w.Body, ErrCodePeerAuthFailed)
		}
	}
}

func TestPeerPollAuthFailureAndForwardedCertChanged(t *testing.T) {
	defer peer.SetTimings(20*time.Millisecond, 100*time.Millisecond, time.Minute)()
	var reject atomic.Bool
	cert1 := testCert(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/targets" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"sim:U1","kind":"simulator","label":"iPhone","available":true}]`)
			return
		}
		writeJSON(w, http.StatusOK, CrashList{Target: "sim:U1"})
	})
	ts := startTLS(t, "", cert1, handler)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	// Polling 401 marks peer down with authFailed: true.
	reject.Store(true)
	eventually(t, "peer marked down with authFailed", func() bool {
		var list []ServerInfo
		_ = json.Unmarshal(h.do(http.MethodGet, "/api/servers", "").Body.Bytes(), &list)
		return len(list) == 1 && list[0].State == "down" && list[0].AuthFailed
	})

	// Swapped certificate on forwarded call returns 502 certChanged.
	reject.Store(false)
	addr := ts.Listener.Addr().String()
	ts.Close()
	startTLS(t, addr, testCert(t), handler)
	w := h.do(http.MethodGet, "/api/crashes?target=mb/sim:U1", "")
	if w.Code != http.StatusBadGateway || errCode(t, w) != ErrCodeCertChanged {
		t.Fatalf("forwarded certChanged = %d %s, want 502 %s", w.Code, w.Body, ErrCodeCertChanged)
	}
}
