package android

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const usbDialog = "com.android.systemui/com.android.systemui.usb.UsbDebuggingActivity"

// A boot that outlived its first caller. The guest accepts the key on
// reconnect, but the first transport will never answer getprop.
func TestEmulatorBootReconnectsUnauthorized(t *testing.T) {
	adb, log := scriptADB(t, `
	"devices -l")
		echo "phone unauthorized usb:1"
		echo "emulator-5554 unauthorized"
		if test -f "$0.ready"; then echo "emulator-5556 device"; else echo "emulator-5556 unauthorized"; fi ;;
	"-s emulator-5556 emu avd name") echo test_avd; echo OK ;;
	"-s emulator-5556 reconnect") > "$0.ready" ;;
	"-s emulator-5556 shell getprop sys.boot_completed") test -f "$0.ready" && echo 1 ;;
	"-s emulator-5556 shell dumpsys window displays")
		echo "mDisplayId=0"
		if test -f "$0.back"; then
			echo "  mCurrentFocus=Window{2 u0 app/.Main}"
		elif test -f "$0.queried"; then
			echo "  mCurrentFocus=Window{1 u0 `+usbDialog+`}"
		else
			> "$0.queried"
			echo "  mCurrentFocus=null"
		fi ;;
	"-s emulator-5556 shell input keyevent 4") > "$0.back" ;;
	`)
	var records []map[string]any
	e := NewEmulator(adb, EmulatorConfig{
		AVD: "test_avd", BootBudget: 1500 * time.Millisecond,
		Trace: func(rec map[string]any) { records = append(records, rec) },
	}, "", "")
	e.proc, e.exited, e.port = &exec.Cmd{}, make(chan struct{}), 5556

	_, err := e.ensureBooted(t.Context())
	calls := adbCalls(t, log)
	t.Logf("adb calls:\n%s", calls)
	if err != nil || e.Serial() != "emulator-5556" {
		t.Fatalf("boot: serial %q, err %v", e.Serial(), err)
	}
	if strings.Count(calls, "reconnect") != 1 || strings.Count(calls, "keyevent") != 1 ||
		!strings.Contains(calls, "-s emulator-5556 shell input keyevent 4\n") {
		t.Fatal("want one reconnect and one Back on emulator-5556")
	}
	if len(records) != 1 || records[0]["kind"] != "emulator" || records[0]["action"] != "reauthorize" ||
		records[0]["avd"] != "test_avd" || records[0]["serial"] != "emulator-5556" ||
		records[0]["reconnects"] != 1 || records[0]["dialogClosed"] != true || records[0]["booted"] != true {
		t.Fatalf("reauthorize trace: %v", records)
	}
}

func TestEmulatorBootRefusedKey(t *testing.T) {
	adb, log := scriptADB(t, `
	"devices -l") echo "emulator-5556 unauthorized" ;;
	*'emu avd name') echo test_avd ;;
	*'reconnect') echo attempt >> "$0.attempts"; exit 1 ;;
	*'getprop sys.boot_completed')
		# Give the watcher its three attempts even on a loaded host.
		for i in 1 2 3 4 5 6 7 8 9 10; do
			if test -f "$0.attempts" && test "$(wc -l < "$0.attempts")" -ge 3; then break; fi
			sleep 0.1
		done
		exit 1 ;;
	`)
	var records []map[string]any
	e := NewEmulator(adb, EmulatorConfig{
		AVD: "test_avd", BootBudget: 500 * time.Millisecond,
		Trace: func(rec map[string]any) { records = append(records, rec) },
	}, "", "")
	e.exited, e.port = make(chan struct{}), 5556
	e.boot.alive.Store(true)
	_, err := e.awaitBootWithAuth(t.Context(), authTiming{poll: time.Millisecond, retry: 10 * time.Millisecond})
	want := e.bootFailure(errors.New("device emulator-5556 did not finish booting within 500ms"), "emulator-5556")
	if err == nil || err.Error() != want.Error() {
		t.Fatalf("boot error = %v, want %v", err, want)
	}
	calls := adbCalls(t, log)
	if strings.Count(calls, "reconnect") != 3 || strings.Count(calls, "emu avd name") != 3 ||
		strings.Contains(calls, "dumpsys") || strings.Contains(calls, "keyevent") {
		t.Fatalf("want three checked reconnects and no dialog handling:\n%s", calls)
	}
	if len(records) != 1 || records[0]["reconnects"] != 3 || records[0]["booted"] != false || records[0]["dialogClosed"] != false {
		t.Fatalf("reauthorize trace: %v", records)
	}
}

func TestEmulatorBootSkipsReconnect(t *testing.T) {
	for _, tc := range []struct {
		name, state, console, wantErr string
	}{
		{"healthy", "offline", "echo test_avd", ""},
		{"other AVD", "unauthorized", "echo other", "is running other"},
		{"no console", "unauthorized", "exit 1", ""},
		{"USB", "unauthorized usb:1", "echo test_avd", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Once the watcher has seen the listing, let the guest boot.
			// getprop can name the AVD even if the console failed, but it
			// must never stand in for the console before reconnecting.
			adb, log := scriptADB(t, `
			"devices -l")
				echo "phone unauthorized usb:1"
				echo "emulator-5554 unauthorized"
				if test -f "$0.listed"; then echo "emulator-5556 device"
				else echo "emulator-5556 `+tc.state+`"; > "$0.listed"; fi ;;
			*'emu avd name') `+tc.console+` ;;
			*'getprop sys.boot_completed') test -f "$0.listed" && echo 1 ;;
			*'getprop ro.boot.qemu.avd_name') echo test_avd ;;
			`)
			e := NewEmulator(adb, EmulatorConfig{
				AVD: "test_avd", BootBudget: 2 * time.Second,
				Trace: func(rec map[string]any) { t.Errorf("unexpected trace: %v", rec) },
			}, "", "")
			e.exited, e.port = make(chan struct{}), 5556
			_, err := e.awaitBootWithAuth(t.Context(), authTiming{poll: 10 * time.Millisecond})
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("boot error = %v, want %q", err, tc.wantErr)
			}
			calls := adbCalls(t, log)
			if strings.Contains(calls, "reconnect") || strings.Contains(calls, "keyevent") || strings.Contains(calls, "dumpsys") {
				t.Fatalf("unexpected recovery:\n%s", calls)
			}
		})
	}
}

// Two refusals put up two dialogs, the second only once the first is closed.
// Each gets one Back, even while the first is still closing.
func TestEmulatorBootClosesEveryDialog(t *testing.T) {
	adb, log := scriptADB(t, `
	"devices -l")
		if test -f "$0.ready"; then echo "emulator-5556 device"; else echo "emulator-5556 unauthorized"; fi ;;
	*'emu avd name') echo test_avd ;;
	*'reconnect') if test -f "$0.refused"; then > "$0.ready"; else > "$0.refused"; fi ;;
	*'getprop sys.boot_completed') test -f "$0.ready" && echo 1 ;;
	*'dumpsys window displays')
		echo x >> "$0.looks"
		echo "mDisplayId=0"
		case $(wc -l < "$0.looks" | tr -d ' ') in
		1|2) echo "  mCurrentFocus=Window{1 u0 `+usbDialog+`}" ;;
		3) echo "  mCurrentFocus=Window{9 u0 app/.Main}" ;;
		4) echo "  mCurrentFocus=Window{2 u0 `+usbDialog+`}" ;;
		*) echo "  mCurrentFocus=Window{9 u0 app/.Main}" ;;
		esac ;;
	`)
	var records []map[string]any
	e := NewEmulator(adb, EmulatorConfig{
		AVD: "test_avd", BootBudget: 5 * time.Second,
		Trace: func(rec map[string]any) { records = append(records, rec) },
	}, "", "")
	e.exited, e.port = make(chan struct{}), 5556
	_, err := e.awaitBootWithAuth(t.Context(), authTiming{poll: time.Millisecond, retry: time.Millisecond, dialog: 3 * time.Second})
	calls := adbCalls(t, log)
	if err != nil || strings.Count(calls, "reconnect") != 2 || strings.Count(calls, "keyevent 4") != 2 {
		t.Fatalf("boot error = %v, want two reconnects and two Backs:\n%s", err, calls)
	}
	var steps []string
	for line := range strings.Lines(calls) {
		if strings.Contains(line, "dumpsys") {
			steps = append(steps, "look")
		} else if strings.Contains(line, "keyevent 4") {
			steps = append(steps, "back")
		}
	}
	if got := strings.Join(steps, " "); got != "look back look look look back look" {
		t.Fatalf("steps = %q, want one Back as each dialog first shows", got)
	}
	if len(records) != 1 || records[0]["dialogClosed"] != true {
		t.Fatalf("reauthorize trace: %v", records)
	}
}

// The guest is up by now, so a Back that never returns must not hold the boot.
func TestEmulatorBootLimitsHangingBack(t *testing.T) {
	adb, log := scriptADB(t, `
	"devices -l") echo "emulator-5556 unauthorized" ;;
	*'emu avd name') echo test_avd ;;
	*'reconnect') > "$0.ready" ;;
	*'getprop sys.boot_completed') test -f "$0.ready" && echo 1 ;;
	*'dumpsys window displays')
		echo "mDisplayId=0"
		echo "  mCurrentFocus=Window{1 u0 `+usbDialog+`}" ;;
	*'keyevent 4') exec sleep 30 ;;
	`)
	var records []map[string]any
	e := NewEmulator(adb, EmulatorConfig{
		AVD: "test_avd", BootBudget: 5 * time.Second,
		Trace: func(rec map[string]any) { records = append(records, rec) },
	}, "", "")
	e.exited, e.port = make(chan struct{}), 5556
	start := time.Now()
	_, err := e.awaitBootWithAuth(t.Context(), authTiming{poll: time.Millisecond, dialog: time.Second})
	calls := adbCalls(t, log)
	if err != nil || strings.Count(calls, "keyevent 4") != 1 {
		t.Fatalf("boot error = %v, want one Back:\n%s", err, calls)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("boot waited %s for a hanging Back", took)
	}
	if len(records) != 1 || records[0]["booted"] != true || records[0]["dialogClosed"] != false {
		t.Fatalf("reauthorize trace: %v", records)
	}
}

func TestEmulatorBootLeavesOtherWindowsAlone(t *testing.T) {
	adb, log := scriptADB(t, `
	"devices -l") echo "emulator-5556 unauthorized" ;;
	*'emu avd name') echo test_avd ;;
	*'reconnect') > "$0.ready" ;;
	*'getprop sys.boot_completed') test -f "$0.ready" && echo 1 ;;
	*'dumpsys window displays')
		echo "mDisplayId=0"
		echo "  mCurrentFocus=Window{1 u0 app/.Main}"
		echo "  mFocusedApp=ActivityRecord{1 u0 `+usbDialog+`}"
		echo "mDisplayId=1"
		echo "  mCurrentFocus=Window{2 u0 `+usbDialog+`}" ;;
	`)
	e := NewEmulator(adb, EmulatorConfig{AVD: "test_avd", BootBudget: 2 * time.Second}, "", "")
	e.exited, e.port = make(chan struct{}), 5556
	_, err := e.awaitBootWithAuth(t.Context(), authTiming{poll: time.Millisecond, dialog: 100 * time.Millisecond})
	calls := adbCalls(t, log)
	if err != nil || !strings.Contains(calls, "dumpsys") || strings.Contains(calls, "keyevent") {
		t.Fatalf("boot error = %v, want focus check without Back:\n%s", err, calls)
	}
}

func TestEmulatorBootCancelsHangingWatcher(t *testing.T) {
	for _, outcome := range []string{"booted", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			adb, log := scriptADB(t, `
			"devices -l") exec sleep 30 ;;
			*'getprop sys.boot_completed') test -f "$0.ready" && echo 1 ;;
			*'emu avd name') echo test_avd ;;
			`)
			e := NewEmulator(adb, EmulatorConfig{AVD: "test_avd", BootBudget: 5 * time.Second}, "", "")
			e.exited, e.port = make(chan struct{}), 5556
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := e.awaitBootWithAuth(ctx, authTiming{poll: time.Millisecond})
				result <- err
			}()
			deadline := time.After(5 * time.Second)
			for !strings.Contains(adbCalls(t, log), "devices -l") {
				select {
				case <-deadline:
					t.Fatal("watcher never started adb")
				case <-time.After(5 * time.Millisecond):
				}
			}
			if outcome == "canceled" {
				cancel()
			} else if err := os.WriteFile(adb.Path+".ready", nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if outcome == "booted" && err != nil || outcome == "canceled" && (err == nil || !strings.Contains(err.Error(), "context canceled")) {
					t.Fatalf("boot error = %v", err)
				}
			case <-deadline:
				t.Fatal("boot waited for a hanging adb devices")
			}
		})
	}
}
