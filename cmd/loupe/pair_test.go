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

func TestScopedPairStopsBeforeMintOnOlderServer(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{"capabilities":["claims"]}`))
	})))
	defer srv.Close()
	if exit := runPair([]string{"--url", srv.URL, "--token", "test", "--agent", "--prefix", "sim:", "--perm", "develop", "--no-install"}); exit != 1 || len(paths) != 1 || paths[0] != "/api/version" {
		t.Fatalf("exit %d, requests %v", exit, paths)
	}
}

func TestScopedPairUsesDedicatedRoute(t *testing.T) {
	for _, kind := range []string{"agent", "peer"} {
		var minted httpapi.ScopedPairingRequest
		redeemed := false
		srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				_, _ = w.Write([]byte(`{"capabilities":["scoped-tokens","scoped-disposable"]}`))
			case "/api/pairings/scoped":
				if err := json.NewDecoder(r.Body).Decode(&minted); err != nil {
					t.Error(err)
				}
				_, _ = w.Write([]byte(`{"code":"test","scope":{"disposableOnly":true,"perm":"develop","targets":["dev"]}}`))
			case "/api/pair":
				var p httpapi.PairRequest
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
				}
				redeemed = p.Kind == "bearer" && p.Code == "test"
				_, _ = w.Write([]byte(`{"token":"lsn_test"}`))
			default:
				t.Errorf("unexpected request to %s", r.URL.Path)
			}
		})))
		exit := runPair([]string{"--url", srv.URL, "--token", "test", "--" + kind, "--target", "dev", "--prefix", "sim:", "--perm", "develop", "--no-install", "--disposable-only", "--ttl", "2h"})
		srv.Close()
		if exit != 0 || minted.Kind != kind || minted.Perm != "develop" || !minted.NoInstall || !minted.DisposableOnly || minted.TTLSeconds != 7200 || len(minted.Targets) != 1 || len(minted.Prefixes) != 1 || redeemed != (kind == "agent") {
			t.Errorf("%s: exit %d, request %+v, redeemed %t", kind, exit, minted, redeemed)
		}
	}
}

func TestDisposablePairStopsBeforeMintOnScopedOnlyServer(t *testing.T) {
	srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"capabilities":["borrow","scoped-tokens"]}`))
	})))
	defer srv.Close()
	if exit := runPair([]string{"--url", srv.URL, "--token", "test", "--agent", "--prefix", "sim:", "--perm", "develop", "--disposable-only"}); exit != 1 {
		t.Fatal(exit)
	}
}
