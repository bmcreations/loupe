//go:build darwin && arm64

package iosapp

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPrune(t *testing.T) {
	// A socket's path has to be short.
	cache, err := os.MkdirTemp("", "prune")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(cache) })
	if cache, err = filepath.EvalSymlinks(cache); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	in := func(parts ...string) string { return filepath.Join(append([]string{cache}, parts...)...) }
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

	program, source := filepath.Join(outside, "program"), filepath.Join(outside, "main.c")
	check(os.WriteFile(source, []byte("#include <unistd.h>\nint main(void) { sleep(60); return 0; }"), 0o644))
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

	stale := []string{app(in("gone", "Gone.app")), app(in("left", "Left.app")), app(in("gone", "stage-1")), app(in("kept", "stage-2")), in("helper-old")}
	kept := []string{app(in("kept", "Kept.app")), app(in("busy", "Busy.app")), app(in("gone", "data", "Documents", "Own.app")), app(filepath.Join(outside, "Other.app"))}
	recent := []string{app(in("recent", "Recent.app")), app(in("recent", "stage-3")), in("helper-recent")}
	check(os.MkdirAll(in("helper-old"), 0o755))
	check(os.MkdirAll(in("helper-recent"), 0o755))
	check(os.Symlink(outside, in("linked")))
	check(os.Symlink(kept[3], in("gone", "Link.app")))
	yesterday := time.Now().Add(-25 * time.Hour)
	for _, path := range append(stale[:len(stale):len(stale)], kept...) {
		check(os.Chtimes(path, yesterday, yesterday))
	}

	// One this test started, as Loupe does, and two whose parent is gone.
	busy := exec.Command(filepath.Join(kept[1], "App"))
	check(busy.Start())
	t.Cleanup(func() { busy.Process.Kill(); busy.Wait() })
	orphan := func(app string) int {
		out, err := exec.Command("/bin/sh", "-c", `set -m; "$1" >/dev/null 2>&1 & echo $!`, "sh", filepath.Join(app, "App")).Output()
		check(err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		check(err)
		t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if p, ok := processByID(pid); ok && p.parent == 1 && filepath.Base(p.program) == "App" {
				return pid
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d did not become an orphan", pid)
			}
		}
	}
	leftover, foreign := orphan(stale[1]), orphan(kept[3])

	check(os.MkdirAll(in("sock"), 0o700))
	dead, live, full, file := in("sock", "0000dead"), in("sock", "0000aaaa"), in("sock", "0000bbbb"), in("sock", "0000cccc")
	check(os.WriteFile(file, nil, 0o600))
	for _, path := range []string{dead, live} {
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		check(err)
		l.SetUnlinkOnClose(false)
		if path == dead {
			l.Close()
		} else {
			defer l.Close()
		}
	}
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

	check(prune(t.Context(), cache, []string{"kept"}))

	for _, path := range append(stale, dead) {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
	for _, path := range append(append(kept, recent...), live, full, file, in("linked"), in("gone", "Link.app")) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("removed: %v", err)
		}
	}
	if _, ok := processByID(leftover); ok {
		t.Error("the leftover process is still running")
	}
	for name, pid := range map[string]int{"this Loupe's app": busy.Process.Pid, "a program of another folder": foreign} {
		if _, ok := processByID(pid); !ok {
			t.Errorf("stopped %s", name)
		}
	}
	// Only real copies are registered, and they go from the record first.
	record, _ := os.ReadFile(unregistered)
	if want := "-u " + stale[0] + "\n-u " + stale[1] + "\n"; string(record) != want {
		t.Errorf("unregistered %q, want %q", record, want)
	}
	check(prune(t.Context(), cache, []string{"kept"}))
	check(prune(t.Context(), in("none"), nil))
}
