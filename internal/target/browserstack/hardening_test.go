package browserstack

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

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
	real := cloud.TunnelReservation{SessionID: "bs-real-1", Model: "Pixel 8"}
	synthetic := cloud.TunnelReservation{SessionID: syntheticPrefix + "abc", Model: "Pixel 8", Metadata: map[string]string{
		metaKeySyntheticSessionID: "true",
		metaKeyDeviceID:           "udid-1",
	}}
	for _, tc := range []struct {
		res cloud.TunnelReservation
		out string
	}{
		{real, "error: option '--session-id' not found"},
		{real, "Error: unknown flag: --session-id (session not found)"},
		{synthetic, "error: unknown option '--device-id' (tunnel not found)"},
	} {
		runner := &fakeRunner{onRun: func(context.Context, string, []string, []string) ([]byte, []byte, error) {
			return nil, []byte(tc.out), errors.New("exit status 2")
		}}
		d := NewDriver(Config{
			FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
			Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
			Runner:  runner,
		})
		if err := d.Release(context.Background(), tc.res); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("Release(%q) = %v, want ErrUpstream", tc.out, err)
		}
	}
}
