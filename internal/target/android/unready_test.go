package android

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBootStatusNamesTheSerialFromThePortOfAProcessThisServerDidNotStart(t *testing.T) {
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) {
		return parseProcesses("  777 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd elsewhere -port 5560 -no-window\n"), nil
	}
	t.Cleanup(func() { listProcesses = restore })

	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere"}, "", "")
	st := e.BootStatus(context.Background())

	if st.PID != 777 || !st.ProcessAlive || st.Serial != "emulator-5560" || st.ADBState != "offline" || st.State != BootStateBooting {
		t.Errorf("status %+v, want pid 777 alive, emulator-5560 offline, booting", st)
	}
}

func TestBootStatusReportsHowLongAnEmulatorHasBeenUnready(t *testing.T) {
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) {
		return parseProcesses("  777 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd elsewhere -port 5560 -no-window\n"), nil
	}
	t.Cleanup(func() { listProcesses = restore })

	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.NoteUnready(time.Now().Add(-UnreadyNoteAfter+30*time.Second), 777, "offline")
	if st := e.BootStatus(context.Background()); st.UnreadyForSec != 0 {
		t.Errorf("unreadyForSec %d one half minute short of the limit, want absent", st.UnreadyForSec)
	}

	e.NoteReady()
	e.NoteUnready(time.Now().Add(-3*time.Minute), 777, "offline")
	st := e.BootStatus(context.Background())
	if st.UnreadyForSec < 179 || st.UnreadyForSec > 185 {
		t.Errorf("unreadyForSec %d, want about 180", st.UnreadyForSec)
	}
}

func TestNoteUnreadyRestartsTheClockForANewPid(t *testing.T) {
	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "x"}, "", "")
	t0 := time.Now().Add(-10 * time.Minute)
	e.NoteUnready(t0, 100, "offline")
	e.NoteUnready(time.Now(), 100, "authorizing")
	d, pid, state := e.UnreadyFor(time.Now())
	if d < 9*time.Minute || pid != 100 || state != "authorizing" {
		t.Errorf("same pid: %v %d %q, want the clock kept and the state updated", d, pid, state)
	}
	e.NoteUnready(time.Now(), 200, "offline")
	d, pid, _ = e.UnreadyFor(time.Now())
	if d > time.Second || pid != 200 {
		t.Errorf("new pid: %v %d, want the clock restarted under pid 200", d, pid)
	}
	e.NoteReady()
	if d, _, _ := e.UnreadyFor(time.Now()); d != 0 {
		t.Errorf("after NoteReady: %v, want 0", d)
	}
}

// The row's and the boot error's text is the same sentence, and says the way
// out: shut it down.
func TestEnsureBootedSaysToShutDownAnUnreadyEmulator(t *testing.T) {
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
	e.NoteUnready(time.Now().Add(-5*time.Minute), 96811, "offline")
	_, err := e.ensureBooted(context.Background())
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"Pixel_10 has been running (pid 96811)", "adb says offline", "POST /api/devices/shutdown?target=avd:Pixel_10"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q does not contain %q", err, want)
		}
	}
	if note := e.UnreadyNote(time.Now()); !strings.Contains(note, "shut it down") {
		t.Errorf("row note %q does not say to shut it down", note)
	}

	// Below the limit the old wording stands.
	e.NoteReady()
	e.NoteUnready(time.Now(), 96811, "offline")
	_, err = e.ensureBooted(context.Background())
	if err == nil || !strings.Contains(err.Error(), "wait for it to finish booting") {
		t.Errorf("err %v, want the wait wording below the limit", err)
	}
	if note := e.UnreadyNote(time.Now()); note != "" {
		t.Errorf("row note %q below the limit, want none", note)
	}
}

func elsewhereProc(t *testing.T) {
	t.Helper()
	restore := listProcesses
	listProcesses = func(context.Context) ([]process, error) {
		return parseProcesses("  777 /sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64-headless -avd elsewhere -port 5560 -no-window\n"), nil
	}
	t.Cleanup(func() { listProcesses = restore })
}

// An attached emulator keeps the DeviceInfo it was synced with, which says
// ready. Once adb lists the same serial offline it is not up.
func TestBootStatusIsNotUpForAnAttachedEmulatorADBNowListsOffline(t *testing.T) {
	elsewhereProc(t)
	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	e.NoteUnready(time.Now().Add(-3*time.Minute), 777, "offline")

	st := e.BootStatus(context.Background())
	if st.State != BootStateBooting || st.ADBState != "offline" || st.UnreadyForSec < 179 {
		t.Errorf("status %+v, want booting, adb offline, unreadyForSec about 180", st)
	}
}

// The advice reaches the callers that would otherwise wait on adb: an
// attached emulator from a cached listing, and one this server is still
// starting.
func TestEnsureBootedSaysToShutDownAnUnreadyEmulatorBeforeAnyWait(t *testing.T) {
	for name, setup := range map[string]func(e *Emulator){
		"cached attached": func(e *Emulator) { e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"}) },
		"live proc": func(e *Emulator) {
			e.proc, e.exited = &exec.Cmd{}, make(chan struct{})
		},
		"detached": func(*Emulator) {},
	} {
		t.Run(name, func(t *testing.T) {
			elsewhereProc(t)
			e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere", Port: 5560, EmulatorPath: "/nonexistent/emulator"}, "", "")
			setup(e)
			e.NoteUnready(time.Now().Add(-5*time.Minute), 777, "offline")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := e.ensureBooted(ctx)
			if err == nil || !strings.Contains(err.Error(), "has been running (pid 777)") || !strings.Contains(err.Error(), "POST /api/devices/shutdown?target=avd:elsewhere") {
				t.Errorf("err %v, want the shut-it-down advice naming pid 777", err)
			}
		})
	}
}

// A mark made under another pid is about a process that is gone: the advice
// does not name it, and does not blame the process that is there now.
func TestEnsureBootedGivesNoAdviceWhenTheMarkedPidIsNotTheLiveOne(t *testing.T) {
	elsewhereProc(t)
	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere", Port: 5560, EmulatorPath: "/nonexistent/emulator"}, "", "")
	e.NoteUnready(time.Now().Add(-5*time.Minute), 555, "offline")
	_, err := e.ensureBooted(context.Background())
	if err == nil || strings.Contains(err.Error(), "has been running") || strings.Contains(err.Error(), "555") {
		t.Errorf("err %v, want the wait wording with no advice about pid 555", err)
	}
}

// Loupe pauses an idle emulator through the console, so adb keeps listing it
// `device`. A stale mark on it gives no advice, and boot status is not
// downgraded.
func TestEnsureBootedGivesNoAdviceToAPausedEmulatorAdbListsReady(t *testing.T) {
	elsewhereProc(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "adb")
	script := "#!/bin/sh\ncase \"$*\" in\n  devices*) printf 'List of devices attached\\nemulator-5560\\tdevice transport_id:3\\n' ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e := NewEmulator(ADB{Path: bin}, EmulatorConfig{AVD: "elsewhere", Port: 5560}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	e.pause.paused.Store(true)
	e.NoteUnready(time.Now().Add(-5*time.Minute), 777, "offline")

	if err := e.unreadyErr(context.Background()); err != nil {
		t.Errorf("unreadyErr = %v, want none: adb lists the paused emulator ready", err)
	}
	if st := e.BootStatus(context.Background()); st.State != BootStateUp {
		t.Errorf("state %q, want up", st.State)
	}
}

// scriptADB is a fake adb that runs body as the arms of a case on its
// arguments, after appending them to the log file it returns.
func scriptADB(t *testing.T, body string) (ADB, string) {
	t.Helper()
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "adb"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncase \"$*\" in\n" + body + "\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: bin}, log
}

// adb answered, and the serial is not in its list: the attachment is from a
// listing that no longer holds, so the emulator is not up. `absent` is a
// fact here, not a failed probe.
func TestBootStatusIsNotUpForAnAttachedEmulatorADBNoLongerLists(t *testing.T) {
	elsewhereProc(t)
	adb, _ := scriptADB(t, "  devices*) echo 'List of devices attached' ;;")
	e := NewEmulator(adb, EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})

	st := e.BootStatus(context.Background())
	if st.State != BootStateBooting || st.ADBState != "absent" {
		t.Errorf("status %+v, want booting with adb absent", st)
	}
}

// adb did not answer: that says nothing about the emulator, so the
// attachment stands and no adb state is reported.
func TestBootStatusBelievesTheAttachmentWhenTheListingFails(t *testing.T) {
	elsewhereProc(t)
	adb, _ := scriptADB(t, "  devices*) exit 1 ;;")
	e := NewEmulator(adb, EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})

	st := e.BootStatus(context.Background())
	if st.State != BootStateUp || st.ADBState != "" {
		t.Errorf("status %+v, want up with no adb state", st)
	}
}

// A VM loupe paused is up whatever adb lists for it, and is not given an
// unready time.
func TestBootStatusIsUpForAPausedEmulatorADBListsOffline(t *testing.T) {
	elsewhereProc(t)
	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
	e.pause.paused.Store(true)
	e.NoteUnready(time.Now().Add(-3*time.Minute), 777, "offline")

	st := e.BootStatus(context.Background())
	if st.State != BootStateUp || st.UnreadyForSec != 0 {
		t.Errorf("status %+v, want up with no unreadyForSec", st)
	}
}

// unreadyForSec is about the process and the state in the same answer. A
// mark made under another pid is a replaced process's time, and one on an
// emulator adb no longer lists as not ready is stale.
func TestBootStatusGivesNoUnreadyTimeToAnotherProcessOrAnotherState(t *testing.T) {
	elsewhereProc(t)
	marked := time.Now().Add(-3 * time.Minute)

	e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.NoteUnready(marked, 555, "offline")
	if st := e.BootStatus(context.Background()); st.PID != 777 || st.State != BootStateBooting || st.UnreadyForSec != 0 {
		t.Errorf("mark under pid 555: status %+v, want pid 777 booting with no unreadyForSec", st)
	}

	adb, _ := scriptADB(t, "  devices*) echo 'List of devices attached' ;;")
	e = NewEmulator(adb, EmulatorConfig{AVD: "elsewhere"}, "", "")
	e.NoteUnready(marked, 777, "offline")
	if st := e.BootStatus(context.Background()); st.ADBState != "absent" || st.State != BootStateBooting || st.UnreadyForSec != 0 {
		t.Errorf("no longer listed: status %+v, want booting, adb absent, no unreadyForSec", st)
	}
}

// adb can list a VM loupe paused as offline. A mark left from before the
// pause gets no advice, attached or not: attached, the open goes on to wake
// it.
func TestEnsureBootedGivesNoAdviceToAPausedEmulatorADBListsOffline(t *testing.T) {
	t.Run("detached", func(t *testing.T) {
		elsewhereProc(t)
		e := NewEmulator(offlineADB(t), EmulatorConfig{AVD: "elsewhere", Port: 5560}, "", "")
		e.pause.paused.Store(true)
		e.NoteUnready(time.Now().Add(-5*time.Minute), 777, "offline")
		if st := e.BootStatus(context.Background()); st.State != BootStateBooting || st.ADBState != "offline" || st.PID != 777 {
			t.Fatalf("status %+v, want booting, offline, pid 777: the probe alone would give the advice", st)
		}
		if err := e.unreadyErr(context.Background()); err != nil {
			t.Errorf("unreadyErr = %v, want none for a paused emulator", err)
		}
	})
	t.Run("attached", func(t *testing.T) {
		elsewhereProc(t)
		adb, log := scriptADB(t, "  devices*) printf 'List of devices attached\\nemulator-5560\\toffline transport_id:3\\n' ;;\n"+
			"  *\"emu avd start\"*) echo OK ;;")
		e := NewEmulator(adb, EmulatorConfig{AVD: "elsewhere", Port: 5560, EmulatorPath: "/nonexistent/emulator"}, "", "")
		e.Attach(DeviceInfo{Serial: "emulator-5560", State: "device"})
		e.pause.paused.Store(true)
		e.NoteUnready(time.Now().Add(-5*time.Minute), 777, "offline")

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := e.ensureBooted(ctx)
		if err != nil && strings.Contains(err.Error(), "shut it down") {
			t.Errorf("err %v, want no shutdown advice", err)
		}
		calls, _ := os.ReadFile(log)
		if !strings.Contains(string(calls), "emu avd start") {
			t.Errorf("adb saw %q, want the resume", calls)
		}
		if e.Paused() {
			t.Error("still paused after the open")
		}
	})
}
