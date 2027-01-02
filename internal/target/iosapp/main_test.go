//go:build darwin && arm64

package iosapp

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
		return m.Run()
	}())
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

// end stops a process a test started, unless its id is another's by now.
func end(p process) {
	if now, ok := processByID(p.pid); ok && now.started == p.started && now.program == p.program {
		syscall.Kill(p.pid, syscall.SIGKILL)
	}
}
