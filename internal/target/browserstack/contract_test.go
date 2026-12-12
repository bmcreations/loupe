package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	testUser   = "bs_contract_user"
	testSecret = "bs-contract-secret-xyz"

	s23ID   = "R5CT12345"
	s23Name = "Samsung Galaxy S23"
	s23OS   = "13.0"
)

// rig wires a Driver to the grammar-enforcing fake CLI.
type rig struct {
	t     *testing.T
	cli   *fakeCLI
	state string
	drv   *Driver
}

func driverConfig(cli *fakeCLI, state string) Config {
	return Config{
		StatePath: state,
		FindCLI:   func() string { return "/usr/local/bin/browserstack" },
		Getenv:    mapEnv(map[string]string{EnvUsername: testUser, EnvAccessKey: testSecret}),
		Runner:    cli,
		LookPath:  func(string) (string, error) { return "/usr/bin/adb", nil },
	}
}

func fastDriver(d *Driver) *Driver {
	d.sessionIDGrace = 15 * time.Millisecond
	d.orchPoll = 5 * time.Millisecond
	d.tunnelStartTimeout = 3 * time.Second
	return d
}

func newRigAt(t *testing.T, cli *fakeCLI, state string) *rig {
	t.Helper()
	return &rig{t: t, cli: cli, state: state, drv: fastDriver(NewDriver(driverConfig(cli, state)))}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigAt(t, newFakeCLI(t), filepath.Join(t.TempDir(), "bs-state.json"))
}

func (r *rig) reserve(req cloud.StartRequest) (cloud.TunnelReservation, func() []cloud.TunnelReservation, error) {
	r.t.Helper()
	ctx, recorded := recorderCtx(context.Background())
	res, err := r.drv.Reserve(ctx, req)
	return res, recorded, err
}

func s23Request() cloud.StartRequest {
	return cloud.StartRequest{Platform: "android", Model: s23Name, OSVersion: s23OS}
}

// sig is a call as the CLI sees it, without the leading device-tunnel.
func sig(c cliCall) string {
	if len(c.args) > 0 && c.args[0] == "device-tunnel" {
		return strings.Join(c.args[1:], " ")
	}
	return strings.Join(c.args, " ")
}

func sigs(calls []cliCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, sig(c))
	}
	return out
}

func indexOfPrefix(list []string, prefix string, from int) int {
	for i := from; i < len(list); i++ {
		if strings.HasPrefix(list[i], prefix) {
			return i
		}
	}
	return -1
}

func newManager(t *testing.T, cli *fakeCLI, state string) *cloud.ADBTunnelManager {
	t.Helper()
	cfg := driverConfig(cli, state)
	cfg.Presence = func(string) string { return "device" }
	mgr, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return mgr
}

func activeSessions(mgr *cloud.ADBTunnelManager) []cloud.Session {
	ss, _ := mgr.Sessions(context.Background(), false)
	return ss
}

// --- unchanged behaviour carried over from the earlier suite ---------------

func TestMeta(t *testing.T) {
	d := NewDriver(Config{Getenv: emptyEnv, FindCLI: func() string { return "" }})
	m := d.Meta()
	if m.ID != "browserstack" || m.Label != "BrowserStack" || m.Kind != cloud.KindADBTunnel {
		t.Fatalf("Meta = %+v", m)
	}
	if !slices.Equal(m.Platforms, []string{"android"}) {
		t.Fatalf("Platforms = %v, want [android]", m.Platforms)
	}
	if !slices.Equal(m.AuthModes, []cloud.AuthMode{cloud.AuthAPIKey}) {
		t.Fatalf("AuthModes = %v, want [%s]", m.AuthModes, cloud.AuthAPIKey)
	}
}

func TestCredentialEnvPrecedenceAndPartialEnv(t *testing.T) {
	cs, _ := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{Username: "stored-user", AccessKey: "stored-key"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	dEnv := NewDriver(Config{
		Creds:   cs,
		FindCLI: func() string { return "/bin/browserstack" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "env-user", EnvAccessKey: "env-key"}),
	})
	acct := dEnv.Account(context.Background())
	if !acct.SignedIn || acct.Email != "env-user" || acct.AuthMethod != "env" {
		t.Fatalf("env Account = %+v", acct)
	}
	raw, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "env AccountStatus", string(raw), "env-key", "env-user")

	dPartial := NewDriver(Config{
		Creds:   cs,
		FindCLI: func() string { return "/bin/browserstack" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "partial-user"}),
	})
	acct = dPartial.Account(context.Background())
	if !acct.SignedIn || acct.Email != "stored-user" || acct.AuthMethod != "stored" {
		t.Fatalf("partial env Account = %+v, want stored fallback", acct)
	}
}

func TestMergeEnvReplacesDuplicates(t *testing.T) {
	base := []string{"PATH=/usr/bin", EnvUsername + "=old-user", EnvAccessKey + "=old-key", "HOME=/tmp"}
	extra := []string{EnvUsername + "=new-user", EnvAccessKey + "=new-key"}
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

func TestParseTunnelOutputFormats(t *testing.T) {
	cases := []struct {
		name, input, wantSer, wantSess, wantDev string
	}{
		{
			name: "connect banner documented for the real CLI",
			input: "TUNNEL CONNECTED SUCCESSFULLY\nDevice: Samsung Galaxy S23\nDevice ID: R5CT12345\n" +
				"Build ID: b-1\nSession ID: sess-77\nLocal Port: localhost:12345\n",
			wantSer: "localhost:12345", wantSess: "sess-77", wantDev: "R5CT12345",
		},
		{
			name:    "plain text localhost and session id",
			input:   "Starting BrowserStack device-tunnel...\nSession ID: bs-sess-123\nDevice connected at localhost:15555\n",
			wantSer: "localhost:15555", wantSess: "bs-sess-123",
		},
		{
			name:    "127.0.0.1 normalized and ansi stripped",
			input:   "\x1b[32m✓\x1b[0m Tunnel ID: tun_9988\nadb connect 127.0.0.1:5555\n",
			wantSer: "localhost:5555", wantSess: "tun_9988",
		},
		{
			name:    "json output with port and tunnel_id",
			input:   `{"tunnel_id":"t-json-7","port":5566}` + "\n",
			wantSer: "localhost:5566", wantSess: "t-json-7",
		},
		{
			name:    "json device_id is kept",
			input:   `{"session_id":"s-1","device_id":"R5CT12345","port":5566}` + "\n",
			wantSer: "localhost:5566", wantSess: "s-1", wantDev: "R5CT12345",
		},
		{
			name:    "json deviceId is kept",
			input:   `{"sessionId":"s-2","deviceId":"PX8-UDID","adb_port":5567}` + "\n",
			wantSer: "localhost:5567", wantSess: "s-2", wantDev: "PX8-UDID",
		},
		{
			name:    "json udid is kept",
			input:   `{"id":"s-3","udid":"UDID-3","local_port":5568}` + "\n",
			wantSer: "localhost:5568", wantSess: "s-3", wantDev: "UDID-3",
		},
		{
			name:    "json line that only names the device still reports it",
			input:   `{"device_id":"R5CT12345"}` + "\n",
			wantDev: "R5CT12345",
		},
		{name: "invalid port ignored", input: "localhost:99999\nlocalhost:0\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseTunnelOutput(tc.input)
			if got.Serial != tc.wantSer || got.SessionID != tc.wantSess || got.DeviceID != tc.wantDev {
				t.Fatalf("ParseTunnelOutput = %+v, want serial %q session %q device %q", got, tc.wantSer, tc.wantSess, tc.wantDev)
			}
		})
	}
}

func TestAlreadyStoppedMatching(t *testing.T) {
	notStopped := []string{
		"error: configuration file not found",
		"device-tunnel: command not found",
		"device-tunnel not found",
		"error: no session id provided",
		"error: file not found: /etc/hosts",
		"error: device not found",
		"error: invalid access key",
		"network is unreachable",
		"error: unknown option '--session-id'",
		"error: session token has expired",
		"error: session token not found",
		"error: tunnel binary not found",
		"error: session config not found",
		"error: 401 unauthorized: session expired, please log in",
	}
	for _, s := range notStopped {
		if isAlreadyStoppedText(strings.ToLower(s), "abc123") {
			t.Errorf("isAlreadyStoppedText(%q) = true, want false", s)
		}
	}
	stopped := []string{
		"error: session abc123 not found",
		"error: tunnel not found",
		"error: no active tunnel",
		"error: no active session found for device r5ct12345",
		"error: no such session",
		"session has ended",
		"tunnel is already closed",
		"session abc123 was already terminated",
		"tunnel 'abc123' not found",
	}
	for _, s := range stopped {
		if !isAlreadyStoppedText(strings.ToLower(s), "abc123") {
			t.Errorf("isAlreadyStoppedText(%q) = false, want true", s)
		}
	}
}

func TestFindCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "browserstack")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindCLI(bin); got != bin {
		t.Fatalf("FindCLI(override) = %q, want %q", got, bin)
	}
	if got := FindCLI(dir); got == dir {
		t.Fatalf("FindCLI(dir) matched directory %q", got)
	}
}

// The SDK keeps its copy of the CLI at ~/.browserstack/cli/binary-<ver>/…, and
// the binary found in ~/.local/bin is called device-tunnel on some installs.
// Both are the same multi-command binary.
func TestFindCLIAcceptsSDKCopyAndBothNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	write := func(rel string) string {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dt := write(".local/bin/device-tunnel")
	if got := FindCLI(""); got != dt {
		t.Fatalf("FindCLI = %q, want %q", got, dt)
	}
	sdk := write(".browserstack/cli/binary-macos-arm64")
	if got := FindCLI(""); got != sdk && got != dt {
		t.Fatalf("FindCLI = %q, want the SDK copy or device-tunnel", got)
	}
	if err := os.Remove(dt); err != nil {
		t.Fatal(err)
	}
	if got := FindCLI(""); got != sdk {
		t.Fatalf("FindCLI = %q, want the SDK copy %q", got, sdk)
	}
}

// --- the fake itself --------------------------------------------------------

// Every shape the old driver used must be refused by the fake, or the tests
// built on it prove nothing.
func TestFakeCLIEnforcesRealGrammar(t *testing.T) {
	var violations []string
	cli := newFakeCLI(t)
	cli.report = func(s string) { violations = append(violations, s) }
	env := credEnv(cloud.Credentials{Username: testUser, AccessKey: testSecret})
	run := func(args ...string) error {
		_, _, err := cli.Run(context.Background(), "/bin/browserstack", args, env)
		return err
	}
	bad := [][]string{
		{"start", "--device", "Pixel 8"},                                        // old grammar: no device-tunnel prefix
		{"device-tunnel", "start", "--device", "Pixel 8", "--os-version", "14"}, // flags the CLI does not have
		{"device-tunnel", "stop", "--session-id"},                               // missing value
		{"device-tunnel", "connect", "--device-id", "A", "--device-name", "B"},  // mutually exclusive
		{"device-tunnel", "stop", "--device-id", "A,B"},                         // comma lists are not tracked
		{"device-tunnel", "frobnicate"},                                         // unknown subcommand
		{"device-tunnel", "devices", "--json", "extra"},                         // positional
		{"device-tunnel", "connect", "--username", "u"},                         // credentials in argv
	}
	for _, args := range bad {
		before := len(violations)
		if err := run(args...); err == nil {
			t.Errorf("%v accepted", args)
		}
		if len(violations) == before {
			t.Errorf("%v not reported as a violation", args)
		}
	}
	if len(violations) == 0 {
		t.Fatal("no violations recorded")
	}
}

// A plain `stop` ends the orchestrator and every session on it (captured help,
// cli-contracts/browserstack.md). A fake that only flipped the orchestrator
// flag would hide a driver that issues one while other sessions are live.
func TestFakeCLIPlainStopEndsEverySession(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.reserve(s23Request()); err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	if _, _, err := r.reserve(cloud.StartRequest{Platform: "android", Model: "Google Pixel 8", OSVersion: "14.0"}); err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	env := credEnv(cloud.Credentials{Username: testUser, AccessKey: testSecret})
	if _, _, err := r.cli.Run(context.Background(), "/bin/browserstack", dt("stop"), env); err != nil {
		t.Fatalf("plain stop: %v", err)
	}
	if got := r.cli.sessionsSnapshot(); len(got) != 0 {
		t.Fatalf("sessions after a plain stop = %v, want none", got)
	}
	if r.cli.isOrchOn() {
		t.Fatal("orchestrator still on after a plain stop")
	}
	if got, want := r.cli.stoppedDevices(), []string{"PX8-UDID/sess-2", s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

// --- B1/B2: invocation grammar, orchestrator, selectors ---------------------

func TestPreflightChecksVersionAndAdb(t *testing.T) {
	r := newRig(t)
	if err := r.drv.Preflight(context.Background(), s23Request()); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if got := sigs(r.cli.allCalls()); !slices.Equal(got, []string{"version"}) {
		t.Fatalf("preflight ran %v, want only `version` (nothing reserved, no orchestrator)", got)
	}

	noADB := NewDriver(Config{
		FindCLI:  func() string { return "/usr/local/bin/browserstack" },
		Getenv:   mapEnv(map[string]string{EnvUsername: testUser, EnvAccessKey: testSecret}),
		Runner:   r.cli,
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err := noADB.Preflight(context.Background(), s23Request()); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Preflight without adb = %v, want ErrNotInstalled", err)
	}

	noCLI := NewDriver(Config{FindCLI: func() string { return "" }, Getenv: emptyEnv})
	if err := noCLI.Preflight(context.Background(), s23Request()); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Preflight without CLI = %v, want ErrNotInstalled", err)
	}
	noCreds := NewDriver(Config{FindCLI: func() string { return "/x/browserstack" }, Getenv: emptyEnv, Runner: r.cli})
	if err := noCreds.Preflight(context.Background(), s23Request()); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Preflight without credentials = %v, want ErrNotSignedIn", err)
	}
}

func TestPreflightRejectsOldOrForeignBinary(t *testing.T) {
	r := newRig(t)
	for _, tc := range []struct{ name, out string }{
		{"old", "0.9.0"},
		{"not browserstack", "usage: some other tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := NewDriver(Config{
				FindCLI:  func() string { return "/usr/local/bin/browserstack" },
				Getenv:   mapEnv(map[string]string{EnvUsername: testUser, EnvAccessKey: testSecret}),
				LookPath: func(string) (string, error) { return "/usr/bin/adb", nil },
				Runner:   versionRunner{out: tc.out},
			})
			if err := old.Preflight(context.Background(), s23Request()); !errors.Is(err, cloud.ErrNotInstalled) {
				t.Fatalf("Preflight = %v, want ErrNotInstalled", err)
			}
		})
	}
	_ = r
}

type versionRunner struct{ out string }

func (v versionRunner) Run(context.Context, string, []string, []string) ([]byte, []byte, error) {
	return []byte(v.out + "\n"), nil, nil
}
func (v versionRunner) Start(context.Context, string, []string, []string) (Process, error) {
	return nil, errors.New("unexpected start")
}

// B1+B2+B3+B4: orchestrator first, `connect` by device, `stop --device-id`,
// then the orchestrator we started is stopped with a plain `stop`.
func TestLifecycleStartsOrchestratorConnectsAndStopsByDevice(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	mgr := newManager(t, cli, state)

	resp, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active session", func() bool {
		ss := activeSessions(mgr)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})
	ss := activeSessions(mgr)
	if ss[0].Target != "localhost:12345" || ss[0].SessionID != "sess-1" || ss[0].Provider != "browserstack" {
		t.Fatalf("session = %+v", ss[0])
	}
	if !cli.isOrchOn() {
		t.Fatal("orchestrator not running while a session is active")
	}

	if after, err := mgr.Stop(context.Background(), resp.Key); err != nil || len(after) != 0 {
		t.Fatalf("Stop = %v, %v", after, err)
	}
	waitFor(t, "orchestrator stopped", func() bool { return !cli.isOrchOn() })

	got := sigs(cli.allCalls())
	iVersion := indexOfPrefix(got, "version", 0)
	iStart := indexOfPrefix(got, "start --orchestrator-port 8080", 0)
	iConnect := indexOfPrefix(got, "connect", 0)
	iStop := indexOfPrefix(got, "stop --device-id "+s23ID, 0)
	iPlainStop := slices.Index(got, "stop")
	if iVersion < 0 || iStart < 0 || iConnect < 0 || iStop < 0 || iPlainStop < 0 {
		t.Fatalf("calls = %v", got)
	}
	if !(iVersion < iStart && iStart < iConnect && iConnect < iStop && iStop < iPlainStop) {
		t.Fatalf("order wrong: %v", got)
	}
	if want := "connect --device-name " + s23Name + "-" + s23OS + " --platform android"; got[iConnect] != want {
		t.Fatalf("connect = %q, want %q", got[iConnect], want)
	}
	if n := len(cli.stopCalls()); n != 2 {
		t.Fatalf("stop calls = %v, want one per device and one for the orchestrator", got)
	}
	if want := []string{s23ID + "/sess-1"}; !slices.Equal(cli.stoppedDevices(), want) {
		t.Fatalf("stopped = %v, want %v", cli.stoppedDevices(), want)
	}

	// Credentials only ever in the environment.
	for _, c := range cli.allCalls() {
		if joined := strings.Join(c.args, " "); strings.Contains(joined, testSecret) || strings.Contains(joined, testUser) {
			t.Fatalf("args leaked credentials: %v", c.args)
		}
		if c.cmd() == "version" {
			continue
		}
		if !slices.Contains(c.env, EnvUsername+"="+testUser) || !slices.Contains(c.env, EnvAccessKey+"="+testSecret) {
			t.Fatalf("%s ran without credentials in env", sig(c))
		}
	}
	raw, _ := os.ReadFile(state)
	assertNoSecretLeak(t, "state file", string(raw), testSecret, testUser)
}

func TestConnectByDeviceIDUsesDeviceIDFlag(t *testing.T) {
	r := newRig(t)
	res, rec, err := r.reserve(cloud.StartRequest{Platform: "android", Model: s23Name, OSVersion: s23OS, DeviceID: s23ID})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	connects := r.cli.callsFor("connect")
	if len(connects) != 1 || sig(connects[0]) != "connect --device-id "+s23ID {
		t.Fatalf("connects = %v", sigs(connects))
	}
	if res.Metadata[metaKeyDeviceID] != s23ID || res.SessionID != "sess-1" || res.Metadata[metaKeySerial] != "localhost:12345" {
		t.Fatalf("reservation = %+v", res)
	}
	if got := rec(); len(got) != 1 || got[0].SessionID != "sess-1" {
		t.Fatalf("recorded = %+v, want the session recorded once as soon as it printed", got)
	}
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestSecondSessionReusesOrchestratorAndLastReleaseStopsIt(t *testing.T) {
	r := newRig(t)
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	b, _, err := r.reserve(cloud.StartRequest{Platform: "android", Model: "Google Pixel 8", OSVersion: "14.0"})
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	if n := len(r.cli.callsFor("start")); n != 1 {
		t.Fatalf("orchestrator started %d times, want 1", n)
	}
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("Release A: %v", err)
	}
	if !r.cli.isOrchOn() {
		t.Fatal("orchestrator stopped while B still needs it")
	}
	if err := r.drv.Release(context.Background(), b); err != nil {
		t.Fatalf("Release B: %v", err)
	}
	if r.cli.isOrchOn() {
		t.Fatal("orchestrator left running after the last release")
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1", "PX8-UDID/sess-2"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

// An orchestrator somebody else started is not ours to stop.
func TestAdoptsRunningOrchestratorAndNeverStopsIt(t *testing.T) {
	r := newRig(t)
	r.cli.mu.Lock()
	r.cli.orchOn = true
	r.cli.mu.Unlock()

	res, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if n := len(r.cli.callsFor("start")); n != 0 {
		t.Fatalf("started an orchestrator although one answered status")
	}
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !r.cli.isOrchOn() {
		t.Fatal("adopted orchestrator was stopped")
	}
	for _, c := range r.cli.stopCalls() {
		if sig(c) == "stop" {
			t.Fatal("plain `stop` sent to an orchestrator loupe did not start")
		}
	}
}

func TestOrchestratorStartFailureIsSurfaced(t *testing.T) {
	r := newRig(t)
	r.cli.orchStartText = "Error: port 8080 is already in use"
	_, rec, err := r.reserve(s23Request())
	if err == nil || !strings.Contains(err.Error(), "8080") {
		t.Fatalf("Reserve = %v, want the CLI's complaint", err)
	}
	if got := rec(); len(got) != 0 {
		t.Fatalf("recorded %+v for a start that never connected", got)
	}
	if n := len(r.cli.callsFor("connect")); n != 0 {
		t.Fatalf("connect ran without an orchestrator")
	}
}

// --- B5: catalog and sign-in through the CLI --------------------------------

func TestCatalogUsesDevicesJSONNotThePublicCloud(t *testing.T) {
	r := newRig(t)
	cat, err := r.drv.Catalog(context.Background(), "android")
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if got := sigs(r.cli.allCalls()); !slices.Equal(got, []string{"devices --json --platform android"}) {
		t.Fatalf("calls = %v", got)
	}
	if len(cat.Models) != 2 {
		t.Fatalf("models = %+v", cat.Models)
	}
	found := false
	for _, m := range cat.Models {
		if m.Model == s23Name && m.OSVersion == s23OS && m.Platform == "android" {
			found = true
		}
	}
	if !found {
		t.Fatalf("catalog lost %s %s: %+v", s23Name, s23OS, cat.Models)
	}
}

func TestSignInVerifiesThroughCLIAndStoresCredentials(t *testing.T) {
	cs, _ := newTestCredStore(t)
	cli := newFakeCLI(t)
	cfg := driverConfig(cli, "")
	cfg.Creds = cs
	cfg.Getenv = emptyEnv
	d := NewDriver(cfg)

	code, acct, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: testUser, AccessKey: testSecret})
	if err != nil || code != 200 || !acct.SignedIn || acct.Email != testUser {
		t.Fatalf("SignIn = %d %+v %v", code, acct, err)
	}
	if got := sigs(cli.allCalls()); !slices.Equal(got, []string{"devices --json --platform android"}) {
		t.Fatalf("calls = %v", got)
	}
	raw, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "AccountStatus", string(raw), testSecret, testUser)
	if c, ok := cs.Get(ProviderID); !ok || c.AccessKey != testSecret {
		t.Fatalf("stored creds = %+v, %v", c, ok)
	}
}

// Whether `devices` needs an orchestrator is unverified: both answers work.
func TestSignInAndCatalogStartOrchestratorWhenDevicesNeedsOne(t *testing.T) {
	cli := newFakeCLI(t)
	cli.devicesNeedOrch = true
	cs, _ := newTestCredStore(t)
	cfg := driverConfig(cli, "")
	cfg.Creds = cs
	cfg.Getenv = emptyEnv
	d := fastDriver(NewDriver(cfg))

	if _, _, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: testUser, AccessKey: testSecret}); err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if cli.isOrchOn() {
		t.Fatal("orchestrator left running after sign-in")
	}
	if n := len(cli.callsFor("start")); n != 1 {
		t.Fatalf("starts = %d, want 1", n)
	}
	if _, err := d.Catalog(context.Background(), ""); err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if cli.isOrchOn() {
		t.Fatal("orchestrator left running after catalog")
	}
}

func TestSignInRejectsBadCredentialsWithoutStoring(t *testing.T) {
	cli := newFakeCLI(t)
	cs, _ := newTestCredStore(t)
	cfg := driverConfig(cli, "")
	cfg.Creds = cs
	cfg.Getenv = emptyEnv
	d := NewDriver(cfg)
	if _, _, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: "bad user", AccessKey: testSecret}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn bad username = %v", err)
	}
	if n := len(cli.allCalls()); n != 0 {
		t.Fatalf("CLI ran %d times for an invalid username", n)
	}
}

// --- B2: selector validation -------------------------------------------------

func TestRejectsCommaAndFlagLikeDeviceSelectors(t *testing.T) {
	r := newRig(t)
	for _, req := range []cloud.StartRequest{
		{Platform: "android", Model: "Pixel 8,Pixel 7", OSVersion: "14.0"},
		{Platform: "android", Model: s23Name, DeviceID: "A,B"},
		{Platform: "android", Model: "--device-id", OSVersion: "1"},
		{Platform: "android", Model: s23Name, OSVersion: "13.0\n--session-id x"},
		{Platform: "android", Model: ""},
		{Platform: "ios", Model: "iPhone 15", OSVersion: "17"},
	} {
		if _, _, err := r.reserve(req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("Reserve(%+v) = %v, want ErrBadRequest", req, err)
		}
		if err := r.drv.Preflight(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("Preflight(%+v) = %v, want ErrBadRequest", req, err)
		}
	}
	if n := len(r.cli.callsFor("connect")); n != 0 {
		t.Fatalf("a rejected selector reached the CLI: %v", sigs(r.cli.allCalls()))
	}
}

func TestStopArgsAndTargets(t *testing.T) {
	cases := []struct {
		name string
		res  cloud.TunnelReservation
		want []string
	}{
		{"device id wins", cloud.TunnelReservation{SessionID: "s1", Model: s23Name, OSVersion: s23OS, Metadata: map[string]string{metaKeyDeviceID: s23ID}},
			[]string{"device-tunnel", "stop", "--device-id", s23ID}},
		{"session id when no device id", cloud.TunnelReservation{SessionID: "s1", Model: s23Name},
			[]string{"device-tunnel", "stop", "--session-id", "s1"}},
		{"device name for a synthetic session", cloud.TunnelReservation{SessionID: syntheticPrefix + "abc", Model: s23Name, OSVersion: s23OS, Metadata: map[string]string{metaKeySyntheticSessionID: "true"}},
			[]string{"device-tunnel", "stop", "--device-name", s23Name + "-" + s23OS, "--platform", "android"}},
		{"nothing to stop by", cloud.TunnelReservation{SessionID: syntheticPrefix + "abc", Metadata: map[string]string{metaKeySyntheticSessionID: "true"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopArgs(tc.res); !slices.Equal(got, tc.want) {
				t.Fatalf("stopArgs = %v, want %v", got, tc.want)
			}
		})
	}
}

// --- B3: session capture from the real banner -------------------------------

func TestConnectFailureAfterSessionIsRecordedAndReleased(t *testing.T) {
	r := newRig(t)
	r.cli.failAfterSession = true
	res, rec, err := r.reserve(s23Request())
	if err == nil {
		t.Fatal("Reserve succeeded although connect failed after printing a session")
	}
	if res.SessionID != "sess-1" || res.Metadata[metaKeyDeviceID] != s23ID {
		t.Fatalf("partial reservation = %+v, want the printed session and device", res)
	}
	if got := rec(); len(got) != 1 || got[0].SessionID != "sess-1" {
		t.Fatalf("recorded = %+v", got)
	}
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

// Devices are shared: stopping by device after a connect that never printed a
// session could end someone else's session.
func TestNoSessionPrintedRecordsNothingAndStopsNothing(t *testing.T) {
	r := newRig(t)
	r.cli.failBeforeBanner = "Error: device is busy"
	res, rec, err := r.reserve(s23Request())
	if err == nil || res.SessionID != "" {
		t.Fatalf("Reserve = %+v, %v", res, err)
	}
	if got := rec(); len(got) != 0 {
		t.Fatalf("recorded %+v with no session", got)
	}
	if n := len(r.cli.stopCalls()) - plainStops(r.cli); n != 0 {
		t.Fatalf("a device stop ran for a connect that printed no session: %v", sigs(r.cli.stopCalls()))
	}
	if r.cli.isOrchOn() {
		t.Fatal("orchestrator left running after the only holder failed")
	}
}

func TestConnectExitsWithoutPortFallsBackToListTunnels(t *testing.T) {
	r := newRig(t)
	r.cli.omitPort = true
	res, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if res.Metadata[metaKeySerial] != "localhost:12345" {
		t.Fatalf("serial = %q, want it read from list-tunnels", res.Metadata[metaKeySerial])
	}
	if n := len(r.cli.callsFor("list-tunnels")); n != 1 {
		t.Fatalf("list-tunnels calls = %d", n)
	}
}

func TestCancelledConnectKeepsSessionID(t *testing.T) {
	r := newRig(t)
	r.cli.failAfterSession = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := r.drv.Reserve(ctx, s23Request())
	if err == nil {
		t.Fatal("Reserve succeeded with a cancelled context")
	}
	// Whatever was reserved before the cancel must not be lost: either the
	// session is returned, or nothing was created.
	if res.SessionID == "" && len(r.cli.callsFor("connect")) > 0 && len(r.cli.sessionsSnapshot()) > 0 {
		t.Fatalf("a session exists but was not returned: %+v", r.cli.sessionsSnapshot())
	}
}

func (f *fakeCLI) sessionsSnapshot() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.sessions {
		out[k] = v
	}
	return out
}

// --- B4: release ------------------------------------------------------------

func TestReleaseUsageErrorIsNotStopped(t *testing.T) {
	r := newRig(t)
	res, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r.cli.stopText = "error: unknown option '--device-id'"
	if err := r.drv.Release(context.Background(), res); err == nil {
		t.Fatal("Release treated a usage error as stopped")
	}
}

func TestReleaseAlreadyStoppedIsSuccess(t *testing.T) {
	r := newRig(t)
	res, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r.cli.expire(s23ID)
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("Release of an expired session = %v, want nil", err)
	}
}

func TestReleaseUnrelatedFailureIsRetried(t *testing.T) {
	r := newRig(t)
	res, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r.cli.stopText = "error: network is unreachable"
	if err := r.drv.Release(context.Background(), res); err == nil {
		t.Fatal("Release succeeded although the stop failed")
	}
	r.cli.mu.Lock()
	r.cli.stopText = ""
	r.cli.mu.Unlock()
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

func TestPlanGatingErrorsSurfacedClearly(t *testing.T) {
	r := newRig(t)
	r.cli.connectText = "Error: your plan does not include Custom Device Lab device-tunnel"
	_, _, err := r.reserve(s23Request())
	if !errors.Is(err, ErrPlanUnsupported) {
		t.Fatalf("Reserve = %v, want ErrPlanUnsupported", err)
	}
	r.cli.connectText = "Error: 401 unauthorized"
	_, _, err = r.reserve(s23Request())
	var se *cloud.StatusError
	if !errors.As(err, &se) || se.Code != 401 {
		t.Fatalf("Reserve = %v, want a 401", err)
	}
}

// --- B6/B7: reconnect and ownership -----------------------------------------

func TestReconnectReattachesWithoutStoppingOld(t *testing.T) {
	r := newRig(t)
	old, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// The adb serial went away; the remote session is still live.
	ctx, rec := recorderCtx(context.Background())
	h, repl, err := r.drv.Reconnect(ctx, old)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if repl != nil {
		t.Fatalf("replacement = %+v, want nil: the device kept its session", repl)
	}
	if h.Serial == "" {
		t.Fatal("no serial on the new handle")
	}
	if n := len(r.cli.stopCalls()); n != 0 {
		t.Fatalf("reconnect stopped something: %v", sigs(r.cli.stopCalls()))
	}
	if got := rec(); len(got) != 0 {
		t.Fatalf("recorded %+v for the unchanged session", got)
	}
	disc := r.cli.callsFor("disconnect")
	if len(disc) != 1 || sig(disc[0]) != "disconnect --device-id "+s23ID {
		t.Fatalf("disconnect calls = %v", sigs(disc))
	}
	if err := r.drv.Release(context.Background(), old); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

func TestReconnectNewSessionSupersedesOldPersistently(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	a := newRigAt(t, cli, state)
	old, _, err := a.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	cli.expireOnReconnect = true
	ctx, rec := recorderCtx(context.Background())
	_, repl, err := a.drv.Reconnect(ctx, old)
	if err != nil || repl == nil {
		t.Fatalf("Reconnect = %+v, %v; want a replacement", repl, err)
	}
	if repl.SessionID != "sess-2" {
		t.Fatalf("replacement = %+v", repl)
	}
	if got := rec(); len(got) != 1 || got[0].SessionID != "sess-2" {
		t.Fatalf("recorded = %+v, want the replacement recorded as soon as it printed", got)
	}
	if n := len(cli.stopCalls()); n != 0 {
		t.Fatalf("reconnect stopped %v", sigs(cli.stopCalls()))
	}

	// A different Driver over the same state, as after a restart.
	b := newRigAt(t, cli, state)
	if err := b.drv.Release(context.Background(), old); err != nil {
		t.Fatalf("Release(old) after restart: %v", err)
	}
	if n := len(cli.stopCalls()); n != 0 {
		t.Fatalf("releasing the superseded session stopped the device: %v", sigs(cli.stopCalls()))
	}
	if err := b.drv.Release(context.Background(), *repl); err != nil {
		t.Fatalf("Release(repl): %v", err)
	}
	if got, want := cli.stoppedDevices(), []string{s23ID + "/sess-2"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
	// Releasing old again, after the replacement went, still does nothing.
	if err := b.drv.Release(context.Background(), old); err != nil {
		t.Fatalf("second Release(old): %v", err)
	}
	if n := len(cli.stopCalls()); n != 1 {
		t.Fatalf("stop calls = %v, want exactly the replacement's", sigs(cli.stopCalls()))
	}
}

func TestReconnectFailureReturnsPartialReplacement(t *testing.T) {
	r := newRig(t)
	old, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r.cli.expireOnReconnect = true
	r.cli.failAfterSession = true
	_, repl, err := r.drv.Reconnect(context.Background(), old)
	if err == nil || repl == nil || repl.SessionID != "sess-2" {
		t.Fatalf("Reconnect = %+v, %v; want the printed replacement with the error", repl, err)
	}
}

// writeManagerState writes the manager's persisted rows the way a crash in the
// middle of a reconnect leaves them: the live row still names the old session,
// and the replacement is only its pending record.
func writeManagerState(t *testing.T, path string, old cloud.TunnelReservation, pending *cloud.TunnelReservation) {
	t.Helper()
	row := map[string]any{
		"key":       "row-1",
		"res":       old,
		"state":     cloud.StateActive,
		"startedAt": time.Now().Add(-time.Minute),
		"reqModel":  s23Name,
		"reqOS":     s23OS,
	}
	if pending != nil {
		row["pending"] = pending
	}
	raw, err := json.Marshal([]any{row})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func drained(mgr *cloud.ADBTunnelManager) func() bool {
	return func() bool { return len(activeSessions(mgr)) == 0 }
}

// loupe exits while a reconnect has recorded its replacement but has not
// finished. After the restart the manager reaps both the old session and the
// replacement as orphans. Releasing the old one by device would end the
// replacement's session, and the replacement is released separately anyway.
func TestRestartMidReconnectDoesNotStopReplacementEarly(t *testing.T) {
	for _, tc := range []struct {
		name         string
		keepMarker   bool
		wantStopped  []string
		wantStopCmds int
	}{
		{"with the persisted marker", true, []string{s23ID + "/sess-2"}, 1},
		// Negative control: without the marker the old row's release is a
		// second, device-keyed stop. It would end whatever session the device
		// holds then, which is the bug the marker prevents.
		{"marker deleted", false, []string{s23ID + "/sess-2"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := newFakeCLI(t)
			dir := t.TempDir()
			state := filepath.Join(dir, "bs-state.json")

			// Loupe run 1: reserve, then reconnect into a new session and die.
			first := newRigAt(t, cli, state)
			old, _, err := first.reserve(s23Request())
			if err != nil {
				t.Fatalf("Reserve: %v", err)
			}
			cli.expireOnReconnect = true
			_, repl, err := first.drv.Reconnect(context.Background(), old)
			if err != nil || repl == nil {
				t.Fatalf("Reconnect = %+v, %v", repl, err)
			}
			writeManagerState(t, state, old, repl)
			if _, err := os.Stat(state + ".owners"); err != nil {
				t.Fatalf("ownership marker not on disk after Reconnect returned: %v", err)
			}
			if !tc.keepMarker {
				if err := os.Remove(state + ".owners"); err != nil {
					t.Fatal(err)
				}
			}

			// The process is gone: its orchestrator and local tunnels with it.
			// The remote session on the device is not.
			cli.mu.Lock()
			cli.orchOn = false
			cli.expireOnReconnect = false
			cli.calls = nil
			cli.mu.Unlock()

			// Loupe run 2: a new manager and driver over the same state.
			mgr := newManager(t, cli, state)
			waitFor(t, "orphans released", drained(mgr))
			mgr.StopAll(context.Background())

			if got := cli.stoppedDevices(); !slices.Equal(got, tc.wantStopped) {
				t.Fatalf("stopped = %v, want %v", got, tc.wantStopped)
			}
			if n := len(cli.stopCalls()) - plainStops(cli); n != tc.wantStopCmds {
				t.Fatalf("device stops = %d (%v), want %d", n, sigs(cli.stopCalls()), tc.wantStopCmds)
			}
			if tc.keepMarker {
				// The replacement's stop is the only one, and nothing was
				// stopped before an orchestrator was up (the fake rejects a
				// stop without one, so a premature one would show above).
				if i := indexOfPrefix(sigs(cli.allCalls()), "start --orchestrator-port 8080", 0); i < 0 {
					t.Fatalf("orphan release did not start an orchestrator: %v", sigs(cli.allCalls()))
				}
			}
		})
	}
}

func plainStops(cli *fakeCLI) int {
	n := 0
	for _, c := range cli.stopCalls() {
		if sig(c) == "stop" {
			n++
		}
	}
	return n
}

// The restart case when the replacement was never recorded as pending (the
// crash came between the banner and the record): the marker is what stops the
// old row from killing the replacement's device session.
func TestRestartAfterReconnectKeepsReplacementWhenOnlyOldRowIsPersisted(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	first := newRigAt(t, cli, state)
	old, _, err := first.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	cli.expireOnReconnect = true
	if _, repl, err := first.drv.Reconnect(context.Background(), old); err != nil || repl == nil {
		t.Fatalf("Reconnect = %+v, %v", repl, err)
	}
	writeManagerState(t, state, old, nil)

	cli.mu.Lock()
	cli.orchOn = false
	cli.expireOnReconnect = false
	cli.calls = nil
	cli.mu.Unlock()

	mgr := newManager(t, cli, state)
	waitFor(t, "orphan released", drained(mgr))
	mgr.StopAll(context.Background())

	// The superseded old row must not stop the device: the replacement still
	// runs there and is whatever the user reconnects to.
	if n := len(cli.stoppedDevices()); n != 0 {
		t.Fatalf("stopped %v; the replacement session was ended by the old row's release", cli.stoppedDevices())
	}
	if got := cli.sessionsSnapshot()[s23ID]; got != "sess-2" {
		t.Fatalf("device session = %q, want sess-2 still running", got)
	}
}

func TestOrphanReapAfterRestartStartsOrchestratorBeforeStop(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	first := newRigAt(t, cli, state)
	res, _, err := first.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	writeManagerState(t, state, res, nil)
	cli.mu.Lock()
	cli.orchOn = false
	cli.calls = nil
	cli.mu.Unlock()

	mgr := newManager(t, cli, state)
	waitFor(t, "orphan released", drained(mgr))
	mgr.StopAll(context.Background())

	got := sigs(cli.allCalls())
	iStart := indexOfPrefix(got, "start --orchestrator-port 8080", 0)
	iStop := indexOfPrefix(got, "stop --device-id "+s23ID, 0)
	if iStart < 0 || iStop < 0 || iStart > iStop {
		t.Fatalf("calls = %v, want the orchestrator started before the stop", got)
	}
	if want := []string{s23ID + "/sess-1"}; !slices.Equal(cli.stoppedDevices(), want) {
		t.Fatalf("stopped = %v, want %v", cli.stoppedDevices(), want)
	}
}

// A lab can hold several units of one model. Sessions on two of them share a
// requested name but not a device, so neither release may be skipped as
// superseded by the other.
func TestTwoUnitsOfOneModelAreReleasedSeparately(t *testing.T) {
	r := newRig(t)
	r.cli.mu.Lock()
	r.cli.devices = append(r.cli.devices, fakeDevice{"R5CT99999", s23Name, s23OS})
	r.cli.mu.Unlock()

	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	b, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	if a.Metadata[metaKeyDeviceID] == b.Metadata[metaKeyDeviceID] {
		t.Fatalf("both sessions landed on %s", a.Metadata[metaKeyDeviceID])
	}
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("Release A: %v", err)
	}
	if err := r.drv.Release(context.Background(), b); err != nil {
		t.Fatalf("Release B: %v", err)
	}
	want := []string{a.Metadata[metaKeyDeviceID] + "/" + a.SessionID, b.Metadata[metaKeyDeviceID] + "/" + b.SessionID}
	if got := r.cli.stoppedDevices(); !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v: a unit's session leaked", got, want)
	}
}
