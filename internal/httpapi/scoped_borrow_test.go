package httpapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target/ios"
)

func scopedBorrowFixture(t *testing.T) (*shareFixture, *lifeTarget) {
	t.Helper()
	dir := t.TempDir()
	s, lt := borrowServer(t, dir)
	s.token = "secret"
	if err := s.SetSessionsPath(filepath.Join(dir, "sessions.json")); err != nil {
		t.Fatal(err)
	}
	return &shareFixture{s: s, h: s.Handler()}, lt
}

func TestDisposableOnlyBorrow(t *testing.T) {
	f, lt := scopedBorrowFixture(t)
	s := f.s
	s.devs.cfg.Manager = nil
	var name string
	s.devs.run = func(ctx context.Context, env []string, tool string, args ...string) ([]byte, []byte, error) {
		name = args[2]
		return []byte("AAAA-1111"), nil, nil
	}
	s.devs.listSims = func(context.Context) ([]ios.SimInfo, error) {
		return []ios.SimInfo{{UDID: "AAAA-1111", Name: name}}, nil
	}
	const fields = `"prefixes":["sim:"],"disposableOnly":true,"noInstall":true`
	owner := scopedPair(t, f, "peer", "develop", fields)
	other := scopedPair(t, f, "agent", "develop", fields)
	check := func(who PairResponse, method, path, body string, status int) string {
		t.Helper()
		rec := pdo(f.h, call{method: method, path: "/api/" + path, body: body, auth: "Bearer " + who.Token, header: map[string]string{HeaderSession: owner.ID, HeaderAgent: "test"}})
		if rec.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, status)
		}
		return rec.Body.String()
	}
	const device = "claims?target=sim:AAAA-1111"
	const named = `{"target":"sim:AAAA-1111"}`
	check(owner, "GET", device, "", 403)
	for _, body := range []string{named, `{"match":{"platform":"ios"}}`, `{"create":{"platform":"android"}}`, `{"server":"mini","create":{"platform":"ios"}}`, `{"create":{"platform":"ios"},"snapshot":"saved"}`} {
		check(owner, "POST", "borrow", body, 403)
	}
	check(owner, "GET", "borrow?server=mini", "", 403)
	check(owner, "GET", "borrow?id=mini/bor_test", "", 403)
	check(owner, "POST", "return", `{"id":"mini/bor_test"}`, 403)
	check(owner, "POST", "return", `{"target":"mini/sim:AAAA-1111"}`, 403)
	check(owner, "POST", "borrow", `{"create":{"platform":"ios","os":"27.0","device":"iPhone 17"}}`, 202)
	s.borrowWork.Wait()
	var rows []borrowRow
	if err := readJSONFile(s.borrowPath(), &rows); err != nil || len(rows) != 1 || rows[0].State != "ready" {
		t.Fatal(err, rows)
	}
	b := rows[0]
	if b.Session != owner.ID {
		t.Fatal("wrong claim identity")
	}
	check(owner, "GET", device, "", 200)
	check(owner, "POST", "install?target="+lt.ID(), "", 403)
	check(owner, "POST", "input?target="+lt.ID(), `{"action":"launch","package":"com.example"}`, 403)
	check(other, "GET", device, "", 403)
	check(other, "GET", "borrow?id="+b.ID, "", 404)
	check(other, "POST", "return", named, 404)
	check(other, "POST", "return", `{"id":"`+b.ID+`"}`, 404)
	for _, path := range []string{"targets", "claims", "borrow"} {
		if !strings.Contains(check(owner, "GET", path, "", 200), lt.ID()) || strings.Contains(check(other, "GET", path, "", 200), lt.ID()) {
			t.Fatal(path)
		}
	}
	for _, mutate := range []func(*borrowRow){
		func(row *borrowRow) { row.Disposable = false },
		func(row *borrowRow) { row.Request.Create = nil },
		func(row *borrowRow) { row.Created = "BBBB-2222" },
		func(row *borrowRow) { row.State = "returning" },
		func(row *borrowRow) { row.Session = other.ID },
		func(row *borrowRow) { row.Since = row.Since.Add(1) },
	} {
		changed := b
		mutate(&changed)
		if err := s.saveBorrow(changed); err != nil {
			t.Fatal(err)
		}
		check(owner, "GET", device, "", 403)
	}
	if err := os.WriteFile(s.borrowPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(owner, "GET", device, "", 403)
	if err := writeJSONFile(s.borrowPath(), rows); err != nil {
		t.Fatal(err)
	}
	check(owner, "GET", device, "", 200)
	check(owner, "POST", "return", named, 200)
	if lt.deletes.Load() != 1 || s.claims.held(lt.ID()) {
		t.Fatal("disposable not returned")
	}
	check(owner, "GET", device, "", 403)
}

func TestScopedBorrowTarget(t *testing.T) {
	f, lt := scopedBorrowFixture(t)
	row := scopedPair(t, f, "agent", "develop", `"targets":["sim:AAAA-1111"]`)
	auth := "Bearer " + row.Token
	for _, body := range []string{`{"target":"sim:denied"}`, `{"target":"sim:AAAA-1111","snapshot":"saved"}`, `{"create":{"platform":"ios"}}`, `{"server":"mini","target":"sim:AAAA-1111"}`} {
		if w := pdo(f.h, call{method: "POST", path: "/api/borrow", auth: auth, body: body}); !isOutsideScope(w) {
			t.Fatal(body, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/api/borrow", "/api/return"} {
		w := pdo(f.h, call{method: "POST", path: path, auth: auth, body: `{"target":"sim:AAAA-1111"}`})
		f.s.borrowWork.Wait()
		if path == "/api/borrow" && (w.Code != 202 || !f.s.claims.heldBy(lt.ID(), "share", row.ID)) || path == "/api/return" && (w.Code != 200 || f.s.claims.held(lt.ID())) {
			t.Fatal(path, w.Code, w.Body)
		}
	}
}

func TestScopedBorrowPeerOwner(t *testing.T) {
	f, lt := scopedBorrowFixture(t)
	row := scopedPair(t, f, "peer", "develop", `"targets":["sim:AAAA-1111"]`)
	ts := startTLS(t, "", testCert(t), f.h)
	h := newHub(t)
	if w := h.add(t, "mini", ts.URL, row.Token); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	borrowCall(t, h.Server, "hub", "POST", "borrow", `{"server":"mini","target":"sim:denied"}`, 403)
	b := borrowCall(t, h.Server, "hub", "POST", "borrow", `{"server":"mini","target":"sim:AAAA-1111"}`, 202)
	f.s.borrowWork.Wait()
	ready := waitBorrow(t, h.Server, "hub", b.ID, "ready")
	if ready.Target != "mini/"+lt.ID() || !f.s.claims.heldBy(lt.ID(), "test", row.ID) {
		t.Fatal(ready)
	}
	borrowCall(t, h.Server, "hub", "POST", "return", `{"id":"`+b.ID+`"}`, 200)
}

func TestScopedBorrowQueue(t *testing.T) {
	f, lt := scopedBorrowFixture(t)
	s := f.s
	row := scopedPair(t, f, "agent", "develop", `"targets":["sim:AAAA-1111"]`)
	if _, _, err := s.claims.take(lt.ID(), "test", "busy", ""); err != nil {
		t.Fatal(err)
	}
	w := pdo(f.h, call{method: "POST", path: "/api/borrow?wait=1m", auth: "Bearer " + row.Token, body: `{"target":"sim:AAAA-1111"}`})
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var rows []borrowRow
	if err := readJSONFile(s.borrowPath(), &rows); err != nil || len(rows) != 1 || rows[0].Via == s.claims.self {
		t.Fatal("older sweeper could assign scoped job", err)
	}
	if _, ok, err := s.pairing.Revoke(row.ID); err != nil || !ok {
		t.Fatal("revoke", err)
	}
	s.claims.release(lt.ID(), "test", "busy", false)
	s.sweepBorrows()
	s.borrowWork.Wait()
	if err := readJSONFile(s.borrowPath(), &rows); err != nil || rows[0].State != "expired" || s.claims.held(lt.ID()) {
		t.Fatal("revoked job assigned", err, rows)
	}
}

func TestScopedBorrowMatchSkipsOutsideScope(t *testing.T) {
	f, _ := scopedBorrowFixture(t)
	s := f.s
	for _, id := range []string{"AAAA", "BBBB"} {
		s.mgr.Register(ios.NewSimulator(ios.SimInfo{UDID: id, Name: id}, ""))
	}
	row := scopedPair(t, f, "agent", "develop", `"targets":["sim:BBBB"]`)
	b := borrowRow{Via: scopedBorrowVia + s.claims.self, Agent: "test", Session: row.ID, Request: BorrowRequest{Match: &BorrowSpec{Platform: "ios"}}}
	if ids := s.borrowCandidates(b.Request); len(ids) != 2 || ids[0] != "sim:AAAA" {
		t.Fatal(ids)
	}
	if !s.assignBorrow(&b, nil) || b.Target != "sim:BBBB" || s.claims.held("sim:AAAA") {
		t.Fatal("wrong match", b)
	}
}
