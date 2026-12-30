package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func TestPairLink(t *testing.T) {
	for _, tc := range []struct {
		scheme  string
		targets []string
		want    string
	}{
		{"https", nil, "https://mac.tail1.ts.net:18456/pair#code=K7QM-4XHT-9PZA"},
		{handsetScheme, []string{"avd:Pixel_7a"}, "loupe-handset://mac.tail1.ts.net:18456/pair?target=avd%3APixel_7a#code=K7QM-4XHT-9PZA"},
	} {
		if got := pairLink(tc.scheme, "mac.tail1.ts.net", "18456", tc.targets, "K7QM-4XHT-9PZA"); got != tc.want {
			t.Errorf("pairLink(%s) = %s, want %s", tc.scheme, got, tc.want)
		}
	}
}

// A token printed for a script must not pass as a paired phone.
func TestPairBearerIsMarkedAsAnAgent(t *testing.T) {
	for _, bearer := range []bool{true, false} {
		var minted httpapi.PairingRequest
		srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/pairings" {
				_ = json.NewDecoder(r.Body).Decode(&minted)
				_, _ = w.Write([]byte(`{"code":"ABCD-EFGH"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"s1","token":"lsn_test"}`))
		})))
		args := []string{"-url", srv.URL, "-token", "test"}
		if bearer {
			args = append(args, "-bearer")
		}
		code := runPair(args)
		srv.Close()
		if code != 0 || minted.Agent != bearer {
			t.Errorf("bearer=%v: exit %d, agent %v", bearer, code, minted.Agent)
		}
	}
}
