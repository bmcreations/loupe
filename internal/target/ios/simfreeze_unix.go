//go:build !windows

package ios

import (
	"errors"
	"os"
	"syscall"
)

var sigStop, sigCont = syscall.SIGSTOP, syscall.SIGCONT

func killPID(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

func pidExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// tryFlock takes f's flock without waiting; ok is false while another open
// file holds a conflicting one.
func tryFlock(f *os.File, exclusive bool) (bool, error) {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func funlock(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
