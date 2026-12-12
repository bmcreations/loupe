package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// Manager-level coverage: the same driver behind cloud.ADBTunnelManager, which
// owns admission, the state file, failed-start cleanup and reconnect.

// gatedCLI holds every `connect` process before it prints anything, so a test
// can observe the manager while a device is still starting.
type gatedCLI struct {
	*fakeCLI
	gate    chan struct{}
	entered chan struct{}
}

func newGatedCLI(cli *fakeCLI) *gatedCLI {
	return &gatedCLI{fakeCLI: cli, gate: make(chan struct{}), entered: make(chan struct{}, 8)}
}

func (g *gatedCLI) Start(ctx context.Context, bin string, args []string, env []string) (Process, error) {
	if slices.Contains(args, "connect") {
		g.entered <- struct{}{}
		select {
		case <-g.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.fakeCLI.Start(ctx, bin, args, env)
}

func managerWith(t *testing.T, runner CLIRunner, state string, mut func(*Config)) *cloud.ADBTunnelManager {
	t.Helper()
	cfg := driverConfig(newFakeCLI(t), state)
	cfg.Runner = runner
	cfg.Presence = func(string) string { return "device" }
	if mut != nil {
		mut(&cfg)
	}
	mgr, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return mgr
}

func addDevices(cli *fakeCLI, ds ...fakeDevice) {
	cli.mu.Lock()
	cli.devices = append(cli.devices, ds...)
	cli.mu.Unlock()
}

func connectCalls(cli *fakeCLI) int { return len(cli.callsFor("connect")) }

// The cap counts starting, active and stopping rows; a refused Start reserves
// nothing and does not reach the CLI.
func TestManagerRefusesStartPastTheSessionCap(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "2")
	cli := newFakeCLI(t)
	addDevices(cli, fakeDevice{"R5CT99999", "Samsung Galaxy S24", "14.0"})
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), nil)

	var keys []string
	for _, req := range []cloud.StartRequest{
		s23Request(),
		{Platform: "android", Model: "Google Pixel 8", OSVersion: "14.0"},
	} {
		resp, err := mgr.Start(context.Background(), req)
		if err != nil {
			t.Fatalf("Start %s: %v", req.Model, err)
		}
		keys = append(keys, resp.Key)
		waitFor(t, req.Model+" active", func() bool {
			for _, s := range activeSessions(mgr) {
				if s.Key == resp.Key {
					return s.State == cloud.StateActive
				}
			}
			return false
		})
	}
	before := connectCalls(cli)

	_, err := mgr.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "Samsung Galaxy S24", OSVersion: "14.0"})
	if !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("third Start = %v, want ErrBusy", err)
	}
	if got := connectCalls(cli); got != before {
		t.Fatalf("a refused Start reached the CLI: %d connects, want %d", got, before)
	}
	if n := len(activeSessions(mgr)); n != 2 {
		t.Fatalf("sessions = %d, want 2", n)
	}

	// Stopping one frees a slot.
	if _, err := mgr.Stop(context.Background(), keys[0]); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := mgr.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "Samsung Galaxy S24", OSVersion: "14.0"}); err != nil {
		t.Fatalf("Start after a stop: %v", err)
	}
	waitFor(t, "two active", func() bool {
		ss := activeSessions(mgr)
		n := 0
		for _, s := range ss {
			if s.State == cloud.StateActive {
				n++
			}
		}
		return n == 2
	})
	mgr.StopAll(context.Background())
}

// One device starts at a time: a second Start while the first is still
// connecting is refused, not queued, and the first one is unaffected.
func TestManagerRefusesSecondStartWhileOneIsStarting(t *testing.T) {
	g := newGatedCLI(newFakeCLI(t))
	mgr := managerWith(t, g, filepath.Join(t.TempDir(), "bs-state.json"), nil)

	if _, err := mgr.Start(context.Background(), s23Request()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("connect never began")
	}
	_, err := mgr.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "Google Pixel 8", OSVersion: "14.0"})
	if !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("Start during a start = %v, want ErrBusy", err)
	}

	close(g.gate)
	waitFor(t, "first session active", func() bool {
		ss := activeSessions(mgr)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})
	if n := len(g.callsFor("connect")); n != 1 {
		t.Fatalf("connects = %d, want 1: the refused Start must not connect", n)
	}
	mgr.StopAll(context.Background())
	waitFor(t, "drained", drained(mgr))
}

// A request the driver rejects up front never becomes a row and never starts
// an orchestrator.
func TestManagerStartRefusesBadRequestBeforeReserving(t *testing.T) {
	cli := newFakeCLI(t)
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), nil)

	for _, req := range []cloud.StartRequest{
		{Platform: "android", Model: "Pixel 8,Pixel 7"},
		{Platform: "ios", Model: "iPhone 15"},
		{Platform: "android", Model: ""},
	} {
		if _, err := mgr.Start(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("Start(%+v) = %v, want ErrBadRequest", req, err)
		}
	}
	if n := len(mgr.Decorations()) + len(activeSessions(mgr)); n != 0 {
		t.Fatalf("a refused Start left %d rows", n)
	}
	if n := len(cli.callsFor("start")) + connectCalls(cli); n != 0 {
		t.Fatalf("a refused Start reached the CLI: %v", sigs(cli.allCalls()))
	}
}

func TestManagerStartWithoutCredentialsIsRefused(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	cs, _ := newTestCredStore(t)
	mgr := managerWith(t, cli, state, func(c *Config) {
		c.Creds = cs
		c.Getenv = emptyEnv
	})
	if _, err := mgr.Start(context.Background(), s23Request()); err == nil {
		t.Fatal("Start succeeded without credentials")
	}
	if n := len(cli.callsFor("start")) + connectCalls(cli); n != 0 {
		t.Fatalf("Start without credentials reached the CLI: %v", sigs(cli.allCalls()))
	}
}

// connect prints a session and then fails: the manager has the row recorded
// before the failure, so it releases that session on its own, by device, and
// the row ends up failed with the reason.
func TestManagerReleasesSessionOfFailedStart(t *testing.T) {
	cli := newFakeCLI(t)
	cli.failAfterSession = true
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), nil)

	resp, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "row failed", func() bool {
		for _, s := range activeSessions(mgr) {
			if s.Key == resp.Key {
				return s.State == cloud.StateFailed
			}
		}
		return false
	})
	waitFor(t, "session released", func() bool { return len(cli.stoppedDevices()) == 1 })

	if got, want := cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
	for _, s := range activeSessions(mgr) {
		if s.Key == resp.Key && s.Error == "" {
			t.Fatalf("failed row has no error: %+v", s)
		}
	}
	waitFor(t, "orchestrator stopped", func() bool { return !cli.isOrchOn() })
	if got := cli.sessionsSnapshot(); len(got) != 0 {
		t.Fatalf("sessions left on the fake: %v", got)
	}
}

// A start that fails before any session exists releases nothing: a device
// stop there could end somebody else's session on a shared device.
func TestManagerFailedStartWithoutSessionStopsNothing(t *testing.T) {
	cli := newFakeCLI(t)
	cli.failBeforeBanner = "Error: device is busy"
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), nil)

	resp, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "row failed", func() bool {
		for _, s := range activeSessions(mgr) {
			if s.Key == resp.Key {
				return s.State == cloud.StateFailed
			}
		}
		return false
	})
	waitFor(t, "orchestrator stopped", func() bool { return !cli.isOrchOn() })
	if n := deviceStops(cli); n != 0 {
		t.Fatalf("a device stop ran for a start with no session: %v", sigs(cli.stopCalls()))
	}
}

// The access key reaches neither the session rows the API serves nor the
// trace, even when the CLI repeats it in the failure text.
func TestManagerFailedStartRedactsSecretsInSessionsAndTrace(t *testing.T) {
	cli := newFakeCLI(t)
	cli.failBeforeBanner = "Error: 401 Unauthorized: bad key " + testSecret
	var mu sync.Mutex
	var events []map[string]any
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), func(c *Config) {
		c.Trace = func(ev map[string]any) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	})

	resp, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "row failed", func() bool {
		for _, s := range activeSessions(mgr) {
			if s.Key == resp.Key {
				return s.State == cloud.StateFailed
			}
		}
		return false
	})
	raw, _ := json.Marshal(activeSessions(mgr))
	assertNoSecretLeak(t, "sessions JSON", string(raw), testSecret, testUser)
	mu.Lock()
	traced, _ := json.Marshal(events)
	n := len(events)
	mu.Unlock()
	if n == 0 {
		t.Fatal("no trace events")
	}
	assertNoSecretLeak(t, "trace", string(traced), testSecret, testUser)
}

// The manager's own state file carries ids and selectors, never credentials.
func TestManagerStateFileHoldsNoCredentials(t *testing.T) {
	cli := newFakeCLI(t)
	state := filepath.Join(t.TempDir(), "bs-state.json")
	mgr := managerWith(t, cli, state, nil)
	if _, err := mgr.Start(context.Background(), s23Request()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool {
		ss := activeSessions(mgr)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})
	b, err := os.ReadFile(state)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	raw := string(b)
	if !strings.Contains(raw, "sess-1") {
		t.Fatalf("state file does not record the session: %s", raw)
	}
	assertNoSecretLeak(t, "state file", raw, testSecret, testUser)
	mgr.StopAll(context.Background())
}

// Presence reports the tunnel gone, the watch loop reconnects, and the device
// hands out a new session. The replacement takes the row; the old session is
// not stopped separately (it is the device's, now ended by the new connect),
// and a later Stop ends the replacement once, by device.
func TestManagerReconnectReplacesSessionAndStopsItOnce(t *testing.T) {
	cli := newFakeCLI(t)
	var offline atomic.Bool
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), func(c *Config) {
		c.Presence = func(string) string {
			if offline.Load() {
				return "offline"
			}
			return "device"
		}
		// The watch loop only reconnects a row that has been active a full
		// interval, so run the manager's clock ahead of the real one.
		c.Now = func() time.Time { return time.Now().Add(time.Hour) }
	})

	resp, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool {
		ss := activeSessions(mgr)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); mgr.Watch(ctx) }()
	defer func() { cancel(); <-done }()

	cli.mu.Lock()
	cli.expireOnReconnect = true
	cli.mu.Unlock()
	offline.Store(true)

	// The watch loop ticks every five seconds, longer than waitFor allows.
	deadline := time.Now().Add(20 * time.Second)
	for {
		ss := activeSessions(mgr)
		if len(ss) == 1 && ss[0].SessionID == "sess-2" && ss[0].State == cloud.StateActive {
			offline.Store(false)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no replacement session after 20s: %+v", ss)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := activeSessions(mgr); len(got) != 1 || got[0].Key != resp.Key {
		t.Fatalf("sessions = %+v, want the original row carrying the replacement", got)
	}
	if got := cli.stoppedDevices(); len(got) != 0 {
		t.Fatalf("reconnect stopped %v, want nothing: the new connect already replaced the session", got)
	}

	if _, err := mgr.Stop(context.Background(), resp.Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitFor(t, "drained", drained(mgr))
	if got, want := cli.stoppedDevices(), []string{s23ID + "/sess-2"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
	if n := deviceStops(cli); n != 1 {
		t.Fatalf("device stops = %d (%v), want 1", n, sigs(cli.stopCalls()))
	}
}

// A reconnect whose connect prints the replacement session and then fails:
// the manager releases that replacement itself, so the device ends with no
// session and was stopped once, by device, and the original row is not
// stopped a second time on top of it.
func TestManagerFailedReconnectReleasesTheReplacementOnce(t *testing.T) {
	cli := newFakeCLI(t)
	var offline atomic.Bool
	mgr := managerWith(t, cli, filepath.Join(t.TempDir(), "bs-state.json"), func(c *Config) {
		c.Presence = func(string) string {
			if offline.Load() {
				return "offline"
			}
			return "device"
		}
		c.Now = func() time.Time { return time.Now().Add(time.Hour) }
	})

	_, err := mgr.Start(context.Background(), s23Request())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool {
		ss := activeSessions(mgr)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); mgr.Watch(ctx) }()
	defer func() { cancel(); <-done }()

	cli.mu.Lock()
	cli.expireOnReconnect = true
	cli.failAfterSession = true
	cli.mu.Unlock()
	offline.Store(true)

	deadline := time.Now().Add(20 * time.Second)
	for len(cli.stoppedDevices()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the failed reconnect's replacement was never released: %v", sigs(cli.allCalls()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	offline.Store(false)
	cancel()
	<-done

	mgr.StopAll(context.Background())
	waitFor(t, "drained", drained(mgr))

	if got := cli.sessionsSnapshot(); len(got) != 0 {
		t.Fatalf("sessions left on the fake: %v", got)
	}
	if got, want := cli.stoppedDevices(), []string{s23ID + "/sess-2"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v: one effective stop, of the replacement", got, want)
	}
	if calls := sigs(cli.stopCalls()); len(calls) == 0 || calls[0] == "stop" {
		t.Fatalf("stop calls = %v, want a device stop before any plain stop", calls)
	}
}
