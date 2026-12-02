//go:build !windows

package extmgr

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/bmcreations/loupe/internal/target"
)

// startProcess starts cmd as the leader of a process group of its own, so
// loupe's supervisor stopping loupe doesn't reach it and signalGroup reaches
// everything it spawns.
func startProcess(cmd *exec.Cmd) error {
	cmd.SysProcAttr = target.ProcGroupAttr()
	return cmd.Start()
}

// signalGroup signals every process in the group pgid. target.SignalPID
// signals one process only, which would leave an extension's own children.
func signalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(-pgid, sig)
}

func signalPID(pid int, sig syscall.Signal) error {
	if pid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(pid, sig)
}

// groupAlive reports whether any process is left in the group pgid. EPERM
// means one is, owned by someone else.
func groupAlive(pgid int) bool {
	return pgid > 1 && syscall.Kill(-pgid, 0) != syscall.ESRCH
}

func pidAlive(pid int) bool {
	return pid > 1 && syscall.Kill(pid, 0) != syscall.ESRCH
}

// processCommand answers pid's command line as ps shows it.
func processCommand(pid int) (string, error) {
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return strings.TrimSpace(string(out)), err
}

func getpgid(pid int) int {
	g, err := syscall.Getpgid(pid)
	if err != nil {
		return -1
	}
	return g
}
