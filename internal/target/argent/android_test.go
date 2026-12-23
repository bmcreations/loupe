package argent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	androidStatus = `{"account":{"session_expires_at":1800643552,"tenant":"tenant-a","user":"u+test"},"leases":[],"platforms":["android"],"router_url":"https://example.com:3000"}`
	androidLease  = `{"lease_id":"lease-a","platform":"android","instance_id":"prod-11/emu-1","stream_only":false,"config":{"device":"pixel_10","label":"Pixel 10","form_factor":"phone","api_level":37},"adb_serial":"127.0.0.1:15555","held_here":true}`
	serial        = "127.0.0.1:15555"
)

func TestPlatformCatalog(t *testing.T) {
	clearKeyEnv(t)
	status := androidStatus
	configs := `{"presets":[{"id":"pixel_10","label":"Pixel 10","form_factor":"phone","api_levels":[34,37]},{"id":"pixel_fold","form_factor":"foldable","api_levels":[36]}]}`
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args, " ") {
		case "status --json":
			return []byte(status), nil, nil
		case "--version":
			return []byte("argent-cloud 1.8.0"), nil, nil
		case "configs --json":
			if configs == "" {
				return nil, []byte("not signed in"), errors.New("exit 1")
			}
			return []byte(configs), nil, nil
		default:
			return nil, nil, errors.New("unexpected command")
		}
	})
	cli.daemon = nil
	p := newTestProvider(t, cli, nil)
	ctx := context.Background()
	acct := p.Account(ctx)
	if !acct.SignedIn || acct.Email != "u+test" || acct.Org != "tenant-a" || !slices.Equal(acct.Scopes, []string{"android"}) || !isStatus(cli.snapshot()[0].Args) {
		t.Fatalf("account = %+v", acct)
	}
	cat, err := p.Catalog(ctx, "")
	if err != nil || len(cat.Models) != 3 || !slices.Equal(cat.Models, cat.Platforms["android"]) || cat.Models[2].Form != "foldable" {
		t.Fatalf("catalog = %+v, %v", cat, err)
	}
	m := cat.Models[1]
	req := cloud.StartRequest{DeviceID: m.ID}
	if m.Model != "pixel_10" || m.API != 37 || m.OSVersion != "37" || !m.Available || resolveAndroid(&req) != nil || req.Model != m.Model || req.OSVersion != m.OSVersion {
		t.Fatalf("catalog roundtrip %+v -> %+v", m, req)
	}
	cat, err = p.Catalog(ctx, "ios")
	if err != nil || len(cat.Models) != 0 {
		t.Fatalf("unexpected iOS access: %+v, %v", cat, err)
	}
	status = strings.Replace(status, `["android"]`, `["android","ios"]`, 1)
	for scope, want := range map[string]int{"": 4, "android": 3, "ios": 1} {
		cat, err = p.Catalog(ctx, scope)
		if err != nil || len(cat.Models) != want {
			t.Fatalf("scope %q: %+v, %v", scope, cat, err)
		}
	}
	configs = "{}"
	if _, err = p.Catalog(ctx, "android"); !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("malformed configs: %v", err)
	}
	configs = ""
	if _, err = p.Catalog(ctx, "android"); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("unauthenticated configs: %v", err)
	}
	status = "Logged in as dev@example.org\n"
	if a := p.Account(ctx); !a.SignedIn || a.Email != "dev@example.org" {
		t.Fatalf("legacy status %+v", a)
	}
}

func TestAndroidSelectorsAndSerial(t *testing.T) {
	cli := newFakeCLI(t, nil)
	p := newTestProvider(t, cli, nil)
	for _, req := range []cloud.StartRequest{
		{Model: "-pixel"}, {Model: "../phone"}, {Model: "pixel 10"}, {Model: "phone;echo"},
		{OSVersion: "API "}, {OSVersion: "-1"}, {OSVersion: "3.7"}, {OSVersion: "0"}, {OSVersion: "37\n"}, {OSVersion: "API +37"},
		{API: 35, OSVersion: "37"}, {DeviceID: "bad:api"}, {DeviceID: "phone:36", Model: "other"},
	} {
		req.Platform = "android"
		if _, err := p.Start(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("%+v: %v", req, err)
		}
	}
	if len(cli.snapshot()) != 0 {
		t.Fatal("invalid request reached CLI")
	}
	for _, s := range []string{"", "-x", "127.0.0.1:0", "127.0.0.1:65536", "example.com:1234", "192.168.1.1:5555", "localhost:-1", "a b", "bad;id"} {
		if validSerial(s) {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{serial, "[::1]:5555", "localhost:5031", "emulator-5554"} {
		if !validSerial(s) {
			t.Errorf("rejected %q", s)
		}
	}
}

func TestAndroidLeaseLifecycle(t *testing.T) {
	clearKeyEnv(t)
	t.Setenv(EnvAPIKey, testAPIKey)
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch strings.Join(args, " ") {
		case "acquire --platform android --json --timeout 185 --device pixel_10 --api-level 37":
			return []byte(androidLease), nil, nil
		case "release --lease lease-a --json":
			return []byte("{}"), nil, nil
		}
		return nil, nil, errors.New("unexpected command")
	})
	state := filepath.Join(t.TempDir(), "argent.json")
	var ready, waiting atomic.Bool
	var disconnected atomic.Int32
	p := newTestProvider(t, cli, func(c *Config) {
		c.StatePath = state
		c.ADBBin = "/fake/custom-adb"
		c.Presence = func(id string) string {
			if id != serial {
				t.Errorf("presence %s", id)
			}
			waiting.Store(true)
			if ready.Load() {
				return "device"
			}
			return "offline"
		}
		c.Register = func(target.Target) { t.Error("registered a custom target") }
		c.Unregister = func(string, string) { t.Error("unregistered an ADB target") }
		c.DisconnectADB = func(_ context.Context, bin, id string) {
			if bin != "/fake/custom-adb" || id != serial {
				t.Errorf("disconnect %q %q", bin, id)
			}
			disconnected.Add(1)
		}
	})
	ctx := context.Background()
	resp, err := p.Start(ctx, cloud.StartRequest{Platform: "android", Model: "pixel_10", OSVersion: "API 37"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, waiting.Load, "waiting for adb")
	var rows []leaseItem
	if err := cloud.LoadJSON(state, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("saved rows %+v %v", rows, err)
	}
	r := rows[0]
	if r.State != cloud.StateStarting || r.Platform != "android" || r.Target != serial || r.Lease.LeaseID != "lease-a" || r.OwnerKeyID != keyID(testAPIKey) || r.Lease.Form != "phone" || r.Lease.InstanceID != "prod-11/emu-1" || r.Lease.Device != "pixel_10" {
		t.Fatalf("saved before adb: %+v", r)
	}
	d := p.Decorations()
	if len(d) != 2 || d[0].MatchTargetID != serial || d[1].Placeholder == nil || d[1].Placeholder.Label != "Argent Pixel 10" || d[1].Placeholder.OS != "android" {
		t.Fatalf("starting decorations %+v", d)
	}
	ready.Store(true)
	p.starting.Wait()
	s, _ := sessionByKey(p, resp.Key)
	if s.State != cloud.StateActive || s.Platform != "android" || s.Model != "Pixel 10" || s.OSVersion != "37" || s.Target != serial || s.Reason != "" {
		t.Fatalf("session %+v", s)
	}
	d = p.Decorations()
	if len(d) != 1 || d[0].MatchTargetID != serial || d[0].Info != (cloud.Info{Provider: "argent", Key: resp.Key, SessionID: "lease-a"}) {
		t.Fatalf("active decorations %+v", d)
	}
	if _, err = p.Stop(ctx, serial); err != nil || disconnected.Load() != 1 || cli.count(isRelease) != 1 || len(p.Decorations()) != 0 {
		t.Fatalf("stop %v, disconnects %d, calls %v", err, disconnected.Load(), cli.snapshot())
	}
}

func TestAndroidFailedStartsRelease(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		wait        bool
	}{
		{"invalid serial", strings.Replace(androidLease, serial, "-bad", 1), false},
		{"missing serial", `{"lease_id":"lease-a"}`, false},
		{"cancel while offline", androidLease, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearKeyEnv(t)
			cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
				switch strings.Join(args, " ") {
				case "status --json":
					return []byte(androidStatus), nil, nil
				case "acquire --platform android --json --timeout 185":
					return []byte(tc.reply), nil, nil
				case "release --lease lease-a --json":
					return nil, nil, nil
				}
				return nil, nil, errors.New("unexpected command")
			})
			cli.daemon = nil
			var disconnected atomic.Bool
			var p *Provider
			p = newTestProvider(t, cli, func(c *Config) {
				c.Presence = func(string) string { p.cancelStarts(); return "offline" }
				c.DisconnectADB = func(_ context.Context, bin, id string) {
					if bin != "adb" || id != serial {
						t.Errorf("disconnect %s %s", bin, id)
					}
					disconnected.Store(true)
				}
			})
			resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
			if err != nil {
				t.Fatal(err)
			}
			p.starting.Wait()
			s, _ := sessionByKey(p, resp.Key)
			if s.State != cloud.StateFailed || cli.count(isRelease) != 1 || disconnected.Load() != tc.wait {
				t.Fatalf("session %+v; calls %v", s, cli.snapshot())
			}
			if tc.wait && !strings.Contains(s.Error, "state=offline") {
				t.Fatalf("expected ADB state in timeout/cancel error, got %q", s.Error)
			}
		})
	}
}

func TestRecoverStartingAndroidLease(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon.hold("lease-a", testAPIKey)
	row := leaseItem{
		Key: "pending", Platform: "android", State: cloud.StateStarting,
		Lease: Lease{LeaseID: "lease-a"}, Target: serial, OwnerKeyID: keyID(testAPIKey),
	}
	if err := cloud.SaveJSON(e.statePath, []leaseItem{row}); err != nil {
		t.Fatal(err)
	}
	e.cli.daemon.loginAs(otherAPIKey)
	var disconnected atomic.Int32
	p := newTestProvider(t, e.cli, func(c *Config) {
		c.Creds = e.creds
		c.StatePath = e.statePath
		c.Presence = func(string) string { return "device" }
		c.DisconnectADB = func(_ context.Context, _, id string) {
			if id != serial {
				t.Errorf("disconnect %q", id)
			}
			disconnected.Add(1)
		}
	})
	p.releasing.Wait()
	s, _ := sessionByKey(p, row.Key)
	if s.State != cloud.StateStopping || s.StopError == "" || disconnected.Load() != 0 || e.releases.Load() != 0 {
		t.Fatalf("recovery under another login: %+v, disconnects=%d releases=%d", s, disconnected.Load(), e.releases.Load())
	}
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android"})
	if err != nil {
		t.Fatal(err)
	}
	p.starting.Wait()
	s, _ = sessionByKey(p, resp.Key)
	if s.State != cloud.StateFailed || !strings.Contains(s.Error, "different login") || e.acquires.Load() != 0 {
		t.Fatalf("start under another login: %+v", s)
	}
	e.cli.daemon.logOut()
	if _, err := p.Stop(context.Background(), row.Key); err != nil {
		t.Fatal(err)
	}
	if _, ok := sessionByKey(p, row.Key); ok || disconnected.Load() != 1 || e.releases.Load() != 1 {
		t.Fatalf("retry left lease=%t, disconnects=%d releases=%d", ok, disconnected.Load(), e.releases.Load())
	}
}

func TestAndroidArgsTimeoutFitsAcquireBudget(t *testing.T) {
	args := androidArgs(cloud.StartRequest{Platform: "android", Model: "pixel_10", OSVersion: "37"})
	idx := slices.Index(args, "--timeout")
	if idx < 0 || idx+1 >= len(args) {
		t.Fatalf("missing --timeout in %v", args)
	}
	want := int((acquireTimeout - androidADBWait - 10*time.Second) / time.Second)
	if args[idx+1] != "185" || want != 185 {
		t.Fatalf("timeout = %q, want %d (args=%v)", args[idx+1], want, args)
	}
	if time.Duration(want)*time.Second+androidADBWait >= acquireTimeout {
		t.Fatalf("CLI timeout (%ds) + ADB wait (%s) must be < acquireTimeout (%s)", want, androidADBWait, acquireTimeout)
	}
}
