package argent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

const fakeBin = "/fake/argent-cloud"

// clearKeyEnv unsets every environment variable the CLI reads a key from, so a
// developer's own key cannot reach a test.
func clearKeyEnv(t *testing.T) {
	t.Helper()
	for _, name := range keyEnvNames {
		t.Setenv(name, "")
	}
}

// newTestProvider builds a provider on cli. mod may adjust the config.
func newTestProvider(t *testing.T, cli *fakeCLI, mod func(*Config)) *Provider {
	t.Helper()
	cfg := Config{FindCLI: func() string { return fakeBin }, RunCLI: cli.run}
	if mod != nil {
		mod(&cfg)
	}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

// newTestTarget builds a Target on cli for an iPhone lease.
func newTestTarget(cli *fakeCLI) *Target {
	return &Target{
		lease: Lease{LeaseID: "lease-t1", UDID: testUDID, Model: "iPhone 16 Pro", OSVersion: "18.2"},
		runCLI: func(ctx context.Context, env []string, args ...string) ([]byte, []byte, error) {
			return cli.run(ctx, fakeBin, env, args...)
		},
		apiKey: func() string { return testAPIKey },
		now:    time.Now,
	}
}

// simDevices is `simctl list devices -j` on a leased machine: two iOS 18.2
// devices (one phone, one tablet), one unavailable phone, a watch that is not
// iOS, and an iPhone on a display-name runtime key.
const simDevices = `{
	"devices": {
		"com.apple.CoreSimulator.SimRuntime.iOS-18-2": [
			{"udid": "A1B2C3D4-E5F6-4789-ABCD-0123456789AB", "name": "iPhone 16 Pro", "state": "Shutdown", "isAvailable": true,
			 "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"},
			{"udid": "22222222-3333-4444-8555-666666666666", "name": "iPad Pro 13-inch (M4)", "state": "Shutdown", "isAvailable": true,
			 "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13-inch-M4-8GB"},
			{"udid": "33333333-3333-4444-8555-666666666666", "name": "iPhone Old", "state": "Shutdown", "isAvailable": false,
			 "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-12"}
		],
		"com.apple.CoreSimulator.SimRuntime.watchOS-11-2": [
			{"udid": "44444444-3333-4444-8555-666666666666", "name": "Apple Watch Ultra 2", "state": "Shutdown", "isAvailable": true,
			 "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.Apple-Watch-Ultra-2"}
		],
		"iOS 17.5": [
			{"udid": "55555555-3333-4444-8555-666666666666", "name": "iPhone 15", "state": "Shutdown", "isAvailable": true,
			 "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-15"}
		]
	}
}`

const (
	udidIPhone16Pro = "A1B2C3D4-E5F6-4789-ABCD-0123456789AB"
	udidIPad        = "22222222-3333-4444-8555-666666666666"
	udidIPhone15    = "55555555-3333-4444-8555-666666666666"
)

func TestMeta(t *testing.T) {
	p, err := NewProvider(Config{})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	meta := p.Meta()
	if meta.ID != "argent" {
		t.Fatalf("Meta.ID = %q, want argent", meta.ID)
	}
	if meta.Label != "Argent Cloud" {
		t.Fatalf("Meta.Label = %q, want Argent Cloud", meta.Label)
	}
	if meta.Kind != cloud.KindCustom {
		t.Fatalf("Meta.Kind = %q, want %q", meta.Kind, cloud.KindCustom)
	}
	if !slices.Equal(meta.Platforms, []string{"ios"}) {
		t.Fatalf("Meta.Platforms = %v, want [ios]", meta.Platforms)
	}
	if !slices.Equal(meta.AuthModes, []cloud.AuthMode{cloud.AuthAPIKey, cloud.AuthCLI}) {
		t.Fatalf("Meta.AuthModes = %v, want [apiKey cli]", meta.AuthModes)
	}
}

// The binary is argent-cloud, with sim-remote as its old name. The generic
// `argent` binary is a different tool and must never be picked.
func TestFindCLINames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	write := func(dir, name string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	dir := t.TempDir()
	override := write(dir, "custom-cli")
	if got := FindCLI(override); got != override {
		t.Fatalf("FindCLI(override) = %q, want %q", got, override)
	}

	// Only `argent` on PATH: not a match.
	only := t.TempDir()
	generic := write(only, "argent")
	t.Setenv("PATH", only)
	if got := FindCLI(""); got == generic {
		t.Fatalf("FindCLI picked the generic argent binary %q", got)
	}

	// sim-remote alone is found as the legacy name.
	legacyDir := t.TempDir()
	simRemote := write(legacyDir, "sim-remote")
	t.Setenv("PATH", legacyDir)
	if got := FindCLI(""); got != simRemote {
		t.Fatalf("FindCLI with sim-remote on PATH = %q, want %q", got, simRemote)
	}

	// argent-cloud beats sim-remote, and argent beside them changes nothing.
	both := t.TempDir()
	write(both, "sim-remote")
	write(both, "argent")
	cloudBin := write(both, "argent-cloud")
	t.Setenv("PATH", both)
	if got := FindCLI(""); got != cloudBin {
		t.Fatalf("FindCLI with argent-cloud on PATH = %q, want %q", got, cloudBin)
	}

	// launchd's minimal PATH: found in ~/.local/bin.
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	installed := write(local, "argent-cloud")
	t.Setenv("PATH", t.TempDir())
	if got := FindCLI(""); got != installed {
		t.Fatalf("FindCLI from ~/.local/bin = %q, want %q", got, installed)
	}
}

func TestParseStatusLogin(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    string
		ok    bool
		email string
	}{
		{"logged_in true", `{"logged_in":true,"email":"a@b.dev"}`, true, "a@b.dev"},
		{"loggedIn true", `{"loggedIn":true}`, true, ""},
		{"explicit false wins over an identity", `{"logged_in":false,"email":"a@b.dev"}`, false, "a@b.dev"},
		{"identity string", `{"user":"someone"}`, true, ""},
		{"identity object", `{"account":{"email":"x@y.dev"}}`, true, "x@y.dev"},
		{"unknown shape is not logged in", `{"leases":[],"daemon":"running"}`, false, ""},
		{"empty object", `{}`, false, ""},
		{"not json", `Not logged in. Run argent-cloud login.`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, ok := parseStatusLogin([]byte(tc.in))
			if ok != tc.ok || info.Email != tc.email {
				t.Fatalf("parseStatusLogin(%s) = %+v, %v; want email %q, ok %v", tc.in, info, ok, tc.email, tc.ok)
			}
		})
	}
}

// Account reads the CLI's own login from `status --json`; the old provider
// asked for `auth status`, which argent-cloud does not have.
func TestAccountReadsStatus(t *testing.T) {
	clearKeyEnv(t)
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case slices.Equal(args, []string{"--version"}):
			return []byte("argent-cloud 1.8.0\n"), nil, nil
		case slices.Equal(args, []string{"status", "--json"}):
			return []byte(loggedIn), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	cli.daemon = nil // this test scripts status itself
	p := newTestProvider(t, cli, nil)
	acct := p.Account(context.Background())
	if !acct.CLIInstalled || !acct.SignedIn || acct.AuthMethod != "cli" || acct.Email != "dev@example.com" || acct.CLIVersion != "argent-cloud 1.8.0" {
		t.Fatalf("Account = %+v", acct)
	}

	cli2 := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if slices.Equal(args, []string{"status", "--json"}) {
			return []byte(notLoggedIn), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	if acct := newTestProvider(t, cli2, nil).Account(context.Background()); acct.SignedIn {
		t.Fatalf("Account = %+v, want signed out", acct)
	}
}

func TestAuthEnvPrecedenceCredStoreAndRedaction(t *testing.T) {
	clearKeyEnv(t)
	credPath := filepath.Join(t.TempDir(), "cloud-creds.json")
	creds, err := cloud.NewCredStore(credPath)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	var traceMu sync.Mutex
	var traces []map[string]any
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case slices.Equal(args, []string{"--version"}):
			return []byte("argent-cloud 1.8.0\n"), nil, nil
		case slices.Equal(args, []string{"status", "--json"}):
			return []byte(notLoggedIn), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	p := newTestProvider(t, cli, func(c *Config) {
		c.Creds = creds
		c.Trace = func(ev map[string]any) {
			traceMu.Lock()
			traces = append(traces, ev)
			traceMu.Unlock()
		}
	})
	ctx := context.Background()

	acct := p.Account(ctx)
	if !acct.CLIInstalled || acct.SignedIn {
		t.Fatalf("initial Account = %+v", acct)
	}
	if _, _, err := p.SignIn(ctx, cloud.SignInRequest{APIKey: "bad key with spaces"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(bad key) err = %v, want ErrBadRequest", err)
	}
	// Argent Cloud has no scopes: a scope is refused, not silently dropped.
	if _, _, err := p.SignIn(ctx, cloud.SignInRequest{APIKey: "ak_stored_key_111111", Scope: "team-ios"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(scope) err = %v, want ErrBadRequest", err)
	}
	storedKey := "ak_stored_key_111111"
	status, acct, err := p.SignIn(ctx, cloud.SignInRequest{APIKey: storedKey})
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if status != http.StatusOK || !acct.SignedIn || acct.AuthMethod != "stored" {
		t.Fatalf("SignIn returned status=%d acct=%+v", status, acct)
	}
	fi, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("stat cred file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("cred file mode = %o, want 0600", fi.Mode().Perm())
	}
	acctJSON, _ := json.Marshal(acct)
	traceMu.Lock()
	traceJSON, _ := json.Marshal(traces)
	traceMu.Unlock()
	for _, leak := range []string{string(acctJSON), string(traceJSON)} {
		if strings.Contains(leak, storedKey) {
			t.Fatalf("API key leaked: %s", leak)
		}
	}

	// The environment outranks the store, on every name the CLI reads.
	for _, name := range keyEnvNames {
		t.Setenv(name, testAPIKey)
		if acct := p.Account(ctx); !acct.SignedIn || acct.AuthMethod != "env" {
			t.Fatalf("Account with %s set = %+v, want env", name, acct)
		}
		t.Setenv(name, "")
	}

	acct, err = p.SignOut(ctx)
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acct.SignedIn {
		t.Fatalf("Account after SignOut = %+v, want signed out", acct)
	}
	if _, ok := creds.Get(ProviderID); ok {
		t.Fatal("CredStore still holds credentials after SignOut")
	}
	// loupe never runs `logout`: it would release every lease on the account.
	if n := cli.count(func(a []string) bool { return a[0] == "logout" }); n != 0 {
		t.Fatalf("SignOut ran logout %d times", n)
	}
}

// The catalog is one static entry: argent-cloud has no iOS catalog command
// (`configs` lists Android presets), so asking the CLI would mean a command
// that does not apply. It still checks for the CLI and a login.
func TestCatalogIsStatic(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	cli := newFakeCLI(t, nil)
	p := newTestProvider(t, cli, nil)

	cat, err := p.Catalog(context.Background(), "")
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(cat.Models) != 1 || cat.Models[0].Model != anyModel || cat.Models[0].Platform != "ios" || !cat.Models[0].Available {
		t.Fatalf("Catalog.Models = %+v", cat.Models)
	}
	if got := cat.Platforms["ios"]; len(got) != 1 || got[0] != cat.Models[0] {
		t.Fatalf("Catalog.Platforms = %+v", cat.Platforms)
	}
	if n := len(cli.snapshot()); n != 0 {
		t.Fatalf("Catalog ran the CLI %d times, want 0", n)
	}
	if _, err := p.Catalog(context.Background(), "team"); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("Catalog(scope) = %v, want ErrBadRequest", err)
	}

	noCLI := newTestProvider(t, cli, func(c *Config) { c.FindCLI = func() string { return "" } })
	if _, err := noCLI.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Catalog without CLI = %v, want ErrNotInstalled", err)
	}

	// No key: signed in only if the CLI itself holds a login.
	t.Setenv(EnvAPIKey, "")
	out := notLoggedIn
	cli2 := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if slices.Equal(args, []string{"status", "--json"}) {
			return []byte(out), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	cli2.daemon = nil
	p2 := newTestProvider(t, cli2, nil)
	if _, err := p2.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Catalog signed out = %v, want ErrNotSignedIn", err)
	}
	out = loggedIn
	if _, err := p2.Catalog(context.Background(), ""); err != nil {
		t.Fatalf("Catalog with CLI login = %v", err)
	}
}

func TestParseSimulatorsAndPick(t *testing.T) {
	sims, err := parseSimulators([]byte(simDevices))
	if err != nil {
		t.Fatalf("parseSimulators: %v", err)
	}
	var names []string
	for _, s := range sims {
		names = append(names, s.Name+"@"+s.OSVersion)
	}
	want := []string{"iPad Pro 13-inch (M4)@18.2", "iPhone 16 Pro@18.2", "iPhone 15@17.5"}
	if !slices.Equal(names, want) {
		t.Fatalf("simulators = %v, want %v (unavailable and non-iOS dropped)", names, want)
	}
	for _, bad := range []string{`{}`, `not json`, `{"devices":null}`} {
		if _, err := parseSimulators([]byte(bad)); err == nil {
			t.Errorf("parseSimulators(%q) succeeded", bad)
		}
	}

	for _, tc := range []struct {
		name              string
		model, os, udid   string
		wantUDID, wantErr string
	}{
		{name: "no selector prefers a phone", wantUDID: udidIPhone16Pro},
		{name: "model, any case", model: "iphone 15", wantUDID: udidIPhone15},
		{name: "os prefix", os: "iOS 17", wantUDID: udidIPhone15},
		{name: "os exact", os: "18.2", model: "iPad Pro 13-inch (M4)", wantUDID: udidIPad},
		{name: "udid", udid: udidIPad, wantUDID: udidIPad},
		{name: "model and os disagree", model: "iPhone 16 Pro", os: "17", wantErr: "no simulator"},
		{name: "unknown udid", udid: testUDID2, wantErr: "no simulator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pickSimulator(sims, tc.model, tc.os, tc.udid)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("pickSimulator = %+v, %v; want error %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got.UDID != tc.wantUDID {
				t.Fatalf("pickSimulator = %+v, %v; want %s", got, err, tc.wantUDID)
			}
		})
	}

	booted := slices.Clone(sims)
	for i := range booted {
		if booted[i].UDID == udidIPhone15 {
			booted[i].State = "Booted"
		}
	}
	if got, _ := pickSimulator(booted, "", "", ""); got.UDID != udidIPhone15 {
		t.Fatalf("with no selector a booted simulator should win, got %+v", got)
	}
}

// acquire takes no model, OS, UDID or scope. loupe must not send them.
func TestAcquireArgsCarryNoSelectors(t *testing.T) {
	args := acquireArgs()
	if args[0] != "acquire" || argValue(args, "--platform") != "ios" || !slices.Contains(args, "--json") {
		t.Fatalf("acquireArgs = %v", args)
	}
	for _, banned := range []string{"--model", "--os-version", "--udid", "--scope", "cloud"} {
		if slices.Contains(args, banned) {
			t.Fatalf("acquireArgs carries %s: %v", banned, args)
		}
	}
	if err := validateArgv(args); err != nil {
		t.Fatalf("the real CLI would reject acquireArgs: %v", err)
	}
	// The CLI waits shorter than loupe does, so its own timeout message wins.
	if secs := argValue(args, "--timeout"); secs == "" {
		t.Fatal("acquire has no --timeout")
	}
}

func TestParseAcquireOutput(t *testing.T) {
	l, err := parseAcquireOutput([]byte(`{"lease_id":"lease-1"}`))
	if err != nil || l.LeaseID != "lease-1" || l.UDID != "" {
		t.Fatalf("machine lease = %+v, %v (a lease with no UDID is valid: the simulator is chosen after)", l, err)
	}
	l, err = parseAcquireOutput([]byte(`{"leaseId":"lease-2","udid":"` + testUDID + `","model":"iPhone 16","os_version":"18.2","expires_at":"2099-01-02T03:04:05Z"}`))
	if err != nil || l.LeaseID != "lease-2" || l.UDID != testUDID || l.Model != "iPhone 16" || l.OSVersion != "18.2" || l.ExpiresAt.Year() != 2099 {
		t.Fatalf("full lease = %+v, %v", l, err)
	}
	if l, err := parseAcquireOutput([]byte(`{"lease_id":"lease-3","udid":"nope"}`)); err == nil || l.LeaseID != "lease-3" {
		t.Fatalf("bad UDID = %+v, %v; want an error that still carries the lease ID", l, err)
	}
	for _, bad := range []string{`not json`, `{}`, `{"lease_id":"../x"}`, `{"lease_id":42}`} {
		if l, err := parseAcquireOutput([]byte(bad)); err == nil || l.LeaseID != "" {
			t.Errorf("parseAcquireOutput(%q) = %+v, %v", bad, l, err)
		}
	}
}

// The whole start, in the real grammar: login check, acquire with no
// selectors, simulator chosen from `simctl list devices -j` on the leased
// machine, boot by bootstatus -b, release by --lease.
func TestLifecycleAcquireBootDecorateRelease(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "argent-state.json")
	acquireGate := make(chan struct{})
	var regMu sync.Mutex
	var registered []target.Target
	var unregistered []string

	cli := newFakeCLI(t, func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			select {
			case <-acquireGate:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
			return []byte(`{"lease_id":"lease-abc-123","expires_at":"2099-12-11T21:00:00Z"}`), nil, nil
		case isSimList(args):
			return []byte(simDevices), nil, nil
		case isBootstatus(args):
			if args[2] != udidIPhone16Pro {
				return nil, []byte("wrong simulator " + args[2]), errors.New("exit status 1")
			}
			return []byte("Booted\n"), nil, nil
		case releaseOf(args) == "lease-abc-123":
			return []byte(`{"released":true}`), nil, nil
		}
		return nil, []byte("unexpected: " + strings.Join(args, " ")), errors.New("unexpected")
	})
	p := newTestProvider(t, cli, func(c *Config) {
		c.StatePath = statePath
		c.Register = func(tgt target.Target) {
			regMu.Lock()
			registered = append(registered, tgt)
			regMu.Unlock()
		}
		c.Unregister = func(id, reason string) {
			regMu.Lock()
			unregistered = append(unregistered, id+":"+reason)
			regMu.Unlock()
		}
	})

	ctx := context.Background()
	resp, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "iPhone 16 Pro", OSVersion: "18.2"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	decs := p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil {
		t.Fatalf("starting Decorations = %+v, want 1 placeholder", decs)
	}
	ph := decs[0].Placeholder
	if ph.ID != "argent-starting:"+resp.Key || ph.Kind != "cloud" || ph.OS != "ios" || ph.State != cloud.StateStarting || ph.Label != "Argent iPhone 16 Pro (control only)" {
		t.Fatalf("Placeholder = %+v", ph)
	}
	if _, err := p.SignOut(ctx); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while starting err = %v, want ErrConflict", err)
	}

	close(acquireGate)
	waitUntil(t, 3*time.Second, func() bool {
		regMu.Lock()
		defer regMu.Unlock()
		return len(registered) == 1
	}, "target registration")
	regMu.Lock()
	tgt := registered[0]
	regMu.Unlock()
	if tgt.ID() != "argent:lease-abc-123" || tgt.Kind() != target.KindCloud || tgt.Label() != "Argent iPhone 16 Pro (control only)" {
		t.Fatalf("registered target = (%q, %q, %q)", tgt.ID(), tgt.Kind(), tgt.Label())
	}
	if at, ok := tgt.(*Target); !ok || at.Lease().UDID != udidIPhone16Pro || at.Lease().OSVersion != "18.2" {
		t.Fatalf("lease = %+v", tgt)
	}

	// The order, and that acquire carried no selector.
	var verbs []string
	for _, c := range cli.snapshot() {
		verbs = append(verbs, strings.Join(c.Args[:min(2, len(c.Args))], " "))
		if isAcquire(c.Args) && !slices.Equal(c.Args, acquireArgs()) {
			t.Fatalf("acquire = %v, want %v", c.Args, acquireArgs())
		}
	}
	// The daemon starts signed out, so loupe signs it in and reads the login back first.
	if want := []string{"status --json", "login --api-key", "status --json", "acquire --platform", "simctl list", "simctl bootstatus"}; !slices.Equal(verbs, want) {
		t.Fatalf("CLI calls = %v, want %v", verbs, want)
	}

	decs = p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder != nil {
		t.Fatalf("active Decorations = %+v, want 1 MatchTargetID", decs)
	}
	if decs[0].MatchTargetID != "argent:lease-abc-123" || decs[0].Info.Provider != "argent" || decs[0].Info.SessionID != "lease-abc-123" {
		t.Fatalf("active decoration = %+v", decs[0])
	}
	if decs[0].Info.ViewerURL != "" {
		t.Fatalf("ViewerURL = %q: argent-cloud has no web viewer", decs[0].Info.ViewerURL)
	}
	if _, err := p.SignOut(ctx); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while active err = %v, want ErrConflict", err)
	}

	remaining, err := p.Stop(ctx, "argent:lease-abc-123")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining sessions after Stop = %+v, want empty", remaining)
	}
	regMu.Lock()
	gotUnreg := append([]string(nil), unregistered...)
	regMu.Unlock()
	if !slices.Equal(gotUnreg, []string{"argent:lease-abc-123:shutDown"}) {
		t.Fatalf("unregistered = %v", gotUnreg)
	}
	var rel [][]string
	for _, c := range cli.snapshot() {
		if isRelease(c.Args) {
			rel = append(rel, c.Args)
		}
	}
	if len(rel) != 1 || !slices.Equal(rel[0], []string{"release", "--lease", "lease-abc-123"}) {
		t.Fatalf("release calls = %v, want one `release --lease lease-abc-123`", rel)
	}
}

// No model asked and no UDID on the lease: the provider still has to pick a
// simulator from the machine.
func TestStartWithoutSelectorsPicksFromTheMachine(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	var regMu sync.Mutex
	var got *Target
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-m1"}`), nil, nil
		case isSimList(args):
			return []byte(simDevices), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newTestProvider(t, cli, func(c *Config) {
		c.Register = func(tgt target.Target) {
			regMu.Lock()
			got, _ = tgt.(*Target)
			regMu.Unlock()
		}
	})
	// The catalog's one entry is passed back as the model.
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: anyModel}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { regMu.Lock(); defer regMu.Unlock(); return got != nil }, "registration")
	if l := got.Lease(); l.UDID != udidIPhone16Pro || l.Model != "iPhone 16 Pro" {
		t.Fatalf("lease = %+v, want the first phone", l)
	}
}

func TestStartWithNoMatchingSimulatorReleasesLease(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	var released atomic.Bool
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-nomatch"}`), nil, nil
		case isSimList(args):
			return []byte(simDevices), nil, nil
		case releaseOf(args) == "lease-nomatch":
			released.Store(true)
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newTestProvider(t, cli, nil)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iPhone 99"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, released.Load, "release of the lease with no matching simulator")
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "failed session")
	s, _ := sessionByKey(p, resp.Key)
	if !strings.Contains(s.Error, "no simulator") {
		t.Fatalf("session error = %q", s.Error)
	}
	if cli.count(isBootstatus) != 0 {
		t.Fatal("booted a simulator that was never picked")
	}
}

// acquire needs the daemon to hold a login. When it does not, loupe logs in
// with the key in the environment and never in argv.
func TestStartLogsInWithKeyInEnvOnly(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	var loggedInNow atomic.Bool
	var regCount atomic.Int32
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			if loggedInNow.Load() {
				return []byte(loggedIn), nil, nil
			}
			return []byte(notLoggedIn), nil, nil
		case isLogin(args):
			loggedInNow.Store(true)
			return []byte("ok\n"), nil, nil
		case isAcquire(args):
			if !loggedInNow.Load() {
				return nil, []byte("not logged in"), errors.New("exit status 1")
			}
			return []byte(`{"lease_id":"lease-login","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	cli.daemon = nil // this test scripts its own login state
	p := newTestProvider(t, cli, func(c *Config) { c.Register = func(target.Target) { regCount.Add(1) } })
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { return regCount.Load() == 1 }, "active lease")

	loginAt, acquireAt := -1, -1
	for i, c := range cli.snapshot() {
		for _, a := range c.Args {
			if strings.Contains(a, testAPIKey) {
				t.Fatalf("API key in argv: %v", c.Args)
			}
		}
		if isLogin(c.Args) {
			loginAt = i
			if !slices.Equal(c.Args, []string{"login", "--api-key"}) {
				t.Fatalf("login argv = %v", c.Args)
			}
			for _, name := range keyEnvNames {
				if c.envVal(name) != testAPIKey {
					t.Fatalf("login env %s = %q, want the key", name, c.envVal(name))
				}
			}
		}
		if isAcquire(c.Args) && acquireAt < 0 {
			acquireAt = i
			if c.envVal(EnvAPIKey) != "" {
				t.Fatal("acquire carries the key: only login should")
			}
		}
	}
	if loginAt < 0 || acquireAt < loginAt {
		t.Fatalf("login at %d, acquire at %d: login must come first", loginAt, acquireAt)
	}
}

func TestStartAndSignInRefuseScope(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	cli := newFakeCLI(t, nil)
	p := newTestProvider(t, cli, nil)
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Scope: "team"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("Start(scope) = %v, want ErrBadRequest", err)
	}
	if n := len(cli.snapshot()); n != 0 {
		t.Fatalf("CLI ran %d times for a refused start", n)
	}
}

func TestStartErrorsRedactSecrets(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return nil, []byte("HTTP 500 for https://cloud.argent.dev/s/1?token=tok123 with Bearer " + testAPIKey + " " + EnvAPIKey + "=" + testAPIKey), errors.New("exit status 1")
		}
		return nil, nil, errors.New("unexpected")
	})
	p := newTestProvider(t, cli, nil)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "failed start")
	s, _ := sessionByKey(p, resp.Key)
	for _, leak := range []string{testAPIKey, "tok123"} {
		if strings.Contains(s.Error, leak) {
			t.Fatalf("session error leaks %q: %s", leak, s.Error)
		}
	}
}

func TestBootFailureReleasesLease(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	var released atomic.Bool
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-boot-fail","udid":"` + testUDID + `","model":"iPhone 16"}`), nil, nil
		case isBootstatus(args):
			return nil, []byte("simulator failed to boot"), errors.New("exit status 1")
		case releaseOf(args) == "lease-boot-fail":
			released.Store(true)
			return []byte(`{"ok":true}`), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	p := newTestProvider(t, cli, nil)
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 3*time.Second, released.Load, "lease release after bootstatus failure")
	// bootstatus -b boots the device itself: there is no separate boot step.
	if n := cli.count(func(a []string) bool { return len(a) > 1 && a[1] == "boot" }); n != 0 {
		t.Fatalf("ran simctl boot %d times", n)
	}
}

func TestCrashOrphanCleanupAndStopAll(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "argent-state.json")
	saved := []*leaseItem{{
		Key:       "orphan01",
		Lease:     Lease{LeaseID: "lease-orphan-999", UDID: testUDID, Model: "iPhone 16"},
		Target:    "argent:lease-orphan-999",
		State:     cloud.StateActive,
		StartedAt: time.Now().Add(-10 * time.Minute).UTC(),
	}}
	if err := cloud.SaveJSON(statePath, saved); err != nil {
		t.Fatalf("SaveJSON: %v", err)
	}

	var orphanReleased atomic.Bool
	var releaseInFlight, maxConcurrent, acquireCount atomic.Int32
	releaseBarrier := make(chan struct{})
	var barrierOnce sync.Once
	var mu sync.Mutex
	releasedIDs := map[string]bool{}

	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case releaseOf(args) == "lease-orphan-999":
			orphanReleased.Store(true)
			return []byte(`{"ok":true}`), nil, nil
		case isAcquire(args):
			if acquireCount.Add(1) == 1 {
				return []byte(`{"lease_id":"lease-live-1","udid":"` + testUDID + `","model":"iPhone 16"}`), nil, nil
			}
			return []byte(`{"lease_id":"lease-live-2","udid":"` + testUDID2 + `","model":"iPhone 16 Pro"}`), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		case isRelease(args):
			cur := releaseInFlight.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				barrierOnce.Do(func() { close(releaseBarrier) })
			}
			select {
			case <-releaseBarrier:
			case <-time.After(time.Second):
			}
			releaseInFlight.Add(-1)
			mu.Lock()
			releasedIDs[releaseOf(args)] = true
			mu.Unlock()
			return []byte(`{"ok":true}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})

	// A state file from before owner keys were recorded: the daemon proves it
	// holds the lease through `list`.
	cli.daemon.hold("lease-orphan-999", testAPIKey)
	var regCount atomic.Int32
	var unreg []string
	p := newTestProvider(t, cli, func(c *Config) {
		c.StatePath = statePath
		c.Register = func(target.Target) { regCount.Add(1) }
		c.Unregister = func(id, reason string) {
			mu.Lock()
			unreg = append(unreg, id+":"+reason)
			mu.Unlock()
		}
	})
	waitUntil(t, 3*time.Second, orphanReleased.Load, "orphan release")

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
			t.Fatalf("Start %d: %v", i+1, err)
		}
	}
	waitUntil(t, 3*time.Second, func() bool { return regCount.Load() == 2 }, "two active leases")

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p.StopAll(stopCtx)

	if maxConcurrent.Load() < 2 {
		t.Fatalf("StopAll max concurrent releases = %d, want >= 2", maxConcurrent.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if !releasedIDs["lease-live-1"] || !releasedIDs["lease-live-2"] {
		t.Fatalf("released leases = %v", releasedIDs)
	}
	if len(unreg) < 2 {
		t.Fatalf("unregistered targets = %v, want at least 2", unreg)
	}
}

// While a lease is active loupe pings the daemon, so the daemon's idle timeout
// does not release a machine loupe is driving. The ping is a bare `keepalive`.
func TestTickKeepsDaemonAlive(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	var regCount atomic.Int32
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-ka","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		case isKeepalive(args):
			return nil, nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	var nowMu sync.Mutex
	clock := time.Now()
	now := func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return clock }
	advance := func(d time.Duration) { nowMu.Lock(); clock = clock.Add(d); nowMu.Unlock() }
	p := newTestProvider(t, cli, func(c *Config) {
		c.Now = now
		c.Register = func(target.Target) { regCount.Add(1) }
	})
	ctx := context.Background()

	p.tick(ctx) // nothing active: no ping
	time.Sleep(20 * time.Millisecond)
	if n := cli.count(isKeepalive); n != 0 {
		t.Fatalf("keepalive with no lease: %d", n)
	}

	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { return regCount.Load() == 1 }, "active lease")

	p.tick(ctx)
	waitUntil(t, 3*time.Second, func() bool { return cli.count(isKeepalive) == 1 }, "first keepalive")
	p.tick(ctx) // inside the interval: no second ping
	time.Sleep(20 * time.Millisecond)
	if n := cli.count(isKeepalive); n != 1 {
		t.Fatalf("keepalive inside the interval: %d", n)
	}
	advance(keepaliveEvery + time.Second)
	p.tick(ctx)
	waitUntil(t, 3*time.Second, func() bool { return cli.count(isKeepalive) == 2 }, "second keepalive")
	for _, c := range cli.snapshot() {
		if isKeepalive(c.Args) && len(c.Args) != 1 {
			t.Fatalf("keepalive argv = %v, want bare", c.Args)
		}
	}
}

func TestTargetTapSwipeUseNormalizedCoordinates(t *testing.T) {
	var shots atomic.Int32
	var mu sync.Mutex
	var input [][]string
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case args[0] == "simctl" && args[1] == "io":
			shots.Add(1)
			return nil, nil, writeScreenshot(args, makeTestPNG(t, 1000, 2000))
		case args[0] == "input":
			mu.Lock()
			input = append(input, append([]string(nil), args...))
			mu.Unlock()
			return nil, nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	tgt := newTestTarget(cli)
	ctx := context.Background()

	if err := tgt.Tap(ctx, 250, 1000); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := tgt.Tap(ctx, -5, 5000); err != nil { // off screen: clamped, never a negative flag
		t.Fatalf("Tap clamp: %v", err)
	}
	if err := tgt.Swipe(ctx, 100, 200, 900, 1800, 0); err != nil {
		t.Fatalf("Swipe: %v", err)
	}
	if err := tgt.Swipe(ctx, 0, 0, 1000, 2000, 99999); err != nil {
		t.Fatalf("Swipe long: %v", err)
	}
	if got := shots.Load(); got != 1 {
		t.Fatalf("screen size read %d times, want once and cached", got)
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][]string{
		{"input", "tap", testUDID, "0.25000", "0.50000"},
		{"input", "tap", testUDID, "0.00000", "1.00000"},
		{"input", "swipe", testUDID, "0.10000", "0.10000", "0.90000", "0.90000", "--duration-ms", "300"},
		{"input", "swipe", testUDID, "0.00000", "0.00000", "1.00000", "1.00000", "--duration-ms", "10000"},
	}
	if len(input) != len(want) {
		t.Fatalf("input calls = %v", input)
	}
	for i := range want {
		if !slices.Equal(input[i], want[i]) {
			t.Errorf("input[%d] = %v, want %v", i, input[i], want[i])
		}
	}
	if w, h, err := tgt.ScreenSize(ctx); err != nil || w != 1000 || h != 2000 {
		t.Fatalf("ScreenSize = %d, %d, %v", w, h, err)
	}
}

func TestFrac(t *testing.T) {
	for _, tc := range []struct {
		v, size int
		want    string
	}{
		{0, 100, "0.00000"}, {50, 100, "0.50000"}, {100, 100, "1.00000"},
		{-1, 100, "0.00000"}, {101, 100, "1.00000"}, {1, 3, "0.33333"},
	} {
		if got := frac(tc.v, tc.size); got != tc.want {
			t.Errorf("frac(%d, %d) = %q, want %q", tc.v, tc.size, got, tc.want)
		}
	}
}

// argent-cloud has no `input text`, `input key` or accessibility command.
func TestTargetTextKeyAndTreeAreUnsupported(t *testing.T) {
	cli := newFakeCLI(t, nil)
	tgt := newTestTarget(cli)
	ctx := context.Background()
	if err := tgt.TypeText(ctx, "hello"); !errors.Is(err, target.ErrNoControl) {
		t.Fatalf("TypeText = %v, want target.ErrNoControl", err)
	}
	if err := tgt.PressKey(ctx, 66); !errors.Is(err, target.ErrNoControl) {
		t.Fatalf("PressKey = %v, want target.ErrNoControl", err)
	}
	if err := tgt.TypeText(ctx, ""); err != nil {
		t.Fatalf("TypeText(\"\") = %v, want nil", err)
	}
	if !strings.Contains(tgt.TypeText(ctx, "x").Error(), "argent-cloud") {
		t.Fatal("the error should say which CLI lacks the command")
	}
	if _, ok := any(tgt).(target.Inspector); ok {
		t.Fatal("Target still claims to be an Inspector: argent-cloud has no accessibility command")
	}
	if n := len(cli.snapshot()); n != 0 {
		t.Fatalf("unsupported operations ran the CLI %d times", n)
	}
}

func TestTargetScreenshotUsesALocalPath(t *testing.T) {
	var path string
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		path = args[len(args)-1]
		if !filepath.IsAbs(path) || args[0] != "simctl" || args[3] != "screenshot" {
			return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
		}
		return nil, nil, writeScreenshot(args, makeTestPNG(t, 300, 600))
	})
	tgt := newTestTarget(cli)
	png, err := tgt.Screenshot(context.Background())
	if err != nil || len(png) == 0 || !strings.HasPrefix(string(png), string(target.PNGMagic)) {
		t.Fatalf("Screenshot = %d bytes, %v", len(png), err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary screenshot %s left behind: %v", path, err)
	}

	// Not a PNG, and nothing written, are both errors.
	bad := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		return nil, nil, writeScreenshot(args, []byte("<html>login</html>"))
	})
	if _, err := newTestTarget(bad).Screenshot(context.Background()); err == nil {
		t.Fatal("a non-PNG screenshot was accepted")
	}
	none := newFakeCLI(t, func(context.Context, string, []string, ...string) ([]byte, []byte, error) { return nil, nil, nil })
	if _, err := newTestTarget(none).Screenshot(context.Background()); err == nil {
		t.Fatal("a screenshot with no file was accepted")
	}
}

// loupe has no MoQ client, so an Argent target is control-only. Open answers
// the typed ErrControlOnly without touching the CLI, the target says so through
// ControlOnly and its label, and control (tap, swipe, screenshot) keeps working.
func TestTargetIsControlOnly(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		calls = append(calls, append([]string(nil), args...))
		mu.Unlock()
		if len(args) > 0 && args[0] == "input" {
			return []byte(`{}`), nil, nil
		}
		return nil, nil, writeScreenshot(args, makeTestPNG(t, 300, 600))
	})
	tgt := newTestTarget(cli)
	if !tgt.ControlOnly() {
		t.Fatal("ControlOnly = false")
	}
	if got := tgt.Label(); !strings.HasSuffix(got, "(control only)") {
		t.Fatalf("Label = %q, want a control-only suffix", got)
	}

	_, err := tgt.Open(context.Background(), target.Options{})
	if !errors.Is(err, ErrControlOnly) {
		t.Fatalf("Open = %v, want ErrControlOnly", err)
	}
	mu.Lock()
	n := len(calls)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("Open ran the CLI %d times: %v", n, calls)
	}

	// Control still works on a control-only target.
	if _, err := tgt.Screenshot(context.Background()); err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if err := tgt.Tap(context.Background(), 10, 10); err != nil {
		t.Fatalf("Tap: %v", err)
	}

	tgt.markClosed()
	if _, err := tgt.Open(context.Background(), target.Options{}); err == nil || errors.Is(err, ErrControlOnly) {
		t.Fatalf("Open after release = %v, want a released error", err)
	}
}

// activeCLI is a fake that lets one iPhone 16 Pro start reach Active and
// releases it on request.
func activeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	return newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case slices.Equal(args, []string{"--version"}):
			return []byte("argent-cloud 1.8.0\n"), nil, nil
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-active-1"}`), nil, nil
		case isSimList(args):
			return []byte(simDevices), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		case isRelease(args):
			return []byte(`{}`), nil, nil
		}
		return nil, []byte("unexpected: " + strings.Join(args, " ")), errors.New("unexpected")
	})
}

// An active session says why it has no video, so the UI need not guess.
func TestActiveSessionReportsControlOnly(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	p := newTestProvider(t, activeCLI(t), nil)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateActive
	}, "active")
	s, _ := sessionByKey(p, resp.Key)
	if s.Reason != ControlOnlyReason {
		t.Fatalf("active Reason = %q, want %q", s.Reason, ControlOnlyReason)
	}
}

func TestTargetSimctlOperations(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		mu.Lock()
		calls = append(calls, append([]string(nil), args...))
		mu.Unlock()
		switch args[1] {
		case "install":
			return []byte(`{"bundleId":"com.example.app"}`), nil, nil
		case "launch":
			if args[3] == "com.example.missing" {
				return nil, []byte("The application is not installed"), errors.New("exit status 1")
			}
			return []byte(args[3] + ": 4242\n"), nil, nil
		}
		return nil, nil, nil
	})
	tgt := newTestTarget(cli)
	ctx := context.Background()

	res, err := tgt.InstallApp(ctx, "/tmp/Example.app")
	if err != nil || res.BundleID != "com.example.app" {
		t.Fatalf("InstallApp = %+v, %v", res, err)
	}
	lr, err := tgt.Launch(ctx, "com.example.app", "")
	if err != nil || lr.PID != 4242 {
		t.Fatalf("Launch = %+v, %v", lr, err)
	}
	if _, err := tgt.Launch(ctx, "com.example.missing", ""); !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("Launch missing = %v, want ErrAppNotInstalled", err)
	}
	if _, err := tgt.OpenURL(ctx, "https://example.com/path"); err != nil {
		t.Fatalf("OpenURL: %v", err)
	}
	if err := tgt.Terminate(ctx, "com.example.app"); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][]string{
		{"simctl", "install", testUDID, "/tmp/Example.app"},
		{"simctl", "launch", testUDID, "com.example.app"},
		{"simctl", "launch", testUDID, "com.example.missing"},
		{"simctl", "openurl", testUDID, "https://example.com/path"},
		{"simctl", "terminate", testUDID, "com.example.app"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %v", calls)
	}
	for i := range want {
		if !slices.Equal(calls[i], want[i]) {
			t.Errorf("call %d = %v, want %v", i, calls[i], want[i])
		}
	}
}

func TestInputValidationRejectsUnsafeArgs(t *testing.T) {
	cli := newFakeCLI(t, nil)
	tgt := newTestTarget(cli)
	ctx := context.Background()
	if _, err := tgt.Launch(ctx, "x; rm -rf /", ""); err == nil {
		t.Error("Launch accepted a shell-looking bundle ID")
	}
	if err := tgt.Terminate(ctx, "-flag"); err == nil {
		t.Error("Terminate accepted a flag as a bundle ID")
	}
	if _, err := tgt.InstallApp(ctx, "-evil"); err == nil {
		t.Error("InstallApp accepted a flag as a path")
	}
	bad := newTestTarget(cli)
	bad.lease.UDID = "not-a-udid"
	if err := bad.Tap(ctx, 1, 1); err == nil {
		t.Error("Tap ran on an invalid UDID")
	}
	if _, err := bad.Screenshot(ctx); err == nil {
		t.Error("Screenshot ran on an invalid UDID")
	}
	if n := len(cli.snapshot()); n != 0 {
		t.Fatalf("rejected operations ran the CLI %d times: %v", n, cli.snapshot())
	}
}

// Compares what loupe emits with the installed CLI's own --help. Skipped when
// the CLI is absent. Only --help is run: no login, no lease, no network.
func TestEmittedFlagsExistInRealHelp(t *testing.T) {
	bin := FindCLI("")
	if bin == "" || filepath.Base(bin) != "argent-cloud" {
		t.Skip("argent-cloud is not installed")
	}
	help := func(sub ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, append(sub, "--help")...).CombinedOutput()
		if err != nil {
			t.Skipf("%s %s --help: %v", bin, strings.Join(sub, " "), err)
		}
		return string(out)
	}
	for _, tc := range []struct {
		sub   []string
		flags []string
	}{
		{[]string{"acquire"}, []string{"--platform", "--timeout", "--json"}},
		{[]string{"release"}, []string{"--lease"}},
		{[]string{"status"}, []string{"--json"}},
		{[]string{"login"}, []string{"--api-key"}},
		{[]string{"list"}, []string{"--json"}},
		{[]string{"input", "swipe"}, []string{"--duration-ms"}},
	} {
		text := help(tc.sub...)
		for _, f := range tc.flags {
			if !strings.Contains(text, f) {
				t.Errorf("`%s --help` has no %s", strings.Join(tc.sub, " "), f)
			}
		}
	}
	text := help("input")
	for _, sub := range []string{"tap", "swipe"} {
		if !strings.Contains(text, sub) {
			t.Errorf("`input --help` has no %s", sub)
		}
	}
	if acq := help("acquire"); strings.Contains(acq, "--model") || strings.Contains(acq, "--udid") {
		t.Error("acquire grew selectors: loupe can pass the model again")
	}
}
