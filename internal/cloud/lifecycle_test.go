package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// reconnectDriver adds ADBTunnelReconnector to a scriptDriver.
type reconnectDriver struct {
	*scriptDriver
	reconnectFn func(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error)
}

func (d *reconnectDriver) Reconnect(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error) {
	return d.reconnectFn(ctx, old)
}

// gatedAuthDriver blocks SignIn and SignOut until gate closes.
type gatedAuthDriver struct {
	*scriptDriver
	entered chan struct{}
	gate    chan struct{}
}

func (d *gatedAuthDriver) SignIn(ctx context.Context, req SignInRequest) (int, AccountStatus, error) {
	d.entered <- struct{}{}
	<-d.gate
	return d.scriptDriver.SignIn(ctx, req)
}

func (d *gatedAuthDriver) SignOut(ctx context.Context) (AccountStatus, error) {
	d.entered <- struct{}{}
	<-d.gate
	return d.scriptDriver.SignOut(ctx)
}

// preflightDriver records Preflight calls on a scriptDriver.
type preflightDriver struct {
	*scriptDriver
	err   error
	calls int
}

func (d *preflightDriver) Preflight(ctx context.Context, _ StartRequest) error {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return d.err
}

func makeStale(mgr *ADBTunnelManager) {
	mgr.mu.Lock()
	for _, it := range mgr.items {
		it.ActiveAt = time.Now().Add(-time.Minute)
	}
	mgr.mu.Unlock()
}

// Finding a: a start must not reserve with credentials that are being
// replaced, and two credential changes must not run at once.
func TestAccountChangeBlocksStartUntilDone(t *testing.T) {
	for _, op := range []string{"signin", "signout"} {
		t.Run(op, func(t *testing.T) {
			drv := &gatedAuthDriver{scriptDriver: &scriptDriver{}, entered: make(chan struct{}, 1), gate: make(chan struct{})}
			mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
			done := make(chan error, 1)
			go func() {
				var err error
				if op == "signin" {
					_, _, err = mgr.SignIn(context.Background(), SignInRequest{})
				} else {
					_, err = mgr.SignOut(context.Background())
				}
				done <- err
			}()
			<-drv.entered

			_, err := mgr.Start(context.Background(), StartRequest{Model: "A"})
			if !errors.Is(err, ErrBusy) || HTTPStatus(err) != http.StatusConflict {
				t.Fatalf("Start during %s err = %v, want 409 ErrBusy", op, err)
			}
			if len(sessionsOf(mgr)) != 0 {
				t.Fatalf("start row created during %s: %+v", op, sessionsOf(mgr))
			}
			if _, _, err := mgr.SignIn(context.Background(), SignInRequest{}); !errors.Is(err, ErrConflict) {
				t.Fatalf("concurrent SignIn err = %v, want ErrConflict", err)
			}
			if _, err := mgr.SignOut(context.Background()); !errors.Is(err, ErrConflict) {
				t.Fatalf("concurrent SignOut err = %v, want ErrConflict", err)
			}

			close(drv.gate)
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
				t.Fatalf("Start after %s: %v", op, err)
			}
			waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
			mgr.StopAll(context.Background())
		})
	}
}

// Finding a: a sign-in that begins while Preflight runs is caught by the
// re-check in the same lock hold as the row append.
func TestStartRechecksAccountAfterPreflight(t *testing.T) {
	base := &scriptDriver{}
	auth := &gatedAuthDriver{scriptDriver: base, entered: make(chan struct{}, 1), gate: make(chan struct{})}
	var mgr *ADBTunnelManager
	pf := &hookPreflightDriver{gatedAuthDriver: auth}
	pf.hook = func() {
		go func() { _, _, _ = mgr.SignIn(context.Background(), SignInRequest{}) }()
		<-auth.entered
	}
	mgr, _ = NewADBTunnelManager(ADBTunnelConfig{Driver: pf})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("Start err = %v, want ErrBusy", err)
	}
	close(auth.gate)
}

type hookPreflightDriver struct {
	*gatedAuthDriver
	hook func()
}

func (d *hookPreflightDriver) Preflight(context.Context, StartRequest) error {
	d.hook()
	return nil
}

// Finding d: the old session is released when a reconnect replaces it; see
// TestReconnectReplacementReleasesOldSession. Here: Stop cancels a
// reconnect, and the replacement it had recorded is released, not leaked.
func TestStopCancelsReconnectAndReleasesRecordedReplacement(t *testing.T) {
	drv := &reconnectDriver{scriptDriver: &scriptDriver{}}
	recorded := make(chan struct{})
	exited := make(chan struct{})
	drv.reconnectFn = func(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error) {
		defer close(exited)
		repl := old
		repl.SessionID = "sess-late"
		if err := RecordReservation(ctx, repl); err != nil {
			return TunnelHandle{}, &repl, err
		}
		close(recorded)
		<-ctx.Done() // polling the replacement ready until cancelled
		return TunnelHandle{}, &repl, ctx.Err()
	}
	statePath := filepath.Join(t.TempDir(), "s.json")
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: statePath, Presence: func(string) string { return "missing" }})
	resp, err := mgr.Start(context.Background(), StartRequest{Model: "A"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	makeStale(mgr)
	mgr.tick(context.Background())
	<-recorded
	if b, _ := os.ReadFile(statePath); !strings.Contains(string(b), "sess-late") {
		t.Fatalf("recorded replacement not persisted: %s", b)
	}

	if _, err := mgr.Stop(context.Background(), resp.Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not cancel the reconnect")
	}
	waitFor(t, "both released", func() bool {
		got := strings.Join(drv.releasedIDs(), ",")
		return strings.Contains(got, "sess-123") && strings.Contains(got, "sess-late") && len(sessionsOf(mgr)) == 0
	})
}

// Finding d: StopAll cancels a reconnect, waits for it, and releases a
// replacement it returns late, after shutdown began.
func TestStopAllWaitsForReconnectAndReleasesLateReplacement(t *testing.T) {
	drv := &reconnectDriver{scriptDriver: &scriptDriver{}}
	started := make(chan struct{})
	drv.reconnectFn = func(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error) {
		close(started)
		<-ctx.Done()
		// A driver that finished creating the session anyway and reports it.
		time.Sleep(100 * time.Millisecond)
		repl := old
		repl.SessionID = "sess-late"
		return TunnelHandle{Serial: "localhost:5559"}, &repl, nil
	}
	var ended []string
	var endMu sync.Mutex
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{
		Driver:   drv,
		Presence: func(string) string { return "missing" },
		EndTarget: func(id, _ string) {
			endMu.Lock()
			ended = append(ended, id)
			endMu.Unlock()
		},
	})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	makeStale(mgr)
	mgr.tick(context.Background())
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mgr.StopAll(ctx)
	got := strings.Join(drv.releasedIDs(), ",")
	if !strings.Contains(got, "sess-123") || !strings.Contains(got, "sess-late") {
		t.Fatalf("released = %q, want the original and the late replacement", got)
	}
	endMu.Lock()
	defer endMu.Unlock()
	for _, id := range ended {
		if id == "localhost:5559" {
			t.Fatalf("late reconnect registered/ended its serial: %v", ended)
		}
	}
}

// Finding d: a reconnect that fails after recording a replacement releases
// it and keeps the original live.
func TestFailedReconnectReleasesRecordedReplacement(t *testing.T) {
	drv := &reconnectDriver{scriptDriver: &scriptDriver{}}
	drv.reconnectFn = func(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error) {
		repl := old
		repl.SessionID = "sess-dud"
		if err := RecordReservation(ctx, repl); err != nil {
			return TunnelHandle{}, &repl, err
		}
		return TunnelHandle{}, nil, errors.New("device never came up")
	}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, Presence: func(string) string { return "missing" }})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	makeStale(mgr)
	mgr.tick(context.Background())
	waitFor(t, "dud released", func() bool {
		s := sessionsOf(mgr)
		ids := drv.releasedIDs()
		return len(ids) == 1 && ids[0] == "sess-dud" && len(s) == 1 && s[0].SessionID == "sess-123" && s[0].State == StateActive
	})
	mgr.StopAll(context.Background())
}

// Finding e: a failed release detaches the local target once; retries do
// not end whatever device adb later puts on the same port.
func TestReleaseRetryDoesNotEndReusedTarget(t *testing.T) {
	drv := &scriptDriver{}
	drv.setReleaseErr(errors.New("provider down"))
	clk := newTestClock()
	var mu sync.Mutex
	ends := map[string]int{}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{
		Driver: drv,
		Now:    clk.Now,
		EndTarget: func(id, _ string) {
			mu.Lock()
			ends[id]++
			mu.Unlock()
		},
	})
	resp, err := mgr.Start(context.Background(), StartRequest{Model: "A"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	target := sessionsOf(mgr)[0].Target
	if _, err := mgr.Stop(context.Background(), resp.Key); err == nil {
		t.Fatal("Stop should report the release failure")
	}
	if s := sessionsOf(mgr); len(s) != 1 || s[0].Target != "" {
		t.Fatalf("stopping row still holds a target: %+v", s)
	}
	for i := 0; i < 3; i++ {
		clk.Advance(tunnelMaxBackoff + time.Second)
		before := drv.releaseCount()
		mgr.tick(context.Background())
		waitFor(t, "retry", func() bool { return drv.releaseCount() > before })
		waitFor(t, "retry settled", func() bool {
			mgr.mu.Lock()
			defer mgr.mu.Unlock()
			return !mgr.stopping[resp.Key]
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if ends[target] != 1 {
		t.Fatalf("endTarget(%s) calls = %d, want exactly 1 (ends=%v)", target, ends[target], ends)
	}
}

// Finding e: orphans reaped at startup carry the previous process's serial;
// releasing them must not end a device now on that port. A persisted
// pending replacement is reaped as well.
func TestOrphanReapIgnoresPersistedTargetAndReleasesPending(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "s.json")
	if err := SaveJSON(statePath, []*tunnelItem{{
		Key:     "k1",
		Res:     TunnelReservation{SessionID: "sess-old"},
		Target:  "localhost:5555",
		State:   StateActive,
		Pending: &TunnelReservation{SessionID: "sess-pending"},
	}}); err != nil {
		t.Fatal(err)
	}
	drv := &scriptDriver{}
	var mu sync.Mutex
	var ended []string
	_, err := NewADBTunnelManager(ADBTunnelConfig{
		Driver:    drv,
		StatePath: statePath,
		EndTarget: func(id, _ string) { mu.Lock(); ended = append(ended, id); mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "orphans released", func() bool {
		got := strings.Join(drv.releasedIDs(), ",")
		return strings.Contains(got, "sess-old") && strings.Contains(got, "sess-pending")
	})
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 0 {
		t.Fatalf("orphan reap ended targets %v", ended)
	}
}

func TestStartAlwaysCallsPreflight(t *testing.T) {
	drv := &preflightDriver{scriptDriver: &scriptDriver{}}
	mgr, err := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
	if err != nil {
		t.Fatalf("NewADBTunnelManager: %v", err)
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	drv.mu.Lock()
	calls := drv.calls
	drv.mu.Unlock()
	if calls != 1 {
		t.Fatalf("Preflight calls = %d, want 1", calls)
	}
	mgr.StopAll(context.Background())
}

// Finding f: Preflight runs before the 202 and its errors map to 400/503.
func TestPreflightErrorsReturnSynchronously(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"bad input", fmt.Errorf("%w: unknown model", ErrBadRequest), http.StatusBadRequest},
		{"no cli", fmt.Errorf("%w: install it", ErrNotInstalled), http.StatusServiceUnavailable},
		{"unavailable", fmt.Errorf("%w: api down", ErrUnavailable), http.StatusServiceUnavailable},
		{"untyped", errors.New("something odd"), http.StatusServiceUnavailable},
		{"not signed in", ErrNotSignedIn, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drv := &preflightDriver{scriptDriver: &scriptDriver{}, err: tc.err}
			mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
			_, err := mgr.Start(context.Background(), StartRequest{Model: "A"})
			if err == nil || HTTPStatus(err) != tc.code {
				t.Fatalf("Start err = %v (status %d), want %d", err, HTTPStatus(err), tc.code)
			}
			if s := sessionsOf(mgr); len(s) != 0 {
				t.Fatalf("rows after failed preflight: %+v", s)
			}
			if n := drv.releaseCount(); n != 0 {
				t.Fatalf("release calls = %d", n)
			}
		})
	}

	// The request ctx reaches Preflight.
	drv := &preflightDriver{scriptDriver: &scriptDriver{}}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := mgr.Start(ctx, StartRequest{Model: "A"}); err == nil {
		t.Fatal("Start with a cancelled ctx should fail in Preflight")
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatalf("Start after passing preflight: %v", err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	mgr.StopAll(context.Background())
}

// Finding h: an empty or whitespace-only state file is quarantined like any
// other unreadable one, not read as "no sessions".
func TestEmptyStateFileIsQuarantined(t *testing.T) {
	for _, body := range []string{"", "  \n\t"} {
		statePath := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(statePath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		mgr, err := NewADBTunnelManager(ADBTunnelConfig{Driver: &scriptDriver{}, StatePath: statePath})
		if !errors.Is(err, ErrStateUnreadable) || mgr == nil {
			t.Fatalf("body %q: NewADBTunnelManager err = %v, want ErrStateUnreadable", body, err)
		}
		if _, err := os.Stat(statePath + ".corrupt"); err != nil {
			t.Fatalf("body %q: not moved aside: %v", body, err)
		}
		if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); !errors.Is(err, ErrConflict) {
			t.Fatalf("body %q: Start err = %v, want ErrConflict", body, err)
		}
	}
}
