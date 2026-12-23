package limrun

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const hardeningKey = "lim_hardening_secret_KEY_123"

type limCLI struct {
	mu      sync.Mutex
	deleted []string
	create  func(ctx context.Context, platform string) ([]byte, error)
	del     func(platform, id string) error
}

func (c *limCLI) run(ctx context.Context, _ []string, args ...string) ([]byte, error) {
	if len(args) >= 2 && args[1] == "create" && c.create != nil {
		return c.create(ctx, args[0])
	}
	if len(args) >= 3 && args[1] == "delete" {
		c.mu.Lock()
		c.deleted = append(c.deleted, args[0]+":"+args[2])
		c.mu.Unlock()
		if c.del != nil {
			if err := c.del(args[0], args[2]); err != nil {
				return nil, err
			}
		}
		return []byte(`{"deleted":true}`), nil
	}
	return nil, fmt.Errorf("unexpected cli %v", args)
}

func (c *limCLI) deletes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.deleted)
}

func newLimProvider(t *testing.T, cfg Config) *Provider {
	t.Helper()
	if cfg.FindCLI == nil {
		cfg.FindCLI = func() string { return "/usr/local/bin/lim" }
	}
	if cfg.StatePath == "" {
		cfg.StatePath = filepath.Join(t.TempDir(), "limrun.json")
	}
	if cfg.RunCLI != nil {
		// Every fake CLI sits behind the real command grammar.
		cfg.RunCLI = strictRun(t, cfg.RunCLI)
	}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

func loopbackTunnel(closed *atomic.Int32) func(context.Context, []string, string) (string, func() error, error) {
	return func(context.Context, []string, string) (string, func() error, error) {
		return "127.0.0.1:5601", func() error {
			if closed != nil {
				closed.Add(1)
			}
			return nil
		}, nil
	}
}

func sessionState(p *Provider, key string) string {
	ss, _ := p.Sessions(context.Background(), false)
	for _, s := range ss {
		if s.Key == key {
			return s.State
		}
	}
	return ""
}

// StopAll deletes known sessions at once and cancels in-flight creates
// through their context instead of waiting on them first.
func TestStopAllDeletesBeforeStartsFinish(t *testing.T) {
	cancelled := make(chan struct{})
	cli := &limCLI{create: func(ctx context.Context, _ string) ([]byte, error) {
		return []byte(`{"id":"and_live"}`), nil
	}}
	p := newLimProvider(t, Config{RunCLI: cli.run, StartTunnel: loopbackTunnel(nil)})
	live, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "first session active", func() bool { return sessionState(p, live.Key) == cloud.StateActive })

	cli.create = func(ctx context.Context, _ string) ([]byte, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"}); err != nil {
		t.Fatalf("second Start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	p.StopAll(ctx)
	if time.Since(begin) > 3*time.Second {
		t.Fatalf("StopAll took %v", time.Since(begin))
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("in-flight create was not cancelled")
	}
	if !slices.Contains(cli.deletes(), "android:and_live") {
		t.Fatalf("active session not deleted: %v", cli.deletes())
	}
}

// A tunnel that reports anything but a loopback ADB serial is closed and
// the instance is deleted; loupe never registers the serial.
func TestNonLoopbackTunnelSerialRefused(t *testing.T) {
	var closed atomic.Int32
	var unregistered atomic.Int32
	for _, serial := range []string{"10.0.0.5:5555", "emulator-5554", "localhost:0", "localhost:99999", "127.0.0.1:5555;rm"} {
		t.Run(serial, func(t *testing.T) {
			closed.Store(0)
			cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_bad"}`), nil }}
			p := newLimProvider(t, Config{
				RunCLI: cli.run,
				StartTunnel: func(context.Context, []string, string) (string, func() error, error) {
					return serial, func() error { closed.Add(1); return nil }, nil
				},
				Unregister: func(id, _ string) {
					if id == serial {
						unregistered.Add(1)
					}
				},
			})
			resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitFor(t, "start fails", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
			if closed.Load() != 1 {
				t.Fatalf("tunnel closed %d times, want 1", closed.Load())
			}
			if !slices.Contains(cli.deletes(), "android:and_bad") {
				t.Fatalf("instance not deleted: %v", cli.deletes())
			}
		})
	}
	if unregistered.Load() != 0 {
		t.Fatal("bad serial reached Unregister")
	}
	for _, ok := range []string{"127.0.0.1:5555", "localhost:65535"} {
		if !canonicalADBSerial(ok) {
			t.Fatalf("canonicalADBSerial(%q) = false", ok)
		}
	}
}

// An instance ID that is not safe as a CLI argument is never passed to
// `lim delete`, from a create response or from a loaded state file.
func TestInvalidIdentifiersNeverReachCLI(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun.json")
	if err := cloud.SaveJSON(statePath, []*persistedItem{
		{Key: "a", SessionID: "-rf", Platform: "android", State: cloud.StateActive},
		{Key: "b", SessionID: "ok_1", Platform: "macos", State: cloud.StateActive},
		{Key: "c", SessionID: "../x", Platform: "ios", State: cloud.StateActive},
		{Key: "d", SessionID: "and_good", Platform: "", Target: "emulator-5554", State: cloud.StateActive},
		{Key: "e", SessionID: "ios_good", Platform: "ios", Target: "sim:ABCD", State: cloud.StateActive},
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var unregistered []string
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"--help"}`), nil }}
	p := newLimProvider(t, Config{StatePath: statePath, RunCLI: cli.run, StartTunnel: loopbackTunnel(nil),
		Unregister: func(id, _ string) { mu.Lock(); unregistered = append(unregistered, id); mu.Unlock() }})
	waitFor(t, "valid orphans reaped", func() bool {
		d := cli.deletes()
		return slices.Contains(d, "android:and_good") && slices.Contains(d, "ios:ios_good")
	})
	// A persisted target that is not the form loupe writes for that
	// platform is dropped, so another device is never unregistered.
	mu.Lock()
	if len(unregistered) != 0 {
		t.Fatalf("unregistered %v from a tampered state file", unregistered)
	}
	mu.Unlock()

	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "start fails", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
	if got := cli.deletes(); len(got) != 2 {
		t.Fatalf("deletes = %v, want only the two valid orphans", got)
	}
}

// A shutdown that lands while the ADB tunnel is opening deletes the
// instance at once; the tunnel that opens late is closed and the session
// never goes active.
func TestStopAllDuringTunnelOpenClosesLateTunnel(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{})
	var closed atomic.Int32
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_slow"}`), nil }}
	p := newLimProvider(t, Config{
		RunCLI: cli.run,
		StartTunnel: func(context.Context, []string, string) (string, func() error, error) {
			close(entered)
			<-gate // ignores ctx, like a CLI that does not exit promptly
			return "127.0.0.1:5602", func() error { closed.Add(1); return nil }, nil
		},
	})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	p.StopAll(ctx)
	if !slices.Contains(cli.deletes(), "android:and_slow") {
		t.Fatalf("instance not deleted during shutdown: %v", cli.deletes())
	}
	close(gate)
	waitFor(t, "late tunnel closed", func() bool { return closed.Load() == 1 })
	if st := sessionState(p, resp.Key); st == cloud.StateActive {
		t.Fatal("session went active after shutdown")
	}
}

// An unreadable state file is moved aside and new sessions are refused.
func TestUnreadableStateRefusesStarts(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun.json")
	if err := os.WriteFile(statePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_x"}`), nil }}
	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/usr/local/bin/lim" },
		StatePath: statePath,
		RunCLI:    cli.run,
	})
	if !errors.Is(err, cloud.ErrStateUnreadable) || p == nil {
		t.Fatalf("NewProvider = %v, %v", p, err)
	}
	if _, err := os.Stat(statePath + ".corrupt"); err != nil {
		t.Fatalf("state not moved aside: %v", err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Start = %v, want ErrConflict", err)
	}
}

// A created instance whose ID cannot be saved is deleted at once.
func TestSaveFailureAfterCreateDeletes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as non-root")
	}
	dir := t.TempDir()
	gate := make(chan struct{})
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) {
		<-gate
		return []byte(`{"id":"and_unsaved"}`), nil
	}}
	p := newLimProvider(t, Config{StatePath: filepath.Join(dir, "limrun.json"), RunCLI: cli.run, StartTunnel: loopbackTunnel(nil)})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	close(gate)
	waitFor(t, "instance deleted", func() bool { return slices.Contains(cli.deletes(), "android:and_unsaved") })
	if st := sessionState(p, resp.Key); st == cloud.StateActive {
		t.Fatalf("unsaved session went active")
	}
}

// Live sessions are capped and only the newest failed entries are kept.
func TestStartCapAndFailedPruning(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	block := make(chan struct{})
	cli := &limCLI{create: func(ctx context.Context, _ string) ([]byte, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, errors.New("no capacity")
	}}
	p := newLimProvider(t, Config{RunCLI: cli.run})
	first, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, err = p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if !errors.Is(err, cloud.ErrBusy) || !strings.Contains(err.Error(), cloud.EnvMaxSessions) {
		t.Fatalf("second Start = %v, want ErrBusy naming %s", err, cloud.EnvMaxSessions)
	}
	close(block)
	waitFor(t, "first start fails", func() bool { return sessionState(p, first.Key) == cloud.StateFailed })

	t.Setenv(cloud.EnvMaxSessions, "100")
	p2 := newLimProvider(t, Config{RunCLI: (&limCLI{create: func(context.Context, string) ([]byte, error) {
		return nil, errors.New("no capacity")
	}}).run})
	for i := 0; i < cloud.MaxFailedKept+5; i++ {
		resp, err := p2.Start(context.Background(), cloud.StartRequest{Platform: "android"})
		if err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		waitFor(t, "failed", func() bool { return sessionState(p2, resp.Key) == cloud.StateFailed })
	}
	p2.mu.Lock()
	n := len(p2.items)
	p2.mu.Unlock()
	if n != cloud.MaxFailedKept {
		t.Fatalf("kept %d failed entries, want %d", n, cloud.MaxFailedKept)
	}
}

// A reconnect takes the old tunnel out of the map before closing it, so a
// concurrent release never closes the same handle a second time.
func TestReconnectAndReleaseCloseTunnelOnce(t *testing.T) {
	var firstClosed atomic.Int32
	var opens atomic.Int32
	cli := &limCLI{create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_rc"}`), nil }}
	p := newLimProvider(t, Config{
		RunCLI: cli.run,
		StartTunnel: func(context.Context, []string, string) (string, func() error, error) {
			if opens.Add(1) == 1 {
				return "127.0.0.1:5602", func() error { firstClosed.Add(1); return nil }, nil
			}
			return "127.0.0.1:5603", func() error { return nil }, nil
		},
	})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.reconnectAndroid(context.Background(), resp.Key) }()
	go func() { defer wg.Done(); _, _ = p.Stop(context.Background(), resp.Key) }()
	wg.Wait()
	if n := firstClosed.Load(); n != 1 {
		t.Fatalf("first tunnel closed %d times, want 1", n)
	}
}

// The real tunnel closer may be called any number of times, concurrently.
func TestTunnelCloseIdempotent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script CLI")
	}
	script := filepath.Join(t.TempDir(), "lim")
	// The script refuses any argv but the real one: `lim android connect`
	// takes the instance as --id (no positional) and --no-detach keeps it in
	// the foreground so closing the tunnel is killing the process (L4).
	body := "#!/bin/sh\n" +
		"[ \"$*\" = \"android connect --id and_tunnel --no-detach\" ] || { echo \"lim: unexpected args: $*\" >&2; exit 2; }\n" +
		"echo '{\"serial\":\"127.0.0.1:5604\"}'\nexec sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	p := newLimProvider(t, Config{FindCLI: func() string { return script }})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serial, closeFn, err := p.connectAndroid(ctx, "and_tunnel")
	if err != nil {
		t.Fatalf("connectAndroid: %v", err)
	}
	if serial != "127.0.0.1:5604" {
		t.Fatalf("serial = %q", serial)
	}
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = closeFn() }()
		}
		wg.Wait()
		_ = closeFn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("repeated close blocked")
	}
}

// The CLI sees PATH, HOME and LIM_*/LIMRUN_* but not other secrets.
func TestCLIEnvIsMinimal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/usr/bin/env")
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("SAUCE_ACCESS_KEY", "sauce-should-not-leak")
	p := newLimProvider(t, Config{FindCLI: func() string { return "/usr/bin/env" }})
	out, err := p.runCLI(context.Background(), []string{apiKeyEnvVar + "=" + hardeningKey})
	if err != nil {
		t.Fatalf("runCLI: %v", err)
	}
	s := string(out)
	if strings.Contains(s, "should-not-leak") {
		t.Fatalf("foreign secret reached the CLI:\n%s", s)
	}
	if !strings.Contains(s, "PATH=") || !strings.Contains(s, apiKeyEnvVar+"=") {
		t.Fatalf("missing PATH or the Limrun key:\n%s", s)
	}
}

// CLI errors carry no form of the key.
func TestCLIErrorsRedactKeyForms(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("user:" + hardeningKey))
	p := newLimProvider(t, Config{RunCLI: func(context.Context, []string, ...string) ([]byte, error) {
		return nil, fmt.Errorf("401 key=%s auth=Basic %s Authorization: Token %s\n\x1b[31m", hardeningKey, b64, "zzz")
	}})
	_, err := p.runCLI(context.Background(), []string{apiKeyEnvVar + "=" + hardeningKey}, "android", "list")
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	for _, bad := range []string{hardeningKey, b64, "zzz", "\x1b", "\n"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("error contains %q: %q", bad, msg)
		}
	}
}

// Install output returned to callers is bounded and redacted.
func TestInstallOutputSanitized(t *testing.T) {
	tok := "ios_stream_token_SECRET"
	raw := "invalid signature " + tok + " " + hardeningKey + " " + strings.Repeat("x", 2000)
	it := &IOSTarget{
		instanceID: "ios_1",
		token:      tok,
		envFn:      func() []string { return []string{apiKeyEnvVar + "=" + hardeningKey} },
		runCLI: func(context.Context, []string, ...string) ([]byte, error) {
			return []byte(raw), errors.New("invalid signature")
		},
	}
	_, err := it.InstallApp(context.Background(), "/tmp/app.ipa")
	if err == nil {
		t.Fatal("want error")
	}
	msg := fmt.Sprintf("%+v", err)
	if strings.Contains(msg, tok) || strings.Contains(msg, hardeningKey) {
		t.Fatalf("install error leaks a secret: %s", msg)
	}
	if len(msg) > 1000 {
		t.Fatalf("install error not bounded: %d bytes", len(msg))
	}
}

// The iOS stream token goes only to Limrun hosts over TLS, and a refusal
// happens before any connection: nothing reaches the transport.
func TestIOSStreamRefusesUnapprovedOrigins(t *testing.T) {
	var dials atomic.Int32
	saved := dialTransport
	dialTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		dials.Add(1)
		return nil, errors.New("recorder: no network")
	})
	t.Cleanup(func() { dialTransport = saved })

	for _, u := range []string{
		"ws://ios.limrun.dev/v1/stream",
		"wss://ios.limrun.dev.evil.example/v1/stream",
		"wss://evil.example/v1/stream",
		"ws://127.0.0.1:1/v1/stream",
		"wss://u:p@ios.limrun.dev/v1/stream",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := DialWSConn(ctx, u, hardeningKey)
		cancel()
		if err == nil {
			t.Fatalf("DialWSConn(%q) succeeded", u)
		}
		if !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("DialWSConn(%q) = %v, want a policy refusal (ErrBadRequest), not a dial failure", u, err)
		}
		if strings.Contains(err.Error(), hardeningKey) {
			t.Fatalf("error leaks the token: %v", err)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("%d request(s) left the process for refused origins", n)
	}

	// Control: an approved host does reach the transport, so the recorder works.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := DialWSConn(ctx, "wss://ios.limrun.dev/v1/stream", hardeningKey); err == nil {
		t.Fatal("recorder transport should have failed the dial")
	} else if errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("an approved Limrun host was refused: %v", err)
	}
	if n := dials.Load(); n != 1 {
		t.Fatalf("approved host made %d request(s), want 1", n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIOSStreamRefusesCrossHostRedirect(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		// The control token travels as the `token` query parameter.
		if r.Header.Get("Authorization") != "" || r.URL.Query().Get("token") != "" || strings.Contains(r.URL.RawQuery, hardeningKey) {
			leaked.Store(true)
		}
		http.Error(w, "nope", http.StatusTeapot)
	}))
	defer other.Close()
	redirect := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Like a hostile host: forward the request's own query, token included.
		http.Redirect(w, r, redirect+"/s?"+r.URL.RawQuery, http.StatusFound)
	}))
	defer first.Close()

	saved := streamOrigins
	streamOrigins = cloud.OriginPolicy{Suffixes: saved.Suffixes, AllowLoopback: true}
	t.Cleanup(func() { streamOrigins = saved })

	wsURL := "ws" + strings.TrimPrefix(first.URL, "http") + "/s"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := DialWSConn(ctx, wsURL, hardeningKey); err == nil {
		t.Fatal("dial followed a cross-host redirect")
	} else if strings.Contains(err.Error(), hardeningKey) {
		t.Fatalf("error leaks the token: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the redirect target received %d request(s), want 0", n)
	}
	if leaked.Load() {
		t.Fatal("token reached the redirect target")
	}
}
