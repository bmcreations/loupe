package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeLoggingADB writes an adb that appends each command it is given to a
// log and succeeds, and returns the adb and a reader for that log.
func fakeLoggingADB(t *testing.T) (ADB, func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	bin := filepath.Join(dir, "adb")
	script := "#!/bin/sh\necho \"$1\" >> " + log + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: bin}, func() string {
		b, _ := os.ReadFile(log)
		return strings.TrimSpace(string(b))
	}
}

// stubListener makes serverListener report pid and comm for the test.
// Tests that use it change package state and must not run in parallel.
func stubListener(t *testing.T, pid int, comm string) {
	t.Helper()
	old := serverListener
	serverListener = func(context.Context, int) (int, string) { return pid, comm }
	t.Cleanup(func() { serverListener = old })
}

func TestRestartServerLeavesAnActiveExternalBridgeAlone(t *testing.T) {
	adb, calls := fakeLoggingADB(t)
	stubListener(t, 0, "")
	unregister := RegisterExternalADBBridge("devicefarm-connect", func() bool { return true })
	t.Cleanup(unregister)

	pid, err := adb.RestartServer(context.Background())
	if !errors.Is(err, ErrExternalADBBridge) || !strings.Contains(err.Error(), "devicefarm-connect") {
		t.Fatalf("err = %v, want ErrExternalADBBridge naming the bridge", err)
	}
	if pid != 0 {
		t.Errorf("killed pid %d while a bridge owns the port", pid)
	}
	if got := calls(); got != "" {
		t.Fatalf("adb ran %q while a bridge owns the port, want nothing", got)
	}
}

func TestRestartServerWithAnInactiveBridgeRestartsAsBefore(t *testing.T) {
	adb, calls := fakeLoggingADB(t)
	stubListener(t, 0, "")
	unregister := RegisterExternalADBBridge("devicefarm-connect", func() bool { return false })
	t.Cleanup(unregister)

	if _, err := adb.RestartServer(context.Background()); err != nil {
		t.Fatalf("RestartServer: %v", err)
	}
	if got := calls(); got != "kill-server\nstart-server" {
		t.Fatalf("adb ran %q, want kill-server then start-server", got)
	}
}

// A listener that is not adb may be a bridge nobody registered. kill-server
// would be sent through it, so the check comes first.
func TestRestartServerChecksTheListenerBeforeKillServer(t *testing.T) {
	adb, calls := fakeLoggingADB(t)
	stubListener(t, 4242, "devicefarm-connect")

	_, err := adb.RestartServer(context.Background())
	if err == nil || !strings.Contains(err.Error(), "devicefarm-connect") {
		t.Fatalf("err = %v, want a refusal naming the listener", err)
	}
	if got := calls(); got != "" {
		t.Fatalf("adb ran %q with a non-adb listener on the port, want nothing", got)
	}
}

func TestExternalADBBridgeUnregister(t *testing.T) {
	first := RegisterExternalADBBridge("bridge", func() bool { return true })
	if got := ActiveExternalADBBridge(); got != "bridge" {
		t.Fatalf("active = %q, want bridge", got)
	}
	second := RegisterExternalADBBridge("bridge", func() bool { return true })
	first() // stale: must not remove the newer registration
	if got := ActiveExternalADBBridge(); got != "bridge" {
		t.Fatalf("after a stale unregister active = %q, want bridge", got)
	}
	second()
	second()
	if got := ActiveExternalADBBridge(); got != "" {
		t.Fatalf("after unregister active = %q, want none", got)
	}
}
