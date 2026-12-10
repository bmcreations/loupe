package ios

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSimulatorStopTreatsAlreadyShutDownAsDone(t *testing.T) {
	var calls []string
	simctl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "shutdown" {
			return []byte("Unable to shutdown device in current state: Shutdown"), errExit
		}
		return nil, nil
	}
	t.Cleanup(func() { simctl = defaultSimctl })

	s := NewSimulator(SimInfo{UDID: "U1", Name: "swipe", State: "Booted"}, "")
	s.booted.Store(true)
	if err := s.Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ";"); got != "shutdown U1;delete U1" {
		t.Errorf("calls = %q", got)
	}
	if !s.BootsOnOpen() {
		t.Error("still booted after Stop")
	}
}

var errExit = errors.New("exit status 1")

func TestSimulatorClosesInputHelperWhenShutdownIsSeen(t *testing.T) {
	bin, _, launches := fakeSimcapStale(t, 0)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"}, bin)
	in := s.input()
	defer in.close()
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	if n := launchCount(t, launches); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}

	s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"})

	deadline := time.Now().Add(5 * time.Second)
	for {
		in.mu.Lock()
		gone := in.proc == nil
		in.mu.Unlock()
		if gone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the input helper is still running after the shutdown was seen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSimulatorBootedHereDropsTheOldInputHelper(t *testing.T) {
	bin, _, launches := fakeSimcapStale(t, 1)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, bin)
	in := s.input()
	defer in.close()
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	if n := launchCount(t, launches); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}

	s.bootedHere()

	in.mu.Lock()
	running := in.proc != nil
	in.mu.Unlock()
	if running {
		t.Fatal("the helper from before the boot is still running")
	}
	if !s.booted.Load() {
		t.Fatal("bootedHere did not mark the simulator booted")
	}
	if out, err := in.do(t.Context(), 0, "size"); err != nil || out != "1206 2622" {
		t.Fatalf("size = %q, %v; want a fresh helper's answer", out, err)
	}
	if n := launchCount(t, launches); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}
