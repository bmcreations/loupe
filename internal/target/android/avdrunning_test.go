package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Both lines are from `ps -axww -o pid=,args=` on this machine: Pixel_10 as
// Android Studio starts it, and acmechat_blockstore as the emulator launcher
// starts it.
const psSample = `  501 /usr/libexec/logd
96811 /Users/me/Library/Android/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 @Pixel_10 -no-snapshot
56314 /Users/me/Library/Android/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd acmechat_blockstore -port 5556 -no-window
70001 /usr/bin/vim notes-about-@Pixel_10
70002 /Users/me/Library/Android/sdk/emulator/emulator -avd Pixel_10_Pro -port 5558
`

func TestRunningAVDPidFindsBothSpellings(t *testing.T) {
	ps := parseProcesses(psSample)
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) { return ps, nil }
	t.Cleanup(func() { listProcesses = restore })

	for name, want := range map[string]int{
		"Pixel_10":            96811,
		"acmechat_blockstore": 56314,
		"Pixel_10_Pro":        70002,
		"Pixel_9":             0,
	} {
		if got := runningAVDPid(context.Background(), name); got != want {
			t.Errorf("runningAVDPid(%q) = %d, want %d", name, got, want)
		}
	}
}

// The 2026-09-27 shape: Pixel_10 runs, adb resets every connection, and Open
// used to start a second Pixel_10. It must refuse, say why, and start nothing.
func TestEnsureBootedRefusesAnAVDRunningWithoutAdb(t *testing.T) {
	dir := t.TempDir()
	fakeADB := filepath.Join(dir, "adb")
	script := "#!/bin/sh\n" +
		"echo \"adb: protocol fault (couldn't read status): Connection reset by peer\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(dir, "started")
	fakeEmulator := filepath.Join(dir, "emulator")
	if err := os.WriteFile(fakeEmulator, []byte("#!/bin/sh\ntouch "+started+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) { return parseProcesses(psSample), nil }
	t.Cleanup(func() { listProcesses = restore })

	e := NewEmulator(ADB{Path: fakeADB}, EmulatorConfig{
		AVD:          "Pixel_10",
		Port:         5554,
		BootBudget:   50 * time.Millisecond,
		EmulatorPath: fakeEmulator,
	}, "", "")

	_, err := e.ensureBooted(context.Background())
	if err == nil {
		t.Fatal("ensureBooted with Pixel_10 already running: want an error, got nil")
	}
	for _, want := range []string{"Pixel_10 is already running", "pid 96811", "adb cannot reach it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q does not contain %q", err, want)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if _, statErr := os.Stat(started); statErr == nil {
		t.Error("a second emulator was started for an AVD that is already running")
	}
}

// With adb answering but not yet listing the emulator as ready, the error
// says to wait rather than blaming adb.
func TestEnsureBootedRefusesAnAVDStillBootingElsewhere(t *testing.T) {
	dir := t.TempDir()
	fakeADB := filepath.Join(dir, "adb")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  \"devices -l\") echo \"List of devices attached\"; echo \"emulator-5554 offline\" ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) { return parseProcesses(psSample), nil }
	t.Cleanup(func() { listProcesses = restore })

	e := NewEmulator(ADB{Path: fakeADB}, EmulatorConfig{AVD: "Pixel_10", Port: 5554, EmulatorPath: "/nonexistent/emulator"}, "", "")
	_, err := e.ensureBooted(context.Background())
	if err == nil || !strings.Contains(err.Error(), "wait for it to finish booting") {
		t.Fatalf("err = %v, want it to say the running AVD is still booting", err)
	}
}

// Pixel_10 is Android Studio's, with its window. acmechat_blockstore runs the
// headless qemu, and Pixel_10_Pro is still only the launcher, which says
// nothing about the window qemu will have.
func TestHeadlessAVDsReadsTheQemuBinary(t *testing.T) {
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) { return parseProcesses(psSample), nil }
	t.Cleanup(func() { listProcesses = restore })

	got := HeadlessAVDs(context.Background())
	if len(got) != 1 || !got["acmechat_blockstore"] {
		t.Fatalf("HeadlessAVDs = %v, want only acmechat_blockstore", got)
	}
}

func TestQemuAVDCountsNoWindowOnTheWindowedBinary(t *testing.T) {
	name, headless := qemuAVD([]string{"/sdk/qemu-system-aarch64", "-avd", "Pixel_9", "-no-window"})
	if name != "Pixel_9" || !headless {
		t.Fatalf("qemuAVD = %q, %v; want Pixel_9, true", name, headless)
	}
}

// The argv qemu read when loupe booted a throwaway AVD with its window hidden.
// Missing it would keep every AVD this server boots out of the idle pause and
// shutdown.
func TestQemuAVDCountsAHiddenWindowAsHeadless(t *testing.T) {
	name, headless := qemuAVD(strings.Fields("/Users/me/Library/Android/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd loupe_fps -port 5600 -gpu host -qt-hide-window -no-audio -snapshot loupe-warm -no-snapshot-save -no-boot-anim"))
	if name != "loupe_fps" || !headless {
		t.Fatalf("qemuAVD = %q, %v; want loupe_fps, true", name, headless)
	}
}

func TestRunningAVDsReadsPidPortAndFlags(t *testing.T) {
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) {
		return parseProcesses(psSample + `80001 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd loupe_fresh -port 5560 -no-window -no-snapshot-save
`), nil
	}
	t.Cleanup(func() { listProcesses = restore })

	got := RunningAVDs(context.Background())

	want := map[string]RunningAVD{
		// Studio's: windowed, no -port, saves on exit.
		"Pixel_10": {PID: 96811, SavesOnExit: true},
		// The launcher's, headless, saves on exit.
		"acmechat_blockstore": {PID: 56314, Port: 5556, Headless: true, SavesOnExit: true},
		// loupe's own boot: headless and discarding its exit snapshot.
		"loupe_fresh": {PID: 80001, Port: 5560, Headless: true},
	}
	if len(got) != len(want) {
		t.Errorf("got %d AVDs %v, want %d: the launcher line and vim are not emulators", len(got), got, len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %+v, want %+v", name, got[name], w)
		}
	}
}

// A launcher and the qemu it started, as `ps -o pid=,ppid=,args=` prints them.
const psLauncherAndChild = `  501     1 /usr/libexec/logd
70002   900 /sdk/emulator/emulator -avd Pixel_10_Pro -port 5558 -no-snapshot-save
70010 70002 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd Pixel_10_Pro -port 5558 -no-window -no-snapshot-save
80001     1 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64 -avd other -port 5560
  bad   row /sdk/emulator/emulator -avd Pixel_10_Pro
`

func TestParseProcessTableReadsTheParent(t *testing.T) {
	ps := parseProcessTable(psLauncherAndChild)
	if len(ps) != 4 {
		t.Fatalf("parsed %d rows, want 4 (the row with no pid dropped): %+v", len(ps), ps)
	}
	if ps[2].pid != 70010 || ps[2].ppid != 70002 || !strings.HasSuffix(ps[2].args[0], "qemu-system-aarch64-headless") {
		t.Errorf("qemu row = %+v, want pid 70010 under 70002 with its binary first", ps[2])
	}
}

// What Stop knows about an AVD's process comes from one read of the table:
// two reads can straddle an exit and describe two different emulators.
func TestReadAVDProcTakesOneSnapshot(t *testing.T) {
	restore := listProcesses
	t.Cleanup(func() { listProcesses = restore })
	reads := 0
	listProcesses = func(context.Context) ([]process, error) {
		reads++
		return parseProcessTable(psLauncherAndChild), nil
	}
	got := readAVDProc(context.Background(), "Pixel_10_Pro")
	if reads != 1 {
		t.Errorf("read the process table %d times, want 1", reads)
	}
	if !got.read || got.pid != 70002 || got.launcher != 70002 || got.qemu.PID != 70010 || got.qemuParent != 70002 || got.qemu.SavesOnExit {
		t.Errorf("readAVDProc = %+v, want launcher 70002 with qemu 70010 as its child, not saving on exit", got)
	}
	if other := readAVDProc(context.Background(), "other"); other.launcher != 0 || other.qemu.PID != 80001 || !other.qemu.SavesOnExit {
		t.Errorf("readAVDProc(other) = %+v, want qemu 80001 alone, saving on exit", other)
	}
	if none := readAVDProc(context.Background(), "absent"); !none.read || none.pid != 0 {
		t.Errorf("readAVDProc(absent) = %+v, want a read that found nothing", none)
	}

	listProcesses = func(context.Context) ([]process, error) { return nil, errors.New("ps: no") }
	if failed := readAVDProc(context.Background(), "Pixel_10_Pro"); failed.read || failed.pid != 0 {
		t.Errorf("readAVDProc on an unreadable table = %+v, want nothing read", failed)
	}
}
