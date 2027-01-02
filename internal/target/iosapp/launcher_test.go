//go:build darwin && arm64

package iosapp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// launched is a small app with what the launcher needs to become it. Its data
// folder holds the program too.
type launched struct {
	launcher, app, data string
	env                 map[string]string
}

// The app says so if its own code ever runs, and then tries what it is told:
// "<what> <path>" pairs, each answered with "<what>=<errno>".
const launchedSource = `#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
static int try(const char *what, char *path) {
    if (!strcmp(what, "read")) { int fd = open(path, O_RDONLY); return fd < 0 ? errno : 0; }
    if (!strcmp(what, "stat")) { struct stat s; return stat(path, &s) ? errno : 0; }
    if (!strcmp(what, "look")) return access(path, F_OK) ? errno : 0;
    if (!strcmp(what, "start")) { execv(path, (char *[]){path, "started again", NULL}); return errno; }
    if (!strcmp(what, "remove")) return rmdir(path) ? errno : 0;
    if (!strcmp(what, "move")) { char to[2048]; snprintf(to, sizeof to, "%s/../moved", path); return rename(path, to) ? errno : 0; }
    if (!strcmp(what, "variable")) return getenv(path) ? 0 : ENOENT;
    return -1;
}
int main(int n, char **a) {
    printf("app ran %s\n", n > 1 ? a[1] : "");
    fflush(stdout);
    for (int i = 2; i + 1 < n; i += 2) { printf("%s=%d\n", a[i], try(a[i], a[i + 1])); fflush(stdout); }
}`

func newLaunched(t *testing.T) launched {
	t.Helper()
	helper, err := Helper(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(realTemp(t), "data")
	app, source := filepath.Join(dir, "app"), write(t, filepath.Join(dir, "main.c"), launchedSource)
	if out, err := exec.Command("xcrun", "--sdk", "macosx", "clang", "-target", "arm64-apple-ios17.0-macabi", "-o", app, source).CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	return launched{launcher: launcherFor(helper), app: app, data: dir, env: map[string]string{
		"HOME": dir, "__CFPREFERENCES_AVOID_DAEMON": "1", "LOUPE_IOSAPP_HELPER": helper, "LOUPE_IOSAPP_APP": dir, "LOUPE_IOSAPP_DATA": dir,
		"LOUPE_IOSAPP_SOCKET": filepath.Join(dir, "s"), "LOUPE_IOSAPP_TOKEN": "token", "LOUPE_IOSAPP_NETWORK": "blocked",
	}}
}

// run starts the launcher, and nothing else, with l's environment.
func (l launched) run(t *testing.T, set map[string]string, args ...string) (out string, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), l.launcher, args...)
	for name, value := range l.env {
		if v, ok := set[name]; ok {
			value = v
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	b, err := cmd.CombinedOutput()
	t.Logf("%v: %s", err, b)
	return string(b), cmd.ProcessState.ExitCode()
}

// The launcher and the helper each stop an app that would run outside the
// sandbox.
func TestLauncherFailsClosed(t *testing.T) {
	l := newLaunched(t)
	dir, app := l.data, l.app
	for _, c := range []struct {
		name string
		set  map[string]string
		args []string
		want string // in the output; "app ran" only where it may
	}{
		{"the app starts", nil, []string{app, "with arguments"}, "app ran with arguments"},
		{"no app", nil, nil, "failed (no app)"},
		{"no data folder", map[string]string{"LOUPE_IOSAPP_DATA": ""}, []string{app}, "failed (LOUPE_IOSAPP_DATA)"},
		{"no helper", map[string]string{"LOUPE_IOSAPP_HELPER": ""}, []string{app}, "failed (LOUPE_IOSAPP_HELPER)"},
		{"a relative path", map[string]string{"LOUPE_IOSAPP_DATA": "data"}, []string{app}, "failed (path)"},
		{"a path that breaks the profile", map[string]string{"LOUPE_IOSAPP_DATA": dir + "/a\nb"}, []string{app}, "failed (path)"},
		{"a profile that is too long", map[string]string{"LOUPE_IOSAPP_DATA": dir + strings.Repeat("/a", 300)}, []string{app}, "failed (profile too long)"},
		{"the app is missing", nil, []string{app + "2"}, "failed ("},
		{"the app is no program", nil, []string{filepath.Join(dir, "main.c")}, "failed (start)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, code := l.run(t, c.set, c.args...)
			if !strings.Contains(out, c.want) {
				t.Errorf("want %q", c.want)
			}
			mayRun := strings.HasPrefix(c.want, "app ran")
			if ran := strings.Contains(out, "app ran"); ran != mayRun || (code == 0) != mayRun {
				t.Errorf("the app ran: %v, want %v", ran, mayRun)
			}
			if strings.Contains(c.want, "failed (") && code != exitIsolation {
				t.Errorf("exit code %d, want %d", code, exitIsolation)
			}
		})
	}
	t.Run("the helper is missing", func(t *testing.T) {
		t.Skip("not covered: the system's loader ends such an app, which can show a crash window")
	})
}

// A check that fails ends the app before its own code runs. The sandbox is whole
// here: the helper only acts as if it had found a fault.
func TestIsolationChecksFailClosed(t *testing.T) {
	for flag, want := range map[string]string{
		"-DLOUPE_TEST_NO_LAUNCHER":       "failed (no launcher)",
		"-DLOUPE_TEST_CLIPBOARD_REACHED": "failed (clipboard)",
	} {
		t.Run(want, func(t *testing.T) {
			withHelperFlags(t, flag)
			l := newLaunched(t)
			if out, code := l.run(t, nil, l.app); code != exitIsolation || !strings.Contains(out, want) || strings.Contains(out, "app ran") {
				t.Errorf("exit code %d, want %d and %q", code, exitIsolation, want)
			}
		})
	}
}

// What a running app can no longer do. Everything it tries is this test's own.
func TestAppStaysInside(t *testing.T) {
	l := newLaunched(t)
	shared, err := os.MkdirTemp("/private/tmp", "loupe-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	temp, home := write(t, filepath.Join(realTemp(t), "file"), "secret"), write(t, filepath.Join(ownHome(t), "file"), "secret")
	tmp := write(t, filepath.Join(shared, "file"), "secret")
	const data, denied = "/System/Volumes/Data", 1 // EPERM
	for _, c := range []struct {
		what, path string
		want       int
	}{
		{"read", filepath.Join(l.data, "main.c"), 0},
		{"read", "/System/Library/CoreServices/SystemVersion.plist", 0},
		{"read", home, denied}, {"read", data + home, denied}, {"read", filepath.Dir(home), denied},
		{"read", temp, denied}, {"read", data + temp, denied}, {"read", strings.TrimPrefix(temp, "/private"), denied}, {"read", filepath.Dir(temp), denied},
		{"read", tmp, denied}, {"read", data + tmp, denied}, {"read", strings.TrimPrefix(tmp, "/private"), denied},
		{"look", home, denied}, {"stat", home, denied}, {"look", l.app, 0},
		// Started again, it would run without the library.
		{"start", l.app, denied}, {"start", "/usr/bin/true", denied},
		// Loupe opens the folder by name for the next launch.
		{"move", l.data, denied}, {"remove", l.data, denied},
		{"variable", "LOUPE_IOSAPP_HANDOFF", 2}, {"variable", "DYLD_INSERT_LIBRARIES", 2}, {"variable", "LOUPE_IOSAPP_TOKEN", 2},
	} {
		out, _ := l.run(t, nil, l.app, "tries", c.what, c.path)
		if !strings.Contains(out, fmt.Sprintf("app ran tries\n%s=%d\n", c.what, c.want)) || strings.Contains(out, "started again") {
			t.Errorf("%s %s: want %d", c.what, c.path, c.want)
		}
	}
	expectThere(t, true, l.app)
}

// The check that a write is refused must leave a file that is there alone.
func TestWriteCheckKeepsOthersFiles(t *testing.T) {
	dir := realTemp(t)
	main, program := write(t, filepath.Join(dir, "main.c"), `#include "isolate.h"
int main(int n, char **a) { return writeRefused(a[1]); }`), filepath.Join(dir, "program")
	if out, err := exec.Command("xcrun", "--sdk", "macosx", "clang", "-I", "helper", "-o", program, main, "helper/selftest.c").CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	there, link, free := write(t, filepath.Join(dir, "there"), "mine"), filepath.Join(dir, "link"), filepath.Join(dir, "free")
	if err := os.Symlink(free, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{there, link, free} {
		if out, err := exec.Command(program, path).CombinedOutput(); err != nil { // it was not refused
			t.Errorf("%s: %v: %s", path, err, out)
		}
	}
	expectFile(t, there, "mine")
	expectThere(t, true, link)
	expectThere(t, false, free)
}

func TestLaunchRefusesLibraries(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	_, err := Launch(t.Context(), Options{Data: data, Env: []string{"DYLD_INSERT_LIBRARIES=/private/other.dylib"}})
	if err == nil || !strings.Contains(err.Error(), "DYLD_INSERT_LIBRARIES") || strings.Contains(err.Error(), "other") {
		t.Errorf("launched with another library, or named it: %v", err)
	}
	expectThere(t, false, data)
}
