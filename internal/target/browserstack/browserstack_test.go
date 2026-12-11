package browserstack

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type recordedCall struct {
	op       string // "start" or "run"
	bin      string
	args     []string
	extraEnv []string
}

type fakeProcess struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	exitCh   chan error
	stopOnce sync.Once
	stopped  bool
	mu       sync.Mutex
}

func newFakeProcess() *fakeProcess {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeProcess{
		stdoutR: outR,
		stdoutW: outW,
		stderrR: errR,
		stderrW: errW,
		exitCh:  make(chan error, 1),
	}
}

func (p *fakeProcess) Stdout() io.Reader { return p.stdoutR }
func (p *fakeProcess) Stderr() io.Reader { return p.stderrR }

func (p *fakeProcess) Wait() error {
	return <-p.exitCh
}

func (p *fakeProcess) Stop() error {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopped = true
		p.mu.Unlock()
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		select {
		case p.exitCh <- nil:
		default:
		}
	})
	return nil
}

func (p *fakeProcess) wasStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

func (p *fakeProcess) finish(err error) {
	_ = p.stdoutW.Close()
	_ = p.stderrW.Close()
	select {
	case p.exitCh <- err:
	default:
	}
}

type fakeRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	onStart func(ctx context.Context, bin string, args []string, extraEnv []string) (Process, error)
	onRun   func(ctx context.Context, bin string, args []string, extraEnv []string) ([]byte, []byte, error)
}

func (r *fakeRunner) Start(ctx context.Context, bin string, args []string, extraEnv []string) (Process, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op:       "start",
		bin:      bin,
		args:     slices.Clone(args),
		extraEnv: slices.Clone(extraEnv),
	})
	fn := r.onStart
	r.mu.Unlock()
	if fn == nil {
		return nil, errors.New("unexpected Start call")
	}
	return fn(ctx, bin, args, extraEnv)
}

func (r *fakeRunner) Run(ctx context.Context, bin string, args []string, extraEnv []string) ([]byte, []byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{
		op:       "run",
		bin:      bin,
		args:     slices.Clone(args),
		extraEnv: slices.Clone(extraEnv),
	})
	fn := r.onRun
	r.mu.Unlock()
	if fn == nil {
		return nil, nil, nil
	}
	return fn(ctx, bin, args, extraEnv)
}

func (r *fakeRunner) snapshotCalls() []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedCall, len(r.calls))
	copy(out, r.calls)
	return out
}

func newTestCredStore(t *testing.T) (*cloud.CredStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloud-credentials.json")
	cs, err := cloud.NewCredStore(path)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	return cs, path
}

func emptyEnv(string) string { return "" }

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func assertNoSecretLeak(t *testing.T, label, text, secret, username string) {
	t.Helper()
	if secret != "" && strings.Contains(text, secret) {
		t.Fatalf("%s leaked raw accessKey: %q", label, text)
	}
	if username != "" && secret != "" {
		b64 := base64.StdEncoding.EncodeToString([]byte(username + ":" + secret))
		if strings.Contains(text, b64) {
			t.Fatalf("%s leaked basic-auth token: %q", label, text)
		}
	}
}

func TestMeta(t *testing.T) {
	d := NewDriver(Config{Getenv: emptyEnv, FindCLI: func() string { return "" }})
	m := d.Meta()
	if m.ID != "browserstack" {
		t.Fatalf("ID = %q, want browserstack", m.ID)
	}
	if m.Label != "BrowserStack" {
		t.Fatalf("Label = %q, want BrowserStack", m.Label)
	}
	if m.Kind != cloud.KindADBTunnel {
		t.Fatalf("Kind = %q, want %q", m.Kind, cloud.KindADBTunnel)
	}
	if !slices.Equal(m.Platforms, []string{"android"}) {
		t.Fatalf("Platforms = %v, want [android]", m.Platforms)
	}
	if !slices.Equal(m.AuthModes, []cloud.AuthMode{cloud.AuthAPIKey}) {
		t.Fatalf("AuthModes = %v, want [%s]", m.AuthModes, cloud.AuthAPIKey)
	}
}

func TestFindCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "device-tunnel")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake cli: %v", err)
	}
	if got := FindCLI(bin); got != bin {
		t.Fatalf("FindCLI(override) = %q, want %q", got, bin)
	}
	// Passing a directory must not match.
	if got := FindCLI(dir); got == dir {
		t.Fatalf("FindCLI(dir) matched directory %q", got)
	}
}

func TestSignInSignOutAccountAndSecretRedaction(t *testing.T) {
	const (
		user   = "alice_bs"
		secret = "super-secret-access-key-98765"
	)
	cs, credPath := newTestCredStore(t)

	var seenPath, seenAuth string
	cliPresent := false
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		u, k, ok := r.BasicAuth()
		if !ok || u != user || k != secret {
			// Intentionally echo secret in upstream response to ensure redaction.
			return jsonResponse(http.StatusUnauthorized, `{"message":"invalid access key `+k+`"}`), nil
		}
		return jsonResponse(http.StatusOK, `{"automate_plan":"Enterprise"}`), nil
	})

	d := NewDriver(Config{
		Creds:      cs,
		BaseURL:    "https://bs.example.test",
		HTTPClient: &http.Client{Transport: rt},
		FindCLI: func() string {
			if cliPresent {
				return "/usr/local/bin/device-tunnel"
			}
			return ""
		},
		Getenv: emptyEnv,
	})

	// Initial account state: signed out, CLI missing -> CLIUpgrade hint populated.
	acct := d.Account(context.Background())
	if acct.CLIInstalled || acct.SignedIn || acct.Email != "" || acct.AuthMethod != "" {
		t.Fatalf("initial Account = %+v", acct)
	}
	if acct.CLIUpgrade == "" {
		t.Fatalf("expected CLIUpgrade hint when device-tunnel is missing")
	}

	// Input validation errors.
	badReqs := []cloud.SignInRequest{
		{},
		{Username: user},
		{AccessKey: secret},
		{Username: "bad:user", AccessKey: secret},
		{Username: "bad\nuser", AccessKey: secret},
		{Username: "bad user", AccessKey: secret},
		{Username: user, AccessKey: "bad\nkey"},
	}
	for _, req := range badReqs {
		_, _, err := d.SignIn(context.Background(), req)
		if !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("SignIn(%+v) err = %v, want ErrBadRequest", req, err)
		}
		assertNoSecretLeak(t, "SignIn validation error", err.Error(), req.AccessKey, req.Username)
	}

	// Rejected credentials -> 401, never saved, secret never leaked.
	badKey := "wrong-secret-key-xyz"
	_, _, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: user, AccessKey: badKey})
	if err == nil {
		t.Fatalf("expected error for wrong credentials")
	}
	if got := cloud.HTTPStatus(err); got != http.StatusUnauthorized {
		t.Fatalf("HTTPStatus(wrong creds) = %d, want 401 (err=%v)", got, err)
	}
	assertNoSecretLeak(t, "401 error", err.Error(), badKey, user)
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatalf("failed SignIn must not persist credentials")
	}

	// Valid credentials -> 200, saved in 0600 CredStore, AccountStatus has no secret.
	cliPresent = true
	status, acct, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: user, AccessKey: secret})
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if seenPath != "/app-automate/plan.json" {
		t.Fatalf("verify path = %q, want /app-automate/plan.json", seenPath)
	}
	if !strings.HasPrefix(seenAuth, "Basic ") {
		t.Fatalf("expected Basic auth header, got %q", seenAuth)
	}
	if !acct.CLIInstalled || acct.CLIUpgrade != "" || !acct.SignedIn || acct.Email != user || acct.AuthMethod != "stored" {
		t.Fatalf("signed-in Account = %+v", acct)
	}
	rawAcct, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "AccountStatus JSON", string(rawAcct), secret, user)

	// Verify 0600 file permissions on CredStore.
	fi, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("stat cred file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cred file mode = %o, want 0600", perm)
	}

	// SignOut clears CredStore.
	acct, err = d.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acct.SignedIn || acct.Email != "" || acct.AuthMethod != "" {
		t.Fatalf("after SignOut Account = %+v", acct)
	}
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatalf("expected stored credentials removed after SignOut")
	}
}

func TestSignInFallsBackToDevicesEndpointOn404(t *testing.T) {
	cs, _ := newTestCredStore(t)
	var paths []string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/app-automate/plan.json" {
			return jsonResponse(http.StatusNotFound, `{"error":"not found"}`), nil
		}
		if r.URL.Path == "/app-automate/api/v2/devices" {
			return jsonResponse(http.StatusOK, `[]`), nil
		}
		return jsonResponse(http.StatusInternalServerError, `{}`), nil
	})
	d := NewDriver(Config{
		Creds:      cs,
		BaseURL:    "https://bs.example.test",
		HTTPClient: &http.Client{Transport: rt},
		FindCLI:    func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:     emptyEnv,
	})
	status, acct, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: "u", AccessKey: "k"})
	if err != nil || status != http.StatusOK || !acct.SignedIn {
		t.Fatalf("SignIn fallback = (%d, %+v, %v)", status, acct, err)
	}
	if !slices.Equal(paths, []string{"/app-automate/plan.json", "/app-automate/api/v2/devices"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestCredentialEnvPrecedenceAndPartialEnv(t *testing.T) {
	cs, _ := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{Username: "stored-user", AccessKey: "stored-key"}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Both env vars set -> env wins over stored.
	dEnv := NewDriver(Config{
		Creds:   cs,
		FindCLI: func() string { return "/bin/device-tunnel" },
		Getenv: mapEnv(map[string]string{
			EnvUsername:  "env-user",
			EnvAccessKey: "env-key",
		}),
	})
	acct := dEnv.Account(context.Background())
	if !acct.SignedIn || acct.Email != "env-user" || acct.AuthMethod != "env" {
		t.Fatalf("env Account = %+v", acct)
	}
	raw, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "env AccountStatus", string(raw), "env-key", "env-user")

	// Partial env (only username, no access key) falls back to stored credentials.
	dPartial := NewDriver(Config{
		Creds:   cs,
		FindCLI: func() string { return "/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "partial-user"}),
	})
	acct = dPartial.Account(context.Background())
	if !acct.SignedIn || acct.Email != "stored-user" || acct.AuthMethod != "stored" {
		t.Fatalf("partial env Account = %+v, want stored fallback", acct)
	}
}

func TestCatalogParsingFilteringAndErrors(t *testing.T) {
	const (
		user   = "cat_user"
		secret = "cat-secret-key-42"
	)

	// Signed-out Catalog returns ErrNotSignedIn.
	dOut := NewDriver(Config{Getenv: emptyEnv, FindCLI: func() string { return "" }})
	if _, err := dOut.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("signed-out Catalog err = %v, want ErrNotSignedIn", err)
	}

	// Array payload with Android real devices, iOS, desktop, emulators, duplicates, and availability flags.
	payload := `[
		{"os":"android","os_version":"14.0","device":"Google Pixel 8","real_mobile":true,"udid":"px8-14","form_factor":"phone","available":true},
		{"os":"android","os_version":"15.0","device":"Google Pixel 8","real_mobile":true,"udid":"px8-15","form_factor":"phone","available":true},
		{"os":"android","os_version":"14.0","device":"Google Pixel 8","real_mobile":true,"udid":"px8-14","form_factor":"phone","available":true},
		{"os":"android","os_version":"13.0","device":"Samsung Galaxy S23","real_mobile":true,"status":"busy"},
		{"os":"android","os_version":"12.0","device":"Android Emulator","real_mobile":false},
		{"os":"android","os_version":"14.0","device":"Pixel 8 Emulator"},
		{"os":"ios","os_version":"17.0","device":"iPhone 15 Pro","real_mobile":true},
		{"os":"OS X","os_version":"Sonoma","device":"Mac","real_mobile":false}
	]`

	var gotPath, gotUser, gotKey string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotUser, gotKey, _ = r.BasicAuth()
		return jsonResponse(http.StatusOK, payload), nil
	})

	d := NewDriver(Config{
		BaseURL:    "https://custom.browserstack.test/",
		HTTPClient: &http.Client{Transport: rt},
		Getenv:     mapEnv(map[string]string{EnvUsername: user, EnvAccessKey: secret}),
	})

	cat, err := d.Catalog(context.Background(), "")
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if gotPath != "/app-automate/api/v2/devices" || gotUser != user || gotKey != secret {
		t.Fatalf("request = (%q, %q, %q)", gotPath, gotUser, gotKey)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("got %d models, want 3: %+v", len(cat.Models), cat.Models)
	}
	if len(cat.Platforms["android"]) != 3 {
		t.Fatalf("Platforms[android] = %+v, want 3", cat.Platforms["android"])
	}
	// Sorted by Model asc, OSVersion desc.
	if cat.Models[0].Model != "Google Pixel 8" || cat.Models[0].OSVersion != "15.0" || cat.Models[0].ID != "px8-15" || !cat.Models[0].RealDevice || !cat.Models[0].Available || cat.Models[0].Form != "phone" {
		t.Fatalf("model[0] = %+v", cat.Models[0])
	}
	if cat.Models[1].Model != "Google Pixel 8" || cat.Models[1].OSVersion != "14.0" || cat.Models[1].ID != "px8-14" {
		t.Fatalf("model[1] = %+v", cat.Models[1])
	}
	if cat.Models[2].Model != "Samsung Galaxy S23" || cat.Models[2].OSVersion != "13.0" || cat.Models[2].Available {
		t.Fatalf("model[2] = %+v (want Available=false for status=busy)", cat.Models[2])
	}

	// Wrapped object payload {"devices": [...]}.
	dWrapped := NewDriver(Config{
		BaseURL: "https://bs.test",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"devices":[{"os":"android","osVersion":"14","deviceName":"OnePlus 12","realMobile":true}]}`), nil
		})},
		Getenv: mapEnv(map[string]string{EnvUsername: user, EnvAccessKey: secret}),
	})
	cat, err = dWrapped.Catalog(context.Background(), "")
	if err != nil || len(cat.Models) != 1 || cat.Models[0].Model != "OnePlus 12" {
		t.Fatalf("wrapped Catalog = (%+v, %v)", cat, err)
	}

	// Upstream error redacts secret even when echoed in body.
	dErr := NewDriver(Config{
		BaseURL: "https://bs.test",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusInternalServerError, `{"error":"boom `+secret+`"}`), nil
		})},
		Getenv: mapEnv(map[string]string{EnvUsername: user, EnvAccessKey: secret}),
	})
	_, err = dErr.Catalog(context.Background(), "")
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("500 Catalog err = %v, want ErrUpstream", err)
	}
	assertNoSecretLeak(t, "Catalog 500 error", err.Error(), secret, user)
}

func TestParseTunnelOutputFormats(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantSer  string
		wantSess string
	}{
		{
			name:     "plain text localhost and session id",
			input:    "Starting BrowserStack device-tunnel...\nSession ID: bs-sess-123\nDevice connected at localhost:15555\n",
			wantSer:  "localhost:15555",
			wantSess: "bs-sess-123",
		},
		{
			name:     "127.0.0.1 normalized and ansi stripped",
			input:    "\x1b[32m✓\x1b[0m Tunnel ID: tun_9988\nadb connect 127.0.0.1:5555\n",
			wantSer:  "localhost:5555",
			wantSess: "tun_9988",
		},
		{
			name:     "json output with port and tunnel_id",
			input:    `{"tunnel_id":"t-json-7","port":5566}` + "\n",
			wantSer:  "localhost:5566",
			wantSess: "t-json-7",
		},
		{
			name:     "port fallback and started tunnel",
			input:    "Started tunnel my-tun-01\nForwarding ADB on port 5577\n",
			wantSer:  "localhost:5577",
			wantSess: "my-tun-01",
		},
		{
			name:     "invalid port ignored",
			input:    "localhost:99999\nlocalhost:0\n",
			wantSer:  "",
			wantSess: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseTunnelOutput(tc.input)
			if got.Serial != tc.wantSer || got.SessionID != tc.wantSess {
				t.Fatalf("ParseTunnelOutput = %+v, want {Serial:%q SessionID:%q}", got, tc.wantSer, tc.wantSess)
			}
		})
	}
}

func TestADBTunnelManagerFullLifecycleAndEnvOnlySecrets(t *testing.T) {
	const (
		user   = "bs_lifecycle_user"
		secret = "bs-lifecycle-secret-xyz"
	)
	statePath := filepath.Join(t.TempDir(), "bs-state.json")
	cs, _ := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{Username: user, AccessKey: secret}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	var proc *fakeProcess
	var stopCalls int
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			p := newFakeProcess()
			proc = p
			go func() {
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-tun-42\n")
				_, _ = io.WriteString(p.stderrW, "ADB ready at localhost:15555\n")
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			stopCalls++
			if !slices.Equal(args, []string{"stop", "--session-id", "bs-tun-42"}) {
				t.Errorf("unexpected stop args: %v", args)
			}
			return []byte("stopped\n"), nil, nil
		},
	}

	var ended []string
	var endMu sync.Mutex
	mgr, err := NewProvider(Config{
		Creds:     cs,
		StatePath: statePath,
		FindCLI:   func() string { return "/opt/homebrew/bin/device-tunnel" },
		Getenv:    emptyEnv,
		Runner:    runner,
		EndTarget: func(id, reason string) {
			endMu.Lock()
			ended = append(ended, id+":"+reason)
			endMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := mgr.Start(context.Background(), cloud.StartRequest{
		Platform:  "android",
		Model:     "Google Pixel 8",
		OSVersion: "14.0",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitFor(t, "active session", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})

	ss, _ := mgr.Sessions(context.Background(), false)
	if ss[0].Target != "localhost:15555" || ss[0].SessionID != "bs-tun-42" || ss[0].Provider != "browserstack" {
		t.Fatalf("active session = %+v", ss[0])
	}

	decs := mgr.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "localhost:15555" || decs[0].Info.Provider != "browserstack" {
		t.Fatalf("decorations = %+v", decs)
	}

	// Stop closes the local subprocess and invokes device-tunnel stop.
	after, err := mgr.Stop(context.Background(), resp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(after) != 0 {
		t.Fatalf("sessions after Stop = %+v, want empty", after)
	}
	if proc == nil || !proc.wasStopped() {
		t.Fatalf("expected foreground device-tunnel process to be stopped")
	}
	if stopCalls != 1 {
		t.Fatalf("device-tunnel stop calls = %d, want 1", stopCalls)
	}

	endMu.Lock()
	if !slices.Equal(ended, []string{"localhost:15555:shutDown"}) {
		t.Fatalf("ended targets = %v", ended)
	}
	endMu.Unlock()

	// Verify credentials were ONLY in extraEnv and NEVER in CLI args.
	calls := runner.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 CLI calls (start + stop), got %d", len(calls))
	}
	for _, c := range calls {
		joinedArgs := strings.Join(c.args, " ")
		if strings.Contains(joinedArgs, secret) || strings.Contains(joinedArgs, user) {
			t.Fatalf("CLI %s args leaked credentials: %v", c.op, c.args)
		}
		if !slices.Contains(c.extraEnv, EnvUsername+"="+user) || !slices.Contains(c.extraEnv, EnvAccessKey+"="+secret) {
			t.Fatalf("CLI %s extraEnv missing credentials: %v", c.op, c.extraEnv)
		}
	}
	wantStartArgs := []string{"start", "--device", "Google Pixel 8", "--os-version", "14.0"}
	if !slices.Equal(calls[0].args, wantStartArgs) {
		t.Fatalf("start args = %v, want %v", calls[0].args, wantStartArgs)
	}
}

func TestDaemonModeAndReconnect(t *testing.T) {
	port := 15560
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			port++
			p := newFakeProcess()
			curPort := port
			go func() {
				// Daemonizing CLI prints info and exits 0 immediately.
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-daemon-1\nConnected on 127.0.0.1:"+strconv.Itoa(curPort)+"\n")
				p.finish(nil)
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, _ []string, _ []string) ([]byte, []byte, error) {
			// Simulate idempotent "already stopped" error from stop command.
			return nil, []byte("Error: tunnel not found"), errors.New("exit status 1")
		},
	}

	d := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:  runner,
	})

	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 9", DeviceID: "udid-9"})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if res.SessionID != "bs-daemon-1" {
		t.Fatalf("SessionID = %q, want bs-daemon-1", res.SessionID)
	}

	// First Connect attaches to the reservation from Reserve without spawning a second start.
	h1, err := d.Connect(context.Background(), res)
	if err != nil {
		t.Fatalf("Connect 1: %v", err)
	}
	if h1.Serial != "localhost:15561" {
		t.Fatalf("h1.Serial = %q, want localhost:15561", h1.Serial)
	}
	if got := len(runner.snapshotCalls()); got != 1 {
		t.Fatalf("expected 1 start call after Reserve+Connect, got %d", got)
	}

	// Close + Reconnect spawns a fresh tunnel. The CLI reports the same
	// session ID, so there is no replacement reservation.
	if err := h1.Close(); err != nil {
		t.Fatalf("h1.Close: %v", err)
	}
	h2, repl, err := d.Reconnect(context.Background(), res)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if repl != nil {
		t.Fatalf("Reconnect replacement = %+v, want nil for an unchanged session ID", repl)
	}
	if h2.Serial != "localhost:15562" {
		t.Fatalf("h2.Serial = %q, want localhost:15562", h2.Serial)
	}
	_ = h2.Close()

	// Release treats "tunnel not found" idempotently as nil.
	if err := d.Release(context.Background(), res); err != nil {
		t.Fatalf("Release idempotent err = %v, want nil", err)
	}
}

func TestSyntheticSessionIDStopsRemoteTunnelByDevice(t *testing.T) {
	var stopArgs []string
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			p := newFakeProcess()
			go func() {
				// Prints serial only, no explicit session/tunnel ID.
				_, _ = io.WriteString(p.stdoutW, "ADB forwarded to localhost:15570\n")
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			stopArgs = append([]string(nil), args...)
			return nil, nil, nil
		},
	}

	d := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:  runner,
	})
	d.sessionIDGrace = 15 * time.Millisecond

	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8"})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if !strings.HasPrefix(res.SessionID, "bs-tunnel-") {
		t.Fatalf("expected synthetic session ID, got %q", res.SessionID)
	}
	h, err := d.Connect(context.Background(), res)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if h.Serial != "localhost:15570" {
		t.Fatalf("Serial = %q, want localhost:15570", h.Serial)
	}
	_ = h.Close()
	if err := d.Release(context.Background(), res); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// device-tunnel stop has no --serial; a synthetic session is stopped by name.
	if !slices.Equal(stopArgs, []string{"stop", "--device-name", "Pixel 8"}) {
		t.Fatalf("stop args = %v, want stop --device-name \"Pixel 8\"", stopArgs)
	}
}

func TestOrphanReapOnRestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "bs-orphan.json")
	raw := `[{"key":"k1","state":"active","res":{"sessionId":"bs-orphan-77","model":"Pixel 8"}}]`
	if err := os.WriteFile(statePath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}

	var mu sync.Mutex
	var stoppedID string
	runner := &fakeRunner{
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			mu.Lock()
			if len(args) == 3 && args[0] == "stop" && args[1] == "--session-id" {
				stoppedID = args[2]
			}
			mu.Unlock()
			return []byte("ok"), nil, nil
		},
	}

	_, err := NewProvider(Config{
		StatePath: statePath,
		FindCLI:   func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:    mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	waitFor(t, "orphan stop call", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return stoppedID == "bs-orphan-77"
	})
}

func TestPlanGatingErrorsSurfacedClearly(t *testing.T) {
	const (
		user   = "free_tier_user"
		secret = "free-tier-secret-999"
	)

	planMessages := []string{
		"Error: device-tunnel is not enabled on your current BrowserStack plan",
		"Error: Dedicated device access is required for device-tunnel. Please upgrade to an Enterprise plan.",
		"HTTP 403 Forbidden: account not entitled to private device access (key=" + secret + ")",
	}

	for _, msg := range planMessages {
		t.Run(msg[:24], func(t *testing.T) {
			runner := &fakeRunner{
				onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
					p := newFakeProcess()
					go func() {
						_, _ = io.WriteString(p.stderrW, msg+"\n")
						p.finish(errors.New("exit status 1"))
					}()
					return p, nil
				},
			}

			mgr, err := NewProvider(Config{
				FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
				Getenv:  mapEnv(map[string]string{EnvUsername: user, EnvAccessKey: secret}),
				Runner:  runner,
			})
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}

			// Direct Driver.Reserve check for ErrPlanUnsupported + HTTP 403.
			drv := NewDriver(Config{
				FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
				Getenv:  mapEnv(map[string]string{EnvUsername: user, EnvAccessKey: secret}),
				Runner:  runner,
			})
			_, err = drv.Reserve(context.Background(), cloud.StartRequest{Model: "Google Pixel 8"})
			if !errors.Is(err, ErrPlanUnsupported) {
				t.Fatalf("Reserve err = %v, want ErrPlanUnsupported", err)
			}
			if code := cloud.HTTPStatus(err); code != http.StatusForbidden {
				t.Fatalf("HTTPStatus = %d, want 403", code)
			}
			assertNoSecretLeak(t, "plan error", err.Error(), secret, user)

			// Through ADBTunnelManager: surfaces StateFailed with actionable message.
			if _, err := mgr.Start(context.Background(), cloud.StartRequest{Model: "Google Pixel 8"}); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			waitFor(t, "failed session", func() bool {
				ss, _ := mgr.Sessions(context.Background(), false)
				return len(ss) == 1 && ss[0].State == cloud.StateFailed
			})
			ss, _ := mgr.Sessions(context.Background(), false)
			if !strings.Contains(strings.ToLower(ss[0].Error), "device-tunnel") {
				t.Fatalf("session error not actionable: %q", ss[0].Error)
			}
			assertNoSecretLeak(t, "session error", ss[0].Error, secret, user)
		})
	}
}

func TestReserveInputValidationAndPreconditions(t *testing.T) {
	// Not signed in.
	dNoCreds := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  emptyEnv,
	})
	if _, err := dNoCreds.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8"}); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("not signed in err = %v, want ErrNotSignedIn", err)
	}

	// CLI missing.
	dNoCLI := NewDriver(Config{
		FindCLI: func() string { return "" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
	})
	if _, err := dNoCLI.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8"}); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("no CLI err = %v, want ErrNotInstalled", err)
	}

	// Bad inputs.
	d := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:  &fakeRunner{},
	})
	badReqs := []cloud.StartRequest{
		{},
		{Platform: "ios", Model: "iPhone 15"},
		{Model: "--inject"},
		{Model: "Pixel 8", OSVersion: "--bad"},
		{DeviceID: "-bad"},
		{Model: "Pixel\n8"},
		{Model: "Pixel 8", OSVersion: "14\x00"},
	}
	for _, req := range badReqs {
		if _, err := d.Reserve(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("Reserve(%+v) err = %v, want ErrBadRequest", req, err)
		}
	}
}

func TestMergeEnvReplacesDuplicates(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		EnvUsername + "=old-user",
		EnvAccessKey + "=old-key",
		"HOME=/tmp",
	}
	extra := []string{
		EnvUsername + "=new-user",
		EnvAccessKey + "=new-key",
	}
	got := mergeEnv(base, extra)
	if slices.Contains(got, EnvUsername+"=old-user") || slices.Contains(got, EnvAccessKey+"=old-key") {
		t.Fatalf("old creds still present: %v", got)
	}
	if !slices.Contains(got, EnvUsername+"=new-user") || !slices.Contains(got, EnvAccessKey+"=new-key") {
		t.Fatalf("new creds missing: %v", got)
	}
	if !slices.Contains(got, "PATH=/usr/bin") || !slices.Contains(got, "HOME=/tmp") {
		t.Fatalf("unrelated env dropped: %v", got)
	}
}
