package saucelabs

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

func TestReserveKeepsCreatedIDOnPollFailure(t *testing.T) {
	const secretKey = "secret-sauce-key-xyz"
	basic := base64.StdEncoding.EncodeToString([]byte("u:" + secretKey))
	cases := []struct {
		name string
		poll func() *http.Response
	}{
		{"http error", func() *http.Response {
			return jsonResponse(http.StatusInternalServerError, `{"message":"boom Basic `+basic+` `+secretKey+`"}`)
		}},
		{"malformed", func() *http.Response { return jsonResponse(http.StatusOK, `{not json`) }},
		{"different id", func() *http.Response { return jsonResponse(http.StatusOK, `{"id":"sess-other","state":"ACTIVE"}`) }},
		{"terminal", func() *http.Response { return jsonResponse(http.StatusOK, `{"id":"sess-1","state":"FAILED"}`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := newTestCredStore(t)
			_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: secretKey, Region: "us-west-1"})
			var deleted atomic.Bool
			drv := NewDriver(Config{
				Creds: cs, Getenv: mapGetenv(nil), PollInterval: time.Millisecond,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					switch r.Method {
					case http.MethodPost:
						return jsonResponse(http.StatusCreated, `{"id":"sess-1","state":"CREATING"}`), nil
					case http.MethodDelete:
						deleted.Store(r.URL.Path == "/v1/rdc/sessions/sess-1")
						return jsonResponse(http.StatusNoContent, ""), nil
					}
					return tc.poll(), nil
				}),
			})
			var recorded string
			ctx := cloud.WithReservationRecorder(context.Background(), func(r cloud.TunnelReservation) error {
				recorded = r.SessionID
				return nil
			})
			res, err := drv.Reserve(ctx, cloud.StartRequest{Model: "Pixel 9"})
			if err == nil {
				t.Fatal("Reserve succeeded, want error")
			}
			if res.SessionID != "sess-1" || recorded != "sess-1" {
				t.Fatalf("returned %q recorded %q, want sess-1 for both", res.SessionID, recorded)
			}
			if res.Metadata["account"] != "u" {
				t.Fatalf("account metadata = %q", res.Metadata["account"])
			}
			if tc.name != "terminal" && !deleted.Load() {
				t.Fatal("expected a best-effort DELETE of the created session")
			}
			if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), basic) {
				t.Fatalf("error leaked a secret: %q", err)
			}
		})
	}
}

func TestValidSessionIDRejectsDotSegments(t *testing.T) {
	for _, id := range []string{".", "..", "", "-x", "a/b"} {
		if validSessionID(id) {
			t.Errorf("validSessionID(%q) = true", id)
		}
	}
	if !validSessionID("sess.1") {
		t.Error("validSessionID(sess.1) = false")
	}
}

func TestReleaseRefusesOtherAccount(t *testing.T) {
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "new-user", AccessKey: "k123", Region: "us-west-1"})
	var calls atomic.Int32
	drv := NewDriver(Config{
		Creds: cs, Getenv: mapGetenv(nil),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return jsonResponse(http.StatusNotFound, ""), nil
		}),
	})
	err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: "s1", Metadata: map[string]string{"account": "old-user"}})
	if !errors.Is(err, cloud.ErrConflict) || calls.Load() != 0 {
		t.Fatalf("err = %v calls = %d, want ErrConflict and no request", err, calls.Load())
	}
	if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: "s1", Metadata: map[string]string{"account": "new-user"}}); err != nil {
		t.Fatalf("same-account 404 err = %v, want nil", err)
	}
}

func TestCredentialedRequestsRefuseOffOriginRedirects(t *testing.T) {
	for _, loc := range []string{"https://evil.example/v1/rdc/sessions", "http://api.us-west-1.saucelabs.com/v1/rdc/sessions"} {
		cs := newTestCredStore(t)
		_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k123", Region: "us-west-1"})
		var leaked atomic.Bool
		drv := NewDriver(Config{
			Creds: cs, Getenv: mapGetenv(nil),
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "api.us-west-1.saucelabs.com" || r.URL.Scheme != "https" {
					leaked.Store(true)
					return jsonResponse(http.StatusOK, `{}`), nil
				}
				resp := jsonResponse(http.StatusFound, "")
				resp.Header.Set("Location", loc)
				resp.Body = io.NopCloser(strings.NewReader(""))
				return resp, nil
			}),
		})
		if _, err := drv.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel"}); err == nil {
			t.Fatalf("redirect to %s: Reserve succeeded", loc)
		}
		if leaked.Load() {
			t.Fatalf("credentials followed a redirect to %s", loc)
		}
	}
}

func TestConnectEnvDropsUnrelatedVars(t *testing.T) {
	t.Setenv("UNRELATED_TOKEN", "do-not-forward")
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k123", Region: "us-west-1"})
	var gotEnv []string
	drv := NewDriver(Config{
		Creds: cs, Getenv: mapGetenv(nil),
		FindCLI: func(string) string { return "/bin/true" },
		StartTunnel: func(_ context.Context, _ string, _ []string, env []string) (*TunnelProcess, error) {
			gotEnv = env
			return &TunnelProcess{Output: io.NopCloser(strings.NewReader("ready on 127.0.0.1:15555\n")), Close: func() error { return nil }}, nil
		},
	})
	if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	joined := strings.Join(gotEnv, "\n")
	if strings.Contains(joined, "UNRELATED_TOKEN") || !strings.Contains(joined, EnvAccessKey+"=k123") {
		t.Fatalf("env = %v", gotEnv)
	}
}
