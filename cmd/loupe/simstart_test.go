package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// shortSimPoll makes the poll and the listing's bound 20ms for one test.
func shortSimPoll(t *testing.T) {
	t.Helper()
	old := simulatorPoll
	simulatorPoll = 20 * time.Millisecond
	t.Cleanup(func() { simulatorPoll = old })
}

// fakeSimcapFile is a file at a path that passes the startup stat.
func fakeSimcapFile(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "simcap")
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func checkPasses(context.Context, string) error { return nil }

// syncBuffer is a bytes.Buffer the poller and the test can share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testListLog() (*simListLog, *syncBuffer, *syncBuffer) {
	out, errOut := &syncBuffer{}, &syncBuffer{}
	return &simListLog{out: out, errOut: errOut, now: time.Now}, out, errOut
}

// waitFor polls cond for up to 2s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// #226: a first listing that fails used to leave the process with no poller,
// no rescan hook and no iOS in New device until a restart.
func TestStartSimulatorsKeepsPollingAfterAFailedFirstListing(t *testing.T) {
	shortSimPoll(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	list := func(context.Context) ([]ios.SimInfo, error) {
		if calls.Add(1) <= 2 {
			return nil, errors.New("simctl list: exit status 1: CoreSimulatorService connection interrupted")
		}
		return []ios.SimInfo{simA}, nil
	}
	log, out, errOut := testListLog()
	bin, registered := startSimulators(ctx, mgr, fakeSimcapFile(t), checkPasses, list, log)
	if bin == "" {
		t.Fatal("simcap path empty after a passing check")
	}
	if registered != 0 {
		t.Errorf("registered = %d after a failed listing", registered)
	}
	// First: a lookup of an unlisted id rescans, and the throttle would then
	// keep this one from running.
	if !mgr.RescanSimulators(ctx, "sim:B") {
		t.Error("no rescan hook after a failed first listing")
	}
	waitFor(t, "sim:A from the poller", func() bool { _, ok := mgr.Target("sim:A"); return ok })
	if n := strings.Count(errOut.String(), "listing failed"); n != 1 {
		t.Errorf("%d failure lines, want 1:\n%s", n, errOut)
	}
	waitFor(t, "the recovery line", func() bool { return strings.Contains(out.String(), "listing recovered after 2 failed attempts") })
}

func TestStartSimulatorsBoundsAHungFirstListing(t *testing.T) {
	shortSimPoll(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	list := func(lctx context.Context) ([]ios.SimInfo, error) {
		calls.Add(1)
		<-lctx.Done()
		return nil, errors.New("signal: killed")
	}
	log, _, errOut := testListLog()
	began := time.Now()
	bin, _ := startSimulators(ctx, mgr, fakeSimcapFile(t), checkPasses, list, log)
	if took := time.Since(began); took > time.Second {
		t.Fatalf("startup took %v with a hung listing", took)
	}
	if bin == "" {
		t.Fatal("simcap path empty after a passing check")
	}
	if !strings.Contains(errOut.String(), "timed out after 20ms") {
		t.Errorf("log %q does not name the timeout", errOut)
	}
	waitFor(t, "the poller's next listing", func() bool { return calls.Load() >= 2 })
	if !mgr.RescanSimulators(ctx, "sim:B") {
		t.Error("no rescan hook after a hung first listing")
	}
}

func TestStartSimulatorsWithoutSimcap(t *testing.T) {
	shortSimPoll(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := httpapi.NewManager(target.Options{})
	var calls atomic.Int32
	list := func(context.Context) ([]ios.SimInfo, error) { calls.Add(1); return nil, nil }
	failing := func(context.Context, string) error { return errors.New("simcap predates input mode") }
	log, _, _ := testListLog()
	bin, _ := startSimulators(ctx, mgr, fakeSimcapFile(t), failing, list, log)
	if bin != "" {
		t.Errorf("simcap path %q after a failing check", bin)
	}
	time.Sleep(5 * simulatorPoll)
	if n := calls.Load(); n != 0 {
		t.Errorf("listed %d times without simcap", n)
	}
	if mgr.RescanSimulators(ctx, "sim:B") {
		t.Error("a rescan hook was set without simcap")
	}
}

// fakeClock is a clock a test moves by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestSimListLogPrintsARunOfFailuresOnce(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	out, errOut := &syncBuffer{}, &syncBuffer{}
	log := &simListLog{out: out, errOut: errOut, now: clock.now}
	boom := errors.New("simctl list: exit status 1")

	log.listed(3) // a success with no failure before it
	if out.String() != "" || errOut.String() != "" {
		t.Fatalf("a plain success printed: %q %q", out, errOut)
	}
	for range 30 {
		log.failed(boom)
		clock.t = clock.t.Add(time.Second)
	}
	if n := strings.Count(errOut.String(), "\n"); n != 1 {
		t.Fatalf("30 identical failures in 30s printed %d lines:\n%s", n, errOut)
	}
	if !strings.Contains(errOut.String(), "warning: iOS simulator listing failed: simctl list: exit status 1; retrying every 5s") {
		t.Errorf("first line %q", errOut)
	}
	log.listed(4)
	if want := "simulators: listing recovered after 30 failed attempts over 30s, 4 listed\n"; out.String() != want {
		t.Errorf("recovery %q, want %q", out, want)
	}
}

func TestSimListLogPrintsAChangedErrorAndAReminder(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	errOut := &syncBuffer{}
	log := &simListLog{out: &syncBuffer{}, errOut: errOut, now: clock.now}

	log.failed(errors.New("a"))
	log.failed(errors.New("b"))
	if n := strings.Count(errOut.String(), "\n"); n != 2 {
		t.Fatalf("a changed error printed %d lines in all, want 2:\n%s", n, errOut)
	}
	clock.t = clock.t.Add(simListLogEvery - time.Second)
	log.failed(errors.New("b"))
	if n := strings.Count(errOut.String(), "\n"); n != 2 {
		t.Fatalf("a repeat inside the minute printed:\n%s", errOut)
	}
	clock.t = clock.t.Add(time.Second)
	log.failed(errors.New("b"))
	if n := strings.Count(errOut.String(), "\n"); n != 3 || !strings.Contains(errOut.String(), "4 failed attempts") {
		t.Fatalf("no reminder with the count after a minute:\n%s", errOut)
	}
}
