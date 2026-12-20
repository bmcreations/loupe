//go:build !windows

package apksim

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

// startSleeper runs a process that would die of the first signal sent to it,
// and reports when it has.
func startSleeper(t *testing.T) (pid int, dead <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ch := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ch) }()
	killOnCleanup(t, cmd.Process.Pid)
	return cmd.Process.Pid, ch
}

// adoptableEngine runs a fake engine for "phone" on port and waits for its
// socket, as a previous loupe would have left it.
func adoptableEngine(t *testing.T, e *apksimTestEnv, port string) (pid int, dead <-chan struct{}) {
	t.Helper()
	cmd := execFake(t, e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", port)
	ch := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ch) }()
	killOnCleanup(t, cmd.Process.Pid)
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	return cmd.Process.Pid, ch
}

// psTable is a process table a test changes as it goes. Rows of processes
// that have exited drop out, as they do from ps.
type psTable struct {
	mu   sync.Mutex
	rows []process
}

func (s *psTable) set(rows ...process) {
	s.mu.Lock()
	s.rows = rows
	s.mu.Unlock()
}

func (s *psTable) list(context.Context) ([]process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []process
	for _, r := range s.rows {
		if syscall.Kill(r.pid, 0) == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

func useTable(t *testing.T, tab *psTable) {
	oldPS, oldPoll, oldVerify, oldGrace := apksimProcesses, apksimAdoptPoll, apksimAdoptVerify, apksimStopGrace
	apksimProcesses, apksimAdoptPoll, apksimAdoptVerify, apksimStopGrace = tab.list, 20*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		apksimProcesses, apksimAdoptPoll, apksimAdoptVerify, apksimStopGrace = oldPS, oldPoll, oldVerify, oldGrace
	})
}

func isDead(dead <-chan struct{}) bool {
	select {
	case <-dead:
		return true
	case <-time.After(500 * time.Millisecond):
		return false
	}
}

// A long-lived shell whose command line is the launch line is split by ps
// into the same words as the launcher. Adoption takes the launcher alone,
// and Stop leaves the shell running.
func TestApksimAdoptLeavesAShellQuotingTheLaunchLine(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	tab := &psTable{}
	useTable(t, tab)
	t.Cleanup(func() { android.ReleasePort(6160) })
	engine, engineDead := adoptableEngine(t, e, "6161")
	shell, shellDead := startSleeper(t)
	tab.set(
		process{pid: shell, args: strings.Fields("/bin/sh -c android apksim -- adbd --instance loupe-phone --port 6161")},
		process{pid: engine, args: []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6161"}},
	)
	p := e.rt.Process("phone")
	if ok, err := p.Adopt(context.Background()); !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !isDead(engineDead) {
		t.Error("Stop left the adopted engine running")
	}
	if isDead(shellDead) {
		t.Error("Stop signalled a shell whose command line quotes the launch line")
	}
}

// Two adbd rows of one simulator on different ports cannot both be its
// engine, and nothing says which one is. Adoption takes neither.
func TestApksimAdoptRefusesAdbdRowsOnTwoPorts(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	tab := &psTable{}
	useTable(t, tab)
	t.Cleanup(func() { android.ReleasePort(6162); android.ReleasePort(6164) })
	engine, engineDead := adoptableEngine(t, e, "6163")
	other, otherDead := startSleeper(t)
	tab.set(
		process{pid: engine, args: []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6163"}},
		process{pid: other, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6165"}},
	)
	p := e.rt.Process("phone")
	ok, err := p.Adopt(context.Background())
	if ok || err == nil || !strings.Contains(err.Error(), "ports") {
		t.Fatalf("Adopt = %v, %v; want an error naming both ports", ok, err)
	}
	if isDead(engineDead) || isDead(otherDead) {
		t.Error("a refused adoption signalled a process")
	}
}

// A pid the system hands to another process after adoption is not the
// engine's any more: Stop does not signal it, and the run ends.
func TestApksimStopDoesNotSignalAReusedPid(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	tab := &psTable{}
	useTable(t, tab)
	t.Cleanup(func() { android.ReleasePort(6166) })
	adoptableEngine(t, e, "6167")
	// The pid adoption takes, standing in for an adbd that exits right after.
	reused, reusedDead := startSleeper(t)
	tab.set(process{pid: reused, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6167"}})
	p := e.rt.Process("phone")
	if ok, err := p.Adopt(context.Background()); !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	// The adbd is gone and its pid now runs something else.
	tab.set(process{pid: reused, args: []string{"sleep", "60"}})
	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop(context.Background()) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	if isDead(reusedDead) {
		t.Error("Stop signalled a pid that no longer runs the adopted adbd")
	}
	if st := p.Status(); st.State == "running" {
		t.Errorf("Status after the adopted adbd left = %+v", st)
	}
}

// A lock directory loupe cannot use fails the adoption with the lock error:
// the pair is not reserved and the engine is not signalled.
func TestApksimAdoptFailsWhenThePairCannotBeLocked(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	tab := &psTable{}
	useTable(t, tab)
	bad := filepath.Join(t.TempDir(), "locks")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(android.FakePorts(6400, 6430, bad))
	t.Cleanup(func() { android.ReleasePort(6166) })
	pid, dead := adoptableEngine(t, e, "6167")
	tab.set(process{pid: pid, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6167"}})
	p := e.rt.Process("phone")
	ok, err := p.Adopt(context.Background())
	if ok || err == nil || !strings.Contains(err.Error(), "console port 6166") || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("Adopt = %v, %v; want the lock error for console port 6166", ok, err)
	}
	if android.PortReserved(6166) {
		t.Error("port 6166 reserved after a failed adoption")
	}
	if isDead(dead) {
		t.Error("the failed adoption signalled the engine")
	}
	if st := p.Status(); st.State == "running" {
		t.Errorf("Status after a failed adoption = %+v", st)
	}
}

// With this simulator's adbd on a withheld pair and another on a pair loupe
// does not hold, Stop cannot tell whose engine is whose: it fails and
// signals neither adbd.
func TestApksimStopLeavesAWithheldAdbdBesideAnother(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	tab := &psTable{}
	useTable(t, tab)
	withheld, withheldDead := startSleeper(t)
	other, otherDead := startSleeper(t)
	adbd := func(pid int, port string) process {
		return process{pid: pid, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", port}}
	}
	tab.set(adbd(withheld, "6167"), adbd(other, "6169"))
	p := e.rt.Process("phone")
	p.withheld = map[int]bool{6166: true}
	if err := p.Stop(context.Background()); err == nil || !strings.Contains(err.Error(), "stopping neither") {
		t.Errorf("Stop = %v; want it to refuse", err)
	}
	if isDead(withheldDead) || isDead(otherDead) {
		t.Error("Stop signalled an adbd it could not tell apart")
	}
}
