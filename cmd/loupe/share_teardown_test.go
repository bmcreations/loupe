package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/tunnel"
	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
)

// stallingServer fronts s and, once stall is raised, holds its share status
// polls (stall 1) or also its revokes (stall 2) without answering until the
// caller gives up: a server too slow to answer within the admin client's
// 15s timeout.
func stallingServer(t *testing.T, s *testServer) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	up, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(up) },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	stall, held := new(atomic.Int32), new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		poll := r.Method == http.MethodGet && r.URL.Path == "/api/shares"
		revoke := r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/shares/")
		if n := stall.Load(); (poll && n >= 1) || (revoke && n >= 2) {
			held.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Minute):
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, stall, held
}

// shareEndedAt reports, from the server itself, that a share is not live.
func shareEndedAt(t *testing.T, s *testServer, id string) bool {
	t.Helper()
	return !shareByID(t, s, id).Live
}

// TestShareTeardownBoundedBySlowServer: Ctrl-C while the server sits on a
// status poll, or on the poll and the revoke, still closes the share's
// streams within 2s. With only the poll stalled the revoke lands and the
// stream gets shareEnded as usual. With the revoke stalled too, closing the
// owner connection still revokes the share at the server within 2s, and
// since the CLI cannot confirm that through the stalled server, it says so
// instead of reporting a clean stop.
func TestShareTeardownBoundedBySlowServer(t *testing.T) {
	s := startTestServer(t)
	for _, mode := range []string{"poll", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			proxy, stall, held := stallingServer(t, s)
			fake := newFake(t, tunneltest.Behavior{})
			ctx, interrupt := context.WithCancel(context.Background())
			defer interrupt()
			rs, err := startShare(ctx, shareOptions{
				Server: proxy.URL, Token: testMaster, Label: "slow-" + mode, PollEvery: 50 * time.Millisecond,
				Tunnel: tunnel.Config{Binary: fake.Binary, HTTPClient: fake.Client(), Dir: t.TempDir()},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				interrupt()
				<-rs.Done()
				// A no-op once the owner connection closed; kept so a
				// failing run leaves nothing live.
				_, _ = s.master(t, "DELETE", "/api/shares/"+rs.Details.ID, nil)
			})
			e := newEdge(fake, rs.Details.PublicURL)
			rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ws := e.ws(t, rctx, "/ws?target=synthetic", map[string]string{"Authorization": "Bearer " + rs.Details.AgentToken})
			readUntilFrame(t, rctx, ws)

			if mode == "poll" {
				stall.Store(1)
			} else {
				stall.Store(2)
			}
			for until := time.Now().Add(3 * time.Second); held.Load() == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("no status poll reached the stalling server")
				}
			}
			type result struct {
				ended string
				at    time.Time
			}
			got := make(chan result, 1)
			go func() {
				ended, at := readUntilEnded(rctx, ws)
				got <- result{ended, at}
			}()
			began := time.Now()
			interrupt() // Ctrl-C, with a poll held at the server
			r := <-got
			if took := r.at.Sub(began); took > 2*time.Second {
				t.Fatalf("stream closed %v after Ctrl-C, want within 2s", took)
			}
			// Straight to the server, past the stall: the share is over
			// within 2s however the revoke fares.
			for !shareEndedAt(t, s, rs.Details.ID) {
				if time.Since(began) > 2*time.Second {
					t.Fatal("share still live at the server 2s after Ctrl-C")
				}
				time.Sleep(20 * time.Millisecond)
			}
			doneBy := 2 * time.Second
			if mode == "revoke" {
				doneBy = shareRevokeWait + shareConfirmWait + 2*time.Second
			}
			select {
			case <-rs.Done():
			case <-time.After(doneBy - time.Since(began)):
				t.Fatalf("teardown not done %v after Ctrl-C", doneBy)
			}
			if rs.Reason() != "stopped" || rs.Streams() != 0 {
				t.Fatalf("reason %q, streams %d", rs.Reason(), rs.Streams())
			}
			switch mode {
			case "poll":
				if r.ended != `{"reason":"shareEnded"}` {
					t.Errorf("ended %q, want shareEnded", r.ended)
				}
				if err := rs.Err(); err != nil {
					t.Errorf("Err after a clean revoke: %v", err)
				}
			case "revoke":
				if took := time.Since(began); took < shareRevokeWait-time.Second {
					t.Errorf("gave up on the revoke after %v", took)
				}
				err := rs.Err()
				if err == nil || !strings.Contains(err.Error(), "could not confirm share "+rs.Details.ID+" was revoked") ||
					!strings.Contains(err.Error(), "loupe sessions revoke "+rs.Details.ID) {
					t.Fatalf("Err = %v, want the unconfirmed revoke and how to finish it", err)
				}
				if strings.Contains(err.Error(), testMaster) || strings.Contains(err.Error(), rs.Details.AgentToken) {
					t.Fatal("Err carries a secret")
				}
			}
		})
	}
}

// TestShareEndedOutlivesTunnelLatency: the listener's streams reach zero
// while cloudflared still holds shareEnded, so teardown must not stop
// cloudflared at that moment or the viewer sees a bare disconnect. The same
// holds when the DELETE fails but closing the owner connection ended the
// share.
func TestShareEndedOutlivesTunnelLatency(t *testing.T) {
	s := startTestServer(t)
	t.Run("revoked", func(t *testing.T) { testShareEndedLatency(t, s, false) })
	t.Run("revoke fails", func(t *testing.T) { testShareEndedLatency(t, s, true) })
}

func testShareEndedLatency(t *testing.T, s *testServer, failRevoke bool) {
	up, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(up) },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	var share atomic.Pointer[runningShare]
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failRevoke && r.Method == http.MethodDelete {
			// Fail only once the owner connection has ended the stream.
			for share.Load().Streams() != 0 && r.Context().Err() == nil {
				time.Sleep(time.Millisecond)
			}
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	fake := newFake(t, tunneltest.Behavior{Latency: 100 * time.Millisecond})
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	rs, err := startShare(ctx, shareOptions{
		Server: front.URL, Token: testMaster, Label: "latency", PollEvery: 50 * time.Millisecond,
		Tunnel: tunnel.Config{Binary: fake.Binary, HTTPClient: fake.Client(), Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	share.Store(rs)
	t.Cleanup(func() {
		interrupt()
		<-rs.Done()
	})
	e := newEdge(fake, rs.Details.PublicURL)
	rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ws := e.ws(t, rctx, "/ws?target=synthetic", map[string]string{"Authorization": "Bearer " + rs.Details.AgentToken})
	readUntilFrame(t, rctx, ws)

	began := time.Now()
	interrupt()
	ended, at := readUntilEnded(rctx, ws)
	if ended != `{"reason":"shareEnded"}` {
		t.Errorf("ended %q, want shareEnded", ended)
	}
	if took := at.Sub(began); took > 2*time.Second {
		t.Errorf("stream closed %v after Ctrl-C, want within 2s", took)
	}
}
