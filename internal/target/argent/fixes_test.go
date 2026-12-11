package argent

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

func TestViewerOriginAllowlist(t *testing.T) {
	ok := []string{
		"wss://argent.swmansion.com/s",
		"wss://dashboard.argent.swmansion.com/s",
		"wss://cloud.argent.swmansion.com/s",
		"wss://swmansion.com/s",
		"https://api.swmansion.com/x",
	}
	bad := []string{
		"wss://evil-swmansion.com/s",
		"wss://swmansion.com.evil.example/s",
		"wss://stream.argent.dev/s",
		"wss://argent.dev/s",
		"ws://cloud.argent.swmansion.com/s",
		"http://cloud.argent.swmansion.com/s",
	}
	for _, u := range ok {
		if err := viewerOrigins.Check(u); err != nil {
			t.Errorf("Check(%q) = %v, want allowed", u, err)
		}
	}
	for _, u := range bad {
		if err := viewerOrigins.Check(u); err == nil {
			t.Errorf("Check(%q) allowed, want refused", u)
		}
	}
}

// SIM_REMOTE_* stays in the child env: FindCLI accepts the sim-remote binary.
func TestCLIEnvKeepsSimRemote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /usr/bin/env")
	}
	bin := "/usr/bin/env"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no /usr/bin/env")
	}
	t.Setenv("SIM_REMOTE_TOKEN", "sim-remote-value")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	out, _, err := defaultRunCLI(context.Background(), bin, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := string(out)
	if !strings.Contains(env, "SIM_REMOTE_TOKEN=sim-remote-value") {
		t.Fatalf("SIM_REMOTE_* dropped from the child env:\n%s", env)
	}
	if strings.Contains(env, "should-not-leak") {
		t.Fatalf("foreign secret reached the CLI:\n%s", env)
	}
}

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

func countReleases(cli *fakeCLI) int {
	n := 0
	for _, c := range cli.snapshot() {
		if isRelease(c.Args) {
			n++
		}
	}
	return n
}

// stuckProvider leaves one Stopping lease whose release keeps failing,
// until the returned flag is cleared.
func stuckProvider(t *testing.T) (*Provider, *fakeCLI, *cloud.CredStore, *stuckClock, string, *bool, *sync.Mutex) {
	t.Helper()
	creds, _ := cloud.NewCredStore("")
	if err := creds.Set(ProviderID, cloud.Credentials{APIKey: testAPIKey}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	releaseFails := true
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-stuck","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args):
			return nil, []byte("boot failed"), errors.New("exit status 1")
		case isRelease(args):
			mu.Lock()
			defer mu.Unlock()
			if releaseFails {
				return nil, []byte("service unavailable"), errors.New("exit status 1")
			}
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	}}
	clk := &stuckClock{t: time.Now()}
	p, err := NewProvider(Config{FindCLI: func() string { return "/fake/argent" }, Creds: creds, RunCLI: cli.run, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateStopping && s.StopError != ""
	}, "release failing")
	return p, cli, creds, clk, resp.Key, &releaseFails, &mu
}

// A Stopping-only lease no longer blocks a replacement key; sign-out stays refused.
func TestSignInAllowedWhileOnlyStopping(t *testing.T) {
	p, _, creds, _, _, _, _ := stuckProvider(t)
	const other = "ak_argent_other_key_12345678"
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: other}); err != nil {
		t.Fatalf("SignIn with only Stopping = %v", err)
	}
	if got, _ := creds.Get(ProviderID); got.APIKey != other {
		t.Fatal("replacement key was not stored")
	}
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut = %v, want ErrConflict", err)
	}
}

func TestSignInBlockedWhileStartingOrActive(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	creds, _ := cloud.NewCredStore("")
	if err := creds.Set(ProviderID, cloud.Credentials{APIKey: testAPIKey}); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	cli := &fakeCLI{handler: func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if isAcquire(args) {
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return nil, nil, errors.New("cancelled")
		}
		return nil, nil, errors.New("unexpected")
	}}
	p, err := NewProvider(Config{FindCLI: func() string { return "/fake/argent" }, Creds: creds, RunCLI: cli.run})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "ak_argent_other_key_12345678"}); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignIn while Starting = %v, want ErrConflict", err)
	}
	close(gate)
	p.StopAll(context.Background())
}

func TestReleaseRetryBacksOff(t *testing.T) {
	p, cli, _, clk, key, releaseFails, mu := stuckProvider(t)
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
	mu.Lock()
	*releaseFails = false
	mu.Unlock()
	clk.Advance(maxBackoff)
	p.tick(context.Background())
	waitUntil(t, 3*time.Second, func() bool { s, ok := sessionByKey(p, key); return !ok || s.State != cloud.StateStopping }, "released")
}

func TestAbandonStuckRelease(t *testing.T) {
	p, cli, _, _, key, _, _ := stuckProvider(t)
	if _, _, err := p.Abandon(context.Background(), "nope"); !errors.Is(err, cloud.ErrNotFound) {
		t.Fatalf("Abandon unknown = %v, want ErrNotFound", err)
	}
	before := countReleases(cli)
	sessions, warning, err := p.Abandon(context.Background(), key)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if got := countReleases(cli) - before; got != 1 {
		t.Fatalf("Abandon made %d release attempts, want 1", got)
	}
	if _, ok := sessionByKey(p, key); ok || len(sessions) != 0 {
		t.Fatalf("record kept: %+v", sessions)
	}
	if !strings.Contains(warning, "billed") || !strings.Contains(warning, "lease-stuck") {
		t.Fatalf("warning = %q", warning)
	}
	// Nothing left to abandon.
	if _, _, err := p.Abandon(context.Background(), key); !errors.Is(err, cloud.ErrNotFound) {
		t.Fatalf("second Abandon = %v, want ErrNotFound", err)
	}
}

func TestAbandonRefusesNonStopping(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-ok","udid":"` + testUDID + `"}`), nil, nil
		case isRelease(args):
			return []byte(`{}`), nil, nil
		}
		return []byte(`{}`), nil, nil
	}}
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
