package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// sessionBook is a claims list for one target under one session that the
// test can change between calls, as the agent's own HTTP calls would. A POST
// takes the claim and a DELETE gives it back, as on the server.
type sessionBook struct {
	mu       sync.Mutex
	held     bool
	failList bool
}

func (b *sessionBook) set(held, failList bool) {
	b.mu.Lock()
	b.held, b.failList = held, failList
	b.mu.Unlock()
}

func (b *sessionBook) serve(fake *fakeLoupe, target, session string) {
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/claims" {
			return false
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			if b.failList {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			if !b.held {
				io.WriteString(w, `[]`)
				return true
			}
			io.WriteString(w, `[{"target":"`+target+`","agent":"claude","session":"`+session+`","since":"2026-11-28T00:00:00Z","idleMs":0}]`)
			return true
		case http.MethodPost:
			b.held = true
		case http.MethodDelete:
			b.held = false
		}
		return false
	}
}

func count(fake *fakeLoupe, prefix string) int {
	n := 0
	for _, r := range fake.requests() {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func sharedClient(t *testing.T, fake *fakeLoupe) *Client {
	t.Helper()
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	c, err := NewClient(ts.URL, "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.SetSharedSession("sess-1")
	return c
}

// The agent claims over HTTP, the tools drive under that claim, then the
// agent releases it over HTTP. The next tool call claims the target before
// it drives, and that claim is the tools' to give back on exit.
func TestASharedSessionClaimsAgainAfterTheAgentReleasesOverHTTP(t *testing.T) {
	const tg = "emulator-5554"
	fake := &fakeLoupe{}
	book := &sessionBook{held: true}
	book.serve(fake, tg, "sess-1")
	c := sharedClient(t, fake)
	ctx := context.Background()
	noop := func() (json.RawMessage, error) { return nil, nil }
	if _, err := c.drive(ctx, tg, noop); err != nil {
		t.Fatalf("first drive: %v", err)
	}
	before := count(fake, "POST /api/claims")
	book.set(false, false)
	var claimedFirst bool
	if _, err := c.drive(ctx, tg, func() (json.RawMessage, error) {
		claimedFirst = count(fake, "POST /api/claims") == before+1
		return nil, nil
	}); err != nil {
		t.Fatalf("drive after the release: %v", err)
	}
	if !claimedFirst {
		t.Errorf("drove without claiming the released target first; requests: %v", fake.requests())
	}
	c.ReleaseAll(ctx)
	if !seen(fake, "DELETE /api/claims?target="+tg) {
		t.Errorf("kept the claim the tools took after the release; requests: %v", fake.requests())
	}
}

// A claim the tools took stays theirs while the session still holds it, so
// a later call does not hand it to the agent and exit still gives it back.
func TestAClaimTheToolsTookStaysTheirsOnLaterCalls(t *testing.T) {
	const tg = "emulator-5554"
	fake := &fakeLoupe{}
	book := &sessionBook{}
	book.serve(fake, tg, "sess-1")
	c := sharedClient(t, fake)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := c.drive(ctx, tg, func() (json.RawMessage, error) { return nil, nil }); err != nil {
			t.Fatalf("drive %d: %v", i, err)
		}
	}
	if n := count(fake, "POST /api/claims"); n != 1 {
		t.Errorf("claimed %d times, want 1; requests: %v", n, fake.requests())
	}
	c.ReleaseAll(ctx)
	if !seen(fake, "DELETE /api/claims?target="+tg) {
		t.Errorf("kept the claim the tools took; requests: %v", fake.requests())
	}
}

// A claims list that fails to load says nothing about the claim, so the
// agent's own claim stays the agent's and is not released on exit.
func TestAFailedClaimsReadLeavesTheAgentsClaimWithTheAgent(t *testing.T) {
	const tg = "emulator-5554"
	fake := &fakeLoupe{}
	book := &sessionBook{held: true}
	book.serve(fake, tg, "sess-1")
	c := sharedClient(t, fake)
	ctx := context.Background()
	noop := func() (json.RawMessage, error) { return nil, nil }
	if _, err := c.drive(ctx, tg, noop); err != nil {
		t.Fatalf("first drive: %v", err)
	}
	book.set(true, true)
	if _, err := c.drive(ctx, tg, noop); err != nil {
		t.Fatalf("drive with the list failing: %v", err)
	}
	c.ReleaseAll(ctx)
	if seen(fake, "DELETE /api/claims") {
		t.Errorf("released the agent's own claim after a failed read; requests: %v", fake.requests())
	}
}

// Without a shared session, a claim that lapsed answers claimLapsed until
// the holder claims again. The refusal drops the remembered claim, so the
// next call claims before it drives instead of being refused for an hour.
func TestALapsedClaimIsClaimedAgainOnTheNextCall(t *testing.T) {
	var mu sync.Mutex
	lapsed := true
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/claims" && r.Method == http.MethodPost:
			lapsed = false
		case r.URL.Path == "/api/input" && lapsed:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"your claim on e lapsed","code":"claimLapsed"}`)
			return true
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()
	if res := call(t, cs, "tap", map[string]any{"target": "e", "x": 1, "y": 1}); res.IsError {
		t.Fatalf("first tap: %s", text(res))
	}
	mu.Lock()
	lapsed = true
	mu.Unlock()
	if res := call(t, cs, "tap", map[string]any{"target": "e", "x": 1, "y": 1}); !res.IsError || !strings.Contains(text(res), "claimLapsed") {
		t.Fatalf("tap after the lapse: %s", text(res))
	}
	if res := call(t, cs, "tap", map[string]any{"target": "e", "x": 1, "y": 1}); res.IsError {
		t.Fatalf("tap after the refusal: %s", text(res))
	}
	if n := count(fake, "POST /api/claims"); n != 2 {
		t.Errorf("claimed %d times, want 2: %v", n, fake.requests())
	}
}
