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
	_, own := pruneFolders(t)
	helpers := filepath.Join(own, "helpers")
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
	if left, _ := filepath.Glob(filepath.Join(helpers, "*")); len(left) > 0 {
		t.Errorf("a failed build left %v", left)
	}
	t.Setenv("PATH", path)

	old, recent := filepath.Join(helpers, "0123456789ab"), filepath.Join(helpers, "bbbbbbbbbbbb")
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
	_, own := pruneFolders(t)
	data, dir, err := openData(realTemp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	i := &Instance{Log: filepath.Join(dir, logName), sock: filepath.Join(own, "sock", "0000aaaa"), done: make(chan struct{})}
	i.cmd = exec.Command("/bin/sh", "-c", "sleep 60 & echo $!; wait")
	// The system's sh starts another shell in its place, which is the app here.
	if err := i.start(data, "/bin/bash"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)
	record := filepath.Join(own, "runs", "0000aaaa.json")
	expectThere(t, true, record)
	var child process
	for deadline := time.Now().Add(5 * time.Second); child.pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f, err := os.Open(i.Log); err == nil {
			line, _ := bufio.NewReader(f).ReadString('\n')
			pid, _ := strconv.Atoi(strings.TrimSpace(line))
			f.Close()
			if p, ok := processByID(pid); ok && p.program == "/bin/sleep" {
				child = p
			}
		}
	}
	if child.pid == 0 {
		t.Fatal("no child")
	}
	defer end(child)
	i.Close()
	expectThere(t, false, record)
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p, ok := processByID(child.pid); !ok || p.started != child.started {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the app's child outlived it")
		}
	}
}

// The app can write in its data folder, and Loupe writes there before the next
// launch, outside the sandbox.
func TestDataFolderLinks(t *testing.T) {
	for _, name := range []string{"", "tmp", "Library", "Library/Preferences"} {
		dir, outside := realTemp(t), realTemp(t)
		data := filepath.Join(dir, "data")
		if err := os.MkdirAll(filepath.Dir(filepath.Join(data, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(data, name)); err != nil {
			t.Fatal(err)
		}
		root, _, err := openData(data)
		if err == nil {
			root.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "link") {
			t.Errorf("a link in place of data/%s: %v", name, err)
		}
		if left, err := os.ReadDir(outside); err != nil || len(left) > 0 {
			t.Errorf("a link in place of data/%s led to %v, %v", name, left, err)
		}
	}

	data, outside := realTemp(t), realTemp(t)
	preferences := filepath.Join(data, "Library/Preferences/com.apple.Accessibility.plist")
	if err := os.MkdirAll(filepath.Dir(preferences), 0o700); err != nil {
		t.Fatal(err)
	}
	// A link to a file, and a second name for one.
	linked, twin := write(t, filepath.Join(outside, "linked"), "mine"), write(t, filepath.Join(outside, "twin"), "mine")
	if err := os.Symlink(linked, preferences); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(twin, filepath.Join(data, logName)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time over Loupe's own files
		root, _, err := openData(data)
		if err != nil {
			t.Fatal(err)
		}
		log, err := createLog(root)
		if err != nil {
			t.Fatal(err)
		}
		log.Write([]byte("hello"))
		log.Close()
		root.Close()
	}
	expectFile(t, linked, "mine")
	expectFile(t, twin, "mine")
	expectFile(t, preferences, accessibilityOn)
	expectFile(t, filepath.Join(data, logName), "hello")
}
