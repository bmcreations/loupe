package ios

import (
	"context"
	"testing"
	"time"
)

// A tap that arrives while an idle shutdown runs waits for it without
// holding the input lock, so the shutdown's own close of the helper is not
// stuck behind it. The tap then finds the simulator shut down and sends
// nothing.
func TestInputDuringAnIdleStopDoesNotBlockIt(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	old := stopWait
	stopWait = 3 * time.Second
	t.Cleanup(func() { stopWait = old })

	bin, logPath := fakeSimcap(t)
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Booted"}, bin)
	s.booted.Store(true)
	// A helper that is already running, as one kept warm would be.
	if _, err := s.input().do(context.Background(), 0, "size"); err != nil {
		t.Fatal(err)
	}
	readyToFreeze(t, udidA, 100)

	tapped := make(chan error, 1)
	shutdownDone := make(chan time.Time, 1)
	a.onCall = func(args []string) {
		if args[0] != "shutdown" {
			return
		}
		go func() { tapped <- s.Tap(context.Background(), 10, 20) }()
		// Give the tap time to reach its wait on the reservation.
		time.Sleep(200 * time.Millisecond)
		shutdownDone <- time.Now()
	}
	stopped := make(chan error, 1)
	go func() {
		_, err := s.StopIfIdle(context.Background(), time.Minute, nil)
		stopped <- err
	}()

	var after time.Time
	select {
	case after = <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle shutdown never ran")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopIfIdle: %v", err)
		}
		if d := time.Since(after); d > time.Second {
			t.Errorf("the stop took %v after simctl shutdown returned: its helper close waited on the tap", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("StopIfIdle never returned")
	}
	select {
	case err := <-tapped:
		if err == nil {
			t.Error("the tap succeeded on a simulator the idle stop shut down")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the tap never returned")
	}
	for _, c := range commands(t, logPath) {
		if c == "tap_10_20" {
			t.Errorf("the tap reached the helper after the shutdown: %v", commands(t, logPath))
		}
	}
}
