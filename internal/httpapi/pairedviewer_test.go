package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
)

func TestPairedTestViewer(t *testing.T) {
	s, _ := pairingServer(t)
	now := time.Now()
	live := pairing.Session{Kind: pairing.KindBearer, ExpiresAt: now.Add(time.Hour)}
	agent, scoped, revoked, expired, peer := live, live, live, live, live
	agent.Agent = true
	scoped.Scope = &pairing.Scope{Share: "share", NotAfter: live.ExpiresAt}
	revoked.RevokedAt = &now
	expired.ExpiresAt = now.Add(-time.Hour)
	peer.Kind = pairing.KindPeer

	for _, tc := range []struct {
		name string
		cred credential
		want bool
	}{
		{"master token", credential{method: credMaster}, false},
		{"paired phone", credential{method: credSession, session: &live}, true},
		{"agent", credential{method: credSession, session: &agent}, false},
		{"share", credential{method: credSession, session: &scoped}, false},
		{"revoked", credential{method: credSession, session: &revoked}, false},
		{"expired", credential{method: credSession, session: &expired}, false},
		{"peer", credential{method: credSession, session: &peer}, false},
		{"bound", credential{method: credSession, session: &live, bound: "share"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := withCred(httptest.NewRequest(http.MethodGet, "/", nil), tc.cred)
			if got := s.pairedTestViewer(r); got != tc.want {
				t.Fatalf("pairedTestViewer = %t, want %t", got, tc.want)
			}
		})
	}
}
