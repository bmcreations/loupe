package argent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

func TestReconcileOwnedLeases(t *testing.T) {
	clearKeyEnv(t)
	ctx := context.Background()
	now := time.Now()
	status := strings.Replace(androidStatus, `["android"]`, `["android","ios"]`, 1)
	list := `{"leases":[]}`
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			return []byte(status), nil, nil
		case isAcquire(args):
			if argValue(args, "--platform") == "android" {
				return []byte(androidLease), nil, nil
			}
			return []byte(`{"lease_id":"lease-i","udid":"` + testUDID + `"}`), nil, nil
		case isBootstatus(args), isKeepalive(args):
			return nil, nil, nil
		case isList(args):
			if list == "error" {
				return nil, nil, errors.New("offline")
			}
			return []byte(list), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	cli.daemon = nil
	var disconnected, unregistered atomic.Int32
	var iosTarget *Target
	p := newTestProvider(t, cli, func(c *Config) {
		c.Now = func() time.Time { return now }
		c.StatePath = filepath.Join(t.TempDir(), "argent.json")
		c.Presence = func(string) string { return "device" }
		c.Register = func(tgt target.Target) { iosTarget = tgt.(*Target) }
		c.DisconnectADB = func(_ context.Context, _, id string) {
			if id != serial {
				t.Errorf("disconnect %s", id)
			}
			disconnected.Add(1)
		}
		c.Unregister = func(id, reason string) {
			if id != "argent:lease-i" || reason != "shutDown" {
				t.Errorf("unregister %s %s", id, reason)
			}
			unregistered.Add(1)
		}
	})
	for _, platform := range []string{"android", "ios"} {
		resp, err := p.Start(ctx, cloud.StartRequest{Platform: platform})
		if err != nil {
			t.Fatal(err)
		}
		p.starting.Wait()
		if s, _ := sessionByKey(p, resp.Key); s.State != cloud.StateActive {
			t.Fatalf("start: %+v", s)
		}
	}
	tick := func(d time.Duration, want int) {
		t.Helper()
		now = now.Add(d)
		p.tick(ctx)
		p.reconciles.Wait()
		if ss, _ := p.Sessions(ctx, false); len(ss) != want {
			t.Fatalf("list %q, want %d sessions, got %+v", list, want, ss)
		}
	}
	tick(reconcileGrace-time.Second, 2)
	if cli.count(isList) != 0 {
		t.Fatal("listed during grace period")
	}
	waitUntil(t, time.Second, func() bool { return cli.count(isKeepalive) > 0 }, "daemon keepalive")
	for _, bad := range []string{"error", "bad JSON", "null", "{}", `{"leases":null}`, `{"leases":[{}]}`, `{"leases":[{"lease_id":"lease-i"},null]}`} {
		list = bad
		tick(reconcileInterval, 2)
	}
	list = `{"leases":[{"lease_id":"lease-i"},{"lease_id":"lease-a","held_here":false}]}`
	tick(reconcileInterval, 2)
	list = `{"leases":[]}`
	tick(reconcileInterval-time.Second, 2)
	original := status
	status = strings.Replace(status, "tenant-a", "tenant-b", 1)
	tick(reconcileInterval, 2)
	status = strings.Replace(original, "1800643552", "1800643666", 1)
	list = `{"leases":[{"lease_id":"lease-i"}]}`
	tick(reconcileInterval, 1)
	if disconnected.Load() != 1 || unregistered.Load() != 0 {
		t.Fatalf("disconnects %d, unregisters %d", disconnected.Load(), unregistered.Load())
	}
	list = `{"leases":[]}`
	tick(reconcileInterval, 0)
	if disconnected.Load() != 1 || unregistered.Load() != 1 || cli.count(isRelease) != 0 || iosTarget == nil || !iosTarget.closed {
		t.Fatal("incorrect upstream termination cleanup")
	}
	var rows []leaseItem
	if err := cloud.LoadJSON(p.statePath, &rows); err != nil || len(rows) != 0 {
		t.Fatalf("persisted rows %+v, %v", rows, err)
	}
}
