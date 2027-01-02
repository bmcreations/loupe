//go:build darwin && arm64

package iosapp

import (
	"bytes"
	"crypto/rand"
	"debug/macho"
	"encoding/binary"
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

// A device build has a profile and entitlements, which a copy for the Mac must
// not keep. This one is signed ad hoc, so without an identity or a keychain.
func TestPrepareDropsTheSigning(t *testing.T) {
	const group = "group.dev.example.app"
	build := smallApp(t, t.TempDir(), "Small")
	write(t, filepath.Join(build, "embedded.mobileprovision"), "profile")
	rights := write(t, filepath.Join(t.TempDir(), "rights.plist"),
		`<plist version="1.0"><dict><key>com.apple.security.application-groups</key><array><string>`+group+`</string></array></dict></plist>`)
	if out, err := exec.Command("codesign", "--force", "--sign", "-", "--timestamp=none", "--entitlements", rights, build).CombinedOutput(); err != nil {
		t.Fatalf("codesign: %s", out)
	}
	entitled := func(app string) bool {
		t.Helper()
		out, err := exec.Command("codesign", "--display", "--entitlements", "-", app).CombinedOutput()
		if err != nil {
			t.Fatalf("codesign: %s", out)
		}
		return bytes.Contains(out, []byte(group))
	}
	if !entitled(build) {
		t.Fatal("the build has no entitlements to drop")
	}
	app, err := Prepare(t.Context(), build, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	expectThere(t, false, filepath.Join(app.App, "embedded.mobileprovision"))
	if entitled(app.App) {
		t.Error("the copy still has the entitlements")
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
// Each case is one change to a launch that is good.
func TestLaunchChecksBeforeItWrites(t *testing.T) {
	dir := realTemp(t)
	good, err := Prepare(t.Context(), smallApp(t, realTemp(t), "Small"), filepath.Join(dir, "apps"))
	if err != nil {
		t.Fatal(err)
	}
	// From here on with a home folder that Loupe has not used.
	home, cwd := ownHome(t), realTemp(t)
	t.Chdir(cwd)
	in := func(name string) string { return filepath.Join(dir, name) }
	link := func(to, name string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(in(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, in(name)); err != nil {
			t.Fatal(err)
		}
		return in(name)
	}
	edit := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %s", name, out)
		}
	}
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// changed is a copy of the good app after change.
	changed := func(name string, change func(p *Prepared)) Prepared {
		t.Helper()
		p, app := good, in(filepath.Join("changed", name, "Small.app"))
		if err := os.MkdirAll(filepath.Dir(app), 0o755); err != nil {
			t.Fatal(err)
		}
		edit("cp", "-Rc", good.App, app)
		p.App, p.Executable = app, filepath.Join(app, "Small")
		change(&p)
		return p
	}
	// with puts other contents in the program, which stays executable.
	with := func(name, contents string) Prepared {
		t.Helper()
		return changed(name, func(p *Prepared) { write(t, p.Executable, contents) })
	}
	code, err := macho.Open(good.Executable)
	if err != nil {
		t.Fatal(err)
	}
	defer code.Close()
	program := []byte(read(good.Executable))
	flipped := bytes.Clone(program)
	flipped[code.Section("__text").Offset] ^= 1
	catalyst := []uint32{loadBuildVersion, platformCatalyst, 14 << 16, 27 << 16, 0}
	intel := []byte(read(machO(t, catalyst)))
	binary.LittleEndian.PutUint32(intel[4:], uint32(macho.CpuAmd64))

	data, apps, outside := in("data"), in("apps"), in("outside")
	file := write(t, filepath.Join(outside, "file"), "mine")
	if err := os.Chmod(file, 0o755); err != nil {
		t.Fatal(err)
	}
	linked := link(outside, "linked")
	const (
		noPath   = "is not the full path of a folder."
		noFolder = "is not a folder, or is a link to one."
		overlap  = "would overlap the app"
		ours     = "would overlap Loupe's own folder"
		closed   = "cannot be written"
		noApp    = "is not the full path of an app or its program."
		foreign  = "is not a program made for this Mac."
		damaged  = "is damaged."
	)
	type attempt struct {
		app        Prepared
		data, want string
	}
	loupe := filepath.Join(home, "Library", "Caches", "loupe")
	own := filepath.Join(loupe, "headless-ios-run")
	cases := map[string]attempt{
		"no data folder":                {good, "", noPath},
		"relative data folder":          {good, "data", noPath},
		"data folder here":              {good, ".", noPath},
		"data folder with a NUL":        {good, data + "\x00", noPath},
		"data folder at the root":       {good, "/", noPath},
		"data folder in the app":        {good, filepath.Join(good.App, "data"), overlap},
		"data folder around the app":    {good, apps, overlap},
		"a link to a folder around it":  {good, link(apps, "around"), noFolder},
		"a file for a data folder":      {good, file, noFolder},
		"a link to another folder":      {good, linked, noFolder},
		"a link to a file":              {good, link(file, "to file"), noFolder},
		"a link to nothing":             {good, link(in("nothing"), "to nothing"), noFolder},
		"data folder below a link":      {good, filepath.Join(linked, "data"), noFolder},
		"new folders below a link":      {good, filepath.Join(linked, "some", "new", "data"), noFolder},
		"data folder below a file":      {good, filepath.Join(file, "data"), noFolder},
		"data folder with a linked tmp": {good, filepath.Dir(link(outside, "data1/tmp")), noFolder},
		"with a linked Library":         {good, filepath.Dir(link(outside, "data2/Library")), noFolder},
		"with linked preferences":       {good, filepath.Dir(filepath.Dir(link(outside, "data3/Library/Preferences"))), noFolder},
		"with a file for a Library":     {good, filepath.Dir(write(t, in("data4/Library"), "mine")), noFolder},
		"the store":                     {good, own, ours},
		"the store's lock":              {good, filepath.Join(own, "lock"), ours},
		"data folder in the store":      {good, filepath.Join(own, "sock", "data"), ours},
		"data folder around the store":  {good, loupe, ours},
		"the home folder":               {good, home, ours},
		"no app":                        {Prepared{}, data, noApp},
		"no program":                    {Prepared{App: good.App, BundleID: good.BundleID}, data, noApp},
		"relative app":                  {Prepared{App: "Small.app", Executable: good.Executable, BundleID: good.BundleID}, data, noApp},
		"an app that is gone":           {Prepared{App: good.App + ".old", Executable: good.Executable, BundleID: good.BundleID}, data, "no such file"},
		"a folder that is not an app":   {Prepared{App: outside, Executable: file, BundleID: good.BundleID}, data, "is not an app."},
		"a program that is gone":        {Prepared{App: good.App, Executable: filepath.Join(good.App, "gone"), BundleID: good.BundleID}, data, "no such file"},
		"a program not in the app":      {Prepared{App: good.App, Executable: file, BundleID: good.BundleID}, data, "is not in the app."},
		"a folder for a program":        {Prepared{App: good.App, Executable: good.App, BundleID: good.BundleID}, data, "is not a program."},
		"a file that cannot be run":     {Prepared{App: good.App, Executable: filepath.Join(good.App, "Info.plist"), BundleID: good.BundleID}, data, "is not a program."},
		"text for a program":            {with("text", "a program"), data, foreign},
		"a program cut short":           {with("cut", string(program[:16])), data, foreign},
		"a program for iOS":             {with("iOS", read(machO(t, []uint32{loadBuildVersion, platformIOS, 17 << 16, 27 << 16, 0}))), data, foreign},
		"a program for Intel":           {with("Intel", string(intel)), data, foreign},
		"a library for a program":       {with("library", read(filepath.Join(smallApp(t, realTemp(t), "Small", "-dynamiclib"), "Small"))), data, foreign},
		"an encrypted program":          {with("encrypted", read(machO(t, catalyst, []uint32{loadEncryption64, 0x4000, 0x4000, 1, 0}))), data, errEncrypted.Error()},
		"a program changed once signed": {with("flipped", string(flipped)), data, damaged},
		"an Info.plist changed since then": {changed("plist", func(p *Prepared) {
			edit("plutil", "-replace", "LSUIElement", "-bool", "NO", filepath.Join(p.App, "Info.plist"))
		}), data, damaged},
		"an Info.plist for another program": {changed("name", func(p *Prepared) {
			edit("plutil", "-replace", "CFBundleExecutable", "-string", "Other", filepath.Join(p.App, "Info.plist"))
		}), data, `CFBundleExecutable "Other", not "Small"`},
		"another program in the app": {changed("other", func(p *Prepared) {
			p.Executable = filepath.Join(p.App, "Other")
			edit("cp", filepath.Join(p.App, "Small"), p.Executable)
		}), data, `CFBundleExecutable "Small", not "Other"`},
		"another app's id": {changed("id", func(p *Prepared) { p.BundleID = "dev.example.other" }), data, `CFBundleIdentifier "dev.example.app", not "dev.example.other"`},
	}

	if os.Geteuid() != 0 { // who can write anywhere
		makeClosed := func(path string) {
			t.Helper()
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(path, 0o700) })
			if err := os.Chmod(path, 0o500); err != nil {
				t.Fatal(err)
			}
		}
		for name, c := range map[string]struct{ closed, data string }{
			"new data folder in a closed one":    {"closed1", "closed1/data"},
			"new folders in a closed one":        {"closed2", "closed2/some/new/data"},
			"closed data folder without folders": {"closed3", "closed3"},
			"closed Library without preferences": {"closed4/Library", "closed4"},
			"closed preferences":                 {"closed5/Library/Preferences", "closed5"},
		} {
			makeClosed(in(c.closed))
			cases[name] = attempt{good, in(c.data), closed}
		}
		// Nothing has to be made in this Library.
		if err := os.MkdirAll(in("open/Library/Preferences"), 0o700); err != nil {
			t.Fatal(err)
		}
		makeClosed(in("open/Library"))
		if got, err := checkData(in("open")); err != nil || got != in("open") {
			t.Errorf("a closed Library with open preferences: got %q, %v", got, err)
		}
	}

	before, homeBefore := contents(t, dir), "\n"
	unchanged := func(name string) {
		t.Helper()
		if contents(t, dir) != before || contents(t, home) != homeBefore || contents(t, cwd) != "\n" {
			t.Fatalf("%s: something was written", name)
		}
	}
	checkGood := func() {
		t.Helper()
		through := good
		through.App = filepath.Join(link(apps, "apps link"), "Small.app")
		through.Executable = filepath.Join(through.App, "Small")
		defer os.Remove(in("apps link"))
		for _, app := range []Prepared{good, through} {
			if o, err := (Options{App: app, Data: data}).check(t.Context()); err != nil || o.App != good || o.Data != data {
				t.Fatalf("got %+v, %v, want the real paths of %+v", o, err, good)
			}
		}
	}
	// Without this, a case could fail for another reason than its own.
	checkGood()
	unchanged("a good one")
	for name, c := range cases {
		run, err := Launch(t.Context(), Options{App: c.app, Data: c.data})
		if err == nil {
			run.Close()
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
		unchanged(name)
	}

	// The same for what was good before the store was held, and is not any more.
	if err := locked(t.Context(), func(*store) error { return nil }); err != nil {
		t.Fatal(err)
	}
	homeBefore = contents(t, home)
	cases["the store's lock"] = attempt{good, filepath.Join(own, "lock"), noFolder} // a file by now
	for name, c := range cases {
		err := locked(t.Context(), func(s *store) error {
			run, err := s.launch(t.Context(), Options{App: c.app, Data: c.data})
			if err == nil {
				run.Close()
			}
			return err
		})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s, with the store held: got %v, want %q", name, err, c.want)
		}
		unchanged(name + ", with the store held")
	}
	checkGood()
}

// A data folder that would be in the store, or around it, is refused before the
// store is there, and by any path that leads to it. This only checks, and so
// writes nothing whatever the outcome.
func TestDataFolderIsNotTheStore(t *testing.T) {
	home := t.TempDir() // below /var, a link, unless TMPDIR says otherwise
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	const (
		store = "Library/Caches/loupe/headless-ios-run"
		ours  = "would overlap Loupe's own folder"
		noApp = "is not the full path of an app or its program." // what is checked next
	)
	type attempt struct{ home, data, want string }
	cases := []attempt{
		{real, filepath.Join(real, store, "lock"), ours},
		{real, filepath.Join(home, store, "lock"), ours},
		{home, filepath.Join(real, store, "lock"), ours},
		{home, filepath.Join(real, "Library"), ours},
		{real, filepath.Join(real, strings.ToUpper(store), "lock"), ours},
		{real, filepath.Join(real, store+"-2", "data"), noApp},
		{real, filepath.Join(real, "Library/Caches/loupe/headless-ios/app/data"), noApp},
	}
	// The system's other path for the same folder, which is no link.
	other := filepath.Join("/System/Volumes/Data", real)
	if a, err := os.Stat(other); err == nil {
		if b, err := os.Stat(real); err == nil && os.SameFile(a, b) {
			cases = append(cases,
				attempt{real, filepath.Join(other, store, "lock"), ours},
				attempt{other, filepath.Join(real, store, "lock"), ours},
				attempt{other, filepath.Join(real, "Library"), ours})
		}
	}
	for _, c := range cases {
		t.Setenv("HOME", c.home)
		if _, err := (Options{Data: c.data}).check(t.Context()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s, with the home folder %s: got %v, want %q", c.data, c.home, err, c.want)
		}
		if contents(t, real) != "\n" {
			t.Fatalf("%s: something was written", c.data)
		}
	}
}

// A folder is made where its path says, below the system's own links too, and
// not where another link leads.
func TestOpenFolder(t *testing.T) {
	dir := t.TempDir() // below /var, a link, unless TMPDIR says otherwise
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // made, and then found
		root, got, err := openFolder(filepath.Join(dir, "some", "new", "folder"))
		if err != nil {
			t.Fatal(err)
		}
		root.Close()
		if want := filepath.Join(real, "some", "new", "folder"); got != want {
			t.Errorf("opened %s, want %s", got, want)
		}
	}
	// The system's links are followed on the way to a folder, and are not one.
	// Others use where they lead, so only what never writes may be called here.
	for _, link := range []string{"/var", "/tmp"} {
		to, err := filepath.EvalSymlinks(link)
		if err != nil {
			t.Fatal(err)
		}
		name := "loupe-test-" + rand.Text() // which is not there
		at, got, missing, err := walkFolder(filepath.Join(link, name))
		if err != nil {
			t.Fatal(err)
		}
		at.Close()
		if got != to || len(missing) != 1 || missing[0] != name {
			t.Errorf("%s leads to %s, without %v, want %s without %s", link, got, missing, to, name)
		}
		for _, path := range []string{link, link + "/"} {
			if _, err := checkData(path); err == nil || !strings.Contains(err.Error(), "link to one") {
				t.Errorf("%s as a data folder: %v", path, err)
			}
		}
	}

	outside := realTemp(t)
	if err := os.Symlink(outside, filepath.Join(real, "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"link", "link/new", "link/some/new"} {
		root, _, err := openFolder(filepath.Join(real, path))
		if err == nil {
			root.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "link to one") {
			t.Errorf("%s: %v", path, err)
		}
	}
	if left, err := os.ReadDir(outside); err != nil || len(left) > 0 {
		t.Errorf("a link led to %v, %v", left, err)
	}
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
