package ios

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
)

// dylibs makes n files to name in DYLD_INSERT_LIBRARIES.
func dylibs(t *testing.T, n int) []string {
	t.Helper()
	dir := t.TempDir()
	var out []string
	for i := range n {
		p := filepath.Join(dir, string(rune('a'+i))+".dylib")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// The camera shim's insert and file stay in the launch, with the
// extensions' libraries after the shim's rather than in its place.
func TestSimLaunchEnvJoinsTheCameraShim(t *testing.T) {
	const shim, file = "/c/loupecam-0123456789ab.dylib", "/c/sim-UDID.png"
	for _, tc := range []struct {
		name         string
		shim, camera string
		exts         []target.LaunchExtension
		want         []string
	}{
		{
			name: "camera staged",
			shim: shim, camera: file,
			exts: []target.LaunchExtension{{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x/loader.dylib", "ONE_SERVER": "http://127.0.0.1:1"}}},
			want: []string{
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + shim + ":/x/loader.dylib",
				"SIMCTL_CHILD_LOUPE_CAMERA_FILE=" + file,
				"SIMCTL_CHILD_ONE_SERVER=http://127.0.0.1:1",
			},
		},
		{
			name: "no camera",
			exts: []target.LaunchExtension{{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x/loader.dylib", "ONE_SERVER": "s"}}},
			want: []string{
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=/x/loader.dylib",
				"SIMCTL_CHILD_ONE_SERVER=s",
			},
		},
		{
			name: "camera, extension inserts nothing",
			shim: shim, camera: file,
			exts: []target.LaunchExtension{{Name: "one", Env: map[string]string{"ONE_SERVER": "s"}}},
			want: []string{
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + shim,
				"SIMCTL_CHILD_LOUPE_CAMERA_FILE=" + file,
				"SIMCTL_CHILD_ONE_SERVER=s",
			},
		},
		{
			name: "two extensions, in with order, a shared library once",
			shim: shim, camera: file,
			exts: []target.LaunchExtension{
				{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x/a.dylib:/x/shared.dylib"}},
				{Name: "two", Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x/shared.dylib:/x/b.dylib", "TWO": "2"}},
			},
			want: []string{
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + shim + ":/x/a.dylib:/x/shared.dylib:/x/b.dylib",
				"SIMCTL_CHILD_LOUPE_CAMERA_FILE=" + file,
				"SIMCTL_CHILD_TWO=2",
			},
		},
		{
			name: "an extension that names the shim does not list it twice",
			shim: shim, camera: file,
			exts: []target.LaunchExtension{{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": shim + ":/x/a.dylib"}}},
			want: []string{
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + shim + ":/x/a.dylib",
				"SIMCTL_CHILD_LOUPE_CAMERA_FILE=" + file,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := simLaunchEnv(tc.shim, tc.camera, tc.exts)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("simLaunchEnv =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// A key two parties both set would have one of them lose without a word, so
// it is a refusal: two extensions, or an extension and loupe's camera.
func TestSimLaunchEnvRefusesACollision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		camera string
		exts   []target.LaunchExtension
	}{
		{"two extensions", "", []target.LaunchExtension{
			{Name: "one", Env: map[string]string{"SERVER": "a"}},
			{Name: "two", Env: map[string]string{"SERVER": "b"}},
		}},
		{"the camera's file", "/c/sim.png", []target.LaunchExtension{
			{Name: "one", Env: map[string]string{target.ReservedLaunchEnv: "/x.png"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shim := ""
			if tc.camera != "" {
				shim = "/c/loupecam.dylib"
			}
			_, err := simLaunchEnv(shim, tc.camera, tc.exts)
			if !errors.Is(err, target.ErrBadLaunchSpec) {
				t.Errorf("err = %v, want ErrBadLaunchSpec", err)
			}
		})
	}
}

// stubSimLaunch stands in for simctl and launchctl. list is launchctl's
// answer before the launch.
func stubSimLaunch(t *testing.T, list string) *[][]string {
	t.Helper()
	oldLaunch, oldList := simctlLaunch, simAppList
	t.Cleanup(func() { simctlLaunch, simAppList = oldLaunch, oldList })
	var calls [][]string
	simAppList = func(context.Context, *Simulator) (string, error) { return list, nil }
	simctlLaunch = func(_ context.Context, env []string, args ...string) ([]byte, error) {
		calls = append(calls, append(append([]string{}, args...), env...))
		return []byte(args[len(args)-1] + ": 4242\n"), nil
	}
	return &calls
}

func TestSimLaunchWithAlwaysTerminatesAndSaysWhenItRelaunched(t *testing.T) {
	lib := dylibs(t, 1)[0]
	exts := []target.LaunchExtension{{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": lib, "ONE_SERVER": "s"}}}
	for _, tc := range []struct {
		name       string
		list       string
		relaunched bool
	}{
		{"running", "4100\t0\tUIKitApplication:com.example.app[a1b2][rb-legacy]\n", true},
		{"listed, not running", "-\t0\tUIKitApplication:com.example.app[a1b2][rb-legacy]\n", false},
		{"not listed", "4100\t0\tUIKitApplication:com.example.other[a1b2][rb-legacy]\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := stubSimLaunch(t, tc.list)
			s := &Simulator{info: SimInfo{UDID: "LAUNCHWITH-TEST-UDID", OSVersion: "27.0"}}
			res, err := s.LaunchWith(context.Background(), "com.example.app", "", exts)
			if err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 {
				t.Fatalf("simctl calls = %q", *calls)
			}
			got := (*calls)[0]
			want := []string{"launch", "--terminate-running-process", "LAUNCHWITH-TEST-UDID", "com.example.app",
				"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + lib, "SIMCTL_CHILD_ONE_SERVER=s"}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("simctl = %q, want %q", got, want)
			}
			if res.Relaunched != tc.relaunched {
				t.Errorf("relaunched = %v, want %v", res.Relaunched, tc.relaunched)
			}
			if wantWith := []target.LaunchedExtension{{Name: "one", PID: 4242}}; !reflect.DeepEqual(res.With, wantWith) {
				t.Errorf("with = %+v, want %+v", res.With, wantWith)
			}
		})
	}
}

// A spec that fails a check is refused here too, before simctl runs.
func TestSimLaunchWithChecksEachSpec(t *testing.T) {
	calls := stubSimLaunch(t, "")
	s := &Simulator{info: SimInfo{UDID: "LAUNCHWITH-TEST-UDID"}}
	for _, exts := range [][]target.LaunchExtension{
		{{Name: "one", Env: map[string]string{"DYLD_INSERT_LIBRARIES": "relative.dylib"}}},
		{{Name: "one"}},
		{{Name: "one", Env: map[string]string{"A": "b"}}, {Name: "two", Env: map[string]string{"A": "c"}}},
	} {
		if _, err := s.LaunchWith(context.Background(), "com.example.app", "", exts); !errors.Is(err, target.ErrBadLaunchSpec) {
			t.Errorf("%+v: err = %v, want ErrBadLaunchSpec", exts, err)
		}
	}
	if _, err := s.LaunchWith(context.Background(), "not a bundle", "", nil); !errors.Is(err, target.ErrBadLaunchName) {
		t.Errorf("bad bundle: err = %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("simctl ran: %q", *calls)
	}
}

func TestSimLaunchFacts(t *testing.T) {
	s := &Simulator{info: SimInfo{UDID: "U", OSVersion: "27.2"}}
	f, err := s.LaunchFacts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (target.LaunchFacts{Platform: target.LaunchIOSSimulator, UDID: "U", IOSVersion: "27.2"}); f != want {
		t.Errorf("facts = %+v, want %+v", f, want)
	}
}

// A launch the request's deadline ends is simctl killed by SIGKILL, whose
// error is a bare "signal: killed". The error names the bundle and says the
// launch timed out instead.
func TestSimLaunchWithNamesATimeout(t *testing.T) {
	oldLaunch, oldList := simctlLaunch, simAppList
	t.Cleanup(func() { simctlLaunch, simAppList = oldLaunch, oldList })
	simAppList = func(context.Context, *Simulator) (string, error) { return "", nil }
	simctlLaunch = func(ctx context.Context, _ []string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, errors.New("signal: killed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	s := &Simulator{info: SimInfo{UDID: "LAUNCHWITH-TEST-UDID"}}
	_, err := s.LaunchWith(ctx, "com.example.app", "", nil)
	if err == nil {
		t.Fatal("LaunchWith succeeded, want a timeout")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "simctl launch com.example.app: timed out after ") || strings.Contains(msg, "signal: killed") {
		t.Errorf("err = %q, want %q", msg, "simctl launch com.example.app: timed out after <n>ms")
	}
}

// Plain Launch names a timeout the same way. The args assertion is what ties
// the test to the simctlLaunch seam: without it a Mac's real xcrun, killed at
// the same deadline, passes the wording check too.
func TestSimLaunchNamesATimeout(t *testing.T) {
	oldLaunch := simctlLaunch
	t.Cleanup(func() { simctlLaunch = oldLaunch })
	var gotArgs []string
	simctlLaunch = func(ctx context.Context, _ []string, args ...string) ([]byte, error) {
		gotArgs = args
		<-ctx.Done()
		return nil, errors.New("signal: killed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	s := &Simulator{info: SimInfo{UDID: "LAUNCH-TEST-UDID"}}
	_, err := s.Launch(ctx, "com.example.app", "")
	if err == nil {
		t.Fatal("Launch succeeded, want a timeout")
	}
	if want := []string{"launch", "LAUNCH-TEST-UDID", "com.example.app"}; !reflect.DeepEqual(gotArgs, want) {
		t.Errorf("simctlLaunch args = %v, want %v", gotArgs, want)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "simctl launch com.example.app: timed out after ") || strings.Contains(msg, "signal: killed") {
		t.Errorf("err = %q, want %q", msg, "simctl launch com.example.app: timed out after <n>ms")
	}
}

// The launch's deadline also covers the launchctl listing that runs before
// simctl launch. A simulator that hangs there is killed at the deadline, and
// its error says so instead of "signal: killed".
func TestLaunchctlListNamesATimeout(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nexec sleep 5\n"
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	s := &Simulator{info: SimInfo{UDID: "LAUNCHWITH-TEST-UDID"}}
	_, err := s.launchctlList(ctx)
	if want := "launchctl list: timed out waiting for the simulator"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

// A launch that fails before its deadline keeps simctl's own words, and a
// whole-second wait is worded in seconds.
func TestLaunchFailedKeepsSimctlsErrorBeforeTheDeadline(t *testing.T) {
	s := &Simulator{info: SimInfo{UDID: "LAUNCHWITH-TEST-UDID"}}
	// A cancelled request is not a timeout, and its container check does not
	// run, so no xcrun is needed.
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	err := s.launchFailed(cancelled, "com.example.app", []byte("boom\n"), errors.New("exit status 1"), time.Now())
	if want := "simctl launch com.example.app: exit status 1: boom"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	for in, want := range map[time.Duration]time.Duration{
		29_600 * time.Millisecond: 30 * time.Second,
		30_400 * time.Millisecond: 30 * time.Second,
		20_400 * time.Microsecond: 20 * time.Millisecond,
	} {
		if got := launchWaited(in); got != want {
			t.Errorf("launchWaited(%v) = %v, want %v", in, got, want)
		}
	}
}
