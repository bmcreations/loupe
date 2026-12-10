package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func okCheck(context.Context, string) error { return nil }

// failFirst lists simA after failing its first n calls, and counts the calls.
func failFirst(n int32, calls *atomic.Int32) func(context.Context) ([]ios.SimInfo, error) {
	return func(context.Context) ([]ios.SimInfo, error) {
		if calls.Add(1) <= n {
			return nil, errors.New("simctl: exit status 1")
		}
		return []ios.SimInfo{simA}, nil
	}
}

func cancelOnCleanup(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// A first listing that fails must not end simulator discovery: the poll still
// runs and registers the simulators once simctl answers.
func TestStartSimulatorsPollRecoversAfterAFailedFirstListing(t *testing.T) {
	ctx := cancelOnCleanup(t)
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	bin, n := startSimulators(ctx, mgr, "simcap", okCheck, failFirst(2, &calls), 10*time.Millisecond)
	if bin != "simcap" || n != 0 {
		t.Fatalf("startSimulators = %q, %d; want simcap, 0", bin, n)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !mgr.Registered("sim:A") {
		if time.Now().After(deadline) {
			t.Fatal("the poll never registered sim:A after the first listing failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// One more listing, so the poll's recovery line is printed before this
	// test returns.
	seen := calls.Load()
	for calls.Load() <= seen {
		if time.Now().After(deadline) {
			t.Fatal("the poll stopped listing")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A lookup of a simulator that is not listed yet rescans simctl, even when
// the first listing failed.
func TestStartSimulatorsWiresTheRescanAfterAFailedFirstListing(t *testing.T) {
	ctx := cancelOnCleanup(t)
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	startSimulators(ctx, mgr, "simcap", okCheck, failFirst(1, &calls), time.Hour)
	if _, ok := mgr.TargetContext(ctx, "sim:A"); !ok {
		t.Fatal("a lookup of sim:A did not rescan after the first listing failed")
	}
}

// A simcap that fails its check starts nothing and never lists simctl.
func TestStartSimulatorsDoesNothingWhenTheSimcapCheckFails(t *testing.T) {
	ctx := cancelOnCleanup(t)
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	check := func(context.Context, string) error { return errors.New("simcap predates input mode") }
	bin, n := startSimulators(ctx, mgr, "simcap", check, failFirst(0, &calls), 10*time.Millisecond)
	if bin != "" || n != 0 {
		t.Fatalf("startSimulators = %q, %d; want empty, 0", bin, n)
	}
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("simctl was listed %d times", calls.Load())
	}
	if _, ok := mgr.TargetContext(ctx, "sim:A"); ok {
		t.Fatal("sim:A found with no simcap")
	}
}

func TestSimListLogNote(t *testing.T) {
	now := time.Now()
	boom := errors.New("exit status 1")
	l := &simListLog{every: 5 * time.Second}

	if got := l.note(boom, now); !strings.Contains(got, "listing failed") || !strings.Contains(got, "exit status 1") {
		t.Fatalf("first failure = %q", got)
	}
	for i := 0; i < 2; i++ {
		if got := l.note(errors.New("timed out"), now.Add(time.Second)); got != "" {
			t.Fatalf("failure %d while failing = %q, want no line", i+2, got)
		}
	}
	if got := l.note(nil, now.Add(15*time.Second)); !strings.Contains(got, "3 failed listings") {
		t.Fatalf("recovery = %q", got)
	}
	if got := l.note(nil, now.Add(20*time.Second)); got != "" {
		t.Fatalf("success while healthy = %q, want no line", got)
	}

	// Seeded as failing, as after a failed first listing: no second warning,
	// and the recovery still prints.
	seeded := &simListLog{every: 5 * time.Second, failing: true, since: now, failed: 1}
	if got := seeded.note(boom, now); got != "" {
		t.Fatalf("failure while seeded failing = %q, want no line", got)
	}
	if got := seeded.note(nil, now.Add(5*time.Second)); !strings.Contains(got, "2 failed listings") {
		t.Fatalf("seeded recovery = %q", got)
	}
}

// The poll prints one line when listings start failing and one when they
// work again, and none for the failures between or for a listing that
// shutdown cut short.
func TestWatchSimulatorsLogsOncePerChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := httpapi.NewManager(target.Options{})
	var calls int
	list := func(lctx context.Context) ([]ios.SimInfo, error) {
		calls++
		switch {
		case calls <= 3:
			return nil, errors.New("simctl: exit status 1")
		case calls <= 5:
			return []ios.SimInfo{simA}, nil
		}
		cancel()
		return nil, lctx.Err()
	}
	out := captureStderr(t, func() {
		watchSimulators(ctx, mgr, "simcap", list, 5*time.Millisecond, &simListLog{every: 5 * time.Millisecond})
	})
	if n := strings.Count(out, "listing failed"); n != 1 {
		t.Fatalf("%d listing-failed lines, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "lists again"); n != 1 {
		t.Fatalf("%d lists-again lines, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "\n"); n != 2 {
		t.Fatalf("%d lines, want 2 (none for the cancelled listing):\n%s", n, out)
	}
}

// The startup line carries the check's own reason. A timeout is not fixed by
// rebuilding simcap, so no `(make simcap)` hint follows it.
func TestStartSimulatorsPrintsTheCheckFailureWithoutARebuildHint(t *testing.T) {
	ctx := cancelOnCleanup(t)
	mgr := httpapi.NewManager(target.Options{})
	check := func(context.Context, string) error {
		return errors.New("simcap timed out during the startup check (5s)")
	}
	var calls atomic.Int32
	_, out := captureStdout(t, func() int {
		startSimulators(ctx, mgr, "simcap", check, failFirst(0, &calls), time.Hour)
		return 0
	})
	want := "simulators: not listed, simcap timed out during the startup check (5s)\n"
	if out != want {
		t.Fatalf("stdout = %q, want %q", out, want)
	}
}
