package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// A caller that asked for a running AVD only is refused under e.mu when
// nothing is running: the emulator binary is never started. Unmarked, the
// same Emulator launches it, which shows the launcher would have been seen.
func TestARunningOnlyOpenNeverLaunchesAnEmulator(t *testing.T) {
	for _, marked := range []bool{true, false} {
		name := "running-only"
		if !marked {
			name = "unmarked"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// The emulator log goes under the user cache dir; keep it here.
			t.Setenv("HOME", dir)
			fakeADB := filepath.Join(dir, "adb")
			adb := "#!/bin/sh\n" +
				"case \"$*\" in\n" +
				"  \"devices -l\") echo \"List of devices attached\" ;;\n" +
				"  *\"shell getprop sys.boot_completed\"*) echo 0 ;;\n" +
				"esac\n"
			if err := os.WriteFile(fakeADB, []byte(adb), 0o755); err != nil {
				t.Fatal(err)
			}
			launched := filepath.Join(dir, "launched")
			launcher := filepath.Join(dir, "emulator")
			if err := os.WriteFile(launcher, []byte("#!/bin/sh\ntouch '"+launched+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			e := NewEmulator(ADB{Path: fakeADB}, EmulatorConfig{
				AVD:          "loupe_test_running_only_avd",
				Port:         5554,
				BootBudget:   50 * time.Millisecond,
				EmulatorPath: launcher,
			}, "", "")

			ctx := context.Background()
			if marked {
				ctx = target.WithRunningOnly(ctx)
			}
			_, err := e.Open(ctx, target.Options{})
			if marked && !errors.Is(err, target.ErrNotRunning) {
				t.Fatalf("err = %v, want ErrNotRunning", err)
			}
			if !marked && err == nil {
				t.Fatal("a boot that never completes opened")
			}
			// The launcher runs detached; give an unmarked one time to land.
			deadline := time.Now().Add(2 * time.Second)
			for !marked && time.Now().Before(deadline) {
				if _, err := os.Stat(launched); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			_, statErr := os.Stat(launched)
			if ran := statErr == nil; ran == marked {
				t.Fatalf("emulator launched = %v, want %v", ran, !marked)
			}
			if !e.BootsOnOpen() {
				t.Fatal("BootsOnOpen false with nothing booted")
			}
		})
	}
}
