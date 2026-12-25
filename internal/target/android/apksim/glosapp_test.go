package apksim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	glosAppTree = `{"windows":[{"title":"com.example.app/com.example.app.Main","activity":".Main","state":"resumed","focused":true}]}`
	glosBadging = "package: name='com.example.app' versionCode='7' versionName='1.2'"
)

// glosStats is a `stats` reply as apksim 0.101.0 gives it. The data path has a
// space in it, as it does under macOS's Application Support.
func glosStats(pid int) string {
	return fmt.Sprintf("frames=3 heapUsedMb=17 footprintMb=87 cpuMs=1734 pid=%d data=/home/u/Application Support/apksim/cache/data/com.example.app/instance-1 clockAheadMs=-122 lastDown=none", pid)
}

// deadPID is the id of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.ProcessState.Pid()
}

// fakeGlosApp is a GlosTarget whose apksim is a script naming a fake control
// port and whose aapt2 is a script printing the APK file, so a test changes
// what aapt2 would read by writing the APK. The control port answers `stats`
// with this test process's id until a test sets another.
type fakeGlosApp struct {
	*GlosTarget
	ctl *fakeGlosControl
}

// newFakeGlosApp returns a stopped row. onBoot is shell the fake apksim runs
// before it offers its control port.
func newFakeGlosApp(t *testing.T, tree, onBoot string) *fakeGlosApp {
	t.Helper()
	ctl := newFakeGlosControl(t, map[string]string{"ui": tree, "stats": glosStats(os.Getpid())})
	port := ctl.ln.Addr().(*net.TCPAddr).Port
	dir := t.TempDir()
	// The file is named for a package it does not hold.
	apk := filepath.Join(dir, "com.example.fromfilename.apk")
	writeGlosFile(t, apk, glosBadging+"\n", 0o644)
	bin := filepath.Join(dir, "apksim")
	writeGlosFile(t, bin, fmt.Sprintf("#!/bin/sh\n%s\necho '[apksim] control port %d'\nexec sleep 60\n", onBoot, port), 0o755)
	aapt2 := filepath.Join(dir, "aapt2")
	writeGlosFile(t, aapt2, "#!/bin/sh\ncat \"$3\"\n", 0o755)
	g := NewGlosTarget("com.example.fromfilename", apk, bin, aapt2)
	t.Cleanup(func() { _ = g.Stop(context.Background()) })
	return &fakeGlosApp{GlosTarget: g, ctl: ctl}
}

func writeGlosFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeGlosApp) boot(t *testing.T) {
	t.Helper()
	if err := f.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// restart is the app's process being replaced by pid, as apksim does when an
// app restarts itself.
func (f *fakeGlosApp) restart(pid int) { f.ctl.set("stats", glosStats(pid)) }

func (f *fakeGlosApp) replaceAPK(t *testing.T, badging string) {
	t.Helper()
	writeGlosFile(t, f.APK(), badging+"\n", 0o644)
}

func (f *fakeGlosApp) wantApp(t *testing.T, want target.App) {
	t.Helper()
	got, err := f.ForegroundApp(t.Context())
	if err != nil || *got != want {
		t.Fatalf("ForegroundApp = %+v, %v; want %+v", got, err, want)
	}
}

func (f *fakeGlosApp) wantApps(t *testing.T, want ...target.InstalledApp) {
	t.Helper()
	got, err := f.InstalledApps(t.Context())
	if err != nil || got == nil || !slices.Equal(got, want) {
		t.Fatalf("InstalledApps = %#v, %v; want %+v", got, err, want)
	}
}

func TestGlosRunningApp(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	pid := os.Getpid()
	f.wantApp(t, target.App{Package: "com.example.app", Activity: "com.example.app.Main", PID: pid, VersionName: "1.2", VersionCode: 7})
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
	if got, err := f.AppPID(t.Context(), "com.example.app"); err != nil || got != pid {
		t.Fatalf("AppPID = %d, %v; want %d", got, err, pid)
	}
	if _, err := f.AppPID(t.Context(), "com.example.other"); !errors.Is(err, target.ErrAppNotRunning) {
		t.Fatalf("another package: err = %v, want ErrAppNotRunning", err)
	}
	if _, err := f.AppPID(t.Context(), "x; rm"); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("bad name: err = %v, want ErrBadLaunchName", err)
	}
}

// The process is the one `stats` on the control port names, not the launcher
// Loupe started, which a warm standby leaves waiting.
func TestGlosPIDIsWhatStatsNames(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.restart(os.Getppid())
	f.boot(t)
	if got, err := f.AppPID(t.Context(), "com.example.app"); err != nil || got != os.Getppid() {
		t.Fatalf("AppPID = %d, %v; want %d", got, err, os.Getppid())
	}
}

// A process that exited between the request and the answer is not reported,
// and the launcher's id does not stand in for it.
func TestGlosDeadPIDIsNotReported(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	f.restart(deadPID(t))
	if _, err := f.AppPID(t.Context(), "com.example.app"); !errors.Is(err, target.ErrAppNotRunning) {
		t.Fatalf("AppPID: err = %v, want ErrAppNotRunning", err)
	}
	got, err := f.ForegroundApp(t.Context())
	if err != nil || got.PID != 0 {
		t.Fatalf("ForegroundApp = %+v, %v; want no pid", got, err)
	}
}

// An apksim that does not put pid in `stats` leaves the pid out, and AppPID
// says the lookup failed, not that the app is stopped.
func TestGlosStatsWithoutPID(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.ctl.set("stats", "frames=3 heapUsedMb=17")
	f.boot(t)
	got, err := f.ForegroundApp(t.Context())
	if err != nil || got.PID != 0 || got.VersionName != "1.2" {
		t.Fatalf("ForegroundApp = %+v, %v; want no pid, versions kept", got, err)
	}
	if _, err := f.AppPID(t.Context(), "com.example.app"); err == nil || errors.Is(err, target.ErrAppNotRunning) {
		t.Fatalf("AppPID: err = %v, want a lookup error", err)
	}
}

func TestGlosVersionsAreThoseAtBoot(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	writeGlosFile(t, f.APK(), "package: name='com.example.app' versionCode='8' versionName='2.0'\n", 0o644)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
	got, err := f.ForegroundApp(t.Context())
	if err != nil || got.VersionName != "1.2" || got.VersionCode != 7 {
		t.Fatalf("ForegroundApp = %+v, %v; want the versions from boot", got, err)
	}
}

// Which file the instance loaded is not known, so neither version is given.
func TestGlosNoVersionsWhenTheAPKChangesDuringBoot(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, `for a; do apk=$a; done; echo "package: name='com.example.app' versionCode='80' versionName='20.0'" > "$apk"`)
	f.boot(t)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
}

func TestGlosWithoutAAPT2LeavesVersionsOut(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.aapt2 = ""
	f.boot(t)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
	f.wantApp(t, target.App{Package: "com.example.app", Activity: "com.example.app.Main", PID: os.Getpid()})
}

// An app sent to the background is still the one running.
func TestGlosBackgroundedApp(t *testing.T) {
	for name, tree := range map[string]string{
		"stopped activity": `{"windows":[{"title":"com.example.app/.Main","state":"stopped"}]}`,
		"no window":        `{"windows":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGlosApp(t, tree, "")
			f.boot(t)
			if got, err := f.ForegroundApp(t.Context()); err == nil {
				t.Fatalf("ForegroundApp = %+v, want an error", got)
			}
			f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
			if _, err := f.AppPID(t.Context(), "com.example.app"); err != nil {
				t.Fatalf("AppPID: %v", err)
			}
		})
	}
}

func TestGlosStoppedNamesNoApp(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.wantApps(t)
	if got, err := f.ForegroundApp(t.Context()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("ForegroundApp = %+v, %v; want ErrNotRunning", got, err)
	}
	if _, err := f.AppPID(t.Context(), "com.example.fromfilename"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("AppPID: %v, want ErrNotRunning", err)
	}
	if s := f.BootStatus(t.Context()).State; s != "stopped" {
		t.Fatalf("state = %q: a read booted the instance", s)
	}
}

// An app that restarts its own process is relaunched from the same path. If
// the file was replaced since boot, the new process runs other code, so the
// versions and the package read at boot are no longer its.
func TestGlosVersionsLeaveAfterASelfRestartOnAReplacedAPK(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	f.replaceAPK(t, "package: name='com.example.app' versionCode='8' versionName='2.0'")
	// Same process: it is still the code that booted.
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
	f.restart(os.Getppid())
	// Twice: the second read must not find the boot versions again.
	for range 2 {
		f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
		f.wantApp(t, target.App{Package: "com.example.app", Activity: "com.example.app.Main", PID: os.Getppid()})
	}
	// Being back on the first process's id (ids are reused) does not make it
	// the booted code.
	f.restart(os.Getpid())
	f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
}

// A restart that ran the same file leaves the boot versions true.
func TestGlosVersionsStayAfterASelfRestartOnTheSameAPK(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	f.restart(os.Getppid())
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
	// A file replaced under the new process is no more its code than it was
	// the first one's.
	f.replaceAPK(t, "package: name='com.example.app' versionCode='8' versionName='2.0'")
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
}

// With no window, the package falls back to the APK's own, which a restart on
// a replaced file makes unknown.
func TestGlosPackageFromTheAPKIsNotKeptAfterASelfRestart(t *testing.T) {
	f := newFakeGlosApp(t, `{"windows":[]}`, "")
	f.boot(t)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app", VersionName: "1.2", VersionCode: 7})
	f.replaceAPK(t, "package: name='com.example.other' versionCode='8' versionName='2.0'")
	f.restart(os.Getppid())
	f.wantApps(t)
}

// Without aapt2 the package is known only while the app has a window. After it
// goes to the background the last one seen stands, until the process changes.
func TestGlosBackgroundedAppWithoutAAPT2KeepsItsPackage(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.aapt2 = ""
	f.boot(t)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
	f.ctl.set("ui", `{"windows":[]}`)
	f.wantApps(t, target.InstalledApp{Package: "com.example.app"})
	if _, err := f.AppPID(t.Context(), "com.example.app"); err != nil {
		t.Fatalf("AppPID: %v", err)
	}
	f.restart(os.Getppid())
	f.wantApps(t)
}

func TestGlosRunningPackageIsSafeToReadConcurrently(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.aapt2 = ""
	f.boot(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				f.ctl.set("ui", `{"windows":[]}`)
			} else {
				f.ctl.set("ui", glosAppTree)
			}
			if _, err := f.InstalledApps(t.Context()); err != nil {
				t.Error(err)
			}
			f.restart(os.Getpid())
		}()
	}
	wg.Wait()
}
