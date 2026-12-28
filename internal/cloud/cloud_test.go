package cloud

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCredStorePersistsMode0600AndEnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud-credentials.json")

	cs, err := NewCredStore(path)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	if err := cs.Set("browserstack", Credentials{Username: "u1", AccessKey: "k1"}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 0600", got)
	}

	// Reload from disk.
	cs2, err := NewCredStore(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, src := cs2.Resolve("browserstack", func() Credentials { return Credentials{} })
	if src != "stored" || got.Username != "u1" || got.AccessKey != "k1" {
		t.Fatalf("Resolve(stored) = (%+v, %q)", got, src)
	}

	// Env takes precedence over stored.
	got, src = cs2.Resolve("browserstack", func() Credentials {
		return Credentials{Username: "env-u", AccessKey: "env-k"}
	})
	if src != "env" || got.Username != "env-u" {
		t.Fatalf("Resolve(env) = (%+v, %q)", got, src)
	}

	if err := cs2.Delete("browserstack"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := cs2.Get("browserstack"); ok {
		t.Fatalf("expected credentials deleted")
	}
}

type fakeTunnelDriver struct {
	mu           sync.Mutex
	reserveGate  chan struct{}
	reserveErr   error
	connectErr   error
	releaseErr   error
	connectCalls int
	releaseCalls int
	released     []string
	serialPrefix string
	needsRelay   bool
}

func (f *fakeTunnelDriver) Meta() ProviderMeta {
	return ProviderMeta{
		ID:             "fakeadb",
		Label:          "Fake ADB Cloud",
		Kind:           KindADBTunnel,
		Platforms:      []string{"android"},
		AuthModes:      []AuthMode{AuthAPIKey},
		SupportsExtend: true,
	}
}

func (f *fakeTunnelDriver) Account(context.Context) AccountStatus {
	return AccountStatus{CLIInstalled: true, SignedIn: true}
}

func (f *fakeTunnelDriver) Catalog(context.Context, string) (Catalog, error) {
	return Catalog{Models: []CatalogModel{{Model: "Pixel 9", Platform: "android", OSVersion: "15", Available: true}}}, nil
}

func (f *fakeTunnelDriver) Preflight(context.Context, StartRequest) error { return nil }

func (f *fakeTunnelDriver) Reserve(ctx context.Context, req StartRequest) (TunnelReservation, error) {
	if f.reserveGate != nil {
		select {
		case <-f.reserveGate:
		case <-ctx.Done():
			return TunnelReservation{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reserveErr != nil {
		return TunnelReservation{}, f.reserveErr
	}
	return TunnelReservation{
		SessionID: "sess-123",
		Model:     req.Model,
		OSVersion: req.OSVersion,
		Scope:     req.Scope,
		ExpiresAt: time.Now().Add(30 * time.Minute),
	}, nil
}

func (f *fakeTunnelDriver) Connect(_ context.Context, _ TunnelReservation) (TunnelHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectCalls++
	if f.connectErr != nil {
		return TunnelHandle{}, f.connectErr
	}
	p := f.serialPrefix
	if p == "" {
		p = "localhost:55"
	}
	return TunnelHandle{Serial: p + string(rune('0'+f.connectCalls))}, nil
}

func (f *fakeTunnelDriver) Release(_ context.Context, res TunnelReservation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	if f.releaseErr != nil {
		return f.releaseErr
	}
	f.released = append(f.released, res.SessionID)
	return nil
}

func (f *fakeTunnelDriver) Extend(_ context.Context, res TunnelReservation, minutes int) (time.Time, error) {
	return res.ExpiresAt.Add(time.Duration(minutes) * time.Minute), nil
}

func (f *fakeTunnelDriver) NeedsReverseRelay() bool { return f.needsRelay }

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestADBTunnelManagerLifecycleDecorateReconnectAndStop(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	drv := &fakeTunnelDriver{reserveGate: make(chan struct{}), needsRelay: true}

	var presentState atomic.Value
	presentState.Store("device")
	var ended []string
	var endMu sync.Mutex

	mgr, err := NewADBTunnelManager(ADBTunnelConfig{
		Driver:    drv,
		StatePath: statePath,
		Presence:  func(string) string { return presentState.Load().(string) },
		EndTarget: func(id, reason string) {
			endMu.Lock()
			ended = append(ended, id+":"+reason)
			endMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewADBTunnelManager: %v", err)
	}

	resp, err := mgr.Start(context.Background(), StartRequest{Model: "Pixel 9", OSVersion: "15", Scope: "proj-1"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Second concurrent start is refused with ErrBusy.
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "Pixel 9"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent Start err = %v, want ErrBusy", err)
	}

	// While starting, Decorations emits a placeholder row.
	decs := mgr.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil || decs[0].Placeholder.State != StateStarting {
		t.Fatalf("starting decorations = %+v", decs)
	}

	// Unblock Reserve -> transitions to active.
	close(drv.reserveGate)
	waitFor(t, "active session", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == StateActive
	})

	decs = mgr.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "localhost:551" || !decs[0].Info.CanExtend {
		t.Fatalf("active decorations = %+v", decs)
	}
	if !mgr.NeedsReverseRelay("localhost:551") || mgr.NeedsReverseRelay("other") {
		t.Fatalf("NeedsReverseRelay mismatch")
	}

	// Extend works.
	if _, err := mgr.Extend(context.Background(), ExtendRequest{Key: resp.Key, Minutes: 15}); err != nil {
		t.Fatalf("Extend: %v", err)
	}

	// Simulate tunnel drop -> tick reconnects to new serial localhost:552.
	mgr.mu.Lock()
	mgr.items[0].ActiveAt = time.Now().Add(-time.Minute)
	mgr.mu.Unlock()
	presentState.Store("missing")
	mgr.tick(context.Background())
	waitFor(t, "reconnect", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].Target == "localhost:552"
	})

	// Stop releases upstream and forgets row.
	ss, err := mgr.Stop(context.Background(), resp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(ss) != 0 {
		t.Fatalf("after Stop sessions = %+v, want empty", ss)
	}
	drv.mu.Lock()
	if drv.releaseCalls != 1 || len(drv.released) != 1 || drv.released[0] != "sess-123" {
		t.Fatalf("released = %+v (calls=%d)", drv.released, drv.releaseCalls)
	}
	drv.mu.Unlock()
}

func TestADBTunnelManagerReapsOrphansOnRestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := SaveJSON(statePath, []*tunnelItem{{
		Key:   "old1",
		State: StateActive,
		Res:   TunnelReservation{SessionID: "orphan-99"},
	}}); err != nil {
		t.Fatalf("SaveJSON: %v", err)
	}
	drv := &fakeTunnelDriver{}
	_, err := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: statePath})
	if err != nil {
		t.Fatalf("NewADBTunnelManager: %v", err)
	}
	waitFor(t, "orphan released", func() bool {
		drv.mu.Lock()
		defer drv.mu.Unlock()
		return len(drv.released) == 1 && drv.released[0] == "orphan-99"
	})
}

func TestRegistryListsSortedAndStopsAllConcurrently(t *testing.T) {
	reg := NewRegistry()
	d1 := &fakeTunnelDriver{}
	m1, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: d1})
	reg.Register(m1)

	list := reg.List()
	if len(list) != 1 || list[0].ID != "fakeadb" {
		t.Fatalf("List = %+v", list)
	}
	if _, ok := reg.Get("fakeadb"); !ok {
		t.Fatalf("Get failed")
	}
	reg.StopAll(context.Background())
}
