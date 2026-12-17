//go:build !windows

package android

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// lockPort takes the lock file of console port p in dir, or in
// /tmp/loupe-ports-<uid> when dir is "". It returns held when another
// process holds the lock. The file stays open for as long as this loupe keeps
// the pair, and the kernel drops the lock when the process dies. The
// directory is /tmp, not one under HOME, so loupes started with different
// HOMEs still see each other.
func lockPort(dir string, p int) (lock *os.File, held bool, err error) {
	if dir == "" {
		dir = fmt.Sprintf("/tmp/loupe-ports-%d", os.Getuid())
	}
	if err := portLockDir(dir); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(p)+".lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("flock: %w", err)
	}
	return f, false, nil
}

// portLockDir makes dir if it is missing and refuses it unless it is a real
// directory this user owns that no one else can write to or read.
func portLockDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not owned by this user", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is open to other users (%v)", dir, fi.Mode().Perm())
	}
	return nil
}

// connRefused reports whether a dial failed because nothing listens.
func connRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}
