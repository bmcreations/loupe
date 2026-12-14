package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// stuckClaimServer is a server whose claims book is book, with one booted
// simulator that stuck(true) keeps from thawing: its .frozen marker is
// written and every process listing fails.
func stuckClaimServer(t *testing.T, book *claimBook, udid string) (s *Server, id string, stuck func(bool)) {
	t.Helper()
	m := NewManager(target.Options{})
	sim := bootedSim(t, m, udid)
	s = &Server{mgr: m, claims: book}
	marker := freezeFile(t, udid, ".frozen")
	stuck = func(on bool) {
		t.Helper()
		if !on {
			os.Remove(psFail)
			os.Remove(marker)
			return
		}
		for _, f := range []string{psFail, marker} {
			if err := os.WriteFile(f, []byte(`{"root":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { stuck(false) })
	return s, sim.ID(), stuck
}

// failThaw answers got's claim as the handlers do, with the simulator stuck,
// and returns the response.
func failThaw(t *testing.T, s *Server, id string, got *ClaimInfo) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/claims?target="+id, nil)
	s.claimTaken(w, r, id, got)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("claim on a stuck simulator: %d %s, want 502", w.Code, w.Body.String())
	}
	return w
}

// A claim's thaw that fails ends the claim it made, but not once the same
// session renewed it from another request while the thaw ran: that request
// was answered 200 and drives on the lease.
func TestAFailedClaimKeepsARenewalMadeDuringItsThaw(t *testing.T) {
	s, id, stuck := stuckClaimServer(t, newClaimBook(nil), "SIM-RB-RENEW")
	got, _, err := s.claims.take(id, "claude", "s1", "")
	if err != nil || got == nil {
		t.Fatalf("claim: got %+v err %v", got, err)
	}
	if again, _, err := s.claims.take(id, "claude", "s1", ""); err != nil || again == nil {
		t.Fatalf("renewal: got %+v err %v", again, err)
	}
	stuck(true)
	failThaw(t, s, id, got)
	if agent, _, held := s.claims.holderOf(id); !held || agent != "claude" {
		t.Fatal("the failed claim ended a renewal answered 200")
	}

	// Without the renewal the failed claim still ends its own lease.
	if _, _, _, err := s.claims.release(id, "claude", "s1", false); err != nil {
		t.Fatal(err)
	}
	stuck(false)
	got, _, _ = s.claims.take(id, "claude", "s1", "")
	stuck(true)
	failThaw(t, s, id, got)
	if _, _, held := s.claims.holderOf(id); held {
		t.Error("a failed claim left its lease")
	}
}

// A renewal through another server counts too: the rollback reads the file
// under its lock before it ends anything.
func TestAFailedClaimKeepsARenewalMadeThroughAnotherServer(t *testing.T) {
	a, b, _, _ := twoServers(t)
	s, id, stuck := stuckClaimServer(t, a, "SIM-RB-PEER")
	got, _, err := a.take(id, "claude", "s1", "")
	if err != nil || got == nil {
		t.Fatalf("claim: got %+v err %v", got, err)
	}
	if again, _, err := b.take(id, "claude", "s1", ""); err != nil || again == nil {
		t.Fatalf("renewal through b: got %+v err %v", again, err)
	}
	stuck(true)
	failThaw(t, s, id, got)
	if agent, _, held := b.holderOf(id); !held || agent != "claude" {
		t.Fatal("the failed claim through a ended the renewal through b")
	}
}

// A wait's grant that fails its thaw ends only that grant: a renewal from
// the same session after the grant stays.
func TestAFailedWaitGrantKeepsALaterRenewal(t *testing.T) {
	s, id, stuck := stuckClaimServer(t, newClaimBook(nil), "SIM-RB-WAIT")
	if _, _, err := s.claims.take(id, "other", "o1", ""); err != nil {
		t.Fatal(err)
	}
	type result struct {
		got *ClaimInfo
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, _, _, err := s.claims.wait(context.Background(), id, "claude", "s1", "", 5*time.Second)
		done <- result{got, err}
	}()
	waitFor(t, func() bool {
		s.claims.mu.Lock()
		defer s.claims.mu.Unlock()
		return len(s.claims.waiters(id)) == 1
	})
	if _, _, _, err := s.claims.release(id, "other", "o1", false); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil || res.got == nil {
		t.Fatalf("wait: got %+v err %v", res.got, res.err)
	}
	if again, _, err := s.claims.take(id, "claude", "s1", ""); err != nil || again == nil {
		t.Fatalf("renewal: got %+v err %v", again, err)
	}
	stuck(true)
	failThaw(t, s, id, res.got)
	if agent, _, held := s.claims.holderOf(id); !held || agent != "claude" {
		t.Fatal("the failed grant ended a later renewal")
	}
}

// A rollback that cannot get the lock says so in the 502, since the claim
// it meant to end stands until it lapses.
func TestAFailedClaimSaysWhenItsRollbackFailed(t *testing.T) {
	shortLockWait(t, 200*time.Millisecond)
	a, _, _, dir := twoServers(t)
	s, id, stuck := stuckClaimServer(t, a, "SIM-RB-BUSY")
	got, _, err := a.take(id, "claude", "s1", "")
	if err != nil || got == nil {
		t.Fatalf("claim: got %+v err %v", got, err)
	}
	unlock := holdClaimLock(t, filepath.Join(dir, "cache", "claims.json"))
	defer unlock()
	stuck(true)
	w := failThaw(t, s, id, got)
	if !strings.Contains(w.Body.String(), "could not be ended") {
		t.Errorf("502 body %s does not say the claim stands", w.Body.String())
	}
}
