package ios

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func TestOfflineEnvironment(t *testing.T) {
	env, err := simLaunchEnv("/camera.dylib", "/image.png", []target.LaunchExtension{{Name: "ext", Env: map[string]string{target.InsertLibrariesKey: "/extra.dylib"}}}, "/net.dylib")
	if err != nil || !slices.Contains(env, "SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=/camera.dylib:/net.dylib:/extra.dylib") || !slices.Contains(env, "SIMCTL_CHILD_LOUPE_CAMERA_FILE=/image.png") {
		t.Fatalf("%q %v", env, err)
	}
	bad := map[string]string{"LOUPE_OFFLINE_FILE": "/foreign"}
	if err := (target.LaunchOptions{Env: bad}).Check(); !errors.Is(err, target.ErrBadLaunchOptions) {
		t.Fatal(err)
	}
	if err := (target.LaunchExtension{Name: "ext", Env: bad}).Validate(target.LaunchIOSSimulator); !errors.Is(err, target.ErrBadLaunchSpec) {
		t.Fatal(err)
	}
}

func TestOfflineConfirmationBelongsToProcessAndRequest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "control")
	b := make([]byte, 24)
	binary.LittleEndian.PutUint64(b, 3)
	binary.LittleEndian.PutUint64(b[8:], 3)
	binary.LittleEndian.PutUint64(b[16:], 42)
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	if on, ok := offlineState(file, 42); !ok || !on {
		t.Fatal("missing confirmed value")
	}
	if on, ok := offlineState(file, 43); ok || on {
		t.Fatal("a different process inherited offline")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := toggleOffline(ctx, file, 42, true); !errors.Is(err, target.ErrOfflineUnconfirmed) {
		t.Fatalf("old confirmation accepted: %v", err)
	}
	if on, _ := offlineState(file, 42); on {
		t.Fatal("unconfirmed write reads true")
	}
}

func TestOfflineLoopback(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin socket ABI")
	}
	bin := filepath.Join(t.TempDir(), "addresses")
	if out, err := exec.Command("xcrun", "clang", "-Wall", "-Werror", "loupenet/addresses_test.c", "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if out, err := exec.Command(bin).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
}
