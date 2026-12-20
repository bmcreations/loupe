//go:build !windows

package httpapi

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFile takes an exclusive lock on f, or reports false when another
// process holds it.
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// pidAlive reports whether a process with pid may still be running on this
// machine. Only a clear "no such process" counts as gone, so a pid this user
// may not signal is taken as alive.
func pidAlive(pid int) bool {
	return pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
