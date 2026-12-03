package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The claim tool sends its wait, and sends again for a claim this process
// already holds, which renews it.
func TestTheClaimToolSendsItsWaitEachTime(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	for range 2 {
		if res := call(t, cs, "claim", map[string]any{"target": "dev1", "wait": "45"}); res.IsError {
			t.Fatalf("claim: %s", text(res))
		}
	}
	if got := count(fake, "POST /api/claims?target=dev1&wait=45s"); got != 2 {
		t.Fatalf("claims sent %d, want 2; requests: %v", got, fake.requests())
	}
}

func TestTheClaimToolWaitsAtMostAMinute(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "claim", map[string]any{"target": "dev1", "wait": "5m"})
	if !res.IsError || !strings.Contains(text(res), "at most 1m0s") {
		t.Fatalf("5m wait = %v %s", res.IsError, text(res))
	}
	if n := count(fake, "POST /api/claims"); n != 0 {
		t.Fatalf("an over-long wait was sent: %v", fake.requests())
	}
}

func TestAClaimWaitNeedsASession(t *testing.T) {
	c, err := NewClient("http://127.0.0.1:1", "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.SetSession("")
	if _, err := c.takeClaim(context.Background(), "dev1", time.Second, true); err == nil || !strings.Contains(err.Error(), "LOUPE_SESSION") {
		t.Fatalf("wait without a session = %v", err)
	}
}
