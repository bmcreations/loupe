package ios

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// A hands-off mark or a claim that lands while the freeze reads Device
// Hub's flag stops the freeze: the caller's checks run again once the
// marker is down.
func TestHoldDuringFreezeHubReadCancelsIt(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	var held atomic.Bool
	a.onCall = func(args []string) {
		if args[0] == "spawn" {
			held.Store(true)
		}
	}
	still := func() bool { return !held.Load() }
	froze, err := bootedSimulator(udidA).FreezeIfIdle(context.Background(), time.Minute, still)
	if froze || err != nil {
		t.Fatalf("FreezeIfIdle = %v, %v after a hold during the hub read", froze, err)
	}
	if len(f.signalled()) != 0 {
		t.Errorf("signals sent: %v", f.signalled())
	}
	if Paused(udidA) {
		t.Error("marker left behind")
	}
}

// A second server's hands-off mark, made while this server's freeze reads
// the hub flag, stops the freeze through the shared idle clock, and the
// mark does not answer until that freeze has decided.
func TestMarkHeldFromAnotherServerDuringTheHubRead(t *testing.T) {
	f := newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	before := usedAt(t, udidA)
	peer := bootedSimulator(udidA) // server B's object for the same simulator
	var marked atomic.Int64        // when MarkHeld returned, in ns
	var freezeDone atomic.Int64
	a.onCall = func(args []string) {
		if args[0] != "spawn" {
			return
		}
		go func() {
			if err := peer.MarkHeld(context.Background()); err != nil {
				t.Errorf("MarkHeld: %v", err)
			}
			marked.Store(time.Now().UnixNano())
		}()
		waitFor(t, "the peer's stamp", func() bool { return usedAt(t, udidA).After(before) })
	}
	froze, err := bootedSimulator(udidA).FreezeIfIdle(context.Background(), time.Minute, nil)
	freezeDone.Store(time.Now().UnixNano())
	if froze || err != nil {
		t.Fatalf("FreezeIfIdle = %v, %v after a peer's mark during the hub read", froze, err)
	}
	if len(f.signalled()) != 0 {
		t.Errorf("signals sent: %v", f.signalled())
	}
	waitFor(t, "MarkHeld to return", func() bool { return marked.Load() != 0 })
	if marked.Load() < freezeDone.Load()-int64(50*time.Millisecond) {
		t.Error("MarkHeld answered while the freeze still held the lock")
	}
}

// A mark that comes once an idle shutdown is reserved answers after the
// shutdown ends, so the caller is not told the simulator is held while it
// is being shut down.
func TestMarkHeldWaitsOutAReservedStop(t *testing.T) {
	newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	inStop, finish := make(chan struct{}), make(chan struct{})
	a.onCall = func(args []string) {
		if args[0] == "shutdown" {
			close(inStop)
			<-finish
		}
	}
	stopped := make(chan error, 1)
	go func() {
		_, err := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, nil)
		stopped <- err
	}()
	<-inStop
	marked := make(chan error, 1)
	go func() { marked <- bootedSimulator(udidA).MarkHeld(context.Background()) }()
	select {
	case err := <-marked:
		t.Fatalf("MarkHeld returned (%v) while the reserved shutdown ran", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if err := <-marked; err != nil {
		t.Fatalf("MarkHeld after the shutdown: %v", err)
	}
}
