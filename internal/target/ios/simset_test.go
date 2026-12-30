package ios

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSimulatorSetChangedAt(t *testing.T) {
	set := filepath.Join(t.TempDir(), "Devices")
	old := deviceDir
	t.Cleanup(func() { deviceDir = old })
	deviceDir = func(udid string) string { return filepath.Join(set, udid) }

	if at := SimulatorSetChangedAt(); !at.IsZero() {
		t.Fatalf("no device set = %v, want zero", at)
	}
	sim := deviceDir("AAAA")
	if err := os.MkdirAll(sim, 0o755); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	settle := func() {
		t.Helper()
		if err := os.Chtimes(set, past, past); err != nil {
			t.Fatal(err)
		}
	}
	settle()
	if err := os.WriteFile(filepath.Join(sim, "device.plist"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if at := SimulatorSetChangedAt(); !at.Equal(past) {
		t.Fatalf("a write inside a simulator moved it to %v", at)
	}
	if err := os.Mkdir(deviceDir("BBBB"), 0o755); err != nil {
		t.Fatal(err)
	}
	if at := SimulatorSetChangedAt(); !at.After(past) {
		t.Fatal("a create did not move it")
	}
	settle()
	if err := os.RemoveAll(sim); err != nil {
		t.Fatal(err)
	}
	if at := SimulatorSetChangedAt(); !at.After(past) {
		t.Fatal("a delete did not move it")
	}
}
