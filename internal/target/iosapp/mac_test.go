//go:build darwin && arm64

package iosapp

import (
	"bufio"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testPlist = `<plist version="1.0"><dict><key>CFBundleExecutable</key><string>EXECUTABLE</string><key>CFBundleIdentifier</key><string>dev.example.app</string>
<key>CFBundleURLTypes</key><array/><key>CFBundleDocumentTypes</key><array/><key>NSUserActivityTypes</key><array/></dict></plist>`

// smallApp makes dir/Small.app, with an executable that does nothing.
func smallApp(t *testing.T, dir, executable string, flags ...string) string {
	t.Helper()
	app, source := filepath.Join(dir, "Small.app"), filepath.Join(t.TempDir(), "main.c")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{source: "int main(void) { return 0; }", filepath.Join(app, "Info.plist"): strings.Replace(testPlist, "EXECUTABLE", executable, 1)} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{"--sdk", "macosx", "clang", "-target", "arm64-apple-ios17.0-macabi", "-o", filepath.Join(app, "Small"), source}, flags...)
	if out, err := exec.Command("xcrun", args...).CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	return app
}

// contents reads every file under dir.
func contents(t *testing.T, dir string) string {
	t.Helper()
	var all strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		all.WriteString(strings.TrimPrefix(path, dir) + "\n")
		if d.Type().IsRegular() {
			b, err := os.ReadFile(path)
			all.Write(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all.String()
}

func TestPrepareLeavesALinkedBuildAlone(t *testing.T) {
	build, dir := smallApp(t, t.TempDir(), "Small"), t.TempDir()
	link := filepath.Join(t.TempDir(), "Linked.app")
	if err := os.Symlink(build, link); err != nil {
		t.Fatal(err)
	}
	before := contents(t, build)
	app, err := Prepare(t.Context(), link, dir)
	if err != nil {
		t.Fatal(err)
	}
	if contents(t, build) != before {
		t.Error("the build changed")
	}
	if info, err := os.Lstat(app.App); err != nil || !info.IsDir() || filepath.Base(app.App) != "Linked.app" {
		t.Errorf("%s is not a copy: %v %v", app.App, info, err)
	}
	for _, key := range []string{"CFBundleURLTypes", "CFBundleDocumentTypes", "NSUserActivityTypes"} {
		if exec.Command("plutil", "-extract", key, "xml1", "-o", "/dev/null", filepath.Join(app.App, "Info.plist")).Run() == nil {
			t.Errorf("the copy still has %s", key)
		}
	}
}

func TestPrepareKeepsTheOldCopyOnFailure(t *testing.T) {
	builds, dir := t.TempDir(), t.TempDir()
	if _, err := Prepare(t.Context(), smallApp(t, builds, "Small"), dir); err != nil {
		t.Fatal(err)
	}
	before := contents(t, dir)
	for name, bad := range map[string]struct {
		executable, want string
		flags            []string
	}{
		"escapes":    {"../../../../../../../../usr/bin/true", "not a program in the app", nil},
		"restricted": {"Small", "__RESTRICT", []string{"-Wl,-sectcreate,__RESTRICT,__restrict,/dev/null"}},
	} {
		if _, err := Prepare(t.Context(), smallApp(t, builds, bad.executable, bad.flags...), dir); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: got %v, want %q", name, err, bad.want)
		}
		if contents(t, dir) != before {
			t.Errorf("%s: the earlier copy changed", name)
		}
	}
}

func TestPrepareRefusesToOverwriteTheBuild(t *testing.T) {
	parent := t.TempDir()
	build := smallApp(t, parent, "Small")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(t.TempDir(), "Small.app")
	inner := smallApp(t, filepath.Join(outer, "Payload"), "Small")
	for name, c := range map[string][2]string{
		"same folder": {build, parent}, "through a link": {build, link}, "inside the build": {build, filepath.Join(build, "new", "sub")},
		"around the build": {inner, filepath.Dir(outer)},
	} {
		before := contents(t, c[0])
		if _, err := Prepare(t.Context(), c[0], c[1]); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Errorf("%s: got %v", name, err)
		}
		if _, err := os.Stat(c[0]); err != nil || contents(t, c[0]) != before {
			t.Fatalf("%s: the build changed: %v", name, err)
		}
	}
}

func TestHelperCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	// A compiler that fails leaves nothing behind.
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "xcrun"), []byte("#!/bin/sh\ncase \"$*\" in *clang*) exit 1;; esac\nexec /usr/bin/xcrun \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", fake+":"+path)
	if _, err := Helper(t.Context()); err == nil {
		t.Fatal("built without a compiler")
	}
	if left, _ := filepath.Glob(filepath.Join(cache, "*")); len(left) > 0 {
		t.Errorf("a failed build left %v", left)
	}
	t.Setenv("PATH", path)

	old, recent := filepath.Join(cache, "helper-old"), filepath.Join(cache, "helper-recent")
	for _, dir := range []string{old, recent} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lastWeek := time.Now().Add(-7 * 24 * time.Hour)
	if err := os.Chtimes(old, lastWeek, lastWeek); err != nil {
		t.Fatal(err)
	}
	built, err := Helper(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("a helper unused for a week is still there")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Error("a helper another Loupe may be using is gone")
	}

	first, err := os.Stat(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Dir(built), lastWeek, lastWeek); err != nil {
		t.Fatal(err)
	}
	if _, err := Helper(t.Context()); err != nil {
		t.Fatal(err)
	}
	if now, err := os.Stat(built); err != nil || !os.SameFile(first, now) {
		t.Errorf("this version's helper was built again after a week unused: %v", err)
	}

	if err := os.Truncate(built, 20000); err != nil {
		t.Fatal(err)
	}
	again, err := Helper(t.Context())
	if err != nil || again != built {
		t.Fatal(again, err)
	}
	if out, err := exec.Command("codesign", "--verify", built).CombinedOutput(); err != nil {
		t.Errorf("a damaged helper was used again: %s", out)
	}
}

func TestCloseStopsTheWholeGroup(t *testing.T) {
	i := &Instance{Log: filepath.Join(t.TempDir(), "app.log"), sock: filepath.Join(t.TempDir(), "s"), done: make(chan struct{})}
	i.cmd = exec.Command("/bin/sh", "-c", "sleep 60 & echo $!; wait")
	if err := i.start(); err != nil {
		t.Fatal(err)
	}
	var child int
	for deadline := time.Now().Add(5 * time.Second); child == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f, err := os.Open(i.Log); err == nil {
			line, _ := bufio.NewReader(f).ReadString('\n')
			child, _ = strconv.Atoi(strings.TrimSpace(line))
			f.Close()
		}
	}
	if child == 0 {
		t.Fatal("no child")
	}
	defer syscall.Kill(child, syscall.SIGKILL)
	i.Close()
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the app's child outlived it")
		}
	}
}
