//go:build !windows

package apksim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// testPackages is a packages.json in apksim's shape: an app with a MAIN
// LAUNCHER activity listed after a plain one, an app with only a MAIN one,
// an app with none, and the framework package.
const testPackages = `{"version":1,"packages":[
 {"packageName":"run.handset.porchlight","uid":10000,"versionCode":3,"versionName":"1.2","label":"Porchlight",
  "activities":[{"name":"android.app.AppDetailsActivity","exported":true,"main":false,"launcher":false},
                {"name":"run.handset.porchlight.MainActivity","exported":true,"main":true,"launcher":true}]},
 {"packageName":"android","label":"Android System","activities":[]},
 {"packageName":"com.example.service","versionCode":1,"label":"Service","activities":[{"name":"com.example.service.Settings","main":false,"launcher":false}]},
 {"packageName":"com.example.alpha","versionCode":7,"versionName":"7.0",
  "activities":[{"name":"com.example.alpha.Entry","main":true,"launcher":false}]}
]}`

// withPackages points a's store at a fresh run root and writes body as its
// sandbox's packages.json; an empty body writes no file.
func withPackages(t *testing.T, a *Target, body string) {
	t.Helper()
	a.rt.cfg.Store.RunRoot = t.TempDir()
	if body == "" {
		return
	}
	dir := filepath.Dir(a.packagesPath())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.packagesPath(), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledAppsReadsPackagesJSON(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	withPackages(t, a, testPackages)

	apps, err := a.InstalledApps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []target.InstalledApp{
		{Package: "com.example.alpha", VersionName: "7.0", VersionCode: 7, Launchable: true},
		{Package: "com.example.service", Label: "Service", VersionCode: 1},
		{Package: "run.handset.porchlight", Label: "Porchlight", VersionName: "1.2", VersionCode: 3, Launchable: true},
	}
	if !reflect.DeepEqual(apps, want) {
		t.Errorf("apps = %+v\nwant %+v", apps, want)
	}
	if cmds := srv.commands(); len(cmds) != 0 {
		t.Errorf("listing sent %q over control, want nothing", cmds)
	}
}

// A sandbox before its first install has no packages.json: no apps, not an
// error, and an empty list rather than nil so it encodes as [].
func TestInstalledAppsWithoutPackagesJSON(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	withPackages(t, a, "")

	apps, err := a.InstalledApps(context.Background())
	if err != nil || apps == nil || len(apps) != 0 {
		t.Fatalf("apps = %#v, err %v; want an empty list", apps, err)
	}
}

func TestInstalledAppsBadJSON(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	withPackages(t, a, `{"packages":[`)
	if _, err := a.InstalledApps(context.Background()); err == nil {
		t.Fatal("want an error for a packages.json that does not parse")
	}
}

// A package-only launch starts the MAIN LAUNCHER activity packages.json
// lists, over control like any other launch.
func TestLaunchPackageOnlyResolvesTheLauncher(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	withPackages(t, a, testPackages)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	if err := a.CheckLaunch("run.handset.porchlight", ""); err != nil {
		t.Fatalf("CheckLaunch: %v", err)
	}
	res, err := a.Launch(context.Background(), "run.handset.porchlight", "")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	const component = "run.handset.porchlight/run.handset.porchlight.MainActivity"
	if res.Activity != component {
		t.Errorf("component = %q, want %q", res.Activity, component)
	}
	if !contains(srv.commands(), "am start -n "+component) {
		t.Errorf("commands = %q, want am start -n %s", srv.commands(), component)
	}

	// Only a MAIN activity: that one, as apksim's own launch picks.
	if res, err := a.Launch(context.Background(), "com.example.alpha", ""); err != nil || res.Activity != "com.example.alpha/com.example.alpha.Entry" {
		t.Errorf("MAIN only: %+v, %v", res, err)
	}
}

func TestLaunchPackageOnlyErrors(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	withPackages(t, a, testPackages)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	if _, err := a.Launch(context.Background(), "com.example.missing", ""); !errors.Is(err, target.ErrAppNotInstalled) {
		t.Errorf("not installed: %v, want ErrAppNotInstalled", err)
	}
	if _, err := a.Launch(context.Background(), "com.example.service", ""); !errors.Is(err, android.ErrNoLaunchActivity) {
		t.Errorf("no launcher: %v, want ErrNoLaunchActivity", err)
	}
	for _, cmd := range srv.commands() {
		if strings.HasPrefix(cmd, "am start") {
			t.Errorf("sent %q for a launch with no activity to start", cmd)
		}
	}

	// Stopped: the not-running error, before packages.json is read.
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if _, err := a.Launch(context.Background(), "com.example.missing", ""); !errors.Is(err, ErrNotRunning) {
		t.Errorf("stopped: %v, want ErrNotRunning", err)
	}
}

func windowsReply(payload string) func(int, string) string {
	return func(_ int, cmd string) string {
		if cmd == "windows" {
			return okReply(payload)
		}
		return amReply(0, cmd)
	}
}

// Running with no engine: up and idle, an empty App rather than an error.
func TestForegroundAppIdle(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	app, err := a.ForegroundApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if *app != (target.App{}) {
		t.Errorf("app = %+v, want empty", app)
	}
	if cmds := srv.commands(); len(cmds) != 0 {
		t.Errorf("idle sent %q, want nothing", cmds)
	}
}

func TestForegroundAppFromWindows(t *testing.T) {
	a, _ := newTestAPKSim(t, windowsReply(`{"windows":[
		{"activity":"","shown":true},
		{"activity":"com.example/.Hidden","shown":false,"drawsFinished":3},
		{"activity":"com.example/.Main","shown":true,"drawsFinished":0}]}`))
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	app, err := a.ForegroundApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if app.Package != "com.example" || app.Activity != ".Main" {
		t.Errorf("app = %+v, want com.example/.Main", app)
	}
}

// With the engine not yet accepting, ForegroundApp does not ask (an adb
// launch would hold the turn) and names what the launch sent.
func TestForegroundAppBeforeTheEngineIsUp(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })

	if _, err := a.ForegroundApp(context.Background()); err == nil {
		t.Fatal("want an error before any launch names the app")
	}
	apksimLaunchStateOf(a.proc).send(a.proc.current(), "com.example/.Main")
	app, err := a.ForegroundApp(context.Background())
	if err != nil || app.Package != "com.example" || app.Activity != ".Main" {
		t.Fatalf("app = %+v, err %v; want com.example/.Main", app, err)
	}
	if cmds := srv.commands(); len(cmds) != 0 {
		t.Errorf("sent %q before the engine was up", cmds)
	}

	// A launch sent on an earlier run names nothing on this one.
	a.proc.mu.Lock()
	a.proc.run = &apksimRun{listening: true, port: 5600}
	a.proc.mu.Unlock()
	if _, err := a.ForegroundApp(context.Background()); err == nil {
		t.Error("an earlier run's launch named the app")
	}
}

// Up with no shown window yet, the last launch names the app.
func TestForegroundAppNoWindowFallsBackToTheLaunch(t *testing.T) {
	a, _ := newTestAPKSim(t, windowsReply(`{"windows":[]}`))
	withPackages(t, a, testPackages)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	if _, err := a.Launch(context.Background(), "run.handset.porchlight", ""); err != nil {
		t.Fatal(err)
	}
	app, err := a.ForegroundApp(context.Background())
	if err != nil || app.Package != "run.handset.porchlight" || app.Activity != "run.handset.porchlight.MainActivity" {
		t.Fatalf("app = %+v, err %v", app, err)
	}
}

// A window that names a bare class resolves through packages.json.
func TestForegroundAppBareClass(t *testing.T) {
	a, _ := newTestAPKSim(t, windowsReply(`{"windows":[{"activity":"run.handset.porchlight.MainActivity","shown":true}]}`))
	withPackages(t, a, testPackages)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	app, err := a.ForegroundApp(context.Background())
	if err != nil || app.Package != "run.handset.porchlight" || app.Activity != "run.handset.porchlight.MainActivity" {
		t.Fatalf("app = %+v, err %v", app, err)
	}
}

// A request context cancelled mid-reply does not reach the shared control
// connection: the read still answers, and the connection is not redialed.
func TestForegroundAppIgnoresACancelledRequest(t *testing.T) {
	a, srv := newTestAPKSim(t, func(_ int, cmd string) string {
		if cmd == "windows" {
			time.Sleep(100 * time.Millisecond)
			return okReply(`{"windows":[{"activity":"com.example/.Main","shown":true}]}`)
		}
		return okReply("")
	})
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if app, err := a.ForegroundApp(ctx); err != nil || app.Package != "com.example" {
		t.Fatalf("app = %+v, err %v", app, err)
	}
	if _, err := a.ForegroundApp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := srv.conns.Load(); n != 1 {
		t.Errorf("control dialed %d times, want 1", n)
	}
}

func TestForegroundAppStopped(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if _, err := a.ForegroundApp(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v, want ErrNotRunning", err)
	}
}

func TestForegroundAppTwoEngines(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{1, 2}, nil })
	if _, err := a.ForegroundApp(context.Background()); err == nil {
		t.Fatal("want an error with two engines")
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
