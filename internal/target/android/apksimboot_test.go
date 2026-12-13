//go:build !windows

package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// newFirstBootAPKSim is an apksim target whose engine pack is not on disk, so
// its boot is a first download, with the fake CLI held before its listening
// line until release.
func newFirstBootAPKSim(t *testing.T) (e *apksimTestEnv, a *APKSim, release func()) {
	t.Helper()
	e = newApksimTestEnv(t, "gated")
	e.rt.cfg.PackDir = func() string { return "" }
	sim, err := e.store.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	a = NewAPKSim(e.rt, sim)
	return e, a, func() { _ = os.WriteFile(filepath.Join(e.f.dir, "go"), nil, 0o600) }
}

// stillBooting fails the test unless the CLI at pid runs and the process
// says booting.
func stillBooting(t *testing.T, a *APKSim, pid int) {
	t.Helper()
	time.Sleep(200 * time.Millisecond) // a kill would land well within this
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the CLI was stopped when its caller left")
	}
	if st := a.proc.Status(); st.State != "booting" {
		t.Fatalf("State = %q, want booting", st.State)
	}
}

// A caller that gives up on a first download, a boot request's wait that ran
// out, leaves the download running, and the next caller joins it.
func TestAPKSimFirstBootOutlivesItsCaller(t *testing.T) {
	e, a, release := newFirstBootAPKSim(t)
	ctx, cancel := context.WithCancel(context.Background())
	booted := make(chan error, 1)
	go func() { booted <- a.Boot(ctx) }()
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	cancel()
	if err := <-booted; !errors.Is(err, context.Canceled) {
		t.Fatalf("Boot after its caller left = %v, want context.Canceled", err)
	}
	stillBooting(t, a, rec.PID)

	rejoined := make(chan error, 1)
	go func() { rejoined <- a.Boot(context.Background()) }()
	release()
	if err := <-rejoined; err != nil {
		t.Fatalf("Boot that joined the download = %v", err)
	}
	if got := len(e.f.lines("cli.json")); got != 1 {
		t.Errorf("the CLI started %d times, want 1", got)
	}
	_ = a.Stop(context.Background())
}

// A viewer whose /ws drops during a first download leaves it running, and a
// viewer that comes back joins the same download.
func TestAPKSimOpenLeftDuringFirstBootRejoins(t *testing.T) {
	e, a, release := newFirstBootAPKSim(t)
	ctx, cancel := context.WithCancel(context.Background())
	opened := make(chan error, 1)
	go func() {
		s, err := a.Open(ctx, target.Options{})
		if s != nil {
			_ = s.Close()
		}
		opened <- err
	}()
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	cancel()
	if err := <-opened; !errors.Is(err, context.Canceled) {
		t.Fatalf("Open after the viewer left = %v, want context.Canceled", err)
	}
	stillBooting(t, a, rec.PID)

	rejoined := make(chan error, 1)
	go func() { rejoined <- a.Boot(context.Background()) }()
	release()
	if err := <-rejoined; err != nil {
		t.Fatalf("Boot that joined the download = %v", err)
	}
	if got := len(e.f.lines("cli.json")); got != 1 {
		t.Errorf("the CLI started %d times, want 1", got)
	}
	_ = a.Stop(context.Background())
}

// Stop and turning apksim off still end a first download nobody waits on.
func TestAPKSimFirstBootLeftAloneStillStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*apksimTestEnv, *APKSim) error
	}{
		{"Stop", func(_ *apksimTestEnv, a *APKSim) error { return a.Stop(context.Background()) }},
		{"disable", func(e *apksimTestEnv, _ *APKSim) error {
			e.rt.SetEnabled(false)
			return e.rt.StopAll(context.Background())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, _ := newFirstBootAPKSim(t)
			ctx, cancel := context.WithCancel(context.Background())
			booted := make(chan error, 1)
			go func() { booted <- a.Boot(ctx) }()
			rec := e.f.cliRecord(t)
			killOnCleanup(t, rec.PID)
			cancel()
			<-booted
			stillBooting(t, a, rec.PID)
			if err := tc.stop(e, a); err != nil {
				t.Fatal(err)
			}
			apksimWaitGone(t, rec.PID, 3*time.Second)
			if st := a.proc.Status(); st.State != "stopped" {
				t.Errorf("State = %q, want stopped", st.State)
			}
			// A caller arriving after the stop starts nothing from the old
			// download: it boots again or is refused.
			apksimWaitFor(t, func() bool { return !apksimBootInFlight(a.proc) })
		})
	}
}
