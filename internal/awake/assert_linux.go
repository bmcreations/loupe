package awake

import (
	"os"
	"os/exec"
	"time"
)

// System takes a logind inhibitor lock on sleep and idle through
// systemd-inhibit. A host that does not run systemd has no logind to ask, so
// System does nothing there, as it does when systemd-inhibit is missing.
func System() (release func(), err error) {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return func() {}, nil
	}
	bin, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		return func() {}, nil
	}
	return inhibit(bin, os.Getpid(), 5*time.Second)
}
