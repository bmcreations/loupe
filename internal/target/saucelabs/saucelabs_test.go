package saucelabs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestCredStore(t *testing.T) *cloud.CredStore {
	t.Helper()
	cs, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "cloud-credentials.json"))
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	return cs
}

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestMeta(t *testing.T) {
	drv := NewDriver(Config{Getenv: mapGetenv(nil)})
	meta := drv.Meta()
	if meta.ID != "saucelabs" {
		t.Fatalf("Meta.ID = %q, want saucelabs", meta.ID)
	}
	if !meta.Experimental {
		t.Fatal("Meta.Experimental = false, want true")
	}
	if meta.Label != "Sauce Labs" {
		t.Fatalf("Meta.Label = %q, want Sauce Labs", meta.Label)
	}
	if meta.Kind != cloud.KindADBTunnel {
		t.Fatalf("Meta.Kind = %q, want %q", meta.Kind, cloud.KindADBTunnel)
	}
	if len(meta.Platforms) != 1 || meta.Platforms[0] != "android" {
		t.Fatalf("Meta.Platforms = %+v, want [android]", meta.Platforms)
	}
	if len(meta.AuthModes) != 1 || meta.AuthModes[0] != cloud.AuthAPIKey {
		t.Fatalf("Meta.AuthModes = %+v, want [%s]", meta.AuthModes, cloud.AuthAPIKey)
	}
	if len(meta.Regions) != 3 || meta.Regions[0] != "us-west-1" || meta.Regions[1] != "us-east-4" || meta.Regions[2] != "eu-central-1" {
		t.Fatalf("Meta.Regions = %+v, want [us-west-1 us-east-4 eu-central-1]", meta.Regions)
	}
}

func TestRegionMappingAndValidation(t *testing.T) {
	tests := []struct {
		in      string
		wantURL string
		wantErr bool
	}{
		{"", "https://api.us-west-1.saucelabs.com", false},
		{"us-west-1", "https://api.us-west-1.saucelabs.com", false},
		{"  US-WEST-1 ", "https://api.us-west-1.saucelabs.com", false},
		{"eu-central-1", "https://api.eu-central-1.saucelabs.com", false},
		{"us-east-4", "https://api.us-east-4.saucelabs.com", false},
		// The CLI's own spellings, as a SAUCE_REGION set up for it would hold.
		{"US", "https://api.us-west-1.saucelabs.com", false},
		{"us_east", "https://api.us-east-4.saucelabs.com", false},
		{" EU ", "https://api.eu-central-1.saucelabs.com", false},
		{"us-east-1", "", true},
		{"EU_WEST", "", true},
		{"ap-southeast-1", "", true},
		{"https://evil.example", "", true},
	}
	for _, tc := range tests {
		got, err := BaseURLForRegion(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("BaseURLForRegion(%q) = %q, want error", tc.in, got)
				continue
			}
			if !errors.Is(err, cloud.ErrBadRequest) {
				t.Errorf("BaseURLForRegion(%q) err = %v, want cloud.ErrBadRequest", tc.in, err)
			}
			if code := cloud.HTTPStatus(err); code != http.StatusBadRequest {
				t.Errorf("HTTPStatus(%v) = %d, want 400", err, code)
			}
			continue
		}
		if err != nil {
			t.Errorf("BaseURLForRegion(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.wantURL {
			t.Errorf("BaseURLForRegion(%q) = %q, want %q", tc.in, got, tc.wantURL)
		}
	}
}

func TestSignInSignOutAccountAndNoSecretLeak(t *testing.T) {
	const secretKey = "super-secret-sauce-access-key-987654"
	credsPath := filepath.Join(t.TempDir(), "creds.json")
	cs, err := cloud.NewCredStore(credsPath)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}

	var lastReq *http.Request
	authStatus := http.StatusOK
	authBody := `["Google_Pixel_8_real"]`

	drv := NewDriver(Config{
		Creds:   cs,
		FindCLI: func(string) string { return "/opt/homebrew/bin/access-api-connect" },
		Getenv:  mapGetenv(nil),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			lastReq = r
			return jsonResponse(authStatus, authBody), nil
		}),
	})

	// Signed out initially.
	acct := drv.Account(context.Background())
	if acct.SignedIn || !acct.CLIInstalled || acct.AuthMethod != "" || acct.Region != "us-west-1" {
		t.Fatalf("initial Account = %+v", acct)
	}

	// Validation errors.
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{Username: "alice"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("missing accessKey err = %v, want ErrBadRequest", err)
	}
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{AccessKey: secretKey}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("missing username err = %v, want ErrBadRequest", err)
	}
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{
		Username:  "alice",
		AccessKey: secretKey,
		Region:    "invalid-region",
	}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("invalid region err = %v, want ErrBadRequest", err)
	}

	// Upstream 401 with echoed secret in body -> 401 error must NOT leak secret.
	authStatus = http.StatusUnauthorized
	authBody = `{"message":"bad key ` + secretKey + `"}`
	_, _, err = drv.SignIn(context.Background(), cloud.SignInRequest{
		Username:  "alice",
		AccessKey: secretKey,
		Region:    "eu-central-1",
	})
	if err == nil || cloud.HTTPStatus(err) != http.StatusUnauthorized {
		t.Fatalf("401 SignIn err = %v (status=%d), want 401", err, cloud.HTTPStatus(err))
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("401 error leaked accessKey: %q", err.Error())
	}

	// Upstream 500 echoing secret -> ErrUpstream must redact secret.
	authStatus = http.StatusInternalServerError
	authBody = `{"error":"boom ` + secretKey + `"}`
	_, _, err = drv.SignIn(context.Background(), cloud.SignInRequest{
		Username:  "alice",
		AccessKey: secretKey,
		Region:    "eu-central-1",
	})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("500 SignIn err = %v, want ErrUpstream", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("500 error leaked accessKey: %q", err.Error())
	}

	// Successful SignIn to eu-central-1.
	authStatus = http.StatusOK
	authBody = `["Google_Pixel_8_real"]`
	code, acct, err := drv.SignIn(context.Background(), cloud.SignInRequest{
		Username:  "alice",
		AccessKey: secretKey,
		Region:    "eu-central-1",
	})
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("SignIn status = %d, want 200", code)
	}
	if lastReq == nil || lastReq.URL.String() != "https://api.eu-central-1.saucelabs.com/v1/rdc/devices/available" {
		t.Fatalf("SignIn request URL = %v", lastReq)
	}
	u, p, ok := lastReq.BasicAuth()
	if !ok || u != "alice" || p != secretKey {
		t.Fatalf("BasicAuth = (%q, %q, %v), want (alice, <secret>, true)", u, p, ok)
	}

	if !acct.SignedIn || acct.Email != "alice" || acct.Region != "eu-central-1" || acct.AuthMethod != "stored" || !acct.CLIInstalled {
		t.Fatalf("Account after SignIn = %+v", acct)
	}
	// Verify JSON serialization of AccountStatus never contains secret.
	acctJSON, _ := json.Marshal(acct)
	if strings.Contains(string(acctJSON), secretKey) {
		t.Fatalf("AccountStatus JSON leaked secret: %s", string(acctJSON))
	}

	// Verify credentials persisted with mode 0600.
	fi, err := os.Stat(credsPath)
	if err != nil {
		t.Fatalf("stat creds: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("creds mode = %o, want 0600", fi.Mode().Perm())
	}

	// SignOut clears stored credentials.
	acct, err = drv.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acct.SignedIn || acct.Email != "" || acct.AuthMethod != "" {
		t.Fatalf("Account after SignOut = %+v", acct)
	}
}

func TestEnvCredentialPrecedence(t *testing.T) {
	cs := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{
		Username:  "stored-user",
		AccessKey: "stored-key",
		Region:    "eu-central-1",
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	env := map[string]string{
		EnvUsername:  "env-user",
		EnvAccessKey: "env-key",
		// Omit SAUCE_REGION to verify default "us-west-1".
	}
	drv := NewDriver(Config{
		Creds:   cs,
		FindCLI: func(string) string { return "" },
		Getenv:  mapGetenv(env),
	})

	acct := drv.Account(context.Background())
	if !acct.SignedIn || acct.Email != "env-user" || acct.Region != "us-west-1" || acct.AuthMethod != "env" || acct.CLIInstalled {
		t.Fatalf("env Account = %+v", acct)
	}

	// Invalid SAUCE_REGION in env marks not signed in with LoginError.
	env[EnvRegion] = "mars-1"
	acct = drv.Account(context.Background())
	if acct.SignedIn || acct.LoginError == "" {
		t.Fatalf("invalid env region Account = %+v", acct)
	}
}

func TestCatalogFiltersAndroidAndAvailability(t *testing.T) {
	cs := newTestCredStore(t)
	var seenURLs []string

	drv := NewDriver(Config{
		Creds:  cs,
		Getenv: mapGetenv(nil),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, r.URL.String())
			switch r.URL.Path {
			case "/v1/rdc/devices":
				return jsonResponse(http.StatusOK, `[
					{"id":"Apple_iPhone_15_real","name":"iPhone 15","os":"IOS","osVersion":"17.4","isTablet":false},
					{"id":"Samsung_Galaxy_Tab_S9_real","name":"Samsung Galaxy Tab S9","os":"ANDROID","osVersion":"14","apiLevel":34,"isTablet":true},
					{"id":"Google_Pixel_8_real","name":"Google Pixel 8","os":"ANDROID","osVersion":"14","apiLevel":34,"isTablet":false},
					{"id":"Google_Pixel_9_real","name":"Google Pixel 9","os":"ANDROID","osVersion":"15","apiLevel":35,"isTablet":false}
				]`), nil
			case "/v1/rdc/devices/available":
				return jsonResponse(http.StatusOK, `["Google_Pixel_9_real","Apple_iPhone_15_real","Samsung_Galaxy_Tab_S9_real"]`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		}),
	})

	// Not signed in -> ErrNotSignedIn.
	if _, err := drv.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Catalog signed-out err = %v, want ErrNotSignedIn", err)
	}

	if err := cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k", Region: "us-west-1"}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Invalid scope region -> ErrBadRequest.
	if _, err := drv.Catalog(context.Background(), "ap-north-1"); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("Catalog bad scope err = %v, want ErrBadRequest", err)
	}

	// Valid scope override routes to eu-central-1.
	cat, err := drv.Catalog(context.Background(), "eu-central-1")
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(seenURLs) != 2 ||
		seenURLs[0] != "https://api.eu-central-1.saucelabs.com/v1/rdc/devices" ||
		seenURLs[1] != "https://api.eu-central-1.saucelabs.com/v1/rdc/devices/available" {
		t.Fatalf("seenURLs = %+v", seenURLs)
	}

	// Expect 3 Android devices (iPhone filtered out), sorted available-first then alphabetical.
	if len(cat.Models) != 3 {
		t.Fatalf("len(Models) = %d, want 3: %+v", len(cat.Models), cat.Models)
	}
	if len(cat.Platforms["android"]) != 3 {
		t.Fatalf("Platforms[android] = %+v", cat.Platforms["android"])
	}
	if cat.Models[0].ID != "Google_Pixel_9_real" || !cat.Models[0].Available || cat.Models[0].Form != "phone" || !cat.Models[0].RealDevice || cat.Models[0].API != 35 {
		t.Fatalf("Models[0] = %+v", cat.Models[0])
	}
	if cat.Models[1].ID != "Samsung_Galaxy_Tab_S9_real" || !cat.Models[1].Available || cat.Models[1].Form != "tablet" {
		t.Fatalf("Models[1] = %+v", cat.Models[1])
	}
	if cat.Models[2].ID != "Google_Pixel_8_real" || cat.Models[2].Available {
		t.Fatalf("Models[2] = %+v", cat.Models[2])
	}
}

func TestReservePollsUntilActive(t *testing.T) {
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k", Region: "us-west-1"})

	var postBody []byte
	var polls int
	drv := NewDriver(Config{
		Creds:        cs,
		Getenv:       mapGetenv(nil),
		PollInterval: time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/rdc/sessions":
				postBody, _ = io.ReadAll(r.Body)
				return jsonResponse(http.StatusCreated, `{"id":"sess-42","state":"CREATING"}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v1/rdc/sessions/sess-42":
				polls++
				if polls == 1 {
					return jsonResponse(http.StatusOK, `{"id":"sess-42","state":"INITIALIZING"}`), nil
				}
				return jsonResponse(http.StatusOK, `{
					"id":"sess-42",
					"state":"ACTIVE",
					"viewerUrl":"https://app.saucelabs.com/live/sess-42",
					"expiresAt":"2026-12-11T20:30:00Z",
					"device":{"id":"Google_Pixel_9_real","name":"Google Pixel 9","os":"ANDROID","osVersion":"15"}
				}`), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		}),
	})

	// Reject non-android platform.
	if _, err := drv.Reserve(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iPhone 15"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("Reserve ios err = %v, want ErrBadRequest", err)
	}

	res, err := drv.Reserve(context.Background(), cloud.StartRequest{
		Platform:  "android",
		Model:     "Google Pixel 9",
		OSVersion: "15",
		DeviceID:  "Google_Pixel_9_real",
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if polls != 2 {
		t.Fatalf("polls = %d, want 2", polls)
	}
	if !bytes.Contains(postBody, []byte(`"Google_Pixel_9_real"`)) || !bytes.Contains(postBody, []byte(`"Android"`)) {
		t.Fatalf("unexpected POST body: %s", string(postBody))
	}
	if res.SessionID != "sess-42" || res.Model != "Google Pixel 9" || res.OSVersion != "15" ||
		res.DeviceKind != "device" || res.ViewerURL != "https://app.saucelabs.com/live/sess-42" || res.Scope != "us-west-1" {
		t.Fatalf("reservation = %+v", res)
	}
	if res.ExpiresAt.IsZero() {
		t.Fatalf("expected ExpiresAt parsed")
	}
}

func TestReserveTerminalFailureAndCancelCleanup(t *testing.T) {
	const secretKey = "secret-sauce-key-xyz"
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: secretKey, Region: "us-west-1"})

	// Case 1: Session transitions to FAILED with secret echoed in message.
	drvFail := NewDriver(Config{
		Creds:        cs,
		Getenv:       mapGetenv(nil),
		PollInterval: time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				return jsonResponse(http.StatusOK, `{"id":"sess-bad","state":"CREATING"}`), nil
			}
			return jsonResponse(http.StatusOK, `{"id":"sess-bad","state":"FAILED","error":"device offline `+secretKey+`"}`), nil
		}),
	})
	_, err := drvFail.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 9"})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("Reserve FAILED err = %v, want ErrUpstream", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("Reserve FAILED error leaked secret: %q", err.Error())
	}

	// Case 2: Context cancelled while polling issues best-effort DELETE cleanup.
	var deleteCalled atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	drvCancel := NewDriver(Config{
		Creds:        cs,
		Getenv:       mapGetenv(nil),
		PollInterval: 50 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Method {
			case http.MethodPost:
				// Cancel right after session creation so the poll wait hits ctx.Done().
				cancel()
				return jsonResponse(http.StatusOK, `{"id":"sess-cancel","state":"CREATING"}`), nil
			case http.MethodDelete:
				if r.URL.Path == "/v1/rdc/sessions/sess-cancel" {
					deleteCalled.Store(true)
				}
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusOK, `{"id":"sess-cancel","state":"CREATING"}`), nil
			}
		}),
	})
	_, err = drvCancel.Reserve(ctx, cloud.StartRequest{Model: "Pixel 9"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Reserve cancelled err = %v, want context.Canceled", err)
	}
	if !deleteCalled.Load() {
		t.Fatalf("expected best-effort DELETE cleanup on poll cancel")
	}
}

func TestConnectEnvNotArgvAndErrors(t *testing.T) {
	const secretKey = "top-secret-access-key-007"
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "bond", AccessKey: secretKey, Region: "eu-central-1"})

	// Missing CLI -> ErrNotInstalled.
	drvNoCLI := NewDriver(Config{
		Creds:   cs,
		Getenv:  mapGetenv(nil),
		FindCLI: func(string) string { return "" },
	})
	if _, err := drvNoCLI.Connect(context.Background(), cloud.TunnelReservation{SessionID: "sess-1"}); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Connect without CLI err = %v, want ErrNotInstalled", err)
	}

	// Successful Connect: check argv has NO secret, env HAS credentials, serial parsed.
	var gotBin string
	var gotArgs []string
	var gotEnv []string
	var closed atomic.Bool

	adb := &fakeADB{}
	drv := NewDriver(adb.config(Config{
		Creds:   cs,
		Getenv:  mapGetenv(nil),
		FindCLI: func(string) string { return "/usr/local/bin/access-api-connect" },
		StartTunnel: func(_ context.Context, bin string, args []string, env []string) (*TunnelProcess, error) {
			gotBin = bin
			gotArgs = append([]string(nil), args...)
			gotEnv = append([]string(nil), env...)
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte("access-api-connect: listening on 127.0.0.1:7001\n"))
				_, _ = pw.Write([]byte("Ready. Session forwarded. Run adb connect localhost:7001\n"))
			}()
			return &TunnelProcess{
				Output: pr,
				Wait:   func() error { return nil },
				Close: func() error {
					closed.Store(true)
					_ = pw.Close()
					return pr.Close()
				},
			}, nil
		},
	}))

	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "sess-99", Scope: "eu-central-1"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if h.Serial != "127.0.0.1:7001" {
		t.Fatalf("Serial = %q, want 127.0.0.1:7001", h.Serial)
	}
	if got := adb.calls(); len(got) != 2 || got[0] != "disconnect 127.0.0.1:7001" || got[1] != "connect 127.0.0.1:7001" {
		t.Fatalf("adb calls = %v, want a disconnect then a connect of the returned serial", got)
	}
	if gotBin != "/usr/local/bin/access-api-connect" {
		t.Fatalf("bin = %q", gotBin)
	}
	// Verify argv contains session id and NEVER contains username or accessKey.
	argJoined := strings.Join(gotArgs, " ")
	if argJoined != "sess-99" {
		t.Fatalf("args = %q, want the session id as the only (positional) argument", argJoined)
	}
	if strings.Contains(argJoined, secretKey) || strings.Contains(argJoined, "bond") {
		t.Fatalf("credentials leaked into argv: %v", gotArgs)
	}

	// Verify env contains SAUCE_USERNAME, SAUCE_ACCESS_KEY, SAUCE_REGION exactly once each.
	envMap := map[string]int{}
	envVal := map[string]string{}
	for _, kv := range gotEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k]++
			envVal[k] = v
		}
	}
	if envMap[EnvUsername] != 1 || envVal[EnvUsername] != "bond" {
		t.Fatalf("env %s count=%d val=%q", EnvUsername, envMap[EnvUsername], envVal[EnvUsername])
	}
	if envMap[EnvAccessKey] != 1 || envVal[EnvAccessKey] != secretKey {
		t.Fatalf("env %s count=%d (missing or wrong)", EnvAccessKey, envMap[EnvAccessKey])
	}
	if envMap[EnvRegion] != 1 || envVal[EnvRegion] != "EU" {
		t.Fatalf("env %s count=%d val=%q", EnvRegion, envMap[EnvRegion], envVal[EnvRegion])
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !closed.Load() {
		t.Fatalf("expected tunnel Close callback called")
	}
	if got := adb.calls(); got[len(got)-1] != "disconnect 127.0.0.1:7001" {
		t.Fatalf("adb calls after Close = %v, want a final disconnect", got)
	}

	// Process exiting before serial with secret in stderr must redact secret.
	drvFail := NewDriver(adb.config(Config{
		Creds:   cs,
		Getenv:  mapGetenv(nil),
		FindCLI: func(string) string { return "/usr/local/bin/access-api-connect" },
		StartTunnel: func(_ context.Context, _ string, _ []string, _ []string) (*TunnelProcess, error) {
			return &TunnelProcess{
				Output: io.NopCloser(strings.NewReader("fatal: auth failed for " + secretKey + "\n")),
				Wait:   func() error { return errors.New("exit status 1") },
				Close:  func() error { return nil },
			}, nil
		},
	}))
	_, err = drvFail.Connect(context.Background(), cloud.TunnelReservation{SessionID: "sess-fail"})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("Connect early exit err = %v, want ErrUpstream", err)
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("Connect error leaked secret: %q", err.Error())
	}

	// Context cancellation during Connect closes process cleanly.
	var cancelClosed atomic.Bool
	cctx, cancel := context.WithCancel(context.Background())
	drvCancel := NewDriver(adb.config(Config{
		Creds:   cs,
		Getenv:  mapGetenv(nil),
		FindCLI: func(string) string { return "/usr/local/bin/access-api-connect" },
		StartTunnel: func(_ context.Context, _ string, _ []string, _ []string) (*TunnelProcess, error) {
			pr, pw := io.Pipe()
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
			return &TunnelProcess{
				Output: pr,
				Wait:   func() error { return nil },
				Close: func() error {
					cancelClosed.Store(true)
					_ = pw.Close()
					return pr.Close()
				},
			}, nil
		},
	}))
	if _, err := drvCancel.Connect(cctx, cloud.TunnelReservation{SessionID: "sess-ctx"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect cancel err = %v, want context.Canceled", err)
	}
	if !cancelClosed.Load() {
		t.Fatalf("expected Close called on Connect cancellation")
	}
}

func TestRelease(t *testing.T) {
	cs := newTestCredStore(t)
	_ = cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "k", Region: "us-west-1"})

	var gotURLs []string
	status := http.StatusNoContent

	drv := NewDriver(Config{
		Creds:  cs,
		Getenv: mapGetenv(nil),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodDelete {
				t.Errorf("method = %s, want DELETE", r.Method)
			}
			gotURLs = append(gotURLs, r.URL.String())
			return jsonResponse(status, ""), nil
		}),
	})

	// Empty / invalid session ID rejected.
	if err := drv.Release(context.Background(), cloud.TunnelReservation{}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("empty sessionId err = %v, want ErrBadRequest", err)
	}

	// Uses reservation region (eu-central-1) even when default creds are us-west-1.
	if err := drv.Release(context.Background(), cloud.TunnelReservation{
		SessionID: "sess-eu-1",
		Scope:     "eu-central-1",
	}); err != nil {
		t.Fatalf("Release 204: %v", err)
	}
	if len(gotURLs) != 1 || gotURLs[0] != "https://api.eu-central-1.saucelabs.com/v1/rdc/sessions/sess-eu-1" {
		t.Fatalf("gotURLs = %+v", gotURLs)
	}

	// 404 (already expired) succeeds cleanly.
	status = http.StatusNotFound
	if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: "sess-gone"}); err != nil {
		t.Fatalf("Release 404 err = %v, want nil", err)
	}

	// 500 returns ErrUpstream.
	status = http.StatusInternalServerError
	if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: "sess-err"}); !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("Release 500 err = %v, want ErrUpstream", err)
	}
}

func TestNewProviderADBTunnelManagerLifecycle(t *testing.T) {
	cs := newTestCredStore(t)
	statePath := filepath.Join(t.TempDir(), "saucelabs-state.json")

	var mu sync.Mutex
	var deletedSessions []string
	var tunnelClosed atomic.Bool
	var endedTargets []string
	reserveGate := make(chan struct{})

	// LOUPE_CLOUD_MAX_SESSIONS must not raise the Sauce cap: the CLI's port is fixed.
	t.Setenv(cloud.EnvMaxSessions, "5")
	adb := &fakeADB{}
	mgr, err := NewProvider(adb.config(Config{
		Creds:        cs,
		StatePath:    statePath,
		FindCLI:      func(string) string { return "/opt/homebrew/bin/access-api-connect" },
		Getenv:       mapGetenv(nil),
		PollInterval: time.Millisecond,
		Presence:     func(string) string { return "device" },
		EndTarget: func(id, reason string) {
			mu.Lock()
			endedTargets = append(endedTargets, id+":"+reason)
			mu.Unlock()
		},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/rdc/devices":
				return jsonResponse(http.StatusOK, `[{"id":"Google_Pixel_9_real","name":"Google Pixel 9","os":"ANDROID","osVersion":"15","apiLevel":35}]`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v1/rdc/devices/available":
				return jsonResponse(http.StatusOK, `["Google_Pixel_9_real"]`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v1/rdc/sessions":
				<-reserveGate
				return jsonResponse(http.StatusCreated, `{"id":"sess-live-1","state":"ACTIVE","device":{"id":"Google_Pixel_9_real","name":"Google Pixel 9","os":"ANDROID","osVersion":"15"}}`), nil
			case r.Method == http.MethodDelete && r.URL.Path == "/v1/rdc/sessions/sess-live-1":
				mu.Lock()
				deletedSessions = append(deletedSessions, "sess-live-1")
				mu.Unlock()
				return jsonResponse(http.StatusNoContent, ""), nil
			default:
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
		}),
		StartTunnel: func(_ context.Context, _ string, _ []string, _ []string) (*TunnelProcess, error) {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte("access-api-connect: listening on 127.0.0.1:7001\nReady. Run adb connect localhost:7001\n"))
			}()
			return &TunnelProcess{
				Output: pr,
				Wait:   func() error { return nil },
				Close: func() error {
					tunnelClosed.Store(true)
					_ = pw.Close()
					return pr.Close()
				},
			}, nil
		},
	}))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	// Sign in through manager.
	code, acct, err := mgr.SignIn(context.Background(), cloud.SignInRequest{
		Username:  "qa-user",
		AccessKey: "qa-secret",
		Region:    "us-west-1",
	})
	if err != nil || code != http.StatusOK || !acct.SignedIn {
		t.Fatalf("SignIn = (%d, %+v, %v)", code, acct, err)
	}

	// Catalog through manager.
	cat, err := mgr.Catalog(context.Background(), "")
	if err != nil || len(cat.Models) != 1 || cat.Models[0].Model != "Google Pixel 9" {
		t.Fatalf("Catalog = (%+v, %v)", cat, err)
	}

	// Start device session -> emits starting placeholder while Reserve waits.
	startResp, err := mgr.Start(context.Background(), cloud.StartRequest{
		Platform:  "android",
		Model:     "Google Pixel 9",
		OSVersion: "15",
		DeviceID:  "Google_Pixel_9_real",
	})
	if err != nil || startResp.Key == "" {
		t.Fatalf("Start = (%+v, %v)", startResp, err)
	}

	decs := mgr.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil || decs[0].Placeholder.State != cloud.StateStarting {
		t.Fatalf("starting Decorations = %+v", decs)
	}

	// Unblock Reserve -> transitions to active on 127.0.0.1:7001.
	close(reserveGate)
	waitFor(t, "active saucelabs session", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive && ss[0].Target == "127.0.0.1:7001"
	})

	decs = mgr.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "127.0.0.1:7001" || decs[0].Info.Provider != "saucelabs" ||
		decs[0].Info.SessionID != "sess-live-1" || decs[0].Info.ViewerURL == "" {
		t.Fatalf("active Decorations = %+v", decs)
	}

	// One session per host: the CLI's port cannot move, whatever the env says.
	_, err = mgr.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "Google Pixel 9"})
	if !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("second Start err = %v, want ErrBusy", err)
	}
	// The cap is fixed, so the refusal must not tell the user to raise an
	// env var that cannot lift it.
	if strings.Contains(err.Error(), cloud.EnvMaxSessions) {
		t.Fatalf("refusal %q advises %s, which cannot raise a fixed cap", err, cloud.EnvMaxSessions)
	}
	if !strings.Contains(err.Error(), "limit 1 for Sauce Labs") {
		t.Fatalf("refusal %q, want the fixed-cap wording (limit 1 for Sauce Labs)", err)
	}

	// SignOut blocked while session is active.
	if _, err := mgr.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut with active session err = %v, want ErrConflict", err)
	}

	// Stop closes tunnel, ends target, releases remote session.
	remaining, err := mgr.Stop(context.Background(), startResp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining sessions = %+v, want empty", remaining)
	}
	if !tunnelClosed.Load() {
		t.Fatalf("expected tunnel closed on Stop")
	}
	mu.Lock()
	if len(deletedSessions) != 1 || deletedSessions[0] != "sess-live-1" {
		t.Fatalf("deletedSessions = %+v, want [sess-live-1]", deletedSessions)
	}
	if len(endedTargets) != 1 || endedTargets[0] != "127.0.0.1:7001:shutDown" {
		t.Fatalf("endedTargets = %+v", endedTargets)
	}
	mu.Unlock()

	// Now SignOut succeeds.
	acct, err = mgr.SignOut(context.Background())
	if err != nil || acct.SignedIn {
		t.Fatalf("SignOut = (%+v, %v)", acct, err)
	}
}

func TestClassifyTunnelLine(t *testing.T) {
	cases := []struct {
		line     string
		wantOK   bool
		wantKind tunnelEventKind
		wantPort int
	}{
		{"access-api-connect: listening on 127.0.0.1:7001", true, evListening, 7001},
		{"Listening on localhost:7002", true, evListening, 7002},
		{"Ready. Run adb connect localhost:7001", true, evReady, 7001},
		{"access-api-connect: Ready.", true, evReady, 0},
		{"ready", true, evReady, 0},
		{"listening on 127.0.0.1:0", false, 0, 0},
		{"listening on 127.0.0.1:70000", false, 0, 0},
		{"Connecting to Sauce Labs...", false, 0, 0},
		{"device not ready yet", false, 0, 0},
		{"already running; readyz probe failed", false, 0, 0},
	}
	for _, tc := range cases {
		kind, port, ok := classifyTunnelLine(tc.line)
		if ok != tc.wantOK || (ok && (kind != tc.wantKind || port != tc.wantPort)) {
			t.Errorf("classifyTunnelLine(%q) = (%v, %d, %v), want (%v, %d, %v)", tc.line, kind, port, ok, tc.wantKind, tc.wantPort, tc.wantOK)
		}
	}
}

func TestFindCLI(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, CLIBinaryName)
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fakeBin: %v", err)
	}
	if got := FindCLI(fakeBin); got != fakeBin {
		t.Fatalf("FindCLI(override) = %q, want %q", got, fakeBin)
	}
	// Passing a directory as override must not match the directory itself.
	if got := FindCLI(dir); got == dir {
		t.Fatalf("FindCLI(dir) matched directory %q", got)
	}
}
