package ios

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func procArgs(args []string, env ...string) []byte {
	b := binary.NativeEndian.AppendUint32(nil, uint32(len(args)))
	b = append(b, "/bin/exec\x00\x00\x00"...)
	for _, a := range append(args, env...) {
		b = append(b, a...)
		b = append(b, 0)
	}
	return b
}

func TestSimProcArgs(t *testing.T) {
	args := []string{"app", "", "XPC_SERVICE_NAME=fake", ""}
	raw := procArgs(args, "A=B", "XPC_SERVICE_NAME=right")
	argv, env, ok := splitProcArgs(raw)
	if !ok || string(argv) != strings.Join(args, "\x00")+"\x00" || string(env) != "A=B\x00XPC_SERVICE_NAME=right\x00" {
		t.Fatal("did not separate arguments from environment")
	}
	for i := 0; i < len(raw); i++ {
		_, env, ok := splitProcArgs(raw[:i])
		if ok && serviceName(env) != "" {
			t.Fatalf("accepted truncated buffer of length %d", i)
		}
	}
}

func TestSimulatorJobs(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	oldPS, oldArgs := simProcesses, simProcArgs
	t.Cleanup(func() { simProcesses, simProcArgs = oldPS, oldArgs })
	row := func(pid, parent int32, name string) unix.KinfoProc {
		var p unix.KinfoProc
		p.Proc.P_pid, p.Eproc.Ppid = pid, parent
		copy(p.Proc.P_comm[:], name)
		return p
	}
	root, other := row(100, 1, "launchd_sim"), row(200, 1, "launchd_sim")
	debug := row(102, 999, "Probe")
	debug.Proc.P_oppid = 100
	zombie := row(103, 100, "Gone")
	zombie.Proc.P_stat = 5
	ps := []unix.KinfoProc{root, other, row(101, 100, "SpringBoard"), debug, zombie, row(201, 200, "Other"), row(300, 102, "Grandchild")}
	app := "UIKitApplication:dev.test[123][rb-legacy]"
	args := []string{"app", "", "XPC_SERVICE_NAME=fake"}
	files := map[int32][]byte{
		100: procArgs(strings.Fields(rootCmd(udidA))),
		200: procArgs(strings.Fields(rootCmd(udidB)), "HOME=/Devices/"+udidA+"/"),
		101: procArgs(args, "XPC_SERVICE_NAME=com.apple.SpringBoard"),
		102: procArgs(args, "XPC_SERVICE_NAME="+app),
	}
	var psErr error
	simProcesses = func() ([]unix.KinfoProc, error) { return ps, psErr }
	simProcArgs = func(pid int32) ([]byte, error) {
		if Paused(udidA) || freezeOf(udidA).holds.Load() == 0 {
			t.Fatal("read without waking and holding simulator")
		}
		if b, ok := files[pid]; ok {
			return b, nil
		}
		return nil, errors.New("cannot read process")
	}
	calls := 0
	simLaunchctl = func(context.Context, string, ...string) ([]byte, error) { calls++; return []byte("fallback"), nil }
	s := &Simulator{info: SimInfo{UDID: udidA}}
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)
	pid, err := s.AppPID(t.Context(), "dev.test")
	if err != nil || pid != 102 || s.springBoardPid(t.Context()) != "101" || calls != 0 || Paused(udidA) {
		t.Fatalf("pid %d, err %v, %d spawns, paused %v", pid, err, calls, Paused(udidA))
	}
	for _, tc := range []struct {
		name string
		pid  int32
		raw  []byte
	}{
		{"no root", 100, procArgs([]string{"launchd_sim", "/tmp/" + udidA + "/"})},
		{"two roots", 200, files[100]},
		{"unreadable root", 200, nil},
		{"unreadable child", 102, nil},
		{"truncated child", 102, files[102][:7]},
		{"no service", 102, procArgs(args, "PATH=/bin")},
		{"empty service", 102, procArgs(args, "XPC_SERVICE_NAME=")},
		{"two services", 102, procArgs(args, "XPC_SERVICE_NAME=a", "XPC_SERVICE_NAME=b")},
		{"process table error", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := files[tc.pid]
			defer func() { files[tc.pid] = old; psErr = nil }()
			if tc.pid == 0 {
				psErr = errors.New("sysctl failed")
			} else if tc.raw == nil {
				delete(files, tc.pid)
			} else {
				files[tc.pid] = tc.raw
			}
			calls = 0
			if list, err := s.launchctlList(t.Context()); list != "fallback" || err != nil || calls != 1 {
				t.Fatalf("got %q, %v, %d spawns", list, err, calls)
			}
		})
	}
	oldWake := wake
	t.Cleanup(func() { wake = oldWake })
	wake = func(context.Context, string) error { return ErrNotThawed }
	calls = 0
	if _, err := s.launchctlList(t.Context()); !errors.Is(err, ErrNotThawed) || calls != 0 {
		t.Fatalf("wake error %v, %d spawns", err, calls)
	}
}
