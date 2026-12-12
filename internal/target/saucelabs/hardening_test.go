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
	drv := NewDriver((&fakeADB{}).config(Config{
		Creds: cs, Getenv: mapGetenv(nil),
		FindCLI: func(string) string { return "/bin/true" },
		StartTunnel: func(_ context.Context, _ string, _ []string, env []string) (*TunnelProcess, error) {
			gotEnv = env
			return &TunnelProcess{Output: io.NopCloser(strings.NewReader("listening on 127.0.0.1:7001\nReady.\n")), Close: func() error { return nil }}, nil
		},
	}))
	if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1"}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	joined := strings.Join(gotEnv, "\n")
	if strings.Contains(joined, "UNRELATED_TOKEN") || !strings.Contains(joined, EnvAccessKey+"=k123") {
		t.Fatalf("env = %v", gotEnv)
	}
}

// A session that exists upstream must reach the manager for release even when
// an optional field in the create response does not decode.
func TestReserveRecordsIDBeforeDecodingOptionalFields(t *testing.T) {
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k", Region: "us-west-1"})
	var deleted atomic.Bool
	drv := NewDriver(Config{
		Creds: cs, Getenv: mapGetenv(nil), PollInterval: time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				deleted.Store(r.URL.Path == "/v1/rdc/sessions/sess-7")
				return jsonResponse(http.StatusNoContent, ""), nil
			}
			// expiresAt is a number, which the typed decode rejects.
			return jsonResponse(http.StatusCreated, `{"id":"sess-7","state":"ACTIVE","expiresAt":1893456000}`), nil
		}),
	})
	var recorded []string
	ctx := cloud.WithReservationRecorder(context.Background(), func(r cloud.TunnelReservation) error {
		recorded = append(recorded, r.SessionID)
		return nil
	})
	res, err := drv.Reserve(ctx, cloud.StartRequest{Model: "Pixel 9"})
	if err == nil {
		t.Fatal("Reserve succeeded, want a decode error")
	}
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream", err)
	}
	if res.SessionID != "sess-7" {
		t.Fatalf("returned session id %q, want sess-7", res.SessionID)
	}
	if len(recorded) != 1 || recorded[0] != "sess-7" {
		t.Fatalf("recorded = %v, want [sess-7]", recorded)
	}
	if !deleted.Load() {
		t.Fatal("expected a best-effort DELETE of the created session")
	}
}

func TestReserveWithoutValidIDRecordsNothing(t *testing.T) {
	for name, body := range map[string]string{
		"missing id": `{"state":"ACTIVE"}`,
		"numeric id": `{"id":42}`,
		"bad id":     `{"id":"a/b"}`,
		"not json":   `{nope`,
	} {
		t.Run(name, func(t *testing.T) {
			cs := newTestCredStore(t)
			_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k"})
			drv := NewDriver(Config{
				Creds: cs, Getenv: mapGetenv(nil),
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return jsonResponse(http.StatusCreated, body), nil
				}),
			})
			called := false
			ctx := cloud.WithReservationRecorder(context.Background(), func(cloud.TunnelReservation) error {
				called = true
				return nil
			})
			res, err := drv.Reserve(ctx, cloud.StartRequest{})
			if err == nil || res.SessionID != "" || called {
				t.Fatalf("res=%+v err=%v recorded=%v, want error with no reservation", res, err, called)
			}
		})
	}
}

func TestPreflight(t *testing.T) {
	withCLI := func(string) string { return "/usr/local/bin/access-api-connect" }
	noCLI := func(string) string { return "" }
	signedIn := func(t *testing.T) *cloud.CredStore {
		cs := newTestCredStore(t)
		_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k", Region: "us-west-1"})
		return cs
	}
	var calls atomic.Int32
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return jsonResponse(http.StatusOK, `{}`), nil
	})
	cases := []struct {
		name  string
		creds func(*testing.T) *cloud.CredStore
		cli   func(string) string
		req   cloud.StartRequest
		want  error
	}{
		{"ok", signedIn, withCLI, cloud.StartRequest{Model: "Pixel 9"}, nil},
		{"ok with scope", signedIn, withCLI, cloud.StartRequest{Scope: "eu-central-1"}, nil},
		{"cli missing", signedIn, noCLI, cloud.StartRequest{}, cloud.ErrNotInstalled},
		{"not signed in", newTestCredStore, withCLI, cloud.StartRequest{}, cloud.ErrNotSignedIn},
		{"ios platform", signedIn, withCLI, cloud.StartRequest{Platform: "ios"}, cloud.ErrBadRequest},
		{"bad scope", signedIn, withCLI, cloud.StartRequest{Scope: "mars-1"}, cloud.ErrBadRequest},
		{"adb missing", signedIn, withCLI, cloud.StartRequest{}, cloud.ErrNotInstalled},
		{"tunnel port held", signedIn, withCLI, cloud.StartRequest{}, cloud.ErrBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adb := &fakeADB{}
			cfg := adb.config(Config{Creds: tc.creds(t), Getenv: mapGetenv(nil), FindCLI: tc.cli, Transport: transport})
			switch tc.name {
			case "adb missing":
				cfg.FindADB = func(string) string { return "" }
			case "tunnel port held":
				cfg.ProbePort = func(string) error { return errors.New("address already in use") }
			}
			drv := NewDriver(cfg)
			err := drv.Preflight(context.Background(), tc.req)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Preflight: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("Preflight err = %v, want %v", err, tc.want)
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Preflight made %d HTTP calls, want 0 (it must not reserve)", n)
	}
}

// Through the manager, a failed preflight is returned from Start before any
// row exists and before any session is created.
func TestManagerStartRunsPreflightBeforeReserving(t *testing.T) {
	var posts atomic.Int32
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k"})
	m, err := NewProvider(Config{
		Creds: cs, Getenv: mapGetenv(nil),
		StatePath: t.TempDir() + "/state.json",
		FindCLI:   func(string) string { return "" },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				posts.Add(1)
			}
			return jsonResponse(http.StatusCreated, `{"id":"s","state":"ACTIVE"}`), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Start(context.Background(), cloud.StartRequest{Model: "Pixel 9"})
	if !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Start err = %v, want ErrNotInstalled", err)
	}
	if posts.Load() != 0 {
		t.Fatal("a session was created despite the failed preflight")
	}
	if ss, _ := m.Sessions(context.Background(), false); len(ss) != 0 {
		t.Fatalf("rows = %+v, want none", ss)
	}
}
