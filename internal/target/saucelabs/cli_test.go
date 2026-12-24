package saucelabs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// fakeADB stands in for adb. No test here runs the real adb or touches the
// real tunnel port (7001).
type fakeADB struct {
	mu       sync.Mutex
	log      []string
	connects []string // queued `adb connect` outputs; the last one repeats
}

func (f *fakeADB) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, strings.Join(args, " "))
	if len(args) > 0 && args[0] == "connect" {
		out := "connected to " + args[1]
		if len(f.connects) > 0 {
			out = f.connects[0]
			if len(f.connects) > 1 {
				f.connects = f.connects[1:]
			}
		}
		// adb exits 0 whatever the outcome.
		return []byte(out + "\n"), nil
	}
	return []byte("disconnected " + strings.Join(args[1:], " ") + "\n"), nil
}

func (f *fakeADB) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeADB) count(prefix string) int {
	n := 0
	for _, c := range f.calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// config injects the adb, port probe and wait hooks into cfg.
func (f *fakeADB) config(cfg Config) Config {
	cfg.FindADB = func(string) string { return "/fake/adb" }
	cfg.RunADB = f.run
	cfg.ProbePort = func(string) error { return nil }
	cfg.ReadyGrace = 50 * time.Millisecond
	cfg.StartTimeout = 200 * time.Millisecond
	cfg.ADBRetryDelay = time.Millisecond
	return cfg
}

func signedInDriver(t *testing.T, cfg Config) *Driver {
	t.Helper()
	cs := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{Username: "u", AccessKey: "key-123", Region: "us-west-1"}); err != nil {
		t.Fatal(err)
	}
	cfg.Creds = cs
	cfg.Getenv = mapGetenv(nil)
	if cfg.FindCLI == nil {
		cfg.FindCLI = func(string) string { return "/usr/local/bin/access-api-connect" }
	}
	return NewDriver(cfg)
}

func pipeTunnel(lines ...string) TunnelStarter {
	return func(context.Context, string, []string, []string) (*TunnelProcess, error) {
		pr, pw := io.Pipe()
		go func() {
			for _, l := range lines {
				_, _ = pw.Write([]byte(l + "\n"))
			}
		}()
		return &TunnelProcess{Output: pr, Close: func() error { _ = pw.Close(); return pr.Close() }}, nil
	}
}

// A fake access-api-connect with the real 0.2.1 grammar: one positional
// session id, no -session-id, SAUCE_REGION limited to US/US_EAST/EU, and a
// refusal to start with neither a region nor an API URL.
const fakeCLIScript = `#!/bin/sh
for a in "$@"; do
  case "$a" in
    -*) echo "flag provided but not defined: $a" >&2; exit 2 ;;
  esac
done
if [ "$#" -ne 1 ]; then echo "usage: access-api-connect [flags] <sessionId>" >&2; exit 2; fi
if [ -z "$SAUCE_USERNAME" ] || [ -z "$SAUCE_ACCESS_KEY" ]; then echo "missing credentials" >&2; exit 1; fi
case "$SAUCE_REGION" in
  US|US_EAST|EU) ;;
  "") if [ -z "$SAUCE_API_URL" ]; then echo "region or api url required" >&2; exit 1; fi ;;
  *) echo "invalid region: $SAUCE_REGION" >&2; exit 1 ;;
esac
if [ -n "$SAUCE_API_URL" ]; then echo "SAUCE_API_URL must not be forwarded" >&2; exit 1; fi
echo "$1 $SAUCE_REGION" > "@RECORD@"
echo "access-api-connect: listening on 127.0.0.1:7001"
echo "Ready. Session forwarded. Run adb connect localhost:7001"
exec sleep 60
`

func TestConnectAgainstRealGrammarCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake CLI")
	}
	dir := t.TempDir()
	record := filepath.Join(dir, "record")
	script := filepath.Join(dir, "access-api-connect")
	body := strings.ReplaceAll(fakeCLIScript, "@RECORD@", record)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	adb := &fakeADB{}
	cfg := adb.config(Config{FindCLI: func(string) string { return script }})
	// Keep the fallback beyond the test deadline. Fake adb would otherwise
	// succeed even if the shell hadn't started and written the record yet.
	cfg.StartTimeout = defaultStartTimeout
	drv := signedInDriver(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, err := drv.Connect(ctx, cloud.TunnelReservation{SessionID: "sess-42", Scope: "us-east-4"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if h.Serial != "127.0.0.1:7001" {
		t.Fatalf("Serial = %q, want 127.0.0.1:7001", h.Serial)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("CLI never recorded its start: %v", err)
	}
	if strings.TrimSpace(string(got)) != "sess-42 US_EAST" {
		t.Fatalf("CLI saw %q, want the positional id and SAUCE_REGION=US_EAST", got)
	}
	want := []string{"disconnect 127.0.0.1:7001", "connect 127.0.0.1:7001"}
	if c := adb.calls(); strings.Join(c, "|") != strings.Join(want, "|") {
		t.Fatalf("adb calls = %v, want %v", c, want)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c := adb.calls(); c[len(c)-1] != "disconnect 127.0.0.1:7001" {
		t.Fatalf("adb calls after Close = %v, want a final disconnect", c)
	}
}

func TestConnectMapsRegionToCLISpelling(t *testing.T) {
	cases := map[string]string{"us-west-1": "US", "us-east-4": "US_EAST", "eu-central-1": "EU"}
	for scope, want := range cases {
		t.Run(scope, func(t *testing.T) {
			var gotEnv []string
			adb := &fakeADB{}
			start := pipeTunnel("listening on 127.0.0.1:7001", "Ready.")
			drv := signedInDriver(t, adb.config(Config{
				StartTunnel: func(ctx context.Context, bin string, args []string, env []string) (*TunnelProcess, error) {
					gotEnv = env
					return start(ctx, bin, args, env)
				},
			}))
			h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: scope})
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer h.Close()
			var region string
			for _, kv := range gotEnv {
				if v, ok := strings.CutPrefix(kv, "SAUCE_REGION="); ok {
					region = v
				}
			}
			if region != want {
				t.Fatalf("SAUCE_REGION = %q, want %q", region, want)
			}
		})
	}
}

func TestBuildTunnelEnvReplacesSauceVars(t *testing.T) {
	base := []string{"PATH=/bin", "SAUCE_USERNAME=old", "SAUCE_ACCESS_KEY=oldkey", "SAUCE_REGION=us-west-1", "SAUCE_API_URL=https://example.test"}
	env := buildTunnelEnv(base, "new", "newkey", "EU")
	count := map[string]int{}
	vals := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		count[k]++
		vals[k] = v
	}
	for k, want := range map[string]string{"SAUCE_USERNAME": "new", "SAUCE_ACCESS_KEY": "newkey", "SAUCE_REGION": "EU", "PATH": "/bin"} {
		if count[k] != 1 || vals[k] != want {
			t.Errorf("%s = %q (x%d), want %q once", k, vals[k], count[k], want)
		}
	}
	if count["SAUCE_API_URL"] != 0 {
		t.Errorf("SAUCE_API_URL leaked to the CLI: it would override the region")
	}
}

func TestConnectReadyGraceWithoutReadyLine(t *testing.T) {
	adb := &fakeADB{}
	drv := signedInDriver(t, adb.config(Config{StartTunnel: pipeTunnel("access-api-connect: listening on 127.0.0.1:7001")}))
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if err != nil {
		t.Fatalf("Connect with no Ready line: %v", err)
	}
	defer h.Close()
	if h.Serial != "127.0.0.1:7001" {
		t.Fatalf("Serial = %q", h.Serial)
	}
}

// The real output wording is unverified: a CLI that prints nothing the parsers
// recognise but stays alive must still reach adb connect.
func TestConnectUnrecognisedOutputStillReachesADB(t *testing.T) {
	adb := &fakeADB{}
	drv := signedInDriver(t, adb.config(Config{StartTunnel: pipeTunnel("tunnel established, forwarding device", "waiting for adb")}))
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if err != nil {
		t.Fatalf("Connect with unrecognised output: %v", err)
	}
	defer h.Close()
	if h.Serial != "127.0.0.1:7001" {
		t.Fatalf("Serial = %q, want the fixed 127.0.0.1:7001", h.Serial)
	}
}

func TestConnectADBFailureClosesTunnel(t *testing.T) {
	var closed atomic.Bool
	adb := &fakeADB{connects: []string{"failed to connect to '127.0.0.1:7001': Connection refused"}}
	start := pipeTunnel("listening on 127.0.0.1:7001", "Ready.")
	drv := signedInDriver(t, adb.config(Config{
		StartTunnel: func(ctx context.Context, bin string, args []string, env []string) (*TunnelProcess, error) {
			p, err := start(ctx, bin, args, env)
			inner := p.Close
			p.Close = func() error { closed.Store(true); return inner() }
			return p, err
		},
	}))
	_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream (adb exits 0 even when connect fails)", err)
	}
	if !closed.Load() {
		t.Fatal("tunnel process left running after adb connect failed")
	}
	if n := adb.count("connect "); n != adbConnectAttempts {
		t.Fatalf("connect attempts = %d, want %d", n, adbConnectAttempts)
	}
}

func TestConnectADBRetrySucceeds(t *testing.T) {
	adb := &fakeADB{connects: []string{
		"failed to connect to '127.0.0.1:7001'",
		"cannot connect to 127.0.0.1:7001: Connection refused",
		"already connected to 127.0.0.1:7001",
	}}
	drv := signedInDriver(t, adb.config(Config{StartTunnel: pipeTunnel("listening on 127.0.0.1:7001", "Ready.")}))
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer h.Close()
	if n := adb.count("connect "); n != 3 {
		t.Fatalf("connect attempts = %d, want 3", n)
	}
}

func TestConnectTunnelExitsBeforeReady(t *testing.T) {
	adb := &fakeADB{}
	drv := signedInDriver(t, adb.config(Config{
		StartTunnel: func(context.Context, string, []string, []string) (*TunnelProcess, error) {
			return &TunnelProcess{
				Output: io.NopCloser(strings.NewReader("invalid session\n")),
				Wait:   func() error { return errors.New("exit status 1") },
				Close:  func() error { return nil },
			}, nil
		},
	}))
	_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "invalid session") {
		t.Fatalf("err = %v, want ErrUpstream carrying the CLI's last line", err)
	}
	if len(adb.calls()) != 0 {
		t.Fatalf("adb ran although the tunnel never came up: %v", adb.calls())
	}
}

func TestConnectNeedsADB(t *testing.T) {
	var started atomic.Bool
	adb := &fakeADB{}
	cfg := adb.config(Config{StartTunnel: func(context.Context, string, []string, []string) (*TunnelProcess, error) {
		started.Store(true)
		return nil, errors.New("must not start")
	}})
	cfg.FindADB = func(string) string { return "" }
	drv := signedInDriver(t, cfg)
	_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("err = %v, want ErrNotInstalled", err)
	}
	if started.Load() {
		t.Fatal("CLI started without adb to connect it")
	}
}
