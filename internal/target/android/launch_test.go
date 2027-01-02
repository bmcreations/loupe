package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target/ios"

	"github.com/bmcreations/loupe/internal/target"
)

// The outputs below are what emulator-5554 (Android 16) printed, captured
// with `adb shell '<cmd>; echo exit=$?'`.
const (
	resolveSettings = "priority=0 preferredOrder=0 match=0x108000 specificIndex=-1 isDefault=true\n" +
		"com.android.settings/.Settings\n"
	resolveNone  = "No activity found\n"
	amStartCold  = "Starting: Intent { cmp=com.android.settings/.Settings }\nStatus: ok\nLaunchState: WARM\nActivity: com.android.settings/.homepage.SettingsHomepageActivity\nTotalTime: 654\nWaitTime: 657\nComplete\n"
	amStartFront = "Starting: Intent { cmp=com.android.settings/.Settings }\nWarning: Activity not started, intent has been delivered to currently running top-most instance.\nStatus: ok\nLaunchState: UNKNOWN (0)\nActivity: com.android.settings/.homepage.SettingsHomepageActivity\nTotalTime: 0\nWaitTime: 6\nComplete\n"
	amStartNope  = "Starting: Intent { cmp=com.android.settings/.Nope }\nError type 3\nError: Activity class {com.android.settings/com.android.settings.Nope} does not exist.\n"
)

const (
	resolveCmd = "cmd package resolve-activity --brief -c android.intent.category.LAUNCHER 'com.android.settings'"
	amCmd      = "am start -W -n 'com.android.settings/.Settings'"
	pidofCmd   = "pidof 'com.android.settings'"
)

func TestLaunchAndroid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		activity string
		answers  map[string]string
		wantErr  error
		wantMsg  string
		wantAct  string
		wantPID  int
		wantCmds []string
	}{
		{
			name:     "launcher activity",
			answers:  map[string]string{resolveCmd: resolveSettings, amCmd: amStartCold, pidofCmd: "4127\n"},
			wantAct:  "com.android.settings/.homepage.SettingsHomepageActivity",
			wantPID:  4127,
			wantCmds: []string{resolveCmd, amCmd, pidofCmd},
		},
		{
			// The launch stands when pidof prints nothing; its pid is 0.
			name:    "already in front is success",
			answers: map[string]string{resolveCmd: resolveSettings, amCmd: amStartFront},
			wantAct: "com.android.settings/.homepage.SettingsHomepageActivity",
		},
		{
			name: "not installed",
			answers: map[string]string{
				resolveCmd:                       resolveNone,
				"pm path 'com.android.settings'": "",
			},
			wantErr: target.ErrAppNotInstalled,
		},
		{
			name: "installed with no launcher activity",
			answers: map[string]string{
				resolveCmd:                       resolveNone,
				"pm path 'com.android.settings'": "package:/system/priv-app/Settings/Settings.apk\n",
			},
			wantErr: ErrNoLaunchActivity,
		},
		{
			name:     "explicit activity skips resolve",
			activity: ".Settings",
			answers:  map[string]string{amCmd: amStartCold},
			wantAct:  "com.android.settings/.homepage.SettingsHomepageActivity",
			wantCmds: []string{amCmd, pidofCmd},
		},
		{
			// Older devices exit 0 after the Error line, so it decides.
			name:     "Error line with a zero exit",
			activity: ".Nope",
			answers:  map[string]string{"am start -W -n 'com.android.settings/.Nope'": amStartNope},
			wantErr:  ErrNoSuchActivity,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeShell{answers: tc.answers}
			res, err := launchAndroid(context.Background(), f.run, "com.android.settings", tc.activity)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantMsg != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantMsg)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if res.Activity != tc.wantAct {
					t.Errorf("Activity = %q, want %q", res.Activity, tc.wantAct)
				}
				if res.PID != tc.wantPID {
					t.Errorf("PID = %d, want %d", res.PID, tc.wantPID)
				}
			}
			if tc.wantCmds != nil && strings.Join(f.calls, "\n") != strings.Join(tc.wantCmds, "\n") {
				t.Errorf("ran %q, want %q", f.calls, tc.wantCmds)
			}
		})
	}
}

// emulator-5554 exits 1 for a missing component, and the Error line is
// still what the caller is told.
func TestLaunchAndroidNonZeroExitNamesTheError(t *testing.T) {
	sh := func(ctx context.Context, args ...string) (string, error) {
		return amStartNope, errors.New("exit status 1")
	}
	_, err := launchAndroid(context.Background(), sh, "com.android.settings", ".Nope")
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("err = %v, want the Error line", err)
	}
}

// Nothing a caller sends reaches the device's shell unless it passed its
// pattern check.
func TestLaunchAndroidRejectsNamesBeforeTheShell(t *testing.T) {
	for _, tc := range []struct{ pkg, activity string }{
		{"com.example; reboot", ""},
		{"settings", ""},
		{"com.example.app", ".Main; reboot"},
		{"com.example.app", "../Main"},
		{"com.example.app", "Main'"},
	} {
		f := &fakeShell{}
		if _, err := launchAndroid(context.Background(), f.run, tc.pkg, tc.activity); err == nil {
			t.Errorf("launch(%q, %q) succeeded", tc.pkg, tc.activity)
		}
		if len(f.calls) != 0 {
			t.Errorf("launch(%q, %q) ran %q", tc.pkg, tc.activity, f.calls)
		}
	}
}

func TestValidActivityName(t *testing.T) {
	for s, want := range map[string]bool{
		".MainActivity":                 true,
		"com.example.app.MainActivity":  true,
		".ui.Main$Inner":                true,
		"MainActivity":                  true,
		"":                              false,
		".":                             false,
		"..Main":                        false,
		".Main Activity":                false,
		"com.example/.Main":             false,
		".1Main":                        false,
		".Main\ncom.example/.Other":     false,
		"com.example.app.MainActivity'": false,
	} {
		if got := ValidActivityName(s); got != want {
			t.Errorf("ValidActivityName(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestParseResolveActivityTakesTheLastLine(t *testing.T) {
	if got, ok := parseResolveActivity(resolveSettings); !ok || got != "com.android.settings/.Settings" {
		t.Errorf("got %q, %v", got, ok)
	}
	for _, out := range []string{resolveNone, "", "Exception occurred while executing 'resolve-activity'"} {
		if got, ok := parseResolveActivity(out); ok {
			t.Errorf("parseResolveActivity(%q) = %q", out, got)
		}
	}
}

func TestSimulatorLaunchRefusesAnActivityAndABadBundle(t *testing.T) {
	s := ios.NewSimulator(ios.SimInfo{UDID: "u"}, "")
	if _, err := s.Launch(context.Background(), "com.apple.Preferences", ".Main"); err == nil {
		t.Error("an activity on a simulator was accepted")
	}
	if _, err := s.Launch(context.Background(), "com.apple Preferences", ""); err == nil {
		t.Error("a bundle ID with a space was accepted")
	}
}

// The newest build-tools wins by number, and a directory without aapt2 or
// with a preview name is passed over.
func TestAAPT2BinaryPicksTheNewestBuildTools(t *testing.T) {
	sdk := t.TempDir()
	for _, v := range []string{"9.0.0", "36.0.0", "36.1.0", "37.0.0-rc1"} {
		dir := filepath.Join(sdk, "build-tools", v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "aapt2"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(sdk, "build-tools", "40.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(sdk, "build-tools", "36.1.0", "aapt2")
	if got := AAPT2Binary(sdk); got != want {
		t.Errorf("AAPT2Binary = %q, want %q", got, want)
	}
	if got := AAPT2Binary(""); got != "" {
		t.Errorf("AAPT2Binary(\"\") = %q", got)
	}
}

func TestAPKPackageWithoutAAPT2(t *testing.T) {
	if _, err := APKPackage(context.Background(), "", "x.apk"); err == nil {
		t.Error("no aapt2 read a package")
	}
}

// fakeAAPT2 is an aapt2 that prints out on stdout and errOut on stderr, then
// exits with code.
func fakeAAPT2(t *testing.T, out, errOut string, code int) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	o, e := write("out", out), write("err", errOut)
	script := "#!/bin/sh\ncat " + o + "\ncat " + e + " >&2\nexit " + strconv.Itoa(code) + "\n"
	p := write("aapt2", script)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAPKVersion(t *testing.T) {
	const line = "package: name='com.example.app' versionCode='7' versionName='1.2'"
	for _, tc := range []struct {
		name, out, errOut string
		code              int
		want              target.InstalledApp
	}{
		{"plain", line + "\nsdkVersion:'24'\n", "", 0, target.InstalledApp{Package: "com.example.app", VersionCode: 7, VersionName: "1.2"}},
		// aapt2 can print the package line and then fail on a later one.
		{"non-zero exit after the line", line + "\n", "warning: bad resource\n", 1, target.InstalledApp{Package: "com.example.app", VersionCode: 7, VersionName: "1.2"}},
		{"empty versionCode", "package: name='com.example.app' versionCode='' versionName='1.2'\n", "", 0, target.InstalledApp{Package: "com.example.app", VersionName: "1.2"}},
		{"trailing attributes", "package: name='com.example.app' versionCode='7' versionName='1.2' platformBuildVersionName='14' platformBuildVersionCode='34' compileSdkVersion='34' compileSdkVersionCodename='14'\nsdkVersion:'24'\n", "", 0, target.InstalledApp{Package: "com.example.app", VersionCode: 7, VersionName: "1.2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := APKVersion(context.Background(), fakeAAPT2(t, tc.out, tc.errOut, tc.code), "x.apk")
			if err != nil || got != tc.want {
				t.Fatalf("APKVersion = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestAPKVersionWithoutAAPT2(t *testing.T) {
	if _, err := APKVersion(context.Background(), "", "x.apk"); err == nil {
		t.Error("no aapt2 read a version")
	}
}

// What aapt2 says on stderr is in the error, and is never taken for output: a
// package line there is not the APK's.
func TestAPKVersionErrorCarriesStderr(t *testing.T) {
	const line = "package: name='com.example.app' versionCode='7' versionName='1.2'"
	_, err := APKVersion(context.Background(), fakeAAPT2(t, "", "ERROR: x.apk: failed opening zip\n"+line+"\n", 1), "x.apk")
	if err == nil {
		t.Fatal("a package line on stderr was read as output")
	}
	if !strings.Contains(err.Error(), "package: name=") {
		t.Fatalf("err = %v, want aapt2's stderr in it", err)
	}
	_, err = APKVersion(context.Background(), fakeAAPT2(t, "", "ERROR: x.apk: failed opening zip\n", 1), "x.apk")
	if err == nil || !strings.Contains(err.Error(), "failed opening zip") {
		t.Fatalf("err = %v, want aapt2's stderr in it", err)
	}
}

func TestParsePidof(t *testing.T) {
	for _, tc := range []struct {
		out  string
		err  error
		want int
	}{
		{"4127\n", nil, 4127},
		{"4127 4130\n", nil, 4127},
		{"", errors.New("exit status 1"), 0},
		{"pidof: not found\n", nil, 0},
	} {
		if got := parsePidof(tc.out, tc.err); got != tc.want {
			t.Errorf("parsePidof(%q) = %d, want %d", tc.out, got, tc.want)
		}
	}
}

// TestParseAmStarting covers `am start` without -W, which prints a
// Starting line and no Status. The first case is the wear apksim's answer
// to a full class name, exit 0; the error cases are what am prints after
// that line when it fails.
func TestParseAmStarting(t *testing.T) {
	const comp = "dev.bmcreations.loupe.handset/dev.bmcreations.loupe.handset.android.MainActivity"
	exit1 := errors.New("exit status 1")
	for _, tc := range []struct {
		name   string
		comp   string
		out    string
		runErr error
		ok     bool
		is     error
	}{
		{"short form for a full name", comp, "Starting: Intent { cmp=dev.bmcreations.loupe.handset/.android.MainActivity }\n", nil, true, nil},
		{"same form", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\n", nil, true, nil},
		{"full form for a short name", "com.example/.Main", "Starting: Intent { cmp=com.example/com.example.Main }\n", nil, true, nil},
		{"other fields first", "com.example/.Main", "Starting: Intent { act=android.intent.action.MAIN flg=0x10000000 cmp=com.example/.Main (has extras) }\n", nil, true, nil},
		{"Exception in the class name", "com.example/.ExceptionActivity", "Starting: Intent { cmp=com.example/.ExceptionActivity }\n", nil, true, nil},
		{"already in front", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\nWarning: Activity not started, its current task has been brought to the front\n", nil, true, nil},
		{"no such activity", "com.example/.Nope", "Starting: Intent { cmp=com.example/.Nope }\nError type 3\nError: Activity class {com.example/com.example.Nope} does not exist.\n", exit1, false, ErrNoSuchActivity},
		{"no such activity, exit 0", "com.example/.Nope", "Starting: Intent { cmp=com.example/.Nope }\nError type 3\nError: Activity class {com.example/com.example.Nope} does not exist.\n", nil, false, ErrNoSuchActivity},
		{"error type alone", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\nError type 2\n", nil, false, nil},
		{"security exception", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\nException occurred while executing 'start':\njava.lang.SecurityException: Permission Denial: starting Intent { cmp=com.example/.Main } not exported\n", exit1, false, nil},
		{"exception, exit 0", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\njava.lang.SecurityException: Permission Denial\n", nil, false, nil},
		{"nothing printed", "com.example/.Main", "", nil, false, nil},
		{"exit 1 alone", "com.example/.Main", "Starting: Intent { cmp=com.example/.Main }\n", exit1, false, nil},
		{"another component", "com.example/.Main", "Starting: Intent { cmp=com.other/.Main }\n", nil, false, nil},
		{"another class", "com.example/.Main", "Starting: Intent { cmp=com.example/.MainX }\n", nil, false, nil},
		{"no cmp", "com.example/.Main", "Starting: Intent { act=android.intent.action.MAIN }\n", nil, false, nil},
	} {
		res, err := ParseAmStarting(tc.comp, tc.out, tc.runErr)
		if tc.ok {
			if err != nil || res == nil || res.Activity != tc.comp {
				t.Errorf("%s: %+v, %v, want Activity %q", tc.name, res, err, tc.comp)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted %+v", tc.name, res)
		} else if tc.is != nil && !errors.Is(err, tc.is) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.is)
		}
	}
}
