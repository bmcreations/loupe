//go:build darwin

package bonjour

import (
	"context"
	"os"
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
	pidFile := filepath.Join(dir, "pid.txt")
	termFile := filepath.Join(dir, "term.txt")
	fake := filepath.Join(dir, "dns-sd")

	script := `#!/bin/sh
printf '%s\n' "$$" > "` + pidFile + `"
for a in "$@"; do
  printf '%s\n' "$a" >> "` + argsFile + `"
done
trap 'printf "term\n" > "` + termFile + `"; exit 0' TERM
while :; do
  sleep 1 &
  wait $!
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

	// Wait for the fake dns-sd to write its args and pid.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(argsFile); err == nil {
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
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("child pid %d is still alive after Done()", pid)
	}
}
