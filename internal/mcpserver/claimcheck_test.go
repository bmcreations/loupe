package mcpserver

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func count(fake *fakeLoupe, prefix string) int {
	n := 0
	for _, r := range fake.requests() {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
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
