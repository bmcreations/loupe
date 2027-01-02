//go:build darwin && arm64

package iosapp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

	// Stands in for lsregister, and says whether the copy was still there.
	unregistered := filepath.Join(outside, "unregistered")
	stub := filepath.Join(outside, "lsregister")
	check(os.WriteFile(stub, []byte("#!/bin/sh\n[ -d \"$2\" ] && echo \"$1 $2\" >> '"+unregistered+"'\n"), 0o755))
	real := lsregister
	lsregister = stub
	t.Cleanup(func() { lsregister = real })

	program, source := filepath.Join(outside, "program"), write(t, filepath.Join(outside, "main.c"), "#include <unistd.h>\nint main(void) { sleep(60); return 0; }")
	if out, err := exec.Command("xcrun", "--sdk", "macosx", "clang", "-o", program, source).CombinedOutput(); err != nil {
		t.Fatalf("clang: %s", out)
	}
	code, err := os.ReadFile(program)
	check(err)
	app := func(path string) string {
		check(os.MkdirAll(path, 0o755))
		check(os.WriteFile(filepath.Join(path, "App"), code, 0o755))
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

	// Apps whose parent is gone, as an app's is when its Loupe crashed.
	orphan := func(app string) process {
		out, err := exec.Command("/bin/sh", "-c", `set -m; "$1" >/dev/null 2>&1 & echo $!`, "sh", filepath.Join(app, "App")).Output()
		check(err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		check(err)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if p, ok := processByID(pid); ok && p.parent == 1 && p.program == filepath.Join(app, "App") {
				t.Cleanup(func() { end(p) })
				return p
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d did not become an orphan", pid)
			}
		}
	}
	record := func(name string, r run) string {
		b, err := json.Marshal(r)
		check(err)
		return write(t, of("runs", name+".json"), string(b))
	}
	recordOf := func(name string, p process) string {
		return record(name, run{PID: p.pid, Started: p.started, App: p.program})
	}
	leftover := orphan(stale[1])
	// No record names these, whatever folder they run from.
	elsewhere, unrecorded := orphan(kept[3]), orphan(kept[4])
	// One this test started, as Loupe does.
	busy := exec.Command(filepath.Join(kept[1], "App"))
	check(busy.Start())
	t.Cleanup(func() { busy.Process.Kill(); busy.Wait() })
	started, ok := processByID(busy.Process.Pid)
	if !ok {
		t.Fatal("no process")
	}
	dropped := []string{recordOf("00000001", leftover),
		record("00000002", run{PID: elsewhere.pid, Started: elsewhere.started - 1, App: elsewhere.program}),
		record("00000003", run{PID: unrecorded.pid, Started: unrecorded.started, Launcher: program, App: program})}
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

	check(Prune(t.Context(), []string{"kept", "helper-demo"}))

	expectThere(t, false, append(append(stale, dropped...), dead)...)
	expectThere(t, true, append(append(append(kept, recent...), records...), own1, live, full, file, named, in("linked"), in("gone", "Link.app"), of("helpers", "cccccccccccc"))...)
	if _, ok := processByID(leftover.pid); ok {
		t.Error("the leftover process is still running")
	}
	for name, p := range map[string]process{"this Loupe's app": started, "a program of another folder": elsewhere, "a program with no record of its own": unrecorded} {
		if _, ok := processByID(p.pid); !ok {
			t.Errorf("stopped %s", name)
		}
	}
	// Only real copies are registered, and they go from the record first.
	got, _ := os.ReadFile(unregistered)
	if want := "-u " + stale[0] + "\n-u " + stale[1] + "\n"; string(got) != want {
		t.Errorf("unregistered %q, want %q", got, want)
	}
	check(Prune(t.Context(), []string{"kept", "helper-demo"}))
	ownHome(t)
	check(Prune(t.Context(), nil)) // with no folders at all
}

// A link in place of one of Loupe's folders, or of its lock, leads nowhere.
func TestStoreRefusesLinks(t *testing.T) {
	for _, name := range []string{"", "sock", "runs", "helpers", "lock"} {
		t.Run("link "+name, func(t *testing.T) {
			_, own := pruneFolders(t)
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
