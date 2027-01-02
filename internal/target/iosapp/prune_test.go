//go:build darwin && arm64

package iosapp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// pruneFolders returns the folders of a Loupe that has run nothing yet.
func pruneFolders(t *testing.T) (cache, run string) {
	t.Helper()
	ownHome(t)
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if run, err = storeDir(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cache, run} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return cache, run
}

func age(t *testing.T, paths ...string) {
	t.Helper()
	yesterday := time.Now().Add(-25 * time.Hour)
	for _, path := range paths {
		if err := os.Chtimes(path, yesterday, yesterday); err != nil {
			t.Fatal(err)
		}
	}
}

// deadSocket leaves a socket no process holds.
func deadSocket(t *testing.T, path string) string {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	return path
}

func expectThere(t *testing.T, want bool, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s is there: %v, want %v", path, err == nil, want)
		}
	}
}

// unregistered puts a script in place of lsregister for one test. It returns the
// file where that notes each copy it is given, if the copy is still there.
func unregistered(t *testing.T) string {
	t.Helper()
	dir := realTemp(t)
	log := filepath.Join(dir, "unregistered")
	stub := write(t, filepath.Join(dir, "lsregister"), "#!/bin/sh\n[ -d \"$2\" ] && echo \"$1 $2\" >> '"+log+"'\n")
	if err := os.Chmod(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	real := lsregister
	lsregister = stub
	t.Cleanup(func() { lsregister = real })
	return log
}

// addRun puts a record in the store at own.
func addRun(t *testing.T, own, name string, r run) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return write(t, filepath.Join(own, "runs", name+".json"), string(b))
}

func TestPrune(t *testing.T) {
	cache, own := pruneFolders(t)
	outside := realTemp(t)
	in := func(parts ...string) string { return filepath.Join(append([]string{cache}, parts...)...) }
	of := func(parts ...string) string { return filepath.Join(append([]string{own}, parts...)...) }
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	log := unregistered(t)
	app := func(path string) string {
		write(t, filepath.Join(path, "App"), "a program")
		return path
	}
	helper := func(path string) string {
		for _, file := range []string{helperFile, launcherFile} {
			write(t, filepath.Join(path, file), "old")
		}
		return path
	}

	stale := []string{app(in("gone", "Gone.app")), app(in("left", "Left.app")), app(in("gone", "stage-1")), app(in("kept", "stage-2")),
		helper(of("helpers", "0123456789ab")), helper(of("helpers", "build-1"))}
	// An app's folder can have any name, also one a helper's once had.
	kept := []string{app(in("kept", "Kept.app")), app(in("busy", "Busy.app")), app(in("gone", "data", "Documents", "Own.app")), app(filepath.Join(outside, "Other.app")),
		app(in("foreign", "Foreign.app")), app(in("helper-demo", "Demo.app")), in("helper-demo"), in("sock", "data"), in("runs"),
		helper(of("helpers", "mine")), helper(of("helpers", "aaaaaaaaaaaa"))}
	for _, dir := range []string{in("sock", "data"), in("runs"), of("sock"), of("runs")} {
		check(os.MkdirAll(dir, 0o700))
	}
	own1 := write(t, of("helpers", "aaaaaaaaaaaa", "notes.txt"), "not a helper")
	recent := []string{app(in("recent", "Recent.app")), app(in("recent", "stage-3")), helper(of("helpers", "bbbbbbbbbbbb")), helper(of("helpers", "build-2"))}
	check(os.Symlink(outside, in("linked")))
	check(os.Symlink(kept[3], in("gone", "Link.app")))
	check(os.Symlink(filepath.Dir(kept[3]), of("helpers", "cccccccccccc")))
	age(t, stale...)
	age(t, kept...)

	// The parent of an app becomes process 1 when its Loupe crashes.
	recordOf := func(name string, p process) string {
		return addRun(t, own, name, run{PID: p.pid, Started: p.started, App: p.program})
	}
	leftover := process{pid: 1001, parent: 1, started: 11, program: filepath.Join(stale[1], "App")}
	// No record names these, whatever folder they run from.
	elsewhere := process{pid: 1002, parent: 1, started: 12, program: filepath.Join(kept[3], "App")}
	unrecorded := process{pid: 1003, parent: 1, started: 13, program: filepath.Join(kept[4], "App")}
	// One whose Loupe runs.
	started := process{pid: 1004, parent: os.Getpid(), started: 14, program: filepath.Join(kept[1], "App")}
	left := ownProcesses(t, leftover, elsewhere, unrecorded, started)
	other := filepath.Join(outside, "program")
	dropped := []string{recordOf("00000001", leftover),
		addRun(t, own, "00000002", run{PID: elsewhere.pid, Started: elsewhere.started - 1, App: elsewhere.program}),
		addRun(t, own, "00000003", run{PID: unrecorded.pid, Started: unrecorded.started, Launcher: other, App: other})}
	records := []string{recordOf("00000004", started), recordOf("other", elsewhere), write(t, of("runs", "00000005.json"), "{")}

	dead, live, full, file := deadSocket(t, of("sock", "0000dead")), of("sock", "0000aaaa"), of("sock", "0000bbbb"), write(t, of("sock", "0000cccc"), "")
	named := deadSocket(t, of("sock", "other"))
	l, err := net.Listen("unix", live)
	check(err)
	defer l.Close()
	// An app that does not answer refuses connections, as a dead socket does.
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	check(err)
	defer unix.Close(fd)
	check(unix.Bind(fd, &unix.SockaddrUnix{Name: full}))
	check(unix.Listen(fd, 1))
	for refused, i := false, 0; !refused; i++ {
		conn, err := net.Dial("unix", full)
		if refused = err != nil; !refused {
			defer conn.Close()
		}
		if i == 10 {
			t.Fatal("the socket still takes connections")
		}
	}
	system.held = func(_ context.Context, socket string) bool { return socket == full }

	check(Prune(t.Context(), []string{"kept", "helper-demo"}))

	expectThere(t, false, append(append(stale, dropped...), dead)...)
	expectThere(t, true, append(append(append(kept, recent...), records...), own1, live, full, file, named, in("linked"), in("gone", "Link.app"), of("helpers", "cccccccccccc"))...)
	if _, ok := left[leftover.pid]; ok {
		t.Error("the leftover process is still running")
	}
	for name, p := range map[string]process{"this Loupe's app": started, "a program of another folder": elsewhere, "a program with no record of its own": unrecorded} {
		if _, ok := left[p.pid]; !ok {
			t.Errorf("stopped %s", name)
		}
	}
	// Only real copies are registered, and they go from the record first.
	got, _ := os.ReadFile(log)
	if want := "-u " + stale[0] + "\n-u " + stale[1] + "\n"; string(got) != want {
		t.Errorf("unregistered %q, want %q", got, want)
	}
	check(Prune(t.Context(), []string{"kept", "helper-demo"}))
	ownHome(t)
	check(Prune(t.Context(), nil)) // with no folders at all
}

// A link in place of the folder with the copies leads nowhere, whatever it holds.
func TestPruneRefusesALinkedCache(t *testing.T) {
	cache, _ := pruneFolders(t)
	ownProcesses(t)
	log, outside := unregistered(t), realTemp(t)
	app, stage := filepath.Join(outside, "app", "Mine.app"), filepath.Join(outside, "app", "stage-1")
	files := []string{write(t, filepath.Join(app, "App"), "mine"), write(t, filepath.Join(stage, "App"), "mine")}
	age(t, app, stage)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, cache); err != nil {
		t.Fatal(err)
	}
	if err := Prune(t.Context(), nil); err == nil {
		t.Error("pruned through a link")
	}
	for _, file := range files {
		expectFile(t, file, "mine")
	}
	expectThere(t, true, cache)
	expectThere(t, false, log)
}

// A copy stays as it is from the moment its launcher is on record until the app
// has ended, also while the one becomes the other.
func TestCopyInUse(t *testing.T) {
	const launcher = "/private/launcher"
	recorded := process{pid: 1001, parent: os.Getpid(), started: 11}
	as := func(program string, started int64) func(app string) []process {
		return func(app string) []process {
			p := recorded
			p.started, p.program = started, program
			if program == "app" {
				p.program = app
			}
			return []process{p}
		}
	}
	for state, c := range map[string]struct {
		processes func(app string) []process
		used      bool
	}{
		"launcher":                {as(launcher, 11), true},
		"between the two":         {as("", 11), true},
		"app":                     {as("app", 11), true},
		"ended":                   {func(string) []process { return nil }, false},
		"another with the id":     {as("/private/other", 12), false},
		"another, being replaced": {as("", 12), false},
	} {
		for name, change := range map[string]func(stage, app string) error{
			"replace": func(stage, app string) error {
				return locked(t.Context(), func(s *store) error { return s.replaceCopy(stage, app) })
			},
			"remove": func(_, app string) error { return Prepared{App: app}.Remove() },
			"prune":  func(_, _ string) error { return Prune(t.Context(), nil) },
		} {
			t.Run(name+", "+state, func(t *testing.T) {
				cache, own := pruneFolders(t)
				log := unregistered(t)
				app, stage := filepath.Join(cache, "app", "App.app"), filepath.Join(cache, "app", "new", "App.app")
				program := write(t, filepath.Join(app, "App"), "old")
				write(t, filepath.Join(stage, "App"), "new")
				age(t, app)
				ownProcesses(t, c.processes(program)...)
				record := addRun(t, own, "0000aaaa", run{PID: recorded.pid, Started: recorded.started, Launcher: launcher, App: program})

				err := change(stage, app)
				// Prune passes over what is in use; the others were asked for it.
				if refused := c.used && name != "prune"; (err != nil) != refused {
					t.Errorf("got %v, want an error: %v", err, refused)
				}
				switch {
				case c.used:
					expectFile(t, program, "old")
					expectThere(t, true, stage, record)
					expectThere(t, false, log)
				case name == "replace":
					expectFile(t, program, "new")
				default:
					expectThere(t, false, app)
				}
			})
		}
	}
}

// A link in place of one of Loupe's folders, or of its lock, leads nowhere.
func TestStoreRefusesLinks(t *testing.T) {
	for _, name := range []string{"", "sock", "runs", "helpers", "lock"} {
		t.Run("link "+name, func(t *testing.T) {
			_, own := pruneFolders(t)
			ownProcesses(t)
			outside := filepath.Join(filepath.Dir(own), "o")
			for _, dir := range []string{"helpers", "build-1"} {
				if err := os.MkdirAll(filepath.Join(outside, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			kept := []string{deadSocket(t, filepath.Join(outside, "0000dead")), write(t, filepath.Join(outside, "0000dead.json"), `{"pid":1}`), filepath.Join(outside, "build-1")}
			target := outside
			if name == "lock" {
				target = write(t, filepath.Join(outside, "file"), "mine")
			}
			age(t, filepath.Join(outside, "build-1"))
			if name == "" {
				if err := os.Remove(own); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, filepath.Join(own, name)); err != nil {
				t.Fatal(err)
			}
			if err := Prune(t.Context(), nil); err == nil {
				t.Error("pruned through a link")
			}
			expectThere(t, true, kept...)
			if name == "lock" {
				expectFile(t, target, "mine")
			}
		})
	}
}

func TestStoreLock(t *testing.T) {
	cache, _ := pruneFolders(t)
	ownProcesses(t)
	stale := filepath.Join(cache, "app", "App.app")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	age(t, stale)
	s, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	unlock, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := Prune(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("pruned while the store was held: %v", err)
	}
	// A launch marks the copy as used before it lets go.
	pruned := make(chan error, 1)
	go func() { pruned <- Prune(t.Context(), nil) }()
	time.Sleep(100 * time.Millisecond)
	now := time.Now()
	err = os.Chtimes(stale, now, now)
	unlock()
	if err := errors.Join(err, <-pruned); err != nil {
		t.Fatal(err)
	}
	expectThere(t, true, stale)
}
