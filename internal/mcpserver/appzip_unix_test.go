//go:build !windows

package mcpserver

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A file the walk saw as regular and a build swapped since for a FIFO, or a
// link to one, fails at once. Opening a FIFO with no writer blocks, and that
// open ignores the install's context.
func TestZipAppRefusesAFileSwappedSinceTheWalk(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside the bundle"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		swap func(path string) error
	}{
		{"fifo", func(p string) error { return syscall.Mkfifo(p, 0o644) }},
		{"link to a fifo", func(p string) error { return os.Symlink(fifo, p) }},
		{"link to a file", func(p string) error { return os.Symlink(outside, p) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "Info.plist")
			if err := os.WriteFile(path, []byte("plist"), 0o644); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := tc.swap(path); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- addZipEntry(zip.NewWriter(io.Discard), path, "Demo.app/Info.plist", fi) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("addZipEntry = nil, want an error for a swapped file")
				}
			case <-time.After(2 * time.Second):
				// Unblock the leaked open by opening the write end.
				if w, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
					w.Close()
				}
				t.Fatal("addZipEntry blocked on the swapped file")
			}
		})
	}
}
