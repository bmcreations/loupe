//go:build darwin

package bonjour

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStartAndStopTerminatesChildCleanly(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	argsTmp := filepath.Join(dir, "args.txt.tmp")
	pidFile := filepath.Join(dir, "pid.txt")
	pidTmp := filepath.Join(dir, "pid.txt.tmp")
	termFile := filepath.Join(dir, "term.txt")
	termTmp := filepath.Join(dir, "term.txt.tmp")
	fake := filepath.Join(dir, "dns-sd")

	script := `#!/bin/sh
spid=""
trap '[ -n "$spid" ] && kill "$spid" 2>/dev/null; printf "term\n" > "` + termTmp + `" && mv "` + termTmp + `" "` + termFile + `"; exit 0' TERM
: > "` + argsTmp + `"
for a in "$@"; do
  printf '%s\n' "$a" >> "` + argsTmp + `"
done
printf '%s\n' "$$" > "` + pidTmp + `"
mv "` + pidTmp + `" "` + pidFile + `"
mv "` + argsTmp + `" "` + argsFile + `"
while :; do
  sleep 1 &
  spid=$!
  wait "$spid"
done
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	origBin := dnsSDBinary
	origGrace := stopGrace
	dnsSDBinary = fake
	stopGrace = 2 * time.Second
	t.Cleanup(func() {
		dnsSDBinary = origBin
		stopGrace = origGrace
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reg, err := Start(ctx, Options{
		Port:      18456,
		HostID:    "0123456789abcdef9999999999999999",
		Instance:  "Test MacBook",
		LocalHost: "Test-MacBook",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for the fake dns-sd to atomically publish its pid and args.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, pErr := os.Stat(pidFile)
		_, aErr := os.Stat(argsFile)
		if pErr == nil && aErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("args file not written: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	want := []string{"-R", "Test MacBook", "_loupe._tcp", "local", "18456", "v=1", "id=0123456789abcdef", "host=test-macbook.local"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("args = %q, want %q", lines, want)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("pid file not written: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatalf("bad pid %q: %v", rawPID, err)
	}

	cancel()
	select {
	case <-reg.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("registration did not stop after context cancel")
	}

	if _, err := os.Stat(termFile); err != nil {
		t.Errorf("child did not receive SIGTERM: %v", err)
	}
	// Verify process was reaped (no zombie or lingering process).
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("child pid %d kill(0) = %v, want ESRCH", pid, err)
	}
}

func TestHelperBonjourParent(t *testing.T) {
	if os.Getenv("LOUPE_TEST_BONJOUR_HELPER") != "1" {
		t.Skip("helper subprocess for TestParentDeathTerminatesChild")
	}
	dnsSDBinary = os.Getenv("LOUPE_TEST_BONJOUR_FAKE")
	reg, err := Start(context.Background(), Options{
		Port:      18456,
		HostID:    "0123456789abcdef9999999999999999",
		Instance:  "Parent Death Mac",
		LocalHost: "Parent-Death-Mac",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer reg.Stop()
	if ready := os.Getenv("LOUPE_TEST_BONJOUR_READY"); ready != "" {
		readyTmp := ready + ".tmp"
		if err := os.WriteFile(readyTmp, []byte("ok\n"), 0o644); err == nil {
			_ = os.Rename(readyTmp, ready)
		}
	}
	select {}
}

func TestParentDeathTerminatesChild(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid.txt")
	pidTmp := filepath.Join(dir, "pid.txt.tmp")
	termFile := filepath.Join(dir, "term.txt")
	termTmp := filepath.Join(dir, "term.txt.tmp")
	readyFile := filepath.Join(dir, "ready.txt")
	fake := filepath.Join(dir, "dns-sd")

	script := `#!/bin/sh
spid=""
trap '[ -n "$spid" ] && kill "$spid" 2>/dev/null; printf "term\n" > "` + termTmp + `" && mv "` + termTmp + `" "` + termFile + `"; exit 0' TERM
printf '%s\n' "$$" > "` + pidTmp + `"
mv "` + pidTmp + `" "` + pidFile + `"
while :; do
  sleep 1 &
  spid=$!
  wait "$spid"
done
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	helper := exec.Command(os.Args[0], "-test.run=^TestHelperBonjourParent$")
	helper.Env = append(os.Environ(),
		"LOUPE_TEST_BONJOUR_HELPER=1",
		"LOUPE_TEST_BONJOUR_FAKE="+fake,
		"LOUPE_TEST_BONJOUR_READY="+readyFile,
	)
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	var childPID int
	t.Cleanup(func() {
		if helper.Process != nil {
			_ = helper.Process.Kill()
			_ = helper.Wait()
		}
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	// Wait for the helper parent to finish Start() and the fake dns-sd to write its PID.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, rErr := os.Stat(readyFile)
		rawPID, pErr := os.ReadFile(pidFile)
		if rErr == nil && pErr == nil && strings.TrimSpace(string(rawPID)) != "" {
			pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
			if err != nil {
				t.Fatalf("bad pid %q: %v", rawPID, err)
			}
			childPID = pid
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatalf("fake dns-sd did not start within deadline")
	}
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("fake dns-sd pid %d not alive before parent kill: %v", childPID, err)
	}

	// Simulate sudden Loupe death with uncatchable SIGKILL.
	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = helper.Wait()
	helper.Process = nil

	// The parent-lifetime pipe must close on SIGKILL and terminate dns-sd.
	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(childPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child pid %d survived sudden parent death (kill(0) = %v)", childPID, err)
	}
	if _, err := os.Stat(termFile); err != nil {
		t.Errorf("child did not receive SIGTERM on parent death: %v", err)
	}
}
