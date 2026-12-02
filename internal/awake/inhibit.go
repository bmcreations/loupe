package awake

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// inhibit holds a logind inhibitor lock on sleep and idle through the
// systemd-inhibit at bin, until release is called or process pid exits.
//
// systemd-inhibit takes the lock before it starts its command and refuses to
// start it if logind says no, so the command printing a line is the sign the
// lock is held. The command then waits for pid, so a loupe that crashes
// frees the lock within a few seconds rather than holding the host awake.
// inhibit gives up after wait with no answer.
func inhibit(bin string, pid int, wait time.Duration) (release func(), err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var stderr bytes.Buffer
	cmd := exec.Command(bin, "--what=sleep:idle", "--who=loupe",
		"--why=A viewer or agent is using a device", "--mode=block",
		"/bin/sh", "-c", `echo held; while kill -0 "$1" 2>/dev/null; do sleep 5; done`, "sh", strconv.Itoa(pid))
	cmd.Stdout = w
	cmd.Stderr = &stderr
	// Wait also waits for stderr to close. On macOS under -race, a release took
	// over 5 s in 7 of 10 runs of TestInhibitHoldsUntilRelease, with a `sleep 5`
	// left over and reparented to launchd, and the Keeper holds its lock through
	// a release. WaitDelay caps that wait; with it, 20 of 20 runs passed.
	cmd.WaitDelay = time.Second
	cmd.SysProcAttr = target.ProcGroupAttr()
	err = cmd.Start()
	w.Close()
	if err != nil {
		return nil, err
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	held := make(chan bool, 1)
	go func() {
		line, _ := bufio.NewReader(r).ReadString('\n')
		held <- strings.TrimSpace(line) == "held"
	}()
	stop := func() {
		_ = target.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}

	select {
	case ok := <-held:
		if ok {
			return sync.OnceFunc(stop), nil
		}
		return nil, refused(<-exited, stderr.String())
	case err := <-exited:
		return nil, refused(err, stderr.String())
	case <-time.After(wait):
		stop()
		return nil, fmt.Errorf("systemd-inhibit took no lock within %s", wait)
	}
}

// refused explains why systemd-inhibit exited without taking the lock. "Access
// denied" is polkit's answer, which a GitHub ubuntu-latest runner gave both
// from the job's shell and from a systemd user unit. Asking again at once gets
// the same answer, so it is ErrRefused; a login or a polkit rule can change it
// later, and the Keeper asks again after a wait.
func refused(err error, stderr string) error {
	if msg := target.LastLine(stderr); msg != "" {
		if strings.Contains(msg, "Access denied") {
			return fmt.Errorf("systemd-inhibit: %s (%w)", msg, ErrRefused)
		}
		return fmt.Errorf("systemd-inhibit: %s", msg)
	}
	if err == nil {
		return fmt.Errorf("systemd-inhibit exited without taking a lock")
	}
	return fmt.Errorf("systemd-inhibit: %w", err)
}
