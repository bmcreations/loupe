package pairing

import (
	"os"
	"path/filepath"
	"testing"
)

// RevokeHeldShares, which a start runs, revokes held shares and everything
// under them, and leaves a share made without hold alone.
func TestRevokeHeldSharesSparesUnheldShares(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	s, _ := openAt(t, path)
	held := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true, Held: true})
	plain := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true})
	if !held.Share.Held || plain.Share.Held {
		t.Fatalf("held = %v, plain = %v", held.Share.Held, plain.Share.Held)
	}

	again, _ := openAt(t, path)
	revoked, err := again.RevokeHeldShares()
	if err != nil {
		t.Fatal(err)
	}
	if len(revoked) != 2 || !containsAll(revoked, held.Share.ID, held.Agent.ID) {
		t.Fatalf("revoked %v, want the held share and its agent", revoked)
	}
	if _, ok := again.Authenticate(held.AgentToken); ok {
		t.Fatal("the held share's agent token still works")
	}
	if _, ok := again.Authenticate(plain.AgentToken); !ok {
		t.Fatal("the unheld share's agent token stopped working")
	}
	if again, err := again.RevokeHeldShares(); err != nil || len(again) != 0 {
		t.Fatalf("second pass revoked %v, %v", again, err)
	}
}

// RevokeNow signs a share's sessions out even when the save fails, where
// Revoke rolls back: an owner who is gone cannot retry.
func TestRevokeNowKeepsTheRevokeWhenTheSaveFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	s, _ := openAt(t, filepath.Join(dir, "sessions.json"))
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true, Held: true})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if _, _, err := s.Revoke(g.Share.ID); err == nil {
		t.Fatal("Revoke saved into a read-only directory")
	}
	if _, ok := s.Authenticate(g.AgentToken); !ok {
		t.Fatal("Revoke kept a revoke it could not save")
	}
	revoked, ok, err := s.RevokeNow(g.Share.ID)
	if err == nil || !ok {
		t.Fatalf("RevokeNow = %v, %v; want found and the save's error", ok, err)
	}
	if !containsAll(revoked, g.Share.ID, g.Agent.ID) {
		t.Fatalf("revoked %v", revoked)
	}
	if _, ok := s.Authenticate(g.AgentToken); ok {
		t.Fatal("the agent token works after RevokeNow")
	}
	if row, _ := s.Get(g.Share.ID); row.RevokedAt == nil {
		t.Fatal("the share is not revoked in memory")
	}
}

func containsAll(ids []string, want ...string) bool {
	have := map[string]bool{}
	for _, id := range ids {
		have[id] = true
	}
	for _, w := range want {
		if !have[w] {
			return false
		}
	}
	return true
}
