package android

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAwaitBootExited(t *testing.T) {
	// Even a stale success on the same port must not attach a dead AVD.
	adb, calls := fakeADB(t, `case "$*" in
  *sys.boot_completed) echo 1 ;;
  *"emu avd name") echo Pixel; echo OK ;;
esac`)
	e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "Pixel", BootBudget: time.Minute}, "", "")
	e.port, e.exited = 5560, make(chan struct{})
	close(e.exited)
	log := filepath.Join(t.TempDir(), "emulator.log")
	mustWrite(t, log, "bad image\n")
	e.boot.logPath.Store(log)
	_, err := e.awaitBoot(context.Background())
	if err == nil || e.current() != nil {
		t.Fatal("attached after emulator exit")
	}
	for _, want := range []string{
		"emulator Pixel exited while booting: device emulator-5560 did not finish booting within 1m0s",
		"check that -gpu host is supported on this host",
		"the emulator process has exited", log, "last lines: bad image",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Error("polled adb after exit")
	}
}

func TestAwaitBootReady(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exited    bool
		processes string
		wantReady bool
	}{
		{"running", false, "", true},
		{"launcher exited", true, "77 1 /sdk/qemu-system-aarch64-headless -avd test_avd -port 5560 -no-window", true},
		{"other port", true, "77 1 /sdk/qemu-system-aarch64 -avd test_avd -port 5562", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withProcesses(t, parseProcessTable(tc.processes))
			e := NewEmulator(newPauseFake(t, false).adb, EmulatorConfig{AVD: "test_avd"}, "", "")
			e.port, e.exited = 5560, make(chan struct{})
			if tc.exited {
				close(e.exited)
			}
			_, err := e.awaitBoot(context.Background())
			if (err == nil) != tc.wantReady || (e.Serial() == "emulator-5560") != tc.wantReady {
				t.Fatalf("serial=%q err=%v, want ready=%v", e.Serial(), err, tc.wantReady)
			}
		})
	}
}

func TestAwaitBootPolling(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"exit", "exited while booting"},
		{"cancel", "context canceled"},
		{"timeout", "did not finish booting within 300ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adb, calls := fakeADB(t, "echo 0")
			synctest.Test(t, func(t *testing.T) {
				e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "Pixel", BootBudget: 300 * time.Millisecond}, "", "")
				e.port, e.exited = 5560, make(chan struct{})
				e.boot.alive.Store(true)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan error, 1)
				go func() {
					_, err := e.awaitBoot(ctx)
					result <- err
				}()
				// Advance fake time through two sleeps. The third poll is
				// sleeping when the process exits or the caller cancels.
				time.Sleep(250 * time.Millisecond)
				switch tc.name {
				case "exit":
					e.boot.alive.Store(false)
					close(e.exited)
				case "cancel":
					cancel()
				case "timeout":
					time.Sleep(50 * time.Millisecond)
				}
				now := time.Now()
				err := <-result
				if time.Since(now) != 0 {
					t.Error("waited for the next poll")
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %q", err, tc.want)
				}
				if got := readArgv(t, calls); len(got) != 3 {
					t.Fatalf("want three polls, got %q", got)
				}
			})
		})
	}
}

func TestAwaitBootExitDuringADB(t *testing.T) {
	for _, command := range []string{"shell getprop sys.boot_completed", "emu avd name"} {
		t.Run(command, func(t *testing.T) {
			adb, calls := fakeADB(t, `case "$*" in
  *"`+command+`") exec sleep 300 ;;
  *sys.boot_completed) echo 1 ;;
esac`)
			e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "Pixel"}, "", "")
			e.port, e.exited = 5560, make(chan struct{})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := e.awaitBoot(ctx)
				result <- err
			}()
			// The fake records the call before blocking. Only cancellation
			// can unblock it while the caller's context is still live.
			for {
				b, _ := os.ReadFile(calls)
				if strings.Contains(string(b), command) {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("before %s: %v", command, err)
				case <-time.After(time.Millisecond):
				}
			}
			close(e.exited)
			if err := <-result; ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), "exited while booting") || e.current() != nil {
				t.Fatalf("exit during %s: err=%v ctx=%v serial=%q", command, err, ctx.Err(), e.Serial())
			}
		})
	}
}
