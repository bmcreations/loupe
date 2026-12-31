package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func borrowServer(t *testing.T, dir string) (*Server, *lifeTarget) {
	t.Helper()
	s, lt := newLifeServer(t, "sim:AAAA-1111", nil)
	s.claims = newClaimBook(nil)
	wireBook(s.mgr, s.claims)
	s.flags = newFlagStore()
	s.txns = newTxnStore(nil)
	if err := s.SetClaimsPaths(filepath.Join(dir, "local.json"), filepath.Join(dir, "claims.json"), "here"); err != nil {
		t.Fatal(err)
	}
	s.devs = devServer(t, false, true).s.devs
	s.devs.listSims = func(context.Context) ([]ios.SimInfo, error) {
		return []ios.SimInfo{{UDID: "AAAA-1111", Name: "loupe-borrow-1234abcd"}}, nil
	}
	return s, lt
}

func borrowCall(t *testing.T, s *Server, session, method, path, body string, status int) BorrowInfo {
	t.Helper()
	r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	r.Header.Set(HeaderAgent, "test")
	r.Header.Set(HeaderSession, session)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
	}
	var out BorrowInfo
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func waitBorrow(t *testing.T, s *Server, session, id, state string) BorrowInfo {
	t.Helper()
	end := time.Now().Add(4 * time.Second)
	for {
		b := borrowCall(t, s, session, "GET", "borrow?id="+id, "", 200)
		if b.State == state {
			return b
		}
		if time.Now().After(end) || b.State == "failed" {
			t.Fatalf("want %s, got %+v", state, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBorrowOrderAndRunningReturn(t *testing.T) {
	dir := t.TempDir()
	s, lt := borrowServer(t, dir)
	if _, _, err := s.claims.take(lt.ID(), "test", "busy", ""); err != nil {
		t.Fatal(err)
	}
	req := `{"target":"sim:AAAA-1111"}`
	a := borrowCall(t, s, "a", "POST", "borrow?wait=1m", req, 202)
	b := borrowCall(t, s, "b", "POST", "borrow?wait=1m", req, 202)
	if a.State != "queued" || a.Position != 1 || b.Position != 2 {
		t.Fatal(a, b)
	}
	if st, err := os.Stat(filepath.Join(dir, "borrows.json")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	borrowCall(t, s, "b", "GET", "borrow?id="+a.ID, "", 404)
	borrowCall(t, s, "b", "POST", "return", `{"id":"`+a.ID+`"}`, 404)
	s.claims.release(lt.ID(), "test", "busy", false)
	s.sweepBorrows()
	waitBorrow(t, s, "a", a.ID, "ready")
	if !s.claims.heldBy(lt.ID(), "test", "a") {
		t.Fatal("wrong grant")
	}
	if r := borrowCall(t, s, "a", "POST", "return", req, 200); r.State != "returned" || lt.stops.Load() != 0 || lt.deletes.Load() != 0 {
		t.Fatal(r)
	}
	s.sweepBorrows()
	waitBorrow(t, s, "b", b.ID, "ready")
	borrowCall(t, s, "b", "POST", "return", req, 200)
}

func TestBorrowRestartAndSafety(t *testing.T) {
	for _, tc := range []struct {
		state, guard string
		deletes      int32
	}{
		{"creating", "", 1}, {"booting", "", 1}, {"returning", "", 1}, {"ready", "", 1},
		{"creating", "no-result", 0}, {"ready", "existing", 0}, {"ready", "renamed", 0}, {"ready", "identity", 0}, {"ready", "claimed", 0}, {"ready", "corrupt-claims", 0},
	} {
		t.Run(tc.state+tc.guard, func(t *testing.T) {
			dir := t.TempDir()
			row := borrowRow{BorrowInfo: BorrowInfo{ID: "bor_test", Target: "sim:AAAA-1111", State: tc.state, Disposable: true}, Name: "loupe-borrow-1234abcd", Created: "AAAA-1111", Session: "a", Agent: "test", Request: BorrowRequest{Create: &BorrowSpec{Platform: "ios"}}}
			switch tc.guard {
			case "no-result":
				row.Created = ""
				row.Target = ""
			case "existing":
				row.Request = BorrowRequest{Target: row.Target}
				row.Disposable = false
			case "renamed":
				row.Name = "loupe-borrow-00000000"
			case "identity":
				row.Created = "BBBB-2222"
			}
			if err := writeJSONFile(filepath.Join(dir, "borrows.json"), []borrowRow{row}); err != nil {
				t.Fatal(err)
			}
			s, lt := borrowServer(t, dir)
			if tc.guard == "claimed" {
				s.claims.take(row.Target, "another", "live", "")
			}
			if tc.guard == "corrupt-claims" {
				os.WriteFile(filepath.Join(dir, "claims.json"), []byte("{"), 0600)
			}
			s.sweepBorrows()
			s.borrowWork.Wait()
			if n := lt.deletes.Load(); n != tc.deletes {
				t.Fatalf("deleted %d times", n)
			}
			if tc.guard == "claimed" && !s.claims.heldBy(row.Target, "another", "live") {
				t.Fatal("lost live claim")
			}
		})
	}
}

func TestBorrowFifthQueues(t *testing.T) {
	dir := t.TempDir()
	s, _ := borrowServer(t, dir)
	if err := s.devs.slot.begin(&createJob{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		b := borrowCall(t, s, "a", "POST", "borrow", `{"create":{"platform":"ios","os":"27.0","device":"iPhone 17"}}`, 202)
		s.sweepBorrows()
		s.borrowWork.Wait()
		want := "creating"
		if i == 4 {
			want = "queued"
		}
		waitBorrow(t, s, "a", b.ID, want)
	}
}

func TestBorrowValidation(t *testing.T) {
	s, _ := borrowServer(t, t.TempDir())
	for _, body := range []string{`{}`, `{"target":"ios:phone"}`, `{"target":"peer/sim:A"}`, `{"target":"sim:A","match":{"platform":"ios"}}`, `{"target":"sim:A","snapshot":"../x"}`, `{"create":{"platform":"ios","os":"27.0","device":"wrong"}}`} {
		borrowCall(t, s, "a", "POST", "borrow", body, 400)
	}
	borrowCall(t, s, "", "GET", "borrow", "", 400)
	borrowCall(t, s, "a", "GET", "borrow?wait=26s", "", 400)
	borrowCall(t, s, "a", "POST", "borrow?wait=61m", "{}", 400)
}

type borrowSnapTarget struct {
	*lifeTarget
	target.Snapshotter
	entered chan string
	resume  chan struct{}
}

func (b *borrowSnapTarget) SnapshotKind() string { return "test" }

func (b *borrowSnapTarget) NeedsStreamReset(context.Context, string) bool { return false }

func (b *borrowSnapTarget) LoadSnapshot(_ context.Context, name string) error {
	b.entered <- name
	<-b.resume
	return nil
}

func TestBorrowStatesAndBootedReturn(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	lt.boots = true
	lt.holdBoot, lt.bootEntered = make(chan struct{}), make(chan struct{}, 1)
	snap := &borrowSnapTarget{lifeTarget: lt, entered: make(chan string, 1), resume: make(chan struct{})}
	s.mgr.Register(snap)
	a := borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111","snapshot":"saved"}`, 202)
	select {
	case <-lt.bootEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("missing boot")
	}
	waitBorrow(t, s, "a", a.ID, "booting")
	close(lt.holdBoot)
	select {
	case name := <-snap.entered:
		if name != "saved" {
			t.Fatal(name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing restore")
	}
	waitBorrow(t, s, "a", a.ID, "restoring")
	close(snap.resume)
	waitBorrow(t, s, "a", a.ID, "ready")
	borrowCall(t, s, "a", "POST", "return", `{"id":"`+a.ID+`"}`, 200)
	if lt.stops.Load() != 1 || lt.deletes.Load() != 0 || lt.saves.Load() != 0 || s.claims.held(lt.ID()) {
		t.Fatal("wrong cleanup")
	}
}

func TestBorrowCreateRetryAndExpiry(t *testing.T) {
	dir := t.TempDir()
	s, lt := borrowServer(t, dir)
	s.devs.cfg.Manager = nil
	var name string
	s.devs.run = func(ctx context.Context, env []string, tool string, args ...string) ([]byte, []byte, error) {
		name = args[2]
		return []byte("AAAA-1111"), nil, nil
	}
	s.devs.listSims = func(context.Context) ([]ios.SimInfo, error) {
		return []ios.SimInfo{{UDID: "AAAA-1111", Name: name}}, nil
	}
	b := borrowCall(t, s, "a", "POST", "borrow", `{"create":{"platform":"ios","os":"27.0","device":"iPhone 17"}}`, 202)
	s.borrowWork.Wait()
	waitBorrow(t, s, "a", b.ID, "ready")
	if !s.claims.list()[0].Disposable {
		t.Fatal("missing disposable claim")
	}
	lt.deleteErr = errors.New("busy")
	result := borrowCall(t, s, "a", "POST", "return", `{"id":"`+b.ID+`"}`, 502)
	if result.Code != "cleanupPending" || result.State != "returning" {
		t.Fatal(result)
	}
	s.sweepBorrows()
	s.borrowWork.Wait()
	if lt.deletes.Load() != 1 {
		t.Fatal("retried too early")
	}
	lt.deleteErr = nil
	if err := s.editBorrows(func(rows *[]borrowRow) bool { (*rows)[0].RetryAt = time.Time{}; return true }); err != nil {
		t.Fatal(err)
	}
	s.sweepBorrows()
	s.borrowWork.Wait()
	waitBorrow(t, s, "a", b.ID, "returned")
	if lt.deletes.Load() != 2 || s.claims.held(lt.ID()) {
		t.Fatal("retry did not finish")
	}
}

func TestBorrowMatchesRunningAndSkipsHandsOff(t *testing.T) {
	s, _ := borrowServer(t, t.TempDir())
	for id, state := range map[string]string{"A": "Shutdown", "B": "Booted"} {
		s.mgr.Register(ios.NewSimulator(ios.SimInfo{UDID: id, DeviceType: ip17, OSVersion: "27.0", State: state}, ""))
	}
	b := borrowRow{Request: BorrowRequest{Match: &BorrowSpec{Platform: "ios", Device: "iPhone 17", OS: "27.0"}}, Agent: "test", Session: "a"}
	if ids := s.borrowCandidates(b.Request); !slices.Equal(ids, []string{"sim:B", "sim:A"}) {
		t.Fatal(ids)
	}
	s.claims.setHandsOff("sim:B", true)
	if !s.assignBorrow(&b, nil) || b.Target != "sim:A" {
		t.Fatal(b)
	}
}

func TestBorrowQueueTimeoutAndFailure(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	s.claims.take(lt.ID(), "busy", "other", "")
	a := borrowCall(t, s, "a", "POST", "borrow?wait=1ns", `{"target":"sim:AAAA-1111"}`, 202)
	waitBorrow(t, s, "a", a.ID, "expired")
	b := borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111"}`, 202)
	waitBorrow(t, s, "a", b.ID, "failed")
}

func TestBorrowExistingDeviceChangesHands(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	lt.boots = true
	b := borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111"}`, 202)
	waitBorrow(t, s, "a", b.ID, "ready")
	s.claims.release(lt.ID(), "test", "a", false)
	if got, _, err := s.claims.take(lt.ID(), "test", "next", ""); err != nil || got == nil {
		t.Fatal(got, err)
	}
	s.sweepBorrows()
	s.borrowWork.Wait()
	r := borrowCall(t, s, "a", "GET", "borrow?id="+b.ID, "", 200)
	if r.State != "expired" || !s.claims.heldBy(lt.ID(), "test", "next") || lt.stops.Load() != 0 {
		t.Fatal(r)
	}
}

func TestBorrowCleanupRetryKeepsFailure(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	b := borrowRow{BorrowInfo: BorrowInfo{ID: "bor_failure", Target: lt.ID(), Disposable: true}, Name: "loupe-borrow-1234abcd", Created: "AAAA-1111", Agent: "test", Session: "a", Request: BorrowRequest{Create: &BorrowSpec{Platform: "ios"}}}
	if err := s.editBorrows(func(rows *[]borrowRow) bool { *rows = append(*rows, b); return true }); err != nil {
		t.Fatal(err)
	}
	lt.deleteErr = errors.New("busy")
	if err := s.failBorrow(&b, "bootFailed", "boot interrupted"); err != nil || b.Code != "cleanupPending" {
		t.Fatal(b, err)
	}
	lt.deleteErr = nil
	if err := s.runBorrow(&b, false); err != nil || b.State != "failed" || b.Code != "bootFailed" || b.Error != "boot interrupted" {
		t.Fatal(b, err)
	}
}

func TestBorrowSkipsAVDDeletedByAnotherServer(t *testing.T) {
	s, _ := borrowServer(t, t.TempDir())
	s.devs.cfg.AVDHome = t.TempDir()
	s.mgr.Register(newAVD("gone"))
	if ids := s.borrowCandidates(BorrowRequest{Match: &BorrowSpec{Platform: "android"}}); len(ids) != 0 {
		t.Fatal(ids)
	}
}

func TestBorrowCompetingSpareSweep(t *testing.T) {
	dir := t.TempDir()
	a, ta := borrowServer(t, dir)
	b, tb := borrowServer(t, dir)
	b.claims.self = "other"
	row := borrowRow{BorrowInfo: BorrowInfo{ID: "bor_concurrent", State: "returning", Disposable: true, Target: ta.ID()}, Request: BorrowRequest{Create: &BorrowSpec{Platform: "ios"}}, Name: "loupe-borrow-1234abcd", Created: "AAAA-1111", Agent: "test", Session: "a", Outcome: "returned"}
	if err := writeJSONFile(filepath.Join(dir, "borrows.json"), []borrowRow{row}); err != nil {
		t.Fatal(err)
	}
	var w sync.WaitGroup
	for _, s := range []*Server{a, b} {
		w.Go(func() { s.sweepBorrows(); s.borrowWork.Wait() })
	}
	w.Wait()
	if ta.deletes.Load()+tb.deletes.Load() != 1 {
		t.Fatal("delete count", ta.deletes.Load(), tb.deletes.Load())
	}
	result := borrowCall(t, b, "a", "GET", "borrow?id="+row.ID, "", 200)
	if result.State != "returned" {
		t.Fatal(result)
	}
}

func TestBorrowUnrelatedRequestRenews(t *testing.T) {
	s, lt := borrowServer(t, t.TempDir())
	now := time.Now()
	s.claims.now = func() time.Time { return now }
	row := borrowCall(t, s, "a", "POST", "borrow", `{"target":"sim:AAAA-1111"}`, 202)
	s.borrowWork.Wait()
	waitBorrow(t, s, "a", row.ID, "ready")
	moveClock(s, &now, 9*time.Minute)
	borrowCall(t, s, "a", "GET", "version", "", 200)
	moveClock(s, &now, 3*time.Minute)
	if !s.claims.heldBy(lt.ID(), "test", "a") {
		t.Fatal("lost renewed lease")
	}
	moveClock(s, &now, 8*time.Minute)
	if s.claims.held(lt.ID()) {
		t.Fatal("borrow did not lapse")
	}
	s.sweepBorrows()
	s.borrowWork.Wait()
	waitBorrow(t, s, "a", row.ID, "expired")
}
