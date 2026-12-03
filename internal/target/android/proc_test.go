package android

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// fakeProc lays out the parts of a Linux /proc that procProcesses and
// procListener read, so both run on any OS.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(rel, target string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}

	write("1/cmdline", "/sbin/init\x00splash\x00")
	write("1/comm", "systemd\n")
	// A kernel thread: empty cmdline.
	write("2/cmdline", "")
	// qemu as the emulator launcher starts it, under an SDK path with a space.
	write("4100/cmdline", "/home/me/My Sdk/emulator/qemu/linux-x86_64/qemu-system-x86_64-headless\x00-avd\x00medium_phone\x00-no-window\x00")
	write("4100/comm", "qemu-system-x86\n")
	// The adb server, listening on 5037 over IPv4.
	write("5200/cmdline", "adb\x00-L\x00tcp:5037\x00fork-server\x00server\x00--reply-fd\x004\x00")
	write("5200/comm", "adb\n")
	link("5200/fd/0", "/dev/null")
	link("5200/fd/3", "socket:[77001]")
	// Something else with a socket open on 5037 that is not listening.
	write("5300/cmdline", "/usr/bin/python3\x00client.py\x00")
	write("5300/comm", "python3\n")
	link("5300/fd/5", "socket:[77002]")
	// Not processes.
	write("self/cmdline", "loupe\x00")
	write("net/tcp", `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:13AD 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 77001 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 77003 1 0000000000000000 100 0 0 10 0
   2: 0100007F:13AD 0100007F:C350 01 00000000:00000000 00:00000000 00000000  1000        0 77002 1 0000000000000000 20 4 30 10 -1
`)
	write("net/tcp6", `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
`)
	return root
}

func TestProcProcessesReadsArgv(t *testing.T) {
	root := fakeProc(t)
	ps, err := procProcesses(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int][]string{}
	for _, p := range ps {
		got[p.pid] = p.args
	}
	if _, ok := got[2]; ok {
		t.Errorf("kernel thread 2 listed: %q", got[2])
	}
	qemu := got[4100]
	if len(qemu) != 4 || qemu[0] != "/home/me/My Sdk/emulator/qemu/linux-x86_64/qemu-system-x86_64-headless" {
		t.Fatalf("pid 4100 argv = %q, want the SDK path with its space kept as one argument", qemu)
	}
	if name, headless := qemuAVD(qemu); name != "medium_phone" || !headless {
		t.Errorf("qemuAVD(%q) = %q, %v, want medium_phone, true", qemu, name, headless)
	}
	if len(ps) != 4 {
		t.Errorf("procProcesses listed %d processes, want 4 (1, 4100, 5200, 5300): %v", len(ps), got)
	}
}

func TestRunningAVDPidFromProc(t *testing.T) {
	root := fakeProc(t)
	restore := listProcesses
	listProcesses = func(ctx context.Context) ([]process, error) { return procProcesses(ctx, root) }
	t.Cleanup(func() { listProcesses = restore })

	if got := runningAVDPid(context.Background(), "medium_phone"); got != 4100 {
		t.Errorf("runningAVDPid(medium_phone) = %d, want 4100", got)
	}
	if got := HeadlessAVDs(context.Background()); !got["medium_phone"] || len(got) != 1 {
		t.Errorf("HeadlessAVDs = %v, want only medium_phone", got)
	}
}

func TestProcListener(t *testing.T) {
	root := fakeProc(t)
	if pid, comm := procListener(context.Background(), root, 5037); pid != 5200 || comm != "adb" {
		t.Errorf("procListener(5037) = %d, %q, want 5200, adb", pid, comm)
	}
	// 8080 listens, but no process this user can read holds the socket.
	if pid, comm := procListener(context.Background(), root, 8080); pid != 0 || comm != "" {
		t.Errorf("procListener(8080) = %d, %q, want 0", pid, comm)
	}
	if pid, _ := procListener(context.Background(), root, 5038); pid != 0 {
		t.Errorf("procListener(5038) = %d, want 0", pid)
	}
}

func TestListenInodesTCP6(t *testing.T) {
	table := `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:13AD 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 88001 1 0000000000000000 100 0 0 10 0
   1: 00000000000000000000000001000000:13AD 00000000000000000000000001000000:9C40 06 00000000:00000000 03:00000F2C 00000000     0        0 0 3 0000000000000000
`
	got := listenInodes(table, 5037)
	if len(got) != 1 || got[0] != "88001" {
		t.Errorf("listenInodes = %q, want [88001]", got)
	}
}
