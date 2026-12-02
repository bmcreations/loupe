//go:build windows

package extmgr

import (
	"errors"
	"os/exec"
	"syscall"
)

var errUnsupported = errors.New("managed extensions are unsupported on Windows")

func startProcess(cmd *exec.Cmd) error { return errUnsupported }

func signalGroup(pgid int, sig syscall.Signal) error { return errUnsupported }

func signalPID(pid int, sig syscall.Signal) error { return errUnsupported }

func groupAlive(pgid int) bool { return false }

func pidAlive(pid int) bool { return false }

func processCommand(pid int) (string, error) { return "", errUnsupported }

func getpgid(pid int) int { return -1 }
