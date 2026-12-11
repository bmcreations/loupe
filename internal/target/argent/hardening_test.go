package argent

import (
	"context"
	"encoding/base64"
	"errors"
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

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func isAcquire(args []string) bool {
	return len(args) >= 2 && args[0] == "cloud" && args[1] == "acquire"
}

func isBootstatus(args []string) bool {
	return len(args) >= 3 && args[1] == "simctl" && args[2] == "bootstatus"
}

func isRelease(args []string) bool {
	return len(args) == 3 && args[0] == "cloud" && args[1] == "release"
}

func newHardeningProvider(t *testing.T, statePath string, cli *fakeCLI) *Provider {
	t.Helper()
	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/fake/argent" },
		StatePath: statePath,
		RunCLI:    cli.run,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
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
	t.Setenv(EnvAPIKey, testAPIKey)
	var mu sync.Mutex
	released := map[string]bool{}
	acquireCancelled := make(chan struct{})
	cli := &fakeCLI{handler: func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args) && argValue(args, "--model") == "Active":
			return []byte(`{"lease_id":"lease-active","model":"Active"}`), nil, nil
		case isAcquire(args) && argValue(args, "--model") == "Booting":
			return []byte(`{"lease_id":"lease-booting","udid":"` + testUDID + `"}`), nil, nil
		case isAcquire(args):
			// Acquire that never answers until cancelled.
			<-ctx.Done()
			close(acquireCancelled)
			return nil, nil, ctx.Err()
		case isBootstatus(args):
			<-ctx.Done()
			return nil, nil, ctx.Err()
		case isRelease(args):
			mu.Lock()
			released[args[2]] = true
			mu.Unlock()
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	}}
	p := newHardeningProvider(t, filepath.Join(t.TempDir(), "state.json"), cli)
	ctx := context.Background()
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "Active"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		ss, _ := p.Sessions(ctx, false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	}, "active lease")
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "Booting"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "Hanging"}); err != nil {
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
	t.Setenv(EnvAPIKey, testAPIKey)
	var released atomic.Bool
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-bad-udid","udid":"not-a-udid; rm -rf /"}`), nil, nil
		case slices.Equal(args, []string{"cloud", "release", "lease-bad-udid"}):
			released.Store(true)
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	}}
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
	t.Setenv(EnvAPIKey, testAPIKey)
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	var released atomic.Bool
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			if err := os.Chmod(dir, 0o500); err != nil {
				return nil, nil, err
			}
			return []byte(`{"lease_id":"lease-unsaved","udid":"` + testUDID + `"}`), nil, nil
		case isRelease(args):
			released.Store(args[2] == "lease-unsaved")
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	}}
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
	for _, c := range cli.snapshot() {
		if isBootstatus(c.Args) {
			t.Fatal("start went on to boot a lease it could not record")
		}
	}
}

func TestUnreadableStateRefusesNewLeases(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(statePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := &fakeCLI{}
	p, err := NewProvider(Config{FindCLI: func() string { return "/fake/argent" }, StatePath: statePath, RunCLI: cli.run})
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
	t.Setenv(EnvAPIKey, testAPIKey)
	t.Setenv(cloud.EnvMaxSessions, "1")
	block := make(chan struct{})
	cli := &fakeCLI{handler: func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if isAcquire(args) && argValue(args, "--model") == "Hold" {
			select {
			case <-block:
			case <-ctx.Done():
			}
		}
		return nil, []byte("no capacity"), errors.New("exit status 1")
	}}
	p := newHardeningProvider(t, "", cli)
	ctx := context.Background()
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "Hold"}); err != nil {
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
	msg := cliError("cloud acquire", []byte(stderr), errors.New("exit status 1"), testAPIKey).Error()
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
	out, _, err := defaultRunCLI(context.Background(), bin, []string{EnvAPIKey + "=" + testAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	env := string(out)
	if strings.Contains(env, "should-not-leak") {
		t.Fatalf("child env carries unrelated secrets:\n%s", env)
	}
	if !strings.Contains(env, EnvAPIKey+"="+testAPIKey) || !strings.Contains(env, "PATH=") {
		t.Fatalf("child env missing the Argent key or PATH:\n%s", env)
	}
}

func TestViewerDialRefusesUnapprovedOrigins(t *testing.T) {
	for _, u := range []string{
		"ws://stream.argent.dev/s",           // no TLS
		"wss://stream.argent.dev.evil.com/s", // look-alike host
		"wss://evil.example/s",
		"ws://127.0.0.1:1/s", // loopback only in tests that opt in
	} {
		_, err := DialWebSocketStream(context.Background(), StreamConfig{StreamURL: u, APIKey: testAPIKey})
		if !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("%s: err = %v, want ErrBadRequest before dialing", u, err)
		}
	}
}

func TestViewerDialRefusesCrossHostRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		http.Error(w, "nope", http.StatusTeapot)
	}))
	defer other.Close()
	// Same port space, different host name: 127.0.0.1 redirects to localhost.
	redirect := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirect+"/s", http.StatusFound)
	}))
	defer first.Close()

	saved := viewerOrigins
	viewerOrigins = cloud.OriginPolicy{Suffixes: saved.Suffixes, AllowLoopback: true}
	t.Cleanup(func() { viewerOrigins = saved })

	wsURL := "ws" + strings.TrimPrefix(first.URL, "http") + "/s"
	_, err := DialWebSocketStream(context.Background(), StreamConfig{StreamURL: wsURL, APIKey: testAPIKey})
	if err == nil {
		t.Fatal("dial followed a cross-host redirect")
	}
	if leaked.Load() {
		t.Fatal("API key reached the redirect target")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error leaks the key: %v", err)
	}
}
