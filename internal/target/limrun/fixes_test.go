package limrun

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// The nested resource shape is what `lim ... --json` prints (the SDK's
// instance type); a flat id/token still parses. The signaling URL comes from
// status.apiUrl only, never from a flat field.
func TestLimInstanceInfoShapes(t *testing.T) {
	tests := []struct {
		name, json, id, signal, token string
		ready                         bool
	}{
		{
			name:   "nested",
			json:   `{"metadata":{"id":"and_nest1"},"status":{"state":"ready","apiUrl":"https://api.limrun.net","token":"tok_nested"}}`,
			id:     "and_nest1",
			signal: "wss://api.limrun.net/signaling",
			token:  "tok_nested",
			ready:  true,
		},
		{
			name:   "apiUrl with a path and query is reduced to /signaling",
			json:   `{"metadata":{"id":"ios_p"},"status":{"state":"ready","apiUrl":"https://eu.limrun.com/v1/x?token=leak#f","token":"t"}}`,
			id:     "ios_p",
			signal: "wss://eu.limrun.com/v1/x/signaling",
			token:  "t",
			ready:  true,
		},
		{
			name:  "creating is not ready",
			json:  `{"metadata":{"id":"ios_c"},"status":{"state":"creating"}}`,
			id:    "ios_c",
			ready: false,
		},
		{
			name:  "flat id and token",
			json:  `{"id":"and_flat1","token":"tok_flat"}`,
			id:    "and_flat1",
			token: "tok_flat",
		},
		{
			name:  "flat camelCase",
			json:  `{"instanceId":"and_flat2","auth_token":"tok_camel"}`,
			id:    "and_flat2",
			token: "tok_camel",
		},
		{
			name:   "nested wins over flat",
			json:   `{"id":"and_old","token":"tok_old","metadata":{"id":"and_new"},"status":{"state":"ready","token":"tok_new","apiUrl":"https://new.limrun.net"}}`,
			id:     "and_new",
			signal: "wss://new.limrun.net/signaling",
			token:  "tok_new",
			ready:  true,
		},
		{
			name:  "flat with status string",
			json:  `{"id":"and_flat3","status":"running","token":"tok_flat3"}`,
			id:    "and_flat3",
			token: "tok_flat3",
		},
		{
			name: "nested id only",
			json: `{"metadata":{"id":"and_only"}}`,
			id:   "and_only",
		},
		{
			name: "metadata of the wrong type",
			json: `{"id":"and_wt","metadata":"x","status":[1]}`,
			id:   "and_wt",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var info limInstanceInfo
			if err := json.Unmarshal([]byte(tc.json), &info); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := info.instanceID(); got != tc.id {
				t.Errorf("instanceID = %q, want %q", got, tc.id)
			}
			if got := info.signalingURL(); got != tc.signal {
				t.Errorf("signalingURL = %q, want %q", got, tc.signal)
			}
			if got := info.authToken(); got != tc.token {
				t.Errorf("authToken = %q, want %q", got, tc.token)
			}
			if got := info.ready(); got != tc.ready {
				t.Errorf("ready = %v, want %v", got, tc.ready)
			}
		})
	}
}

// A nested create response drives the delete with the nested id.
func TestStartAcceptsNestedCreateOutput(t *testing.T) {
	cli := &limCLI{
		create: func(context.Context, string) ([]byte, error) {
			return []byte(`{"metadata":{"id":"and_nested9"},"status":{"state":"ready","token":"tok_fake_nested"}}`), nil
		},
	}
	p := newLimProvider(t, Config{RunCLI: cli.run, StartTunnel: loopbackTunnel(nil)})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
	if _, err := p.Stop(context.Background(), resp.Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := cli.deletes(); !slices.Equal(got, []string{"android:and_nested9"}) {
		t.Fatalf("deletes = %v", got)
	}
}

// An exit-0 create with no recognisable id fails the start and neither
// surfaces nor stores the output.
func TestStartEmptyIDFailsWithoutLeakingOutput(t *testing.T) {
	cli := &limCLI{
		create: func(context.Context, string) ([]byte, error) {
			return []byte(`{"unexpected":"shape","status":{"token":"tok_must_not_leak"}}`), nil
		},
	}
	p := newLimProvider(t, Config{RunCLI: cli.run, StartTunnel: loopbackTunnel(nil)})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "failed", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
	ss, _ := p.Sessions(context.Background(), false)
	for _, s := range ss {
		if s.Key != resp.Key {
			continue
		}
		if !strings.Contains(s.Error, "missing instance id") {
			t.Fatalf("error = %q", s.Error)
		}
		if strings.Contains(s.Error, "tok_must_not_leak") || strings.Contains(s.Error, "unexpected") {
			t.Fatalf("error leaks CLI output: %q", s.Error)
		}
	}
}

func TestStreamOriginAllowlist(t *testing.T) {
	ok := []string{
		"wss://ios.limrun.net/v1/stream",
		"wss://eu.ios.limrun.com/v1/stream",
		"wss://ios.limrun.dev/v1/stream",
		"https://limrun.net/x",
	}
	bad := []string{
		"wss://evil-limrun.net/v1/stream",
		"wss://limrun.net.evil.example/v1/stream",
		"wss://notlimrun.com/v1/stream",
		"ws://ios.limrun.net/v1/stream",
		"http://ios.limrun.com/v1/stream",
		"wss://evil.example/v1/stream",
	}
	for _, u := range ok {
		if err := streamOrigins.Check(u); err != nil {
			t.Errorf("Check(%q) = %v, want allowed", u, err)
		}
	}
	for _, u := range bad {
		if err := streamOrigins.Check(u); err == nil {
			t.Errorf("Check(%q) allowed, want refused", u)
		}
	}
}

func TestAPIKeyEnvNames(t *testing.T) {
	t.Run("LIM_API_KEY", func(t *testing.T) {
		t.Setenv("LIM_API_KEY", "lim_primary")
		t.Setenv("LIMRUN_API_KEY", "")
		p := newLimProvider(t, Config{})
		if k, src := p.resolveAPIKey(); k != "lim_primary" || src != "env" {
			t.Fatalf("resolve = %q, %q", k, src)
		}
	})
	t.Run("LIMRUN_API_KEY alias", func(t *testing.T) {
		t.Setenv("LIM_API_KEY", "")
		t.Setenv("LIMRUN_API_KEY", "lim_alias")
		p := newLimProvider(t, Config{})
		if k, src := p.resolveAPIKey(); k != "lim_alias" || src != "env" {
			t.Fatalf("resolve = %q, %q", k, src)
		}
	})
	t.Run("LIM_API_KEY wins", func(t *testing.T) {
		t.Setenv("LIM_API_KEY", "lim_primary")
		t.Setenv("LIMRUN_API_KEY", "lim_alias")
		p := newLimProvider(t, Config{})
		if k, _ := p.resolveAPIKey(); k != "lim_primary" {
			t.Fatalf("resolve = %q, want the LIM_API_KEY value", k)
		}
	})
	t.Run("stored key reaches the child as LIM_API_KEY", func(t *testing.T) {
		t.Setenv("LIM_API_KEY", "")
		t.Setenv("LIMRUN_API_KEY", "")
		creds, err := cloud.NewCredStore(t.TempDir() + "/creds.json")
		if err != nil {
			t.Fatal(err)
		}
		if err := creds.Set(providerID, cloud.Credentials{APIKey: "lim_stored"}); err != nil {
			t.Fatal(err)
		}
		p := newLimProvider(t, Config{Creds: creds})
		env := p.cliEnv()
		if got := extractEnvValue(env, "LIM_API_KEY"); got != "lim_stored" {
			t.Fatalf("child env = %v", env)
		}
		if got := extractEnvValue(env, "LIMRUN_API_KEY"); got != "" {
			t.Fatalf("stored key also passed as the alias: %v", env)
		}
	})
	t.Run("child env keeps both prefixes", func(t *testing.T) {
		t.Setenv("LIM_BASE_URL", "https://x.limrun.net")
		t.Setenv("LIMRUN_REGION", "eu")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "nope")
		env := childEnv(nil)
		if !slices.Contains(env, "LIM_BASE_URL=https://x.limrun.net") || !slices.Contains(env, "LIMRUN_REGION=eu") {
			t.Fatalf("env = %v", env)
		}
		for _, e := range env {
			if strings.HasPrefix(e, "AWS_") {
				t.Fatalf("foreign secret in child env: %s", e)
			}
		}
	})
}

// whoamiCLI answers whoami and delegates the rest to limCLI.
func whoamiCLI(c *limCLI) func(context.Context, []string, ...string) ([]byte, error) {
	return func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "whoami" {
			return []byte(`{"authenticated":true,"email":"dev@example.test"}`), nil
		}
		return c.run(ctx, env, args...)
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Now()} }
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// stuckProvider returns a provider with one Stopping record whose delete keeps failing.
func stuckProvider(t *testing.T, clk *testClock, delErr *error, mu *sync.Mutex) (*Provider, *limCLI, string) {
	t.Helper()
	creds, err := cloud.NewCredStore(t.TempDir() + "/creds.json")
	if err != nil {
		t.Fatal(err)
	}
	cli := &limCLI{
		create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_stuck2"}`), nil },
		del: func(string, string) error {
			mu.Lock()
			defer mu.Unlock()
			return *delErr
		},
	}
	p := newLimProvider(t, Config{Creds: creds, RunCLI: whoamiCLI(cli), StartTunnel: loopbackTunnel(nil), Now: clk.Now})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
	return p, cli, resp.Key
}

func TestSignInRulesWithPendingRecords(t *testing.T) {
	var mu sync.Mutex
	delErr := errors.New("upstream 500")
	p, _, key := stuckProvider(t, newTestClock(), &delErr, &mu)

	// Active blocks SignIn.
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "lim_other"}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignIn with Active = %v, want ErrConflict", err)
	}
	_, _ = p.Stop(context.Background(), key)
	if st := sessionState(p, key); st != cloud.StateStopping {
		t.Fatalf("state = %q, want stopping", st)
	}
	// Only Stopping is left: a replacement key may be stored, sign-out may not.
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "lim_other"}); err != nil {
		t.Fatalf("SignIn with only Stopping = %v", err)
	}
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut = %v, want ErrConflict", err)
	}
}

func TestReleaseRetryBacksOff(t *testing.T) {
	var mu sync.Mutex
	delErr := errors.New("upstream 500")
	clk := newTestClock()
	p, cli, key := stuckProvider(t, clk, &delErr, &mu)
	_, _ = p.Stop(context.Background(), key)
	if n := len(cli.deletes()); n != 1 {
		t.Fatalf("deletes after Stop = %d", n)
	}
	p.tick(context.Background()) // inside the first backoff window
	time.Sleep(50 * time.Millisecond)
	if n := len(cli.deletes()); n != 1 {
		t.Fatalf("tick retried inside the backoff window: %d deletes", n)
	}
	clk.Advance(watchInterval + time.Second)
	p.tick(context.Background())
	waitFor(t, "second delete", func() bool { return len(cli.deletes()) == 2 })
	// The wait doubled: one watch interval later is still too early.
	waitFor(t, "release settled", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.stopping) == 0
	})
	clk.Advance(watchInterval + time.Second)
	p.tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if n := len(cli.deletes()); n != 2 {
		t.Fatalf("second backoff did not double: %d deletes", n)
	}
	// Recovery: once delete works the next due tick clears the record.
	mu.Lock()
	delErr = nil
	mu.Unlock()
	clk.Advance(maxBackoff)
	p.tick(context.Background())
	waitFor(t, "record released", func() bool { return sessionState(p, key) == "" })
}

func TestAbandonStuckRelease(t *testing.T) {
	var mu sync.Mutex
	delErr := errors.New("upstream 500")
	p, cli, key := stuckProvider(t, newTestClock(), &delErr, &mu)

	if _, _, err := p.Abandon(context.Background(), key); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Abandon on Active = %v, want ErrConflict", err)
	}
	if _, _, err := p.Abandon(context.Background(), "nope"); !errors.Is(err, cloud.ErrNotFound) {
		t.Fatalf("Abandon unknown = %v, want ErrNotFound", err)
	}
	_, _ = p.Stop(context.Background(), key)
	before := len(cli.deletes())
	sessions, warning, err := p.Abandon(context.Background(), key)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if got := len(cli.deletes()) - before; got != 1 {
		t.Fatalf("Abandon made %d delete attempts, want 1", got)
	}
	if len(sessions) != 0 || sessionState(p, key) != "" {
		t.Fatalf("record kept: %+v", sessions)
	}
	if !strings.Contains(warning, "billed") || !strings.Contains(warning, "and_stuck2") {
		t.Fatalf("warning = %q", warning)
	}
}

func TestStopAllWaitsForInFlightRelease(t *testing.T) {
	gate := make(chan struct{})
	var inFlight sync.WaitGroup
	inFlight.Add(1)
	var once sync.Once
	cli := &limCLI{
		create: func(context.Context, string) ([]byte, error) { return []byte(`{"id":"and_slow1"}`), nil },
		del: func(string, string) error {
			once.Do(inFlight.Done)
			<-gate
			return nil
		},
	}
	p := newLimProvider(t, Config{RunCLI: cli.run, StartTunnel: loopbackTunnel(nil)})
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
	stopped := make(chan struct{})
	go func() { _, _ = p.Stop(context.Background(), resp.Key); close(stopped) }()
	inFlight.Wait()

	done := make(chan struct{})
	go func() { p.StopAll(context.Background()); close(done) }()
	select {
	case <-done:
		t.Fatal("StopAll returned while a delete was in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("StopAll never returned")
	}
	<-stopped
}

// An expired Active session moves to Stopping before its delete is tried,
// so a failing delete backs off and the record no longer reads as active.
func TestExpiredSessionBacksOffDelete(t *testing.T) {
	var mu sync.Mutex
	delErr := errors.New("upstream 500")
	clk := newTestClock()
	p, cli, key := stuckProvider(t, clk, &delErr, &mu)
	p.mu.Lock()
	for _, it := range p.items {
		it.ExpiresAt = clk.Now().Add(time.Minute)
	}
	p.mu.Unlock()

	clk.Advance(2 * time.Minute)
	p.tick(context.Background())
	waitFor(t, "first delete", func() bool { return len(cli.deletes()) == 1 })
	waitFor(t, "stopping", func() bool { return sessionState(p, key) == cloud.StateStopping })
	waitFor(t, "release settled", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.stopping) == 0
	})
	p.tick(context.Background()) // inside the backoff window
	time.Sleep(50 * time.Millisecond)
	if n := len(cli.deletes()); n != 1 {
		t.Fatalf("tick retried inside the backoff window: %d deletes", n)
	}
	clk.Advance(watchInterval + time.Second)
	p.tick(context.Background())
	waitFor(t, "second delete", func() bool { return len(cli.deletes()) == 2 })
}
