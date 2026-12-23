package argent

import (
	"context"
	"encoding/base64"
	"errors"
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
	"github.com/bmcreations/loupe/internal/target"
)

const otherAPIKey = "ak_argent_other_key_12345678"

// newHardeningProvider builds a provider on cli with the environment key set.
func newHardeningProvider(t *testing.T, statePath string, cli *fakeCLI) *Provider {
	t.Helper()
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	return newTestProvider(t, cli, func(c *Config) { c.StatePath = statePath })
}

func sessionByKey(p *Provider, key string) (cloud.Session, bool) {
	ss, _ := p.Sessions(context.Background(), false)
	for _, s := range ss {
		if s.Key == key {
			return s, true
		}
	}
	return cloud.Session{}, false
}

// StopAll must release known leases at once, not after in-flight starts
// finish, and must cancel the starts through their context.
func TestStopAllReleasesBeforeStartsFinish(t *testing.T) {
	var mu sync.Mutex
	released := map[string]bool{}
	acquireCancelled := make(chan struct{})
	var acquires atomic.Int32
	cli := newFakeCLI(t, func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			switch acquires.Add(1) {
			case 1:
				return []byte(`{"lease_id":"lease-active","udid":"` + testUDID2 + `"}`), nil, nil
			case 2:
				return []byte(`{"lease_id":"lease-booting","udid":"` + testUDID + `"}`), nil, nil
			}
			// An acquire that never answers until cancelled.
			<-ctx.Done()
			close(acquireCancelled)
			return nil, nil, ctx.Err()
		case isBootstatus(args):
			if args[2] == testUDID2 {
				return []byte("Booted\n"), nil, nil
			}
			<-ctx.Done()
			return nil, nil, ctx.Err()
		case releaseOf(args) != "":
			mu.Lock()
			released[releaseOf(args)] = true
			mu.Unlock()
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newHardeningProvider(t, filepath.Join(t.TempDir(), "state.json"), cli)
	ctx := context.Background()
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		ss, _ := p.Sessions(ctx, false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	}, "active lease")
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		ss, _ := p.Sessions(ctx, false)
		for _, s := range ss {
			if s.SessionID == "lease-booting" {
				return true
			}
		}
		return false
	}, "booting lease recorded")
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { return acquires.Load() == 3 }, "hanging acquire")

	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	began := time.Now()
	p.StopAll(stopCtx)
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("StopAll took %v; it waited on starts", took)
	}
	mu.Lock()
	defer mu.Unlock()
	if !released["lease-active"] || !released["lease-booting"] {
		t.Fatalf("released = %v, want lease-active and lease-booting", released)
	}
	select {
	case <-acquireCancelled:
	default:
		t.Fatal("in-flight acquire was not cancelled")
	}
}

// A lease whose other fields fail validation is still released, and the
// start keeps a Failed record with the lease ID.
func TestAcquireWithBadFieldsReleasesLease(t *testing.T) {
	var released atomic.Bool
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-bad-udid","udid":"not-a-udid; rm -rf /"}`), nil, nil
		case slices.Equal(args, []string{"release", "--lease", "lease-bad-udid", "--json"}):
			released.Store(true)
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newHardeningProvider(t, "", cli)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, released.Load, "release of the half-valid lease")
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "failed record kept after release")
	s, _ := sessionByKey(p, resp.Key)
	if s.SessionID != "lease-bad-udid" || !strings.Contains(s.Error, "invalid UDID") {
		t.Fatalf("session = %+v", s)
	}
	if strings.Contains(s.Error, "rm -rf") {
		t.Fatalf("error echoes the raw field: %q", s.Error)
	}
}

// A lease loupe cannot record on disk is released and the start fails.
func TestSaveFailureAfterAcquireReleases(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root POSIX user to make the state dir unwritable")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	var released atomic.Bool
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			if err := os.Chmod(dir, 0o500); err != nil {
				return nil, nil, err
			}
			return []byte(`{"lease_id":"lease-unsaved","udid":"` + testUDID + `"}`), nil, nil
		case isRelease(args):
			released.Store(releaseOf(args) == "lease-unsaved")
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newHardeningProvider(t, filepath.Join(dir, "state.json"), cli)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, released.Load, "release of the unsaved lease")
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "start failed")
	if cli.count(isBootstatus) != 0 {
		t.Fatal("start went on to boot a lease it could not record")
	}
}

func TestUnreadableStateRefusesNewLeases(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(statePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := newFakeCLI(t, nil)
	p, err := NewProvider(Config{FindCLI: func() string { return fakeBin }, StatePath: statePath, RunCLI: cli.run})
	if !errors.Is(err, cloud.ErrStateUnreadable) || p == nil {
		t.Fatalf("NewProvider = %v, %v; want a provider and ErrStateUnreadable", p, err)
	}
	if _, err := os.Stat(statePath + ".corrupt"); err != nil {
		t.Fatalf("state file not moved aside: %v", err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Start = %v, want ErrConflict", err)
	}
	if len(cli.snapshot()) != 0 {
		t.Fatal("CLI ran despite unreadable state")
	}
}

func TestStartCapAndFailedPruning(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	block := make(chan struct{})
	var acquires atomic.Int32
	cli := newFakeCLI(t, func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			if acquires.Add(1) == 1 {
				select {
				case <-block:
				case <-ctx.Done():
				}
			}
			return nil, []byte("no capacity"), errors.New("exit status 1")
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newHardeningProvider(t, "", cli)
	ctx := context.Background()
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios"}); !errors.Is(err, cloud.ErrBusy) || !strings.Contains(err.Error(), cloud.EnvMaxSessions) {
		t.Fatalf("second Start = %v, want ErrBusy naming %s", err, cloud.EnvMaxSessions)
	}
	close(block)

	for i := 0; i < cloud.MaxFailedKept+5; i++ {
		var resp cloud.StartResponse
		waitUntil(t, 3*time.Second, func() bool {
			var err error
			resp, err = p.Start(ctx, cloud.StartRequest{Platform: "ios"})
			return err == nil
		}, "start slot free")
		waitUntil(t, 3*time.Second, func() bool {
			s, ok := sessionByKey(p, resp.Key)
			return !ok || s.State == cloud.StateFailed
		}, "start failed")
	}
	ss, _ := p.Sessions(ctx, false)
	if len(ss) > cloud.MaxFailedKept {
		t.Fatalf("kept %d failed sessions, want at most %d", len(ss), cloud.MaxFailedKept)
	}
}

func TestCLIErrorsRedactKeyForms(t *testing.T) {
	basic := base64.StdEncoding.EncodeToString([]byte("user:" + testAPIKey))
	stderr := "request failed: Authorization: Basic " + basic + " key=" + testAPIKey + " \x1b[31mred\x1b[0m"
	msg := cliError("acquire", []byte(stderr), errors.New("exit status 1"), testAPIKey).Error()
	for _, leak := range []string{testAPIKey, basic, "\x1b"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("cliError leaked %q: %q", leak, msg)
		}
	}
	long := cliError("x", []byte(strings.Repeat("a", 4000)), nil).Error()
	if len(long) > 400 {
		t.Fatalf("cliError not bounded: %d bytes", len(long))
	}
}

// Every key variable the binary reads is redacted from CLI output.
func TestRedactsEveryKeyVariable(t *testing.T) {
	out := redactSecrets("failed ARGENT_CLOUD_API_KEY=abc123 SIM_REMOTE_API_KEY=def456 SIM_ROUTER_API_KEY=ghi789")
	for _, leak := range []string{"abc123", "def456", "ghi789"} {
		if strings.Contains(out, leak) {
			t.Fatalf("key leaked: %q", out)
		}
	}
}

// The key comes from ARGENT_CLOUD_API_KEY first, then the two names the
// binary also accepts.
func TestEnvCredsPrecedence(t *testing.T) {
	clearKeyEnv(t)
	if got := envCreds(); got.APIKey != "" {
		t.Fatalf("empty env = %+v", got)
	}
	t.Setenv(EnvAPIKeyRouter, "ak_router_key_1234567890")
	if got := envCreds(); got.APIKey != "ak_router_key_1234567890" {
		t.Fatalf("SIM_ROUTER_API_KEY fallback = %+v", got)
	}
	t.Setenv(EnvAPIKeyLegacy, "ak_legacy_key_1234567890")
	if got := envCreds(); got.APIKey != "ak_legacy_key_1234567890" {
		t.Fatalf("SIM_REMOTE_API_KEY must beat the router name = %+v", got)
	}
	t.Setenv(EnvAPIKey, "ak_new_key_1234567890")
	if got := envCreds(); got.APIKey != "ak_new_key_1234567890" {
		t.Fatalf("ARGENT_CLOUD_API_KEY must win = %+v", got)
	}
}

// The child gets a minimal environment: the CLI's own variables stay, other
// vendors' secrets do not.
func TestCLIEnvIsMinimal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /usr/bin/env")
	}
	bin := "/usr/bin/env"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no /usr/bin/env")
	}
	t.Setenv("BROWSERSTACK_ACCESS_KEY", "bs-should-not-leak")
	t.Setenv("UNRELATED_TOKEN", "unrelated-should-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("ARGENT_CLOUD_URL", "https://argent.example")
	t.Setenv("SIM_REMOTE_TOKEN", "sim-remote-value")
	t.Setenv("SIM_ROUTER_URL", "https://router.example")
	out, _, err := defaultRunCLI(context.Background(), bin, []string{EnvAPIKey + "=" + testAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	env := string(out)
	if strings.Contains(env, "should-not-leak") {
		t.Fatalf("child env carries unrelated secrets:\n%s", env)
	}
	for _, want := range []string{EnvAPIKey + "=" + testAPIKey, "PATH=", "ARGENT_CLOUD_URL=https://argent.example", "SIM_REMOTE_TOKEN=sim-remote-value", "SIM_ROUTER_URL=https://router.example"} {
		if !strings.Contains(env, want) {
			t.Fatalf("child env missing %q:\n%s", want, env)
		}
	}
}

// stuckClock is a clock the test moves by hand.
type stuckClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stuckClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stuckClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func countReleases(cli *fakeCLI) int { return cli.count(isRelease) }

type stuck struct {
	p            *Provider
	cli          *fakeCLI
	creds        *cloud.CredStore
	clk          *stuckClock
	key          string
	mu           sync.Mutex
	releaseFails bool
}

func (s *stuck) setReleaseFails(v bool) {
	s.mu.Lock()
	s.releaseFails = v
	s.mu.Unlock()
}

// stuckProvider leaves one Stopping lease whose release keeps failing, until
// setReleaseFails(false).
func stuckProvider(t *testing.T) *stuck {
	t.Helper()
	clearKeyEnv(t)
	creds, _ := cloud.NewCredStore("")
	if err := creds.Set(ProviderID, cloud.Credentials{APIKey: testAPIKey}); err != nil {
		t.Fatal(err)
	}
	s := &stuck{creds: creds, releaseFails: true, clk: &stuckClock{t: time.Now()}}
	s.cli = newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case slices.Equal(args, []string{"--version"}):
			return []byte("argent-cloud 1.8.0\n"), nil, nil
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-stuck","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args):
			return nil, []byte("boot failed"), errors.New("exit status 1")
		case isRelease(args):
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.releaseFails {
				return nil, []byte("service unavailable"), errors.New("exit status 1")
			}
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	s.p = newTestProvider(t, s.cli, func(c *Config) { c.Creds = creds; c.Now = s.clk.Now })
	resp, err := s.p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	s.key = resp.Key
	waitUntil(t, 3*time.Second, func() bool {
		sess, ok := sessionByKey(s.p, s.key)
		return ok && sess.State == cloud.StateStopping && sess.StopError != ""
	}, "release failing")
	return s
}

// A Stopping-only lease no longer blocks a replacement key; sign-out stays refused.
func TestSignInAllowedWhileOnlyStopping(t *testing.T) {
	s := stuckProvider(t)
	if _, _, err := s.p.SignIn(context.Background(), cloud.SignInRequest{APIKey: otherAPIKey}); err != nil {
		t.Fatalf("SignIn with only Stopping = %v", err)
	}
	if got, _ := s.creds.Get(ProviderID); got.APIKey != otherAPIKey {
		t.Fatal("replacement key was not stored")
	}
	if _, err := s.p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut = %v, want ErrConflict", err)
	}
}

func TestSignInBlockedWhileStarting(t *testing.T) {
	gate := make(chan struct{})
	cli := newFakeCLI(t, func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return nil, nil, errors.New("cancelled")
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	creds, _ := cloud.NewCredStore("")
	p := newTestProvider(t, cli, func(c *Config) { c.Creds = creds })
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: otherAPIKey}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignIn while Starting = %v, want ErrConflict", err)
	}
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while Starting = %v, want ErrConflict", err)
	}
	close(gate)
	p.StopAll(context.Background())
}

// A start that races an API key change is refused instead of admitted under
// the old key, and the key change is refused while a start is in flight.
func TestStartRefusedWhileAccountChanges(t *testing.T) {
	p := newHardeningProvider(t, "", newFakeCLI(t, nil))
	if err := p.beginAccountChange("conflict", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("Start during account change = %v, want ErrBusy", err)
	}
	if err := p.beginAccountChange("conflict", false); !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("second change = %v, want ErrBusy", err)
	}
	p.endAccountChange()
	if err := p.beginAccountChange("conflict", false); err != nil {
		t.Fatalf("change after end = %v", err)
	}
	p.endAccountChange()
}

func TestReleaseRetryBacksOff(t *testing.T) {
	s := stuckProvider(t)
	p, cli, clk := s.p, s.cli, s.clk
	first := countReleases(cli)
	p.tick(context.Background()) // inside the first backoff window
	time.Sleep(50 * time.Millisecond)
	if n := countReleases(cli); n != first {
		t.Fatalf("tick retried inside the backoff window: %d -> %d", first, n)
	}
	clk.Advance(watchInterval + time.Second)
	p.tick(context.Background())
	waitUntil(t, 3*time.Second, func() bool { return countReleases(cli) == first+1 }, "retry after the first window")
	waitUntil(t, 3*time.Second, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.stopping) == 0
	}, "release settled")
	clk.Advance(watchInterval + time.Second) // the wait doubled, so too early
	p.tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if n := countReleases(cli); n != first+1 {
		t.Fatalf("second wait did not double: %d releases", n)
	}
	s.setReleaseFails(false)
	clk.Advance(maxBackoff)
	p.tick(context.Background())
	waitUntil(t, 3*time.Second, func() bool {
		sess, ok := sessionByKey(p, s.key)
		return !ok || sess.State != cloud.StateStopping
	}, "released")
	// Every retry names its lease. What a bare `release` does is not documented
	// in the help, so loupe never sends one.
	for _, c := range cli.snapshot() {
		if isRelease(c.Args) && releaseOf(c.Args) != "lease-stuck" {
			t.Fatalf("release without --lease: %v", c.Args)
		}
	}
}

func TestAbandonStuckRelease(t *testing.T) {
	s := stuckProvider(t)
	p := s.p
	if _, _, err := p.Abandon(context.Background(), "nope"); !errors.Is(err, cloud.ErrNotFound) {
		t.Fatalf("Abandon unknown = %v, want ErrNotFound", err)
	}
	before := countReleases(s.cli)
	sessions, warning, err := p.Abandon(context.Background(), s.key)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if got := countReleases(s.cli) - before; got != 1 {
		t.Fatalf("Abandon made %d release attempts, want 1", got)
	}
	if _, ok := sessionByKey(p, s.key); ok || len(sessions) != 0 {
		t.Fatalf("record kept: %+v", sessions)
	}
	if !strings.Contains(warning, "billed") || !strings.Contains(warning, "lease-stuck") {
		t.Fatalf("warning = %q", warning)
	}
	// Nothing left to abandon.
	if _, _, err := p.Abandon(context.Background(), s.key); !errors.Is(err, cloud.ErrNotFound) {
		t.Fatalf("second Abandon = %v, want ErrNotFound", err)
	}
}

func TestAbandonRefusesNonStopping(t *testing.T) {
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-ok","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args), isRelease(args):
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	p := newHardeningProvider(t, t.TempDir()+"/state.json", cli)
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { s, ok := sessionByKey(p, resp.Key); return ok && s.State == cloud.StateActive }, "active")
	if _, _, err := p.Abandon(context.Background(), resp.Key); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Abandon on Active = %v, want ErrConflict", err)
	}
	if s, _ := sessionByKey(p, resp.Key); s.State != cloud.StateActive {
		t.Fatalf("Abandon changed an Active session: %q", s.State)
	}
	p.StopAll(context.Background())
}

// A Stop that lands between the Active transition and Register must not
// leave a registered target behind. The fake manager is a live set: Register
// adds, Unregister removes. The Stop's own unregister happens before Register
// returns (so it removes nothing), then Register adds the target; only the
// provider's recheck after Register can empty the set again.
func TestStopDuringRegisterUnregistersTarget(t *testing.T) {
	var (
		p    *Provider
		mu   sync.Mutex
		live = map[string]bool{}
		done = make(chan struct{})
	)
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(loggedIn), nil, nil
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-race","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args), isRelease(args):
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	p = newTestProvider(t, cli, func(c *Config) {
		c.Register = func(tg target.Target) {
			// The stop (and its unregister) completes before this returns.
			if _, serr := p.Stop(context.Background(), tg.ID()); serr != nil {
				t.Errorf("Stop: %v", serr)
			}
			mu.Lock()
			live[tg.ID()] = true
			mu.Unlock()
			close(done)
		}
		c.Unregister = func(id, _ string) {
			mu.Lock()
			delete(live, id)
			mu.Unlock()
		}
	})
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("target was never registered")
	}
	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(live) == 0
	}, "registered target of a stopped lease to be unregistered")
}
