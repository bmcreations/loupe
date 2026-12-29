package ios

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	fakeHome = "/private/var/mobile/Containers/Data/Application/241849D5"
	fakeApp  = "file:///private/var/containers/Bundle/Application/9C1E/Porchlight.app/"
	team     = "2X56L589EV"
	bundle   = "run.handset.porchlight"
)

// fakePhone stands in for devicectl and one app's data container.
type fakePhone struct {
	t       *testing.T
	mu      sync.Mutex
	files   map[string][]byte // the container, by path relative to home
	pid     int
	running bool
	team    string // the shim copy dyld loads on a probe, "" for none
	notDev  bool   // dyld prints nothing: no get-task-allow
	// appKind is how devicectl lists the app: "" a developer app,
	// "default" only with --include-default-apps, "missing" not at all.
	appKind string
	// appURL is the bundle URL the app list reports, "" for fakeApp: a
	// reinstall moves it. onList runs at each app list, before it answers.
	appURL string
	onList func()
	shims  phoneShims

	appLists [][]string // `device info apps` calls' args
	procList int        // `device info processes` calls

	homes    int        // DYLD_PRINT_ENV launches
	probes   [][]string // DYLD_PRINT_LIBRARIES launches' env
	launches [][]string // real launches' env
	argvs    [][]string // real launches' devicectl args
	signed   []string   // identities codesign was run with
	// onLaunch runs at each real launch, as the app's loader would.
	onLaunch func(f *fakePhone, n int)
	// onHome runs at each DYLD_PRINT_ENV launch, which finds the container.
	onHome func(f *fakePhone)
	// failCopy is the output of a `copy to` that fails, by destination.
	onCopy   func(dst string, data []byte)
	failCopy map[string]string
	copies   []string // destinations of the `copy to` calls that ran
	// raceLaunch is how many of the next real launches fail as devicectl's
	// did on a phone's first launch after a console launch: CoreDeviceError
	// 10004. raced holds their args.
	raceLaunch int
	raced      [][]string
}

// raceOut is what devicectl printed for the first launch after a console
// launch of the same app was killed, on a phone running iOS 27.2.1.
const raceOut = "ERROR: The process identifier of the launched application could not be determined. It may have already terminated. (com.apple.dt.CoreDeviceError error 10004 (0x2714))"

func newFakePhone(t *testing.T) (*Device, *fakePhone) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	f := &fakePhone{t: t, files: map[string][]byte{}, pid: 6000}
	f.shims = phoneShims{key: "build1", teams: map[string]string{}, ids: map[string]string{team: "F91AF585", "ZZZ9999999": "A8FE56FC"}}
	for _, tm := range []string{team, "ZZZ9999999"} {
		p := filepath.Join(tmp, "shim-"+tm)
		os.WriteFile(p, []byte("shim "+tm), 0o644)
		f.shims.teams[tm] = p
	}
	oldDir, oldCtl, oldCon, oldGrace, oldRetry, oldShims, oldSign, oldRace :=
		target.CameraDir, devicectl, devicectlConsole, consoleGrace, markerRetry, phoneShimsFor, codesignSign, launchRaceRetry
	t.Cleanup(func() {
		target.CameraDir, devicectl, devicectlConsole, consoleGrace, markerRetry, phoneShimsFor, codesignSign, launchRaceRetry =
			oldDir, oldCtl, oldCon, oldGrace, oldRetry, oldShims, oldSign, oldRace
	})
	target.CameraDir = func() (string, error) { return filepath.Join(tmp, "camera"), nil }
	devicectl, devicectlConsole = f.run, f.console
	consoleGrace, markerRetry, launchRaceRetry = 0, 0, 0
	phoneShimsFor = func(context.Context) (phoneShims, error) { return f.shims, nil }
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		f.mu.Lock()
		f.signed = append(f.signed, id)
		f.mu.Unlock()
		b, _ := os.ReadFile(path)
		return nil, os.WriteFile(path, append(b, []byte(" signed by "+id)...), 0o644)
	}
	return NewDevice(DeviceInfo{UDID: "00008140-0004583C22D8801C", Name: "bmc-iphone", OSVersion: "27.2"}), f
}

func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func (f *fakePhone) run(_ context.Context, env []string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	verb := strings.Join(args[:min(3, len(args))], " ")
	switch verb {
	case "device copy to":
		dst := flag(args, "--destination")
		f.copies = append(f.copies, dst)
		if out, ok := f.failCopy[dst]; ok {
			return []byte(out), errors.New("exit status 1")
		}
		switch f.appKind {
		case "missing":
			return []byte("ERROR: ... ContainerLookupErrorDomain error -1."), errors.New("exit status 1")
		case "default":
			return []byte("ERROR: The application is not development-signed."), errors.New("exit status 1")
		}
		b, err := os.ReadFile(flag(args, "--source"))
		if err != nil {
			return nil, err
		}
		f.files[dst] = b
		if f.onCopy != nil {
			f.onCopy(dst, b)
		}
	case "device copy from":
		b, ok := f.files[flag(args, "--source")]
		if !ok {
			return []byte("ERROR: Failed to retrieve the file node"), errors.New("exit status 1")
		}
		return nil, os.WriteFile(flag(args, "--destination"), b, 0o644)
	case "device info apps":
		f.appLists = append(f.appLists, args)
		if f.onList != nil {
			f.onList()
		}
		url := f.appURL
		if url == "" {
			url = fakeApp
		}
		apps := `{"bundleIdentifier":"` + bundle + `","url":"` + strings.TrimSuffix(url, "/") + `"}`
		switch {
		case f.appKind == "missing", f.appKind == "default" && !slices.Contains(args, "--include-default-apps"):
			apps = ""
		}
		return nil, os.WriteFile(flag(args, "-j"), []byte(`{"result":{"apps":[`+apps+`]}}`), 0o644)
	case "device info processes":
		f.procList++
		procs := `{"processIdentifier":1,"executable":"file:///sbin/launchd"}`
		if f.running {
			procs += fmt.Sprintf(`,{"processIdentifier":%d,"executable":"%sPorchlight"}`, f.pid, fakeApp)
		}
		return nil, os.WriteFile(flag(args, "-j"), []byte(`{"result":{"runningProcesses":[`+procs+`]}}`), 0o644)
	case "device process launch":
		if f.appKind == "missing" {
			return []byte("ERROR: The requested application " + bundle + " is not installed."), errors.New("exit status 1")
		}
		if f.raceLaunch > 0 {
			f.raceLaunch--
			f.raced = append(f.raced, args)
			return []byte(raceOut), errors.New("exit status 1")
		}
		f.argvs = append(f.argvs, args)
		f.pid++
		f.running = true
		f.launches = append(f.launches, env)
		if f.onLaunch != nil {
			f.onLaunch(f, len(f.launches))
		}
		return nil, os.WriteFile(flag(args, "-j"), []byte(fmt.Sprintf(`{"result":{"process":{"processIdentifier":%d}}}`, f.pid)), 0o644)
	default:
		f.t.Errorf("unexpected devicectl %v", args)
	}
	return nil, nil
}

// console is a --console launch: dyld's lines for what env asks, then
// devicectl's wait. Stopping it ends the app.
func (f *fakePhone) console(_ context.Context, env []string, line func(string) bool, args ...string) error {
	f.mu.Lock()
	lines := []string{"Launched application with " + bundle + " bundle identifier."}
	switch {
	case slices.Contains(env, "DEVICECTL_CHILD_DYLD_PRINT_ENV=1"):
		f.homes++
		if f.onHome != nil {
			f.onHome(f)
		}
		if !f.notDev {
			lines = append(lines, "dyld[90]: HOME="+fakeHome)
		}
	case slices.Contains(env, "DEVICECTL_CHILD_DYLD_PRINT_LIBRARIES=1"):
		f.probes = append(f.probes, env)
		if f.notDev {
			break
		}
		lines = append(lines, "dyld[91]: <D6C63165-0664-3F00-856B-6E9978A85C27> /usr/lib/libc++.1.dylib")
		if f.team != "" {
			lines = append(lines, "dyld[91]: <BB07FEB0-6050-3F0D-89FE-95BEA8B3F056> "+fakeHome+"/Library/loupecam-"+f.team+".dylib")
		}
	default:
		f.t.Errorf("unexpected console launch env %v", env)
	}
	f.running = false
	f.mu.Unlock()
	for _, l := range append(lines, "Waiting for the application to terminate…") {
		if !line(l) {
			break
		}
	}
	return nil
}

// writePid is the loader writing its pid to rel, as the stub's does.
func writePid(rel string) func(*fakePhone, int) {
	return func(f *fakePhone, _ int) { f.files[rel] = []byte(strconv.Itoa(f.pid)) }
}

func stubExt(t *testing.T) (target.LaunchExtension, []byte) {
	t.Helper()
	dir := t.TempDir()
	loader := filepath.Join(dir, "loader.dylib")
	macho := []byte{0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00, 0x00, 0x01, 'l', 'o', 'a', 'd'}
	conf := filepath.Join(dir, "conf.json")
	if err := os.WriteFile(loader, macho, 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(conf, []byte(`{"a":1}`), 0o644)
	return target.LaunchExtension{
		Name: "stub",
		Env: map[string]string{
			target.InsertLibrariesKey: "@home/Library/stub/loader.dylib",
			"STUB_MARKER":             "@home/Library/stub/loaded",
			"STUB_HOME":               "@home",
			"STUB_URL":                "http://127.0.0.1:18492/@home",
		},
		Files: []target.LaunchFile{
			{Src: loader, Dst: "Library/stub/loader.dylib"},
			{Src: conf, Dst: "Library/stub/conf.json"},
		},
		Marker: "Library/stub/loaded",
	}, macho
}

// The team an install through loupe read off the app is the team, with no
// launch to find it.
func TestPhoneTeamFromInstall(t *testing.T) {
	d, f := newFakePhone(t)
	defer func(g func(context.Context, string) (string, error)) { appBundleID = g }(appBundleID)
	appBundleID = func(context.Context, string) (string, error) { return bundle, nil }
	defer func(g func(context.Context, string, string, string) ([]byte, error)) { devicectlInstall = g }(devicectlInstall)
	devicectlInstall = func(context.Context, string, string, string) ([]byte, error) { return nil, nil }
	defer func(g func(context.Context, string) string) { codesignTeam = g }(codesignTeam)
	var signedApp string
	codesignTeam = func(_ context.Context, app string) string { signedApp = app; return team }

	p := writeZip(t, []zipEntry{{name: "Payload/Porchlight.app/Info.plist", body: "plist"}})
	if _, err := d.InstallApp(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(signedApp) != "Porchlight.app" {
		t.Errorf("codesign read %q", signedApp)
	}
	facts, err := d.AppLaunchFacts(context.Background(), bundle)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Team != team || facts.Platform != target.LaunchIOSDevice || facts.UDID != "00008140-0004583C22D8801C" || facts.IOSVersion != "27.2" {
		t.Errorf("facts = %+v", facts)
	}
	if f.homes != 0 || len(f.probes) != 0 {
		t.Errorf("launched to find the team: %d homes, %d probes", f.homes, len(f.probes))
	}
}

// Without an install record the facts find the team before any extension is
// asked, with a probe that inserts every team's shim copy, and dyld names
// the one it loaded. The launch after it says relaunched, since the app was
// running before the probe stopped it, and probes no more.
func TestPhoneTeamFromProbe(t *testing.T) {
	d, f := newFakePhone(t)
	f.team, f.running = team, true
	ctx := context.Background()
	facts, err := d.AppLaunchFacts(ctx, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Team != team || f.homes != 1 || len(f.probes) != 1 || f.running {
		t.Fatalf("facts %+v after %d homes, %d probes, running %v", facts, f.homes, len(f.probes), f.running)
	}

	ext, _ := stubExt(t)
	f.onLaunch = writePid(ext.Marker)
	res, err := d.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Relaunched {
		t.Error("the app was running, and the launch did not say relaunched")
	}
	if len(f.probes) != 1 {
		t.Fatalf("%d probes", len(f.probes))
	}
	want := "DEVICECTL_CHILD_DYLD_INSERT_LIBRARIES=" + fakeHome + "/Library/loupecam-" + team + ".dylib:" + fakeHome + "/Library/loupecam-ZZZ9999999.dylib"
	if !slices.Contains(f.probes[0], want) {
		t.Errorf("probe env %v lacks %s", f.probes[0], want)
	}
	for _, tm := range []string{team, "ZZZ9999999"} {
		if string(f.files["Library/loupecam-"+tm+".dylib"]) != "shim "+tm {
			t.Errorf("shim for %s not copied", tm)
		}
	}
	if !slices.Equal(f.signed, []string{"F91AF585"}) {
		t.Errorf("signed with %v", f.signed)
	}
	if facts, err := d.AppLaunchFacts(ctx, bundle); err != nil || facts.Team != team {
		t.Errorf("facts after the launch: %+v, %v", facts, err)
	}
	if _, err := d.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext}); err != nil || len(f.probes) != 1 || f.homes != 1 {
		t.Errorf("second launch: %v, %d probes, %d homes", err, len(f.probes), f.homes)
	}
}

// A probe of an app that was not running leaves the launch saying it was
// not relaunched.
func TestPhoneTeamProbeNotRunning(t *testing.T) {
	d, f := newFakePhone(t)
	f.team = team
	ctx := context.Background()
	if facts, err := d.AppLaunchFacts(ctx, bundle); err != nil || facts.Team != team {
		t.Fatalf("facts %+v, %v", facts, err)
	}
	ext, _ := stubExt(t)
	f.onLaunch = writePid(ext.Marker)
	res, err := d.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if res.Relaunched {
		t.Error("relaunched, though the app was not running")
	}
}

// The facts' probe refuses what the launch's would: no identity for the
// app's team, and an app that ignores the environment.
func TestPhoneFactsProbeErrors(t *testing.T) {
	d, _ := newFakePhone(t)
	if _, err := d.AppLaunchFacts(context.Background(), bundle); !errors.Is(err, ErrNoTeam) {
		t.Errorf("no team: err = %v", err)
	}
	d, f := newFakePhone(t)
	f.notDev = true
	if _, err := d.AppLaunchFacts(context.Background(), bundle); !errors.Is(err, ErrNotDevSigned) {
		t.Errorf("not dev-signed: err = %v", err)
	}
}

// A launch whose answers have no Mach-O never needs the team.
func TestPhoneLaunchWithoutMachONoProbe(t *testing.T) {
	d, f := newFakePhone(t)
	conf := filepath.Join(t.TempDir(), "conf.json")
	os.WriteFile(conf, []byte(`{}`), 0o644)
	ext := target.LaunchExtension{Name: "plain", Env: map[string]string{"A": "@home/Documents/conf.json"},
		Files: []target.LaunchFile{{Src: conf, Dst: "Documents/conf.json"}}}
	if _, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext}); err != nil {
		t.Fatal(err)
	}
	if len(f.probes) != 0 || len(f.launches) != 1 {
		t.Errorf("%d probes, %d launches", len(f.probes), len(f.launches))
	}
}

func TestPhoneTeamNone(t *testing.T) {
	d, f := newFakePhone(t)
	ext, _ := stubExt(t)
	_, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if !errors.Is(err, ErrNoTeam) || !strings.Contains(err.Error(), "tried "+team+", ZZZ9999999") {
		t.Fatalf("err = %v", err)
	}
	if len(f.launches) != 0 {
		t.Errorf("%d launches", len(f.launches))
	}
}

func TestPhoneNotDevSigned(t *testing.T) {
	d, f := newFakePhone(t)
	f.notDev = true
	ext, _ := stubExt(t)
	if _, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext}); !errors.Is(err, ErrNotDevSigned) {
		t.Fatalf("err = %v", err)
	}
}

// A probe of an app that ignores the environment hears no dyld line: the
// app is not development-signed, which is not a missing identity.
func TestPhoneProbeNotDevSigned(t *testing.T) {
	d, f := newFakePhone(t)
	f.notDev = true
	_, err := d.probeTeam(context.Background(), bundle, fakeHome, f.shims)
	if !errors.Is(err, ErrNotDevSigned) || errors.Is(err, ErrNoTeam) {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadedShimRE(t *testing.T) {
	for line, want := range map[string]string{
		// Printed by a phone on iOS 27 for the shim it loaded.
		"dyld[76568]: <BB07FEB0-6050-3F0D-89FE-95BEA8B3F056> /private/var/mobile/Containers/Data/Application/29A1132C-C6AC-4AFF-8A51-42528712AA9D/Library/loupecam-2X56L589EV.dylib": "2X56L589EV",
		"dyld[91]: " + fakeHome + "/Library/loupecam-ZZZ9999999.dylib": "ZZZ9999999",
		// The rest are written for the test: lines that name a copy dyld
		// did not load.
		"dyld[91]: terminating because inserted dylib '" + fakeHome + "/Library/loupecam-ZZZ9999999.dylib' could not be loaded: code signature invalid": "",
		"dyld[91]: could not use '" + fakeHome + "/Library/loupecam-ZZZ9999999.dylib' because it is not signed by the app's team":                       "",
		"dyld[91]: <BB07FEB0-6050-3F0D-89FE-95BEA8B3F056> " + fakeHome + "/Library/loupecam-ZZZ9999999.dylib.bak":                                       "",
		"2026-12-02 dyld[91]: " + fakeHome + "/Library/loupecam-ZZZ9999999.dylib":                                                                       "",
	} {
		got := ""
		if m := loadedShimRE.FindStringSubmatch(line); m != nil {
			got = m[1]
		}
		if got != want {
			t.Errorf("%q: team %q, want %q", line, got, want)
		}
	}
}

// The files go in, the Mach-O signed for the app's team; @home becomes
// the container; the marker is emptied before the launch and holds the
// launched pid after it.
func TestPhoneLaunchWithLoaded(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	ext, macho := stubExt(t)
	f.files[ext.Marker] = []byte("4242") // a previous launch's
	var atLaunch []byte
	f.onLaunch = func(f *fakePhone, n int) {
		atLaunch = slices.Clone(f.files[ext.Marker])
		writePid(ext.Marker)(f, n)
	}
	ctx := context.Background()
	res, err := d.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if res.PID != f.pid || res.Relaunched || len(res.With) != 1 {
		t.Fatalf("res = %+v", res)
	}
	w := res.With[0]
	if w.Name != "stub" || w.PID != f.pid || w.Loaded == nil || !*w.Loaded {
		t.Errorf("with = %+v", w)
	}
	if atLaunch == nil || len(atLaunch) != 0 {
		t.Errorf("marker at launch = %q, want emptied", atLaunch)
	}
	if len(f.launches) != 1 {
		t.Fatalf("%d launches", len(f.launches))
	}
	for _, kv := range []string{
		"DEVICECTL_CHILD_DYLD_INSERT_LIBRARIES=" + fakeHome + "/Library/stub/loader.dylib",
		"DEVICECTL_CHILD_STUB_MARKER=" + fakeHome + "/Library/stub/loaded",
		"DEVICECTL_CHILD_STUB_HOME=" + fakeHome,
		"DEVICECTL_CHILD_STUB_URL=http://127.0.0.1:18492/@home",
	} {
		if !slices.Contains(f.launches[0], kv) {
			t.Errorf("launch env %v lacks %s", f.launches[0], kv)
		}
	}
	if got := f.files["Library/stub/loader.dylib"]; !bytes.Equal(got, append(slices.Clone(macho), []byte(" signed by F91AF585")...)) {
		t.Errorf("loader in the container = %q", got)
	}
	if got, _ := os.ReadFile(ext.Files[0].Src); !bytes.Equal(got, macho) {
		t.Errorf("the extension's own loader was changed: %q", got)
	}
	if string(f.files["Library/stub/conf.json"]) != `{"a":1}` {
		t.Errorf("conf = %q", f.files["Library/stub/conf.json"])
	}
	if !slices.Equal(f.signed, []string{"F91AF585"}) {
		t.Errorf("signed with %v", f.signed)
	}

	// The second launch reuses the container and the signed copy.
	if _, err := d.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext}); err != nil {
		t.Fatal(err)
	}
	if f.homes != 1 || len(f.signed) != 1 {
		t.Errorf("%d homes, signed %v", f.homes, f.signed)
	}
}

// A marker that never holds the pid finds the container again and launches
// once more, then reports loaded false without failing.
func TestPhoneLaunchWithNotLoaded(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	f.team = team
	ext, _ := stubExt(t)
	f.onLaunch = func(f *fakePhone, _ int) { f.files[ext.Marker] = []byte("1") } // another process's
	res, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.With[0]; w.Loaded == nil || *w.Loaded {
		t.Errorf("with = %+v", w)
	}
	if len(f.launches) != 2 || f.homes != 2 {
		t.Errorf("%d launches, %d homes", len(f.launches), f.homes)
	}
}

func TestPhoneLaunchWithRetryLoads(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	f.team = team
	ext, _ := stubExt(t)
	f.onLaunch = func(f *fakePhone, n int) {
		if n == 2 {
			writePid(ext.Marker)(f, n)
		}
	}
	res, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.With[0]; w.Loaded == nil || !*w.Loaded || w.PID != f.pid {
		t.Errorf("with = %+v, pid %d", w, f.pid)
	}
	if len(f.launches) != 2 {
		t.Errorf("%d launches", len(f.launches))
	}
}

// The app was reinstalled outside loupe, signed by another team, after
// loupe installed it. dyld skips the loader signed for the old team, and
// the retry finds the new team and signs for it.
func TestPhoneLaunchWithRetryFindsTheTeam(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "ZZZ9999999")
	f.team = team
	ext, _ := stubExt(t)
	f.onLaunch = func(f *fakePhone, n int) {
		if bytes.HasSuffix(f.files["Library/stub/loader.dylib"], []byte("signed by F91AF585")) {
			writePid(ext.Marker)(f, n)
		}
	}
	res, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.With[0]; w.Loaded == nil || !*w.Loaded {
		t.Errorf("with = %+v", w)
	}
	if len(f.launches) != 2 || len(f.probes) != 1 || !slices.Equal(f.signed, []string{"A8FE56FC", "F91AF585"}) {
		t.Errorf("%d launches, %d probes, signed %v", len(f.launches), len(f.probes), f.signed)
	}
}

// An extension with no marker reports no loaded, and is never retried.
func TestPhoneLaunchWithNoMarker(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	ext := target.LaunchExtension{Name: "plain", Env: map[string]string{"A": "@home/Documents"}}
	res, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.With[0]; w.Loaded != nil || w.PID != f.pid {
		t.Errorf("with = %+v", w)
	}
	if len(f.launches) != 1 || !slices.Contains(f.launches[0], "DEVICECTL_CHILD_A="+fakeHome+"/Documents") {
		t.Errorf("launches %v", f.launches)
	}
}

// A staged camera image puts the shim's copies first in the insert list
// and the extension's loader after them.
func TestPhoneLaunchWithCamera(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	img, _ := target.CameraFile(d.cameraName())
	os.MkdirAll(filepath.Dir(img), 0o755)
	if err := os.WriteFile(img, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	ext, _ := stubExt(t)
	f.onLaunch = func(f *fakePhone, n int) {
		writePid(ext.Marker)(f, n)
		writePid(phoneCameraMarker)(f, n)
	}
	res, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		t.Fatal(err)
	}
	if w := res.With[0]; w.Loaded == nil || !*w.Loaded {
		t.Errorf("with = %+v", w)
	}
	want := "DEVICECTL_CHILD_DYLD_INSERT_LIBRARIES=" +
		fakeHome + "/Library/loupecam-" + team + ".dylib:" +
		fakeHome + "/Library/loupecam-ZZZ9999999.dylib:" +
		fakeHome + "/Library/stub/loader.dylib"
	if len(f.launches) != 1 || !slices.Contains(f.launches[0], want) ||
		!slices.Contains(f.launches[0], "DEVICECTL_CHILD_"+target.ReservedLaunchEnv+"="+phoneCameraFile) {
		t.Errorf("launches %v, want %s", f.launches, want)
	}
	if string(f.files[phoneCameraFile]) != "png" {
		t.Errorf("image = %q", f.files[phoneCameraFile])
	}
	if c := d.cam(bundle); c.pid != f.pid {
		t.Errorf("camera pid %d, want %d", c.pid, f.pid)
	}
}

// A Mach-O for an app whose team has no local identity is refused before
// anything reaches the phone.
func TestPhoneLaunchFileNoIdentity(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "OTHER00000")
	ext, _ := stubExt(t)
	_, err := d.LaunchWith(context.Background(), bundle, "", []target.LaunchExtension{ext})
	if !errors.Is(err, ErrNoTeam) {
		t.Fatalf("err = %v", err)
	}
	if len(f.launches) != 0 || len(f.signed) != 0 {
		t.Errorf("%d launches, signed %v", len(f.launches), f.signed)
	}
}

func TestResolveHome(t *testing.T) {
	got := resolveHome(map[string]string{
		"A":                       "@home",
		"B":                       "@home/Library/x",
		"C":                       "@homework",
		"D":                       "x/@home/y",
		"E":                       "",
		target.InsertLibrariesKey: "@home/a.dylib:@home/b.dylib",
	}, "/h")
	want := map[string]string{"A": "/h", "B": "/h/Library/x", "C": "@homework", "D": "x/@home/y", "E": "",
		target.InsertLibrariesKey: "/h/a.dylib:/h/b.dylib"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v", got)
	}
	if resolveHome(nil, "/h") != nil {
		t.Error("nil env")
	}
}

func TestIsMachO(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		b    []byte
		want bool
	}{
		"arm64":        {[]byte{0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0, 0, 1}, true},
		"32-bit":       {[]byte{0xce, 0xfa, 0xed, 0xfe, 0x0c, 0, 0, 0}, true},
		"big-endian":   {[]byte{0xfe, 0xed, 0xfa, 0xcf, 0, 0, 0, 0x0c}, true},
		"universal":    {[]byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 2}, true},
		"universal 64": {[]byte{0xca, 0xfe, 0xba, 0xbf, 0, 0, 0, 2}, true},
		"java class":   {[]byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 52}, false},
		"text":         {[]byte(`{"a":1}`), false},
		"short":        {[]byte{0xcf, 0xfa}, false},
		"empty":        {nil, false},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		os.WriteFile(p, c.b, 0o644)
		if got, err := isMachO(p); err != nil || got != c.want {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	if _, err := isMachO(filepath.Join(dir, "none")); err == nil {
		t.Error("a missing file read as not Mach-O")
	}
}

func TestParseAppURL(t *testing.T) {
	// `devicectl device info apps --bundle-id -j`, devicectl 651, shortened.
	raw := []byte(`{"result":{"apps":[{"bundleIdentifier":"run.handset.porchlight","url":"file:///private/var/containers/Bundle/Application/9C1E/Porchlight.app"}]}}`)
	if got := parseAppURL(raw, bundle); got != fakeApp {
		t.Errorf("got %q", got)
	}
	other := `{"result":{"apps":[{"bundleIdentifier":"com.apple.Maps","url":"file:///Applications/Maps.app"}]}}`
	for _, raw := range []string{`{"result":{"apps":[]}}`, `junk`, other} {
		if got := parseAppURL([]byte(raw), bundle); got != "" {
			t.Errorf("%s: got %q", raw, got)
		}
	}
}

func TestAppRunningOnADeveloperApp(t *testing.T) {
	d, f := newFakePhone(t)
	for _, running := range []bool{false, true} {
		f.running = running
		got, err := d.AppRunning(context.Background(), bundle)
		if err != nil || got != running {
			t.Errorf("running %v: got %v, %v", running, got, err)
		}
	}
	// The URL is remembered: one app list for both checks.
	if len(f.appLists) != 1 || slices.Contains(f.appLists[0], "--include-default-apps") {
		t.Errorf("app lists %v", f.appLists)
	}
}

// An App Store or system app is one devicectl lists only
// with --include-default-apps: not development-signed, found without
// starting it or listing processes.
func TestAppRunningOnADefaultAppIsNotDevSigned(t *testing.T) {
	d, f := newFakePhone(t)
	f.appKind = "default"
	_, err := d.AppRunning(context.Background(), bundle)
	if !errors.Is(err, ErrNotDevSigned) || errors.Is(err, target.ErrAppNotInstalled) {
		t.Errorf("err = %v", err)
	}
	if len(f.appLists) != 2 || !slices.Contains(f.appLists[1], "--include-default-apps") {
		t.Errorf("app lists %v", f.appLists)
	}
	if f.procList != 0 || len(f.launches) != 0 || f.homes != 0 {
		t.Errorf("processes %d, launches %d, probes %d", f.procList, len(f.launches), f.homes)
	}
}

func TestAppRunningOnAMissingAppIsNotInstalled(t *testing.T) {
	d, f := newFakePhone(t)
	f.appKind = "missing"
	_, err := d.AppRunning(context.Background(), bundle)
	if !errors.Is(err, target.ErrAppNotInstalled) || errors.Is(err, ErrNotDevSigned) {
		t.Errorf("err = %v", err)
	}
	if len(f.appLists) != 2 || f.procList != 0 {
		t.Errorf("app lists %v, processes %d", f.appLists, f.procList)
	}
}

func TestParseProcesses(t *testing.T) {
	raw := []byte(`{"result":{"runningProcesses":[{"executable":"file:///sbin/launchd","processIdentifier":1},{"executable":"` + fakeApp + `Porchlight","processIdentifier":6297}]}}`)
	got := parseProcesses(raw)
	if len(got) != 2 || got[1].PID != 6297 || got[1].Executable != fakeApp+"Porchlight" {
		t.Errorf("got %+v", got)
	}
}

// target.CheckAppPath keeps an extension off the camera shim's files, by
// the names this package gives them.
func TestCheckAppPathRefusesTheShimsFiles(t *testing.T) {
	var s phoneShims
	for _, p := range []string{phoneCameraFile, phoneCameraMarker, s.libName(team), strings.ToUpper(s.libName(team))} {
		if err := target.CheckAppPath(p); !errors.Is(err, target.ErrBadAppPath) {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestCopyError(t *testing.T) {
	boom := errors.New("exit status 1")
	for _, c := range []struct {
		verb, out string
		is        error
		want      string
	}{
		{"from", "ERROR: Failed to retrieve the file node for Library/nope/missing (com.apple.dt.CoreDeviceError error 7000 (0x1B58))", fs.ErrNotExist, "Library/x in com.x"},
		{"to", "ERROR: ... ContainerLookupErrorDomain error -1.", target.ErrAppNotInstalled, "com.x"},
		{"from", "ERROR: ... ContainerLookupErrorDomain error -1.", target.ErrAppNotInstalled, "com.x"},
		// Only a copy from can miss its source file.
		{"to", "ERROR: Failed to retrieve the file node for x", nil, "devicectl copy to com.x"},
		{"from", "ERROR: The specified file could not be transferred", nil, "could not be transferred"},
	} {
		err := copyError(c.verb, "com.x", "Library/x", []byte(c.out), boom)
		if c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s %q: %v, want %v", c.verb, c.out, err, c.is)
		}
		if c.is == nil && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, target.ErrAppNotInstalled)) {
			t.Errorf("%s %q: %v, want a plain error", c.verb, c.out, err)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: %v, want %q in it", c.verb, c.out, err, c.want)
		}
	}
}

// A signed copy is reused for the same content, team and identity, signed
// again for a new identity, and dropped once unused for signedCacheAge.
func TestSignedCopyCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := codesignSign
	t.Cleanup(func() { codesignSign = old })
	var signs []string
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		signs = append(signs, id)
		b, _ := os.ReadFile(path)
		return nil, os.WriteFile(path, append(b, []byte(" signed by "+id)...), 0o644)
	}
	src := filepath.Join(t.TempDir(), "loader.dylib")
	os.WriteFile(src, []byte("lib"), 0o644)

	a1, err := signedCopy(t.Context(), src, team, "F91AF5852254")
	if err != nil {
		t.Fatal(err)
	}
	old30 := time.Now().Add(-signedCacheAge - time.Hour)
	os.Chtimes(a1, old30, old30)
	a2, _ := signedCopy(t.Context(), src, team, "F91AF5852254")
	if a2 != a1 || len(signs) != 1 {
		t.Fatalf("same identity: %s then %s, %d signs", a1, a2, len(signs))
	}
	if info, _ := os.Stat(a1); info.ModTime().Before(time.Now().Add(-time.Hour)) {
		t.Errorf("a hit left the copy's time at %v", info.ModTime())
	}

	b, _ := signedCopy(t.Context(), src, team, "A8FE56FC3881")
	if b == a1 || len(signs) != 2 {
		t.Fatalf("new identity reused %s, %d signs", b, len(signs))
	}
	if got, _ := os.ReadFile(b); !strings.HasSuffix(string(got), "signed by A8FE56FC3881") {
		t.Errorf("copy is %q", got)
	}

	// Unused past the age, a1 goes at the next miss.
	os.Chtimes(a1, old30, old30)
	os.WriteFile(src, []byte("lib v2"), 0o644)
	if _, err := signedCopy(t.Context(), src, team, "F91AF5852254"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a1); !os.IsNotExist(err) {
		t.Errorf("old copy kept: %v", err)
	}
	if _, err := os.Stat(b); err != nil {
		t.Errorf("recent copy dropped: %v", err)
	}
}

// A launch with options passes the args after a --, so one that reads as a
// devicectl option reaches the app, and sets the env as given.
func TestPhoneLaunchWithOptions(t *testing.T) {
	d, f := newFakePhone(t)
	f.running = true
	o := target.LaunchOptions{
		Args: []string{"--typing-benchmark", "-j", "/tmp/x", "--"},
		Env:  map[string]string{"BENCH": "@home/x"},
	}
	res, relaunched, err := d.LaunchWithOptions(context.Background(), bundle, "", o)
	if err != nil {
		t.Fatal(err)
	}
	if !relaunched || res.PID != f.pid {
		t.Errorf("res = %+v, relaunched %v", res, relaunched)
	}
	if len(f.argvs) != 1 {
		t.Fatalf("launches %v", f.argvs)
	}
	argv := f.argvs[0]
	if !slices.Contains(argv, "--terminate-existing") {
		t.Errorf("argv %v lacks --terminate-existing", argv)
	}
	i := slices.Index(argv, bundle)
	if want := append([]string{bundle, "--"}, o.Args...); i < 0 || !slices.Equal(argv[i:], want) {
		t.Errorf("argv %v, want it to end %v", argv, want)
	}
	if !slices.Equal(f.launches[0], []string{"DEVICECTL_CHILD_BENCH=@home/x"}) {
		t.Errorf("env %v", f.launches[0])
	}
	if f.homes != 0 {
		t.Errorf("%d launches to find the container, want none", f.homes)
	}
}

// relaunch alone starts a new process, and an app that was not running
// was not relaunched.
func TestPhoneLaunchWithOptionsRelaunchOnly(t *testing.T) {
	d, f := newFakePhone(t)
	_, relaunched, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Relaunch: true})
	if err != nil {
		t.Fatal(err)
	}
	if relaunched || len(f.argvs) != 1 || f.argvs[0][len(f.argvs[0])-1] != bundle ||
		!slices.Contains(f.argvs[0], "--terminate-existing") {
		t.Errorf("relaunched %v, argv %v", relaunched, f.argvs)
	}
}

func TestPhoneLaunchWithOptionsNotInstalled(t *testing.T) {
	d, f := newFakePhone(t)
	f.appKind = "missing"
	_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"-a"}})
	if !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("err = %v, want ErrAppNotInstalled", err)
	}
}

// A staged image puts the camera shim in the relaunched app.
func TestPhoneLaunchWithOptionsCamera(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	img, _ := target.CameraFile(d.cameraName())
	os.MkdirAll(filepath.Dir(img), 0o755)
	if err := os.WriteFile(img, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.onLaunch = writePid(phoneCameraMarker)
	if _, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	if len(f.launches) != 1 || !slices.Contains(f.launches[0], "DEVICECTL_CHILD_A=1") ||
		!slices.Contains(f.launches[0], "DEVICECTL_CHILD_"+target.ReservedLaunchEnv+"="+phoneCameraFile) {
		t.Errorf("launches %v", f.launches)
	}
}

func TestPhoneCheckLaunchOptions(t *testing.T) {
	d, _ := newFakePhone(t)
	for name, o := range map[string]target.LaunchOptions{
		"too many args": {Args: make([]string, 65)},
		"long arg":      {Args: []string{strings.Repeat("a", 1025)}},
		"lower key":     {Env: map[string]string{"bench": "1"}},
		"insert":        {Env: map[string]string{target.InsertLibrariesKey: "@home/x.dylib"}},
	} {
		if err := d.CheckLaunchOptions(o); !errors.Is(err, target.ErrBadLaunchOptions) {
			t.Errorf("%s: err = %v, want ErrBadLaunchOptions", name, err)
		}
	}
	if err := d.CheckLaunchOptions(target.LaunchOptions{Args: []string{"--scroll-benchmark"}, Env: map[string]string{"BENCH": "1"}}); err != nil {
		t.Error(err)
	}
}

// stageImage stages a camera image for d and returns its path.
func stageImage(t *testing.T, d *Device) string {
	t.Helper()
	img, _ := target.CameraFile(d.cameraName())
	os.MkdirAll(filepath.Dir(img), 0o755)
	if err := os.WriteFile(img, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	return img
}

// A launch that cannot copy the shim or the image returns before anything
// stops the app: finding the container and the real launch both use
// --terminate-existing, so a running app keeps its pid.
func TestPhoneLaunchCopyFailsBeforeTerminate(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(f *fakePhone)
		want  string
	}{
		"shim copy fails on the phone": {
			func(f *fakePhone) {
				f.failCopy = map[string]string{"Library/loupecam-" + team + ".dylib": "ERROR: no space"}
			},
			"no space",
		},
		"image copy fails on the phone": {
			func(f *fakePhone) { f.failCopy = map[string]string{phoneCameraFile: "ERROR: image refused"} },
			"image refused",
		},
		"a shim's local file is gone": {
			func(f *fakePhone) { os.Remove(f.shims.teams[team]) },
			"is missing",
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, f := newFakePhone(t)
			stageImage(t, d)
			c.setup(f)
			f.running = true
			pid := f.pid
			_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"-a"}})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q in it", err, c.want)
			}
			if f.homes != 0 || len(f.probes) != 0 || len(f.launches) != 0 || !f.running || f.pid != pid {
				t.Errorf("%d homes, %d probes, %d launches, running %v, pid %d (was %d)", f.homes, len(f.probes), len(f.launches), f.running, f.pid, pid)
			}
		})
	}
}

// The shims and the image are in the container by the time the container is
// found, and a second launch copies no shim again.
func TestPhoneLaunchCopiesBeforeHome(t *testing.T) {
	d, f := newFakePhone(t)
	stageImage(t, d)
	var atHome map[string]string
	f.onHome = func(f *fakePhone) {
		atHome = map[string]string{}
		for k, v := range f.files {
			atHome[k] = string(v)
		}
	}
	f.onLaunch = writePid(phoneCameraMarker)
	ctx := context.Background()
	o := target.LaunchOptions{Args: []string{"-a"}}
	if _, _, err := d.LaunchWithOptions(ctx, bundle, "", o); err != nil {
		t.Fatal(err)
	}
	for _, tm := range []string{team, "ZZZ9999999"} {
		if atHome["Library/loupecam-"+tm+".dylib"] != "shim "+tm {
			t.Errorf("shim for %s not in the container when it was found: %v", tm, atHome)
		}
	}
	if atHome[phoneCameraFile] != "png" {
		t.Errorf("image not in the container when it was found: %v", atHome)
	}
	shimCopies := func() (n int) {
		for _, c := range f.copies {
			if strings.HasPrefix(c, "Library/loupecam-") {
				n++
			}
		}
		return
	}
	if n := shimCopies(); n != 2 {
		t.Fatalf("%d shim copies on the first launch", n)
	}
	if _, _, err := d.LaunchWithOptions(ctx, bundle, "", o); err != nil {
		t.Fatal(err)
	}
	if n := shimCopies(); n != 2 || f.homes != 1 {
		t.Errorf("second launch: %d shim copies, %d homes", n, f.homes)
	}
}

// A copy that fails with the container unknown asks the app list why, so an
// App Store app is still not development-signed and a missing app not
// installed, with no launch.
func TestPhoneLaunchCopyFailureNamesTheApp(t *testing.T) {
	for kind, want := range map[string]error{"default": ErrNotDevSigned, "missing": target.ErrAppNotInstalled} {
		t.Run(kind, func(t *testing.T) {
			d, f := newFakePhone(t)
			stageImage(t, d)
			f.appKind, f.running = kind, true
			_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"-a"}})
			if !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
			if f.homes != 0 || len(f.launches) != 0 || !f.running {
				t.Errorf("%d homes, %d launches, running %v", f.homes, len(f.launches), f.running)
			}
		})
	}
}

// Finding the team copies the shims first too, since the probe that finds it
// is a terminating launch.
func TestAppTeamCopiesBeforeHome(t *testing.T) {
	d, f := newFakePhone(t)
	f.failCopy = map[string]string{"Library/loupecam-" + team + ".dylib": "ERROR: no space"}
	f.running = true
	_, err := d.appTeam(context.Background(), bundle)
	if err == nil || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("err = %v", err)
	}
	if f.homes != 0 || len(f.probes) != 0 || !f.running {
		t.Errorf("%d homes, %d probes, running %v", f.homes, len(f.probes), f.running)
	}
}

// A shim that cannot be signed on this Mac stops the launch before anything
// is copied or launched.
func TestPhoneLaunchSigningFailure(t *testing.T) {
	d, f := newFakePhone(t)
	stageImage(t, d)
	phoneShimsFor = func(context.Context) (phoneShims, error) {
		return phoneShims{}, fmt.Errorf("%w: sign with F91AF585: exit status 1", target.ErrCameraShim)
	}
	f.running = true
	_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"-a"}})
	if !errors.Is(err, target.ErrCameraShim) {
		t.Fatalf("err = %v", err)
	}
	if len(f.copies) != 0 || f.homes != 0 || len(f.launches) != 0 || !f.running {
		t.Errorf("%d copies, %d homes, %d launches, running %v", len(f.copies), f.homes, len(f.launches), f.running)
	}
}

// The first real launch after loupe found the container can fail with
// CoreDeviceError 10004 within 0.2s. The second try, with the same
// arguments, goes through.
func TestPhoneLaunchRetriesA10004(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	stageImage(t, d)
	f.raceLaunch = 1
	f.onLaunch = writePid(phoneCameraMarker)
	r, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"--a"}})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if r.PID != f.pid {
		t.Errorf("pid %d, want %d", r.PID, f.pid)
	}
	if len(f.raced) != 1 || len(f.argvs) != 1 || !slices.Equal(sansJSON(f.raced[0]), sansJSON(f.argvs[0])) {
		t.Errorf("raced %v, launched %v", f.raced, f.argvs)
	}
}

// sansJSON is a launch's args without the path devicectl writes its answer
// to, which differs per launch.
func sansJSON(args []string) []string {
	i := slices.Index(args, "-j")
	return append(slices.Clone(args[:i]), args[i+2:]...)
}

// A launch that fails twice with 10004 is not tried a third time, and says
// the app may be quitting at launch.
func TestPhoneLaunchGivesUpOnA10004(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	stageImage(t, d)
	f.raceLaunch = 5
	_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Relaunch: true})
	if err == nil || !strings.Contains(err.Error(), "10004") || !strings.Contains(err.Error(), "/api/crashes") {
		t.Fatalf("err = %v", err)
	}
	if len(f.raced) != 2 {
		t.Errorf("%d launches, want 2", len(f.raced))
	}
}

// Any other failed launch is returned as it is, with no second try.
func TestPhoneLaunchDoesNotRetryOtherErrors(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, team)
	stageImage(t, d)
	f.raceLaunch = 1
	orig := devicectl
	devicectl = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if slices.Contains(args, "launch") {
			f.raced = append(f.raced, args)
			return []byte("ERROR: The operation couldn't be completed. (com.apple.dt.CoreDeviceError error 10002 (0x2712))"), errors.New("exit status 1")
		}
		return orig(ctx, env, args...)
	}
	_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Relaunch: true})
	if err == nil || strings.Contains(err.Error(), "/api/crashes") || len(f.raced) != 1 {
		t.Fatalf("err = %v, %d launches", err, len(f.raced))
	}
}

// An app whose install told loupe a team that none of the Mac's identities
// belongs to is refused before anything launches: a launch would stop a
// running app, and nothing it did could load the shim. The refusal holds on
// every call until the app is reinstalled, since a second call that found the
// team again would launch it.
func TestPhoneCameraKnownTeamMismatchLaunchesNothing(t *testing.T) {
	d, f := newFakePhone(t)
	stageImage(t, d)
	f.running = true
	for name, run := range map[string]func() error{
		"options": func() error {
			_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"--a"}})
			return err
		},
		"plain": func() error {
			_, err := d.Launch(context.Background(), bundle, "")
			return err
		},
	} {
		d.noteInstall(bundle, "OTHER00000")
		for call := 1; call <= 3; call++ {
			err := run()
			if !errors.Is(err, ErrNoTeam) {
				t.Fatalf("%s call %d: err = %v, want ErrNoTeam", name, call, err)
			}
			if len(f.argvs) != 0 || f.homes != 0 || len(f.probes) != 0 || len(f.copies) != 0 || !f.running {
				t.Errorf("%s call %d: launched or copied: argvs %v homes %d probes %d copies %v running %v",
					name, call, f.argvs, f.homes, len(f.probes), f.copies, f.running)
			}
			if got := d.cam(bundle).team; got != "OTHER00000" {
				t.Errorf("%s call %d: team %q, want it kept", name, call, got)
			}
		}
	}
}

// An install from Xcode moves the app's bundle URL. The next call sees the
// new URL in the app list and drops the team it knew, so the launch goes
// ahead and the team is found again when something asks for it.
func TestPhoneCameraKnownTeamForgottenOnReinstall(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "OTHER00000")
	stageImage(t, d)
	f.running = true
	if _, err := d.Launch(context.Background(), bundle, ""); !errors.Is(err, ErrNoTeam) {
		t.Fatalf("err = %v, want ErrNoTeam", err)
	}
	f.appURL = "file:///private/var/containers/Bundle/Application/7B2D/Porchlight.app/"
	f.onLaunch = writePid(phoneCameraMarker)
	if _, err := d.Launch(context.Background(), bundle, ""); err != nil {
		t.Fatalf("after the reinstall: err = %v", err)
	}
	if len(f.argvs) != 1 || f.homes != 1 {
		t.Errorf("%d launches and %d container lookups, want 1 and 1", len(f.argvs), f.homes)
	}
	if got := d.cam(bundle).team; got != "" {
		t.Errorf("team %q kept across the reinstall", got)
	}
}

// An app uninstalled outside loupe is not installed, whatever team loupe
// remembers for it, and the remembered team goes with it so a reinstall under
// another team is found again.
func TestPhoneCameraKnownTeamUninstalledIsNotInstalled(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "OTHER00000")
	stageImage(t, d)
	f.appKind = "missing"
	_, err := d.Launch(context.Background(), bundle, "")
	if !errors.Is(err, target.ErrAppNotInstalled) || errors.Is(err, ErrNoTeam) {
		t.Fatalf("err = %v, want ErrAppNotInstalled", err)
	}
	if len(f.argvs) != 0 || f.homes != 0 || len(f.copies) != 0 {
		t.Errorf("launched or copied: argvs %v homes %d copies %v", f.argvs, f.homes, f.copies)
	}
	if got := d.cam(bundle).team; got != "" {
		t.Errorf("team %q kept for an app that is not installed", got)
	}
}

// A team an install through loupe records while the check is asking the phone
// what is installed is the one the check goes on with, not one it wipes.
func TestCheckKnownTeamKeepsAConcurrentInstall(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "OTHER00000")
	f.onList = func() { d.noteInstall(bundle, team) }
	if err := d.checkKnownTeam(context.Background(), bundle, f.shims); err != nil {
		t.Fatalf("err = %v, want the new team's check to pass", err)
	}
	if got := d.cam(bundle).team; got != team {
		t.Errorf("team %q, want %q kept", got, team)
	}
}

// Checks and installs on different goroutines, for go test -race.
func TestCheckKnownTeamRace(t *testing.T) {
	d, f := newFakePhone(t)
	d.noteInstall(bundle, "OTHER00000")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				d.checkKnownTeam(context.Background(), bundle, f.shims)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				d.noteInstall(bundle, "OTHER00000")
			}
		}()
	}
	wg.Wait()
}

// An app whose team matches none of the shim's copies, when loupe does not
// know the team yet, can only be found out by launching it: the shim does not
// load, the app is launched again once the container is found again, and the
// answer is ErrShimNotLoaded with the app launched, never stopped.
func TestPhoneCameraMissLeavesTheAppLaunched(t *testing.T) {
	d, f := newFakePhone(t)
	stageImage(t, d)
	_, _, err := d.LaunchWithOptions(context.Background(), bundle, "", target.LaunchOptions{Args: []string{"--a"}})
	if !errors.Is(err, ErrShimNotLoaded) {
		t.Fatalf("err = %v, want ErrShimNotLoaded", err)
	}
	if len(f.argvs) != 2 || f.homes != 2 {
		t.Fatalf("%d launches and %d container lookups, want 2 and 2: %v", len(f.argvs), f.homes, f.argvs)
	}
	for _, a := range f.argvs {
		if !slices.Contains(a, "--a") || slices.Contains(a, "--console") {
			t.Errorf("launch %v: want the app's own launch with its arguments", a)
		}
	}
}
