//go:build darwin && arm64

package iosapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// userHome is the home folder of whoever runs the tests. Only the tools that
// build and sign get it.
var userHome string

// Every test works in a home folder of its own, so none finds or prunes what a
// Loupe on this Mac uses. It lies in the real one, which apps must not reach,
// and its path is short, for the sockets.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		var err error
		if userHome, err = os.UserHomeDir(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		home, err := makeHome()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(home)
		os.Setenv("HOME", home)
		childrenOnly()
		return m.Run()
	}())
}

// childrenOnly keeps the tests from looking at, or stopping, a process they did
// not start. Launch needs to find its own; the rest takes ownProcesses.
func childrenOnly() {
	errOthers := errors.New("a test brings its own processes")
	system.byID = func(pid int) (process, bool) {
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil || int(info.Eproc.Ppid) != os.Getpid() {
			return process{}, false
		}
		return describe(info)
	}
	system.all = func() ([]process, error) { return nil, errOthers }
	system.held = func(context.Context, string) bool { return true }
	system.kill = func(int, syscall.Signal) error { return errOthers }
}

// ownProcesses makes ps the only processes there are for one test, and returns
// them by id. None is real. One without a program is one the system does not
// describe, and no process holds a socket.
func ownProcesses(t *testing.T, ps ...process) map[int]process {
	t.Helper()
	before := system
	t.Cleanup(func() { system = before })
	table := map[int]process{}
	for _, p := range ps {
		table[p.pid] = p
	}
	system.byID = func(pid int) (process, bool) { return table[pid], table[pid].program != "" }
	system.all = func() (all []process, _ error) {
		for _, p := range table {
			if p.program != "" {
				all = append(all, p)
			}
		}
		return all, nil
	}
	system.held = func(context.Context, string) bool { return false }
	system.kill = func(pid int, _ syscall.Signal) error {
		if _, ok := table[pid]; !ok {
			return syscall.ESRCH
		}
		delete(table, pid)
		return nil
	}
	return table
}

func makeHome() (string, error) {
	caches, err := filepath.EvalSymlinks(filepath.Join(userHome, "Library/Caches"))
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(caches, "lg-")
}

// ownHome gives one test a home folder that no other test has used.
func ownHome(t *testing.T) string {
	t.Helper()
	home, err := makeHome()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	return home
}

// realTemp is t.TempDir without links in its path, as the system reports it.
func realTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func write(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); string(b) != want || err != nil {
		t.Errorf("%s holds %q (%v), want %q", path, b, err, want)
	}
}
