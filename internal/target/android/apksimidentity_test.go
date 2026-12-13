//go:build !windows

package android

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The rows L12 and L13 read from `ps -axww -o pid=,args=` on a Mac running
// two simulators (Handset .claude/state/apksim-acceptance-l12 and -l13): the
// launcher loupe starts and the pack's front end it runs, one process group.
const (
	realLauncher = "/Users/someone/.android/bin/android-cli apksim -- adbd --instance loupe-l13-phone --port 5557"
	realFrontEnd = "/Users/someone/.android/cli/packs/1.1.17205650/apksim/bin/apksim adbd --instance loupe-l13-phone --port 5557"
)

func TestDroidsimAdbdReadsTheLauncherAndTheFrontEnd(t *testing.T) {
	for _, line := range []string{realLauncher, realFrontEnd} {
		inst, port, ok := droidsimAdbd(strings.Fields(line), "")
		if !ok || inst != "loupe-l13-phone" || port != 5557 {
			t.Errorf("droidsimAdbd(%q) = %q, %d, %v", line, inst, port, ok)
		}
	}
	// The CLI loupe was told to use counts under any name.
	inst, port, ok := droidsimAdbd(strings.Fields("/opt/tools/gcli apksim -- adbd --instance loupe-x --port=6001"), "/opt/tools/gcli")
	if !ok || inst != "loupe-x" || port != 6001 {
		t.Errorf("configured CLI = %q, %d, %v", inst, port, ok)
	}
}

// A shell, an editor or a grep whose command text holds the whole launch line
// is split by ps into the same words. Only a launcher or front end with the
// adbd subcommand in its place is adbd.
func TestDroidsimAdbdRefusesACommandThatOnlyQuotesTheLaunchLine(t *testing.T) {
	for _, line := range []string{
		"/bin/sh -c android apksim -- adbd --instance loupe-phone --port 6191",
		"/bin/zsh -c " + realLauncher,
		"grep android apksim -- adbd --instance loupe-phone --port 6191",
		"tail -f /tmp/log " + realFrontEnd,
		"/usr/bin/android avd list apksim -- adbd --instance loupe-phone --port 6191",
		"/usr/bin/android apksim install -- adbd --instance loupe-phone --port 6191",
		"/x/apksim/bin/apksim install adbd --instance loupe-phone --port 6191",
		"/usr/bin/android apksim -- --instance loupe-phone adbd --port 6191",
	} {
		if inst, port, ok := droidsimAdbd(strings.Fields(line), ""); ok {
			t.Errorf("droidsimAdbd(%q) = %q, %d, true; want no match", line, inst, port)
		}
	}
	// --instance and --port before the subcommand belong to someone else.
	if inst, port, ok := droidsimAdbd(strings.Fields("/usr/bin/android --port 1 apksim -- adbd"), ""); ok {
		t.Errorf("flags before the subcommand: %q, %d, true", inst, port)
	}
}

func TestADroidsimPortQuotedByAShellDoesNotCount(t *testing.T) {
	withProcessTable(t, procs(
		"/bin/sh -c android apksim -- adbd --instance loupe-pixel --port 5561",
		"grep "+packApksim+" adbd --port 5561",
	))
	r := newFakeResolver()
	got := resolveOne(t, r, emu("emulator-5560", "offline", "1"))
	if got.Class != EmulatorPending {
		t.Errorf("Class = %q, want pending", got.Class)
	}
}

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
	t.Cleanup(func() { releasePort(6160) })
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
	t.Cleanup(func() { releasePort(6162); releasePort(6164) })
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
	t.Cleanup(func() { releasePort(6166) })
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
