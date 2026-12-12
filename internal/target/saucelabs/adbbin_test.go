package saucelabs

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

// The -adb flag reaches the adb lookup and the adb invocations, so Preflight
// and Connect use loupe's adb and not whichever adb is first on PATH.
func TestConfiguredADBBinReachesPreflightAndConnect(t *testing.T) {
	const custom = "/opt/sdk/platform-tools/adb"
	var (
		mu        sync.Mutex
		overrides []string
		ran       []string
	)
	adb := &fakeADB{}
	cfg := adb.config(Config{
		ADBBin:  custom,
		FindCLI: func(string) string { return "/usr/local/bin/access-api-connect" },
	})
	// Resolve only the configured binary, as a host whose PATH has no adb.
	cfg.FindADB = func(override string) string {
		mu.Lock()
		overrides = append(overrides, override)
		mu.Unlock()
		if override == custom {
			return custom
		}
		return ""
	}
	cfg.RunADB = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		mu.Lock()
		ran = append(ran, bin)
		mu.Unlock()
		return adb.run(ctx, bin, args...)
	}
	cfg.StartTunnel = pipeTunnel("listening on 127.0.0.1:7001", "Ready.")
	drv := signedInDriver(t, cfg)

	if err := drv.Preflight(context.Background(), cloud.StartRequest{}); err != nil {
		t.Fatalf("Preflight with the configured adb: %v", err)
	}
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "s1", Scope: "us-west-1"})
	if err != nil {
		t.Fatalf("Connect with the configured adb: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, o := range overrides {
		if o != custom {
			t.Errorf("adb lookup override = %q, want %q", o, custom)
		}
	}
	if len(overrides) < 2 {
		t.Errorf("adb looked up %d times, want Preflight and Connect to each look it up", len(overrides))
	}
	// disconnect, connect, and the final disconnect on Close.
	if len(ran) < 3 {
		t.Fatalf("adb ran %d times, want at least 3", len(ran))
	}
	for _, bin := range ran {
		if bin != custom {
			t.Errorf("adb invoked as %q, want %q", bin, custom)
		}
	}
	if !strings.Contains(strings.Join(adb.calls(), "|"), "connect 127.0.0.1:7001") {
		t.Errorf("adb calls = %v, want a connect to the fixed address", adb.calls())
	}
}

// Without the override the lookup gets an empty string, so adb on PATH still
// works when no -adb flag is given.
func TestNoADBBinLooksUpPATH(t *testing.T) {
	var got []string
	adb := &fakeADB{}
	cfg := adb.config(Config{FindCLI: func(string) string { return "/usr/local/bin/access-api-connect" }})
	cfg.FindADB = func(override string) string {
		got = append(got, override)
		return "/usr/bin/adb"
	}
	drv := signedInDriver(t, cfg)
	if err := drv.Preflight(context.Background(), cloud.StartRequest{}); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("adb lookup overrides = %q, want one empty override", got)
	}
}
