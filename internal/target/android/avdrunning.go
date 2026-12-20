package android

import (
	"bufio"
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// process is one row of the process table: its pid, its parent's pid and its
// argv. ppid is 0 for a row built without one.
type process struct {
	pid  int
	ppid int
	args []string
}

// listProcesses reads the process table. A package var so a test can supply
// one without a real emulator running.
var listProcesses = func(ctx context.Context) ([]process, error) {
	// -ww so a long SDK path does not truncate the argv the AVD name is in.
	out, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return parseProcessTable(string(out)), nil
}

// parseProcessTable reads `ps -o pid=,ppid=,args=`: parseProcesses with the
// parent pid as a second column.
// ProcessInfo is one row of the process table.
type ProcessInfo struct {
	PID  int
	PPID int
	Args []string
}

// ListProcessTable reads the process table.
func ListProcessTable(ctx context.Context) ([]ProcessInfo, error) {
	rows, err := listProcesses(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ProcessInfo, len(rows))
	for i, r := range rows {
		out[i] = ProcessInfo{PID: r.pid, PPID: r.ppid, Args: r.args}
	}
	return out, nil
}

func parseProcessTable(out string) []process {
	ps := parseProcesses(out)
	keep := ps[:0]
	for _, p := range ps {
		ppid, err := strconv.Atoi(p.args[0])
		if err != nil || len(p.args) < 2 {
			continue
		}
		p.ppid, p.args = ppid, p.args[1:]
		keep = append(keep, p)
	}
	return keep
}

// FakeProcesses makes this package read table in place of the machine's
// process table, and call signal in place of sending SIGTERM (hard false) or
// SIGKILL (hard true), until the returned func is called. table returns rows
// as `ps -o pid=,ppid=,args=` prints them.
//
// It is for tests in other packages, which cannot reach the vars behind it.
// Left alone, a Stop such a test triggers reads the real table and signals
// whatever emulator on this machine runs an AVD of the test's name. Install
// it before anything else uses the package: it swaps package vars unlocked.
func FakeProcesses(table func() string, signal func(pid int, hard bool) error) (restore func()) {
	list, term, kill := listProcesses, killPid, forceKillPid
	listProcesses = func(context.Context) ([]process, error) { return parseProcessTable(table()), nil }
	killPid = func(pid int) error { return signal(pid, false) }
	forceKillPid = func(pid int) error { return signal(pid, true) }
	return func() { listProcesses, killPid, forceKillPid = list, term, kill }
}

func parseProcesses(out string) []process {
	var ps []process
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		ps = append(ps, process{pid: pid, args: f[1:]})
	}
	return ps
}

// runningAVDPid returns the pid of an emulator process running the named AVD,
// or 0 if there is none.
//
// This is the process table rather than adb, because it is for when adb
// cannot answer. On 2026-09-27 a wedged adb server reset every connection, so
// Pixel_10 on emulator-5554 was never attached and every Open tried to boot a
// second Pixel_10, which the emulator refuses; the viewer read that as a boot
// failure about -gpu host.
//
// Not the AVD's lock files. hardware-qemu.ini.lock does hold qemu's pid, but
// it and multiinstance.lock survive an emulator that crashed, so a lock file
// alone would refuse to boot an AVD nothing is running.
//
// qemu is started as `qemu-system-<arch> @Pixel_10` by Android Studio and as
// `qemu-system-<arch>-headless -avd acmechat_blockstore` by the emulator
// launcher, so both spellings count. The launcher itself counts too, since it
// is what is still running while qemu starts.
func runningAVDPid(ctx context.Context, name string) int {
	pid, _ := runningAVDProc(ctx, name)
	return pid
}

// runningAVDProc is runningAVDPid with the console port from the process's
// "-port N", 0 when argv has none.
func runningAVDProc(ctx context.Context, name string) (pid, port int) {
	ps, err := listProcesses(ctx)
	if err != nil {
		return 0, 0
	}
	for _, p := range ps {
		if runsAVD(p.args, name) {
			return p.pid, argPort(p.args)
		}
	}
	return 0, 0
}

// argPort reads the value of "-port" out of an argv, or 0.
func argPort(args []string) int {
	for i, a := range args {
		if a == "-port" && i+1 < len(args) {
			n, _ := strconv.Atoi(args[i+1])
			return n
		}
	}
	return 0
}

func runsAVD(args []string, name string) bool {
	if len(args) == 0 {
		return false
	}
	exe := filepath.Base(args[0])
	if !strings.HasPrefix(exe, "qemu-system") && exe != "emulator" {
		return false
	}
	for i, a := range args[1:] {
		if a == "@"+name {
			return true
		}
		if a == "-avd" && i+2 < len(args) && args[i+2] == name {
			return true
		}
	}
	return false
}

// HeadlessAVDs returns the AVDs whose emulator runs with no window, by name,
// read from the process table. A headless emulator's qemu is the
// `qemu-system-<arch>-headless` binary, and one started with -no-window or
// -qt-hide-window counts even if it is not; the second is how loupe boots one. Only qemu says: the launcher is gone once qemu is up. An
// AVD that is not running, or runs with its window, is absent.
//
// This is how an emulator loupe did not start is told apart, since only the
// process knows how it was started: Android Studio's Pixel_10 runs with its
// window whatever emulatorWindow says.
func HeadlessAVDs(ctx context.Context) map[string]bool {
	ps, err := listProcesses(ctx)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, p := range ps {
		if name, headless := qemuAVD(p.args); name != "" && headless {
			out[name] = true
		}
	}
	return out
}

// avdProc is what one read of the process table says about the emulator
// running an AVD. Stop takes the pid it signals, the identity it may later
// kill hard and the snapshot flag from the same read, so the three cannot
// describe different processes.
type avdProc struct {
	// read is false when the table could not be read. Nothing else is set
	// then, and that is not the same as nothing running.
	read bool
	// pid is the first process running the AVD, launcher or qemu, as
	// runningAVDPid finds it. 0 when there is none.
	pid int
	// launcher is the pid of the `emulator` launcher, 0 when it has no row.
	launcher int
	// qemu is the qemu process, with PID 0 while only the launcher runs, and
	// qemuParent that process's parent pid.
	qemu       RunningAVD
	qemuParent int
}

// readAVDProc reads the process table once for the emulator running name.
func readAVDProc(ctx context.Context, name string) avdProc {
	ps, err := listProcesses(ctx)
	if err != nil {
		return avdProc{}
	}
	s := avdProc{read: true}
	for _, p := range ps {
		if !runsAVD(p.args, name) {
			continue
		}
		if s.pid == 0 {
			s.pid = p.pid
		}
		if n, headless := qemuAVD(p.args); n != "" {
			if s.qemu.PID == 0 {
				s.qemu, s.qemuParent = runningAVD(p, headless), p.ppid
			}
		} else if s.launcher == 0 {
			s.launcher = p.pid
		}
	}
	return s
}

// RunningAVD is what the process table says about one emulator's qemu.
type RunningAVD struct {
	PID int
	// Port is the console port from "-port N", or 0 when argv has none.
	Port     int
	Headless bool
	// SavesOnExit is true when argv has no -no-snapshot-save, so the guest
	// may be writing an exit snapshot that a SIGKILL would cut off.
	SavesOnExit bool
}

// RunningAVDs reads the process table once and returns the qemu process of
// each AVD that runs, by name. Only qemu counts (the launcher is gone once
// qemu is up), matched like HeadlessAVDs. Nil when the table cannot be read.
func RunningAVDs(ctx context.Context) map[string]RunningAVD {
	ps, err := listProcesses(ctx)
	if err != nil {
		return nil
	}
	out := map[string]RunningAVD{}
	for _, p := range ps {
		name, headless := qemuAVD(p.args)
		if name == "" {
			continue
		}
		out[name] = runningAVD(p, headless)
	}
	return out
}

// runningAVD describes the qemu in row p.
func runningAVD(p process, headless bool) RunningAVD {
	r := RunningAVD{PID: p.pid, Port: argPort(p.args), Headless: headless, SavesOnExit: true}
	for _, a := range p.args {
		if a == "-no-snapshot-save" {
			r.SavesOnExit = false
		}
	}
	return r
}

// qemuAVD reads the AVD name out of a qemu argv, and whether it runs without
// a window. Anything but qemu answers "".
func qemuAVD(args []string) (name string, headless bool) {
	if len(args) == 0 {
		return "", false
	}
	exe := filepath.Base(args[0])
	if !strings.HasPrefix(exe, "qemu-system") {
		return "", false
	}
	headless = strings.HasSuffix(exe, "-headless")
	for i, a := range args[1:] {
		switch {
		case strings.HasPrefix(a, "@") && name == "":
			name = a[1:]
		case a == "-avd" && i+2 < len(args) && name == "":
			name = args[i+2]
		case a == "-no-window", a == "-qt-hide-window":
			headless = true
		}
	}
	return name, headless
}
