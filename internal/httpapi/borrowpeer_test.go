package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/target/ios"
)

func borrowHub(t *testing.T, owner http.Handler) *Server {
	t.Helper()
	ts := startTLS(t, "", testCert(t), owner)
	h := newHub(t)
	if w := h.add(t, "mini", ts.URL, "tok"); w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	return h.Server
}

func TestBorrowPeerVersionGate(t *testing.T) {
	var posts atomic.Int32
	h := borrowHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts.Add(1)
		}
		if r.URL.Path == "/api/targets" {
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte(`{"capabilities":["claims"]}`))
	}))
	b := borrowCall(t, h, "a", "POST", "borrow", `{"server":"mini","target":"sim:AAAA-1111"}`, 501)
	if !strings.Contains(b.Error, "update loupe there") || posts.Load() != 0 {
		t.Fatal(b, posts.Load())
	}
}

func TestBorrowPeerRouting(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	for _, name := range []string{"any", "other/mini"} {
		borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111","server":"`+name+`"}`, 400)
	}
	borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111","server":"gone"}`, 502)
	borrowCall(t, s, "a", "GET", "borrow?id=gone/bor_test", "", 502)
	borrowCall(t, s, "a", "POST", "return", `{"target":"gone/sim:AAAA-1111"}`, 502)
	borrowCall(t, s, "a", "POST", "borrow", `{"target":"other/sim:A","server":"mini"}`, 400)
	r := httptest.NewRequest("GET", "/api/borrow?id=mini/bor_test", nil)
	r.Header.Set(HeaderAgent, "test")
	r.Header.Set(HeaderSession, "a")
	r.Header.Set(HeaderPeerHop, "1")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 508 || s.claims.held(lt.ID()) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestBorrowPeerOwnerRestart(t *testing.T) {
	dir := t.TempDir()
	owner, lt := borrowServer(t, dir)
	var current atomic.Pointer[Server]
	current.Store(owner)
	h := borrowHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/targets" {
			w.Write([]byte("[]"))
			return
		}
		if r.Header.Get(HeaderPeerHop) != "1" || r.Header.Get(HeaderAgent) != "test" || r.Header.Get(HeaderSession) == "" {
			t.Error("missing peer identity")
		}
		current.Load().Handler().ServeHTTP(w, r)
	}))
	a := borrowCall(t, h, "a", "POST", "borrow?wait=1m", `{"server":"mini","target":"mini/sim:AAAA-1111"}`, 202)
	if !strings.HasPrefix(a.ID, "mini/bor_") || a.Target != "" {
		t.Fatal(a)
	}
	b := waitBorrow(t, h, "a", a.ID, "ready")
	owner.borrowWork.Wait()
	if b.Target != "mini/"+lt.ID() || !owner.claims.heldBy(lt.ID(), "test", "a") {
		t.Fatal(b)
	}
	restarted, device := borrowServer(t, dir)
	current.Store(restarted)
	restarted.sweepBorrows()
	restarted.borrowWork.Wait()
	borrowCall(t, h, "b", "GET", "borrow?id="+a.ID, "", 404)
	borrowCall(t, h, "b", "POST", "return", `{"target":"`+b.Target+`"}`, 404)
	r := httptest.NewRequest("GET", "/api/borrow?server=mini", nil)
	r.Header.Set(HeaderAgent, "test")
	r.Header.Set(HeaderSession, "a")
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, r)
	var list []BorrowInfo
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 1 || list[0].ID != a.ID || list[0].Target != b.Target || list[0].State != "ready" {
		t.Fatal(w.Body.String())
	}
	for _, body := range []string{`{"target":"` + b.Target + `"}`, `{"id":"` + a.ID + `"}`} {
		got := borrowCall(t, h, "a", "POST", "return", body, 200)
		if got.ID != a.ID || got.Target != b.Target || got.State != "returned" || device.deletes.Load() != 0 || restarted.claims.held(lt.ID()) {
			t.Fatal(got)
		}
	}
}

func TestBorrowPeerInterruptedBoot(t *testing.T) {
	dir := t.TempDir()
	owner, lt := borrowServer(t, dir)
	b := borrowRow{BorrowInfo: BorrowInfo{ID: "bor_crash"}, Request: BorrowRequest{Target: lt.ID()}, Agent: "test", Session: "a", Booted: true}
	if !owner.assignBorrow(&b, nil) {
		t.Fatal("claim")
	}
	if err := owner.editBorrows(func(rows *[]borrowRow) bool { *rows = append(*rows, b); return true }); err != nil {
		t.Fatal(err)
	}
	restarted, device := borrowServer(t, dir)
	restarted.sweepBorrows()
	restarted.borrowWork.Wait()
	if restarted.claims.held(lt.ID()) || device.stops.Load() != 1 || device.deletes.Load() != 0 {
		t.Fatal("abandoned boot did not release and stop safely")
	}
	h := borrowHub(t, restarted.Handler())
	if got := borrowCall(t, h, "a", "GET", "borrow?id=mini/bor_crash", "", 200); got.State != "expired" {
		t.Fatal(got)
	}
}

func TestBorrowPeerCleanupPending(t *testing.T) {
	owner, device := borrowServer(t, t.TempDir())
	owner.devs.cfg.Manager = nil
	var name string
	owner.devs.run = func(ctx context.Context, env []string, tool string, args ...string) ([]byte, []byte, error) {
		name = args[2]
		return []byte("AAAA-1111"), nil, nil
	}
	owner.devs.listSims = func(context.Context) ([]ios.SimInfo, error) {
		return []ios.SimInfo{{UDID: "AAAA-1111", Name: name}}, nil
	}
	h := borrowHub(t, owner.Handler())
	b := borrowCall(t, h, "a", "POST", "borrow", `{"server":"mini","create":{"platform":"ios","os":"27.0","device":"iPhone 17"}}`, 202)
	waitBorrow(t, h, "a", b.ID, "ready")
	owner.borrowWork.Wait()
	device.deleteErr = errors.New("busy")
	body := `{"id":"` + b.ID + `"}`
	got := borrowCall(t, h, "a", "POST", "return", body, 502)
	if got.ID != b.ID || got.Target != "mini/"+device.ID() || got.Code != "cleanupPending" || !got.Disposable {
		t.Fatal(got)
	}
	device.deleteErr = nil
	name = "kept"
	got = borrowCall(t, h, "a", "POST", "return", body, 200)
	if got.State != "returned" || device.deletes.Load() != 1 || len(got.Kept) == 0 {
		t.Fatal(got)
	}
}
