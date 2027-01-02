//go:build darwin && arm64

package iosapp

import (
	"errors"
	"io"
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
	// The app's child alone keeps the other end open, so this one tells when it
	// has ended.
	alive, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer alive.Close()
	defer held.Close()
	i := &Instance{Log: filepath.Join(dir, logName), sock: filepath.Join(own, "sock", "0000aaaa"), done: make(chan struct{})}
	i.cmd = exec.Command("/bin/sh", "-c", "sleep 60 & exec 3>&-; echo $!; wait")
	i.cmd.ExtraFiles = []*os.File{held} // its descriptor 3
	// The system's sh starts another shell in its place, which is the app here.
	if err := i.start(data, "/bin/bash"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)
	held.Close()
	record := filepath.Join(own, "runs", "0000aaaa.json")
	expectThere(t, true, record)
	child := 0
	for deadline := time.Now().Add(5 * time.Second); child == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(i.Log)
		if line, _, ok := strings.Cut(string(b), "\n"); ok {
			child, _ = strconv.Atoi(line)
		}
	}
	if child <= 1 {
		t.Fatal("no child")
	}
	ended := func(within time.Duration) error {
		if err := alive.SetReadDeadline(time.Now().Add(within)); err != nil {
			t.Fatal(err)
		}
		_, err := alive.Read(make([]byte, 1))
		return err
	}
	if err := ended(50 * time.Millisecond); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the child does not run: %v", err)
	}
	i.Close()
	expectThere(t, false, record)
	if err := ended(2 * time.Second); err != io.EOF {
		// It still holds the pipe, so the id is still its own.
		if errors.Is(err, os.ErrDeadlineExceeded) {
			syscall.Kill(child, syscall.SIGKILL)
		}
		t.Fatalf("the app's child outlived it: %v", err)
	}
}

// Loupe writes nothing, not even its own store, for an app that cannot start.
func TestLaunchChecksBeforeItWrites(t *testing.T) {
	home, cwd, dir := ownHome(t), realTemp(t), realTemp(t)
	t.Chdir(cwd)
	app := filepath.Join(dir, "apps", "Small.app")
	write(t, filepath.Join(app, "Info.plist"), testPlist)
	program := func(path string) string {
		if err := os.Chmod(write(t, path, "a program"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := Prepared{App: app, Executable: program(filepath.Join(app, "Small"))}
	plain := write(t, filepath.Join(app, "plain"), "not a program")
	outside := program(filepath.Join(dir, "apps", "outside"))
	folder := filepath.Dir(program(filepath.Join(dir, "apps", "folder", "Small")))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "apps"), link); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	before := contents(t, dir)
	unchanged := func(name string) {
		t.Helper()
		if contents(t, dir) != before || contents(t, home) != "\n" || contents(t, cwd) != "\n" {
			t.Fatalf("%s: something was written", name)
		}
	}
	for name, o := range map[string]Options{
		"no data folder":              {App: good},
		"relative data folder":        {App: good, Data: "data"},
		"data folder here":            {App: good, Data: "."},
		"data folder with a NUL":      {App: good, Data: data + "\x00"},
		"data folder at the root":     {App: good, Data: "/"},
		"data folder in the app":      {App: good, Data: filepath.Join(app, "data")},
		"data folder around the app":  {App: good, Data: filepath.Join(dir, "apps")},
		"the same, through a link":    {App: good, Data: link},
		"no app":                      {Data: data},
		"no program":                  {App: Prepared{App: app}, Data: data},
		"relative app":                {App: Prepared{App: "Small.app", Executable: good.Executable}, Data: data},
		"an app that is gone":         {App: Prepared{App: app + ".old", Executable: good.Executable}, Data: data},
		"a folder that is not an app": {App: Prepared{App: folder, Executable: filepath.Join(folder, "Small")}, Data: data},
		"a program that is gone":      {App: Prepared{App: app, Executable: filepath.Join(app, "gone")}, Data: data},
		"a program not in the app":    {App: Prepared{App: app, Executable: outside}, Data: data},
		"a folder for a program":      {App: Prepared{App: app, Executable: app}, Data: data},
		"a file that is no program":   {App: Prepared{App: app, Executable: plain}, Data: data},
	} {
		if run, err := Launch(t.Context(), o); err == nil {
			run.Close()
			t.Errorf("%s: launched", name)
		}
		unchanged(name)
	}

	linked := Prepared{App: filepath.Join(link, "Small.app"), Executable: filepath.Join(link, "Small.app", "Small")}
	if o, err := (Options{App: linked, Data: data}).check(); err != nil || o.App != good {
		t.Errorf("got %+v, %v, want the real paths of %+v", o.App, err, good)
	}
	unchanged("a good one")
}

// The last log is there until a new one is, and goes only where a link is, not
// where it leads.
func TestLogReplacesTheLastOne(t *testing.T) {
	for name, c := range map[string]struct {
		before func(t *testing.T, dir, log string)
		fails  bool
	}{
		"none": {func(*testing.T, string, string) {}, false},
		"file": {func(t *testing.T, _, log string) { write(t, log, "old") }, false},
		"link": {func(t *testing.T, _, log string) {
			mine := write(t, filepath.Join(realTemp(t), "mine"), "mine")
			if err := os.Symlink(mine, log); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { expectFile(t, mine, "mine") })
		}, false},
		"folder in its place": {func(t *testing.T, _, log string) { write(t, filepath.Join(log, "file"), "old") }, true},
		"folder that cannot be written": {func(t *testing.T, dir, log string) {
			write(t, log, "old")
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := realTemp(t)
			path := filepath.Join(dir, logName)
			c.before(t, dir, path)
			before := contents(t, dir)
			data, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer data.Close()
			log, err := createLog(data)
			if c.fails {
				if err == nil {
					log.Close()
					t.Error("made a log")
				}
				if after := contents(t, dir); after != before {
					t.Errorf("the folder holds %q, and held %q", after, before)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			if _, err := log.Write([]byte("new")); err != nil {
				t.Fatal(err)
			}
			// The open file is the one with the name, and nothing else is left.
			if got, want := contents(t, dir), "\n/"+logName+"\nnew"; got != want {
				t.Errorf("the folder holds %q, want %q", got, want)
			}
		})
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
