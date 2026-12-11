package browserstack

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

func TestReconnectReturnsReplacementSessionID(t *testing.T) {
	var n int
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			n++
			cur := n
			p := newFakeProcess()
			go func() {
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-sess-"+strconv.Itoa(cur)+"\nConnected on 127.0.0.1:1557"+strconv.Itoa(cur)+"\n")
			}()
			return p, nil
		},
	}
	d := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k123"}),
		Runner:  runner,
	})
	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 9"})
	if err != nil || res.SessionID != "bs-sess-1" {
		t.Fatalf("Reserve = %q, %v", res.SessionID, err)
	}
	h1, err := d.Connect(context.Background(), res)
	if err != nil || h1.SessionID != "" {
		t.Fatalf("Connect 1 = %+v, %v; want no replacement", h1, err)
	}
	_ = h1.Close()
	h2, err := d.Connect(context.Background(), res)
	if err != nil {
		t.Fatalf("Connect 2: %v", err)
	}
	if h2.SessionID != "bs-sess-2" {
		t.Fatalf("replacement SessionID = %q, want bs-sess-2", h2.SessionID)
	}
	d.mu.Lock()
	_, stale := d.tunnels["bs-sess-1"]
	_, live := d.tunnels["bs-sess-2"]
	d.mu.Unlock()
	if stale || !live {
		t.Fatalf("tunnels keyed wrong: stale=%v live=%v", stale, live)
	}
	_ = h2.Close()
}

func TestAPIRefusesOffOriginRedirect(t *testing.T) {
	var leaked atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api-cloud.browserstack.com" {
			leaked.Store(true)
			return jsonResponse(http.StatusOK, `{}`), nil
		}
		resp := jsonResponse(http.StatusFound, "")
		resp.Header.Set("Location", "https://evil.example/automate/plan.json")
		return resp, nil
	})
	d := NewDriver(Config{HTTPClient: &http.Client{Transport: rt}, Getenv: emptyEnv})
	if _, _, err := d.apiGet(context.Background(), "/automate/plan.json", cloud.Credentials{Username: "u", AccessKey: "k123"}); err == nil {
		t.Fatal("apiGet followed an off-origin redirect")
	}
	if leaked.Load() {
		t.Fatal("credentials were sent to the redirect target")
	}
	if err := apiOrigins(DefaultBaseURL).Check("http://api-cloud.browserstack.com/x"); err == nil {
		t.Fatal("plain http to the default host was allowed")
	}
}

// A CLI that rejects the stop flag has stopped nothing, even when its usage
// text says "not found": the release stays retryable.
func TestReleaseUsageErrorIsNotStopped(t *testing.T) {
	for _, out := range []string{
		"error: option '--serial' not found",
		"Error: unknown flag: --serial (session not found)",
	} {
		runner := &fakeRunner{onRun: func(context.Context, string, []string, []string) ([]byte, []byte, error) {
			return nil, []byte(out), errors.New("exit status 2")
		}}
		d := NewDriver(Config{
			FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
			Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
			Runner:  runner,
		})
		res := cloud.TunnelReservation{SessionID: syntheticPrefix + "abc", Metadata: map[string]string{
			metaKeySyntheticSessionID: "true",
			metaKeySerial:             "localhost:15570",
		}}
		if err := d.Release(context.Background(), res); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("Release(%q) = %v, want ErrUpstream", out, err)
		}
	}
}
