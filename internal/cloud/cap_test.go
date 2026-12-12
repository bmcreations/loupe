package cloud

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fillToCap starts one session on a manager capped at one and returns the
// refusal of the second start.
func fillToCap(t *testing.T, mgr *ADBTunnelManager) error {
	t.Helper()
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool {
		for _, s := range sessionsOf(mgr) {
			if s.State == StateActive {
				return true
			}
		}
		return false
	})
	_, err := mgr.Start(context.Background(), StartRequest{Model: "A"})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("second Start err = %v, want ErrBusy", err)
	}
	return err
}

// A provider that sets its own cap (Sauce allows one) cannot be raised with
// LOUPE_CLOUD_MAX_SESSIONS, so the refusal must not tell the caller to set it.
func TestFixedCapRefusalDoesNotAdviseTheEnvCap(t *testing.T) {
	t.Setenv(EnvMaxSessions, "5")
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: &scriptDriver{}, MaxSessions: 1})
	err := fillToCap(t, mgr)
	if strings.Contains(err.Error(), EnvMaxSessions) {
		t.Fatalf("fixed-cap refusal %q names %s", err, EnvMaxSessions)
	}
	if !strings.Contains(err.Error(), "limit 1") {
		t.Fatalf("fixed-cap refusal %q does not give the limit", err)
	}
}

// The env-cap refusal keeps its wording: provider tests match it.
func TestEnvCapRefusalNamesTheEnvVar(t *testing.T) {
	t.Setenv(EnvMaxSessions, "1")
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: &scriptDriver{}})
	err := fillToCap(t, mgr)
	if want := "sessions already open (limit 1, set " + EnvMaxSessions + ")"; !strings.Contains(err.Error(), want) {
		t.Fatalf("env-cap refusal %q, want it to contain %q", err, want)
	}
}
