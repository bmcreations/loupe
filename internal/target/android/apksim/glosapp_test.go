package apksim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	glosAppTree = `{"windows":[{"title":"com.example.app/com.example.app.Main","activity":".Main","state":"resumed","focused":true}]}`
	glosBadging = "package: name='com.example.app' versionCode='7' versionName='1.2'"
)

// fakeGlosApp is a GlosTarget whose apksim is a script naming a fake control
// port and whose aapt2 is a script printing the APK file, so a test changes
// what aapt2 would read by writing the APK.
type fakeGlosApp struct {
	*GlosTarget
	port  int
	state string
}

// newFakeGlosApp returns a stopped row. onBoot is shell the fake apksim runs
// before it offers its control port.
func newFakeGlosApp(t *testing.T, tree, onBoot string) *fakeGlosApp {
	t.Helper()
	f := newFakeGlosControl(t, map[string]string{"ui": tree})
	port := f.ln.Addr().(*net.TCPAddr).Port
	dir, state := t.TempDir(), t.TempDir()
	t.Setenv("APKSIM_HOME", state)
	// The file is named for a package it does not hold.
	apk := filepath.Join(dir, "com.example.fromfilename.apk")
	writeGlosFile(t, apk, glosBadging+"\n", 0o644)
	bin := filepath.Join(dir, "apksim")
	writeGlosFile(t, bin, fmt.Sprintf("#!/bin/sh\n%s\necho '[apksim] control port %d'\nexec sleep 60\n", onBoot, port), 0o755)
	aapt2 := filepath.Join(dir, "aapt2")
	writeGlosFile(t, aapt2, "#!/bin/sh\ncat \"$3\"\n", 0o755)
	g := NewGlosTarget("com.example.fromfilename", apk, bin, aapt2)
	t.Cleanup(func() { _ = g.Stop(context.Background()) })
	return &fakeGlosApp{GlosTarget: g, port: port, state: state}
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

// stateFolder writes apksim's control.port for pid, dated age ago.
func (f *fakeGlosApp) stateFolder(t *testing.T, pid, port int, age time.Duration) {
	t.Helper()
	dir := filepath.Join(f.state, "tmp", strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "control.port")
	writeGlosFile(t, p, strconv.Itoa(port)+"\n", 0o644)
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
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
	pid := f.instance().cmd.Process.Pid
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

// A warm standby runs the app while the launcher waits on it.
func TestGlosPIDIsTheProcessWithTheControlPort(t *testing.T) {
	f := newFakeGlosApp(t, glosAppTree, "")
	f.boot(t)
	launcher := f.instance().cmd.Process.Pid
	// A folder a dead instance left, with the port now ours, and a live
	// instance on another port.
	f.stateFolder(t, os.Getpid(), f.port, time.Hour)
	f.stateFolder(t, os.Getppid(), f.port+1, 0)
	if got := f.instance().pid(); got != launcher {
		t.Fatalf("pid = %d, want the launcher's %d", got, launcher)
	}
	f.stateFolder(t, os.Getpid(), f.port, 0)
	if got := f.instance().pid(); got != os.Getpid() {
		t.Fatalf("pid = %d, want %d", got, os.Getpid())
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
	f.wantApp(t, target.App{Package: "com.example.app", Activity: "com.example.app.Main", PID: f.instance().cmd.Process.Pid})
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
