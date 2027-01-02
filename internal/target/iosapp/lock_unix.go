//go:build !windows

package iosapp

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFile takes an exclusive lock on f, or reports false when it is held,
// in this process too.
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}
