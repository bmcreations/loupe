package awake

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeInhibit writes a stand-in for systemd-inhibit that runs body.
func fakeInhibit(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	bin := filepath.Join(t.TempDir(), "systemd-inhibit")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// Granted: like systemd-inhibit, drop the options and run the command.
const grants = `while [ "${1#--}" != "$1" ]; do shift; done
exec "$@"`

func TestInhibitHoldsUntilRelease(t *testing.T) {
	bin := fakeInhibit(t, grants)
	// Our own pid stays alive, so the command waits until release kills it.
	release, err := inhibit(bin, os.Getpid(), 5*time.Second)
	if err != nil {
		t.Fatalf("inhibit: %v", err)
	}
	done := make(chan struct{})
	go func() {
		release()
		release()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("release did not end the inhibitor")
	}
}

func TestInhibitRefused(t *testing.T) {
	bin := fakeInhibit(t, `echo "Failed to inhibit: Access denied" >&2; exit 1`)
	release, err := inhibit(bin, os.Getpid(), 5*time.Second)
	if err == nil {
		release()
		t.Fatal("inhibit succeeded where systemd-inhibit refused")
	}
	if !strings.Contains(err.Error(), "Access denied") || !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v, want systemd-inhibit's reason, marked ErrRefused", err)
	}
}

func TestInhibitOtherFailureIsNotARefusal(t *testing.T) {
	bin := fakeInhibit(t, `echo "Failed to connect to bus: No such file or directory" >&2; exit 1`)
	_, err := inhibit(bin, os.Getpid(), 5*time.Second)
	if err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("err = %v, want a failure the Keeper retries", err)
	}
}

func TestInhibitGivesUp(t *testing.T) {
	bin := fakeInhibit(t, `exec sleep 30`)
	start := time.Now()
	release, err := inhibit(bin, os.Getpid(), 300*time.Millisecond)
	if err == nil {
		release()
		t.Fatal("inhibit succeeded with no lock taken")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("inhibit took %s to give up after 300ms", d)
	}
}
