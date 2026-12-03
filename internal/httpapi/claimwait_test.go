package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fastWaitTick makes a wait look at the files every few milliseconds.
func fastWaitTick(t *testing.T) {
	t.Helper()
	was := claimWaitTick
	claimWaitTick = 5 * time.Millisecond
	t.Cleanup(func() { claimWaitTick = was })
}

// waitReq starts POST /api/claims?wait= and answers on the channel when it
// ends. ctx ends it as a client hanging up would.
func waitReq(ctx context.Context, s *Server, query string, hdr map[string]string) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/claims?"+query, strings.NewReader(""))
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		s.handleClaims(w, r)
		out <- w
	}()
	return out
}

func answer(t *testing.T, ch <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(3 * time.Second):
		t.Fatal("the wait never answered")
		return nil
	}
}

func notAnswered(t *testing.T, ch <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case rec := <-ch:
		t.Fatalf("the wait answered early: %d %s", rec.Code, rec.Body.String())
	case <-time.After(50 * time.Millisecond):
	}
}

func as(agent, session string) map[string]string {
	return map[string]string{HeaderAgent: agent, HeaderSession: session}
}

// waitersOf is the line for id, by session, as GET /api/claims shows it.
func waitersOf(s *Server, id string) []string {
	var out []string
	for _, c := range s.claims.list() {
		if c.Target != id {
			continue
		}
		for _, w := range c.Waiters {
			out = append(out, w.Session)
		}
	}
	return out
}

func inLine(t *testing.T, s *Server, id string, sessions ...string) {
	t.Helper()
	want := strings.Join(sessions, ",")
	eventually(t, "line "+want, func() bool { return strings.Join(waitersOf(s, id), ",") == want })
}

func claimedTo(t *testing.T, rec *httptest.ResponseRecorder, session string) {
	t.Helper()
	var got ClaimInfo
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Session != session {
		t.Fatalf("want the claim for %s, got %d %s", session, rec.Code, rec.Body.String())
	}
}

// moveClock moves the test clock under the book's lock, since waits read it.
func moveClock(s *Server, now *time.Time, d time.Duration) {
	s.claims.mu.Lock()
	*now = now.Add(d)
	s.claims.mu.Unlock()
}

func TestAWaitOnAFreeTargetClaimsItAtOnce(t *testing.T) {
	s, _ := claimServer(t)
	claimedTo(t, answer(t, waitReq(t.Context(), s, "target=dev1&wait=1m", as("a", "sa"))), "sa")
}

func TestAWaitIsGrantedTheClaimWhenItsHolderReleases(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	notAnswered(t, b)

	// The holder's refusal to a third agent names who waits.
	rec := claimReq(s, http.MethodPost, "target=dev1", "", as("c", "sc"))
	if e := decodeErr(t, rec); e.Code != ErrCodeClaimed || len(e.Claim.Waiters) != 1 || e.Claim.Waiters[0].Agent != "b" {
		t.Fatalf("refusal = %d %s", rec.Code, rec.Body.String())
	}

	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	claimedTo(t, answer(t, b), "sb")
	if got := waitersOf(s, "dev1"); len(got) != 0 {
		t.Fatalf("granted waiter still in line: %v", got)
	}
}

// A lapse is noticed by whoever reads the book first. A plain claim that
// notices it must not take the target from the agent waiting for it.
func TestAWaiterWinsALapsedClaimOverAPlainClaim(t *testing.T) {
	was := claimWaitTick
	claimWaitTick = time.Hour // only the plain claim may notice the lapse
	t.Cleanup(func() { claimWaitTick = was })
	s, now := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	moveClock(s, now, claimLease+time.Second)

	rec := claimReq(s, http.MethodPost, "target=dev1", "", as("c", "sc"))
	if e := decodeErr(t, rec); rec.Code != http.StatusConflict || e.Claim == nil || e.Claim.Session != "sb" {
		t.Fatalf("plain claim after the lapse = %d %s", rec.Code, rec.Body.String())
	}
	claimedTo(t, answer(t, b), "sb")
}

func TestWaitersAreServedInTheOrderTheyCame(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	c := waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))
	inLine(t, s, "dev1", "sb", "sc")

	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	claimedTo(t, answer(t, b), "sb")
	notAnswered(t, c)
	inLine(t, s, "dev1", "sc")

	claimReq(s, http.MethodDelete, "target=dev1", "", as("b", "sb"))
	claimedTo(t, answer(t, c), "sc")
}

// A wait that runs out keeps its place for claimWaitGrace, so waiting again
// keeps its turn ahead of agents that came after it.
func TestAWaitThatRunsOutKeepsItsPlaceForAWhile(t *testing.T) {
	fastWaitTick(t)
	s, now := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	rec := answer(t, waitReq(t.Context(), s, "target=dev1&wait=0.05", as("b", "sb")))
	if e := decodeErr(t, rec); rec.Code != http.StatusConflict || e.Code != ErrCodeClaimed || e.Claim == nil || e.Claim.Session != "sa" {
		t.Fatalf("run-out wait = %d %s", rec.Code, rec.Body.String())
	}
	c := waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))
	inLine(t, s, "dev1", "sb", "sc")

	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	notAnswered(t, b)
	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	claimedTo(t, answer(t, b), "sb")
	notAnswered(t, c)

	// Past the grace, a waiter that left is out of line.
	ctx, hangUp := context.WithCancel(t.Context())
	d := waitReq(ctx, s, "target=dev1&wait=1m", as("d", "sd"))
	inLine(t, s, "dev1", "sc", "sd")
	hangUp()
	answer(t, d)
	moveClock(s, now, claimWaitGrace)
	inLine(t, s, "dev1", "sc")
}

// A caller whose wait ran out and who then claims the target plainly is not
// left in line behind its own claim.
func TestAPlainClaimTakesTheCallersPlaceOutOfLine(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	answer(t, waitReq(t.Context(), s, "target=dev1&wait=0.05", as("b", "sb")))
	inLine(t, s, "dev1", "sb")
	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	if rec := claimReq(s, http.MethodPost, "target=dev1", "", as("b", "sb")); rec.Code != http.StatusOK {
		t.Fatalf("plain claim = %d %s", rec.Code, rec.Body.String())
	}
	inLine(t, s, "dev1")
}

// A waiter that hung up is skipped, so the target does not go to a dead
// connection.
func TestAHungUpWaiterIsPassedOver(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	ctx, hangUp := context.WithCancel(t.Context())
	b := waitReq(ctx, s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	c := waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))
	inLine(t, s, "dev1", "sb", "sc")
	hangUp()
	if rec := answer(t, b); rec.Body.Len() != 0 {
		t.Fatalf("hung-up wait wrote %d %s", rec.Code, rec.Body.String())
	}

	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	claimedTo(t, answer(t, c), "sc")
}

// A second wait from the same session takes the first one's place, and the
// first is told so.
func TestASecondWaitFromASessionReplacesItsFirst(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	first := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	c := waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))
	inLine(t, s, "dev1", "sb", "sc")

	second := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	rec := answer(t, first)
	if e := decodeErr(t, rec); rec.Code != http.StatusConflict || e.Code != ErrCodeClaimed || !strings.Contains(e.Error, "newer wait") {
		t.Fatalf("replaced wait = %d %s", rec.Code, rec.Body.String())
	}
	inLine(t, s, "dev1", "sb", "sc")
	claimReq(s, http.MethodDelete, "target=dev1", "", as("a", "sa"))
	claimedTo(t, answer(t, second), "sb")
	notAnswered(t, c)
}

func TestADroppedTargetEndsItsWaits(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	s.claims.drop("dev1", "deleted")
	if rec := answer(t, b); rec.Code != http.StatusNotFound {
		t.Fatalf("wait on a dropped target = %d %s", rec.Code, rec.Body.String())
	}
	if s.claims.held("dev1") {
		t.Fatal("a dropped target was granted to its waiter")
	}
}

func TestHandsOffEndsAWaitAndRefusesANewOne(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	if err := s.claims.setHandsOff("dev1", true); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*httptest.ResponseRecorder{
		answer(t, b),
		answer(t, waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))),
	} {
		if e := decodeErr(t, rec); rec.Code != http.StatusConflict || e.Code != ErrCodeHandsOff {
			t.Fatalf("wait on hands off = %d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestAShutdownEndsEveryWait(t *testing.T) {
	fastWaitTick(t)
	s, _ := claimServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", as("a", "sa"))
	b := waitReq(t.Context(), s, "target=dev1&wait=1m", as("b", "sb"))
	inLine(t, s, "dev1", "sb")
	s.EndClaimWaits()
	if rec := answer(t, b); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("wait at shutdown = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	// A wait that starts after the shutdown began ends at once too.
	if rec := answer(t, waitReq(t.Context(), s, "target=dev1&wait=1m", as("c", "sc"))); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("wait after shutdown = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAWaitNeedsASessionAndAWaitInRange(t *testing.T) {
	s, _ := claimServer(t)
	for _, c := range []struct {
		query string
		hdr   map[string]string
	}{
		{"target=dev1&wait=1m", map[string]string{HeaderAgent: "a"}},
		{"target=dev1&wait=61m", as("a", "sa")},
		{"target=dev1&wait=soon", as("a", "sa")},
		{"target=dev1&wait=-1s", as("a", "sa")},
	} {
		if rec := claimReq(s, http.MethodPost, c.query, "", c.hdr); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %v = %d %s", c.query, c.hdr, rec.Code, rec.Body.String())
		}
	}
	if s.claims.held("dev1") {
		t.Fatal("a refused wait claimed the target")
	}
}

// A release through another server sharing the claims file reaches a waiter
// on this one by its look at the file.
func TestAWaitSeesAReleaseThroughAnotherServer(t *testing.T) {
	fastWaitTick(t)
	a, b, _, _ := twoServers(t)
	a.take("avd:x", "claude", "s1", "")
	type result struct {
		got    *ClaimInfo
		reason string
	}
	done := make(chan result, 1)
	go func() {
		got, _, reason, _ := b.wait(t.Context(), "avd:x", "claude", "s2", "", time.Minute)
		done <- result{got, reason}
	}()
	eventually(t, "s2 in line on b", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.waiters("avd:x")) == 1
	})
	a.release("avd:x", "claude", "s1", false)
	select {
	case r := <-done:
		if r.got == nil || r.got.Session != "s2" {
			t.Fatalf("wait through b = %+v %q", r.got, r.reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("b's waiter never saw a's release")
	}
	if _, holder, _ := a.take("avd:x", "claude", "s3", ""); holder == nil || holder.Session != "s2" {
		t.Fatalf("a does not see the granted claim: %+v", holder)
	}
}
