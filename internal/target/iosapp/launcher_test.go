//go:build darwin && arm64

package iosapp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The launcher and the helper each stop an app that would run outside the
// sandbox. The app here says so if its own code ever runs.
func TestLauncherFailsClosed(t *testing.T) {
	helper, err := Helper(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if helper, err = filepath.EvalSymlinks(helper); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app, source := filepath.Join(dir, "app"), filepath.Join(dir, "main.c")
	if err := os.WriteFile(source, []byte(`#include <stdio.h>
int main(int n, char **a) { printf("app ran %s\n", n > 1 ? a[1] : ""); }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("xcrun", "--sdk", "macosx", "clang", "-target", "arm64-apple-ios17.0-macabi", "-o", app, source).CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	// The launcher is a Mac program, so as the app it needs a Mac library.
	library := filepath.Join(dir, "empty.dylib")
	if out, err := exec.Command("xcrun", "--sdk", "macosx", "clang", "-dynamiclib", "-x", "c", "/dev/null", "-o", library).CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	launcher := launcherFor(helper)
	env := map[string]string{
		"HOME": dir, "__CFPREFERENCES_AVOID_DAEMON": "1", "LOUPE_IOSAPP_HELPER": helper, "LOUPE_IOSAPP_APP": dir, "LOUPE_IOSAPP_DATA": dir,
		"LOUPE_IOSAPP_SOCKET": filepath.Join(dir, "s"), "LOUPE_IOSAPP_TOKEN": "token", "LOUPE_IOSAPP_NETWORK": "blocked",
	}
	for _, c := range []struct {
		name string
		set  map[string]string
		args []string
		want string // in the output; "app ran" only where it may
	}{
		{"the app starts", nil, []string{launcher, app, "with arguments"}, "app ran with arguments"},
		{"no app", nil, []string{launcher}, "failed (no app)"},
		{"no data folder", map[string]string{"LOUPE_IOSAPP_DATA": ""}, []string{launcher, app}, "failed (LOUPE_IOSAPP_DATA)"},
		{"no helper", map[string]string{"LOUPE_IOSAPP_HELPER": ""}, []string{launcher, app}, "failed (LOUPE_IOSAPP_HELPER)"},
		{"a relative path", map[string]string{"LOUPE_IOSAPP_DATA": "data"}, []string{launcher, app}, "failed (path)"},
		{"a path that breaks the profile", map[string]string{"LOUPE_IOSAPP_DATA": dir + "/a\nb"}, []string{launcher, app}, "failed (path)"},
		{"a profile that is too long", map[string]string{"LOUPE_IOSAPP_DATA": dir + strings.Repeat("/a", 300)}, []string{launcher, app}, "failed (profile too long)"},
		{"the sandbox is refused", map[string]string{"LOUPE_IOSAPP_HELPER": library}, []string{launcher, launcher, app}, "failed (sandbox)"},
		{"the app is missing", nil, []string{launcher, app + "2"}, "failed (start)"},
		{"the app is no program", nil, []string{launcher, source}, "failed (start)"},
		{"the helper is missing", map[string]string{"LOUPE_IOSAPP_HELPER": helper + "2"}, []string{launcher, app}, "helper"},
		{"no launcher", map[string]string{"DYLD_INSERT_LIBRARIES": helper}, []string{app}, "isolation check failed (network)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), c.args[0], c.args[1:]...)
			for name, value := range env {
				if v, ok := c.set[name]; ok {
					value = v
				}
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			if v := c.set["DYLD_INSERT_LIBRARIES"]; v != "" {
				cmd.Env = append(cmd.Env, "DYLD_INSERT_LIBRARIES="+v)
			}
			out, err := cmd.CombinedOutput()
			t.Logf("%v: %s", err, out)
			if !strings.Contains(string(out), c.want) {
				t.Errorf("want %q", c.want)
			}
			mayRun := strings.HasPrefix(c.want, "app ran")
			if ran := strings.Contains(string(out), "app ran"); ran != mayRun || (err == nil) != mayRun {
				t.Errorf("the app ran: %v, want %v", ran, mayRun)
			}
			if strings.Contains(c.want, "failed (") && cmd.ProcessState.ExitCode() != exitIsolation {
				t.Errorf("exit code %d, want %d", cmd.ProcessState.ExitCode(), exitIsolation)
			}
		})
	}
}

func TestLaunchRefusesLibraries(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if _, err := Launch(t.Context(), Options{Data: data, Env: []string{"DYLD_INSERT_LIBRARIES=/tmp/other.dylib"}}); err == nil || !strings.Contains(err.Error(), "DYLD_INSERT_LIBRARIES") {
		t.Errorf("launched with another library: %v", err)
	}
}
