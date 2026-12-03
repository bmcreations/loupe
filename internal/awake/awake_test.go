package awake

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func fake() (*Keeper, *atomic.Int32) {
	var held atomic.Int32
	k := New(func() (func(), error) {
		held.Add(1)
		return func() { held.Add(-1) }, nil
	}, nil)
	return k, &held
}

func TestHoldsTakeOneAssertionAndDropItWithTheLast(t *testing.T) {
	k, held := fake()
	a := k.Hold()
	b := k.Hold()
	if held.Load() != 1 {
		t.Fatalf("two viewers took %d assertions, want 1", held.Load())
	}
	a()
	a() // a second release must not drop b's hold
	if held.Load() != 1 {
		t.Fatal("releasing one viewer twice dropped the other's hold")
	}
	b()
	if held.Load() != 0 || k.Active() {
		t.Fatal("assertion still held with no viewers")
	}
}

func TestTouchHoldsUntilItsWindowEnds(t *testing.T) {
	k, held := fake()
	k.Touch(60 * time.Millisecond)
	if held.Load() != 1 {
		t.Fatal("agent input did not take the assertion")
	}
	done := k.Hold()
	done() // a viewer leaving inside the window must not drop it
	if held.Load() != 1 {
		t.Fatal("assertion dropped inside the agent's window")
	}
	deadline := time.Now().Add(2 * time.Second)
	for held.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("assertion still held after the window ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestKeeperWaitsAfterARefusalAndWarnsOnce(t *testing.T) {
	var asked, refusals, taken atomic.Int32
	var grant atomic.Bool
	k := New(func() (func(), error) {
		asked.Add(1)
		if grant.Load() {
			return func() {}, nil
		}
		return nil, fmt.Errorf("systemd-inhibit: Access denied (%w)", ErrRefused)
	}, func(on bool, err error) {
		switch {
		case err != nil:
			refusals.Add(1)
		case on:
			taken.Add(1)
		}
	})
	k.retry = time.Hour // only the fake clock moves past it
	clock := time.Now()
	k.now = func() time.Time { return clock }

	k.Hold()()
	k.Touch(time.Second)
	k.Hold()()
	if asked.Load() != 1 || refusals.Load() != 1 {
		t.Fatalf("inside the wait: asked %d times, warned %d, want 1 and 1", asked.Load(), refusals.Load())
	}
	clock = clock.Add(time.Hour)
	k.Hold()()
	if asked.Load() != 2 || refusals.Load() != 1 {
		t.Fatalf("after the wait: asked %d times, warned %d, want 2 and still 1", asked.Load(), refusals.Load())
	}
	clock = clock.Add(time.Hour)
	grant.Store(true)
	done := k.Hold()
	if !k.Active() || taken.Load() != 1 {
		t.Fatalf("active %v, taken %d, want the assertion once polkit says yes", k.Active(), taken.Load())
	}
	done()
	grant.Store(false)
	k.Hold()()
	if refusals.Load() != 2 {
		t.Errorf("warned %d times, want a second warning for a refusal after a success", refusals.Load())
	}
}

func TestKeeperAsksAgainWhileAViewerStaysOpen(t *testing.T) {
	var asked atomic.Int32
	k := New(func() (func(), error) {
		if asked.Add(1) == 1 {
			return nil, fmt.Errorf("systemd-inhibit: Access denied (%w)", ErrRefused)
		}
		return func() {}, nil
	}, nil)
	k.retry = 20 * time.Millisecond
	done := k.Hold()
	defer done()
	deadline := time.Now().Add(2 * time.Second)
	for !k.Active() {
		if time.Now().After(deadline) {
			t.Fatalf("not active 2 s after a refusal with a hold open; asked %d times", asked.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if asked.Load() != 2 {
		t.Errorf("asked %d times, want 2", asked.Load())
	}
}

func TestKeeperRetriesAnOrdinaryFailure(t *testing.T) {
	var asked atomic.Int32
	k := New(func() (func(), error) {
		asked.Add(1)
		return nil, errors.New("timed out")
	}, nil)
	k.Hold()()
	k.Hold()()
	if asked.Load() != 2 {
		t.Errorf("asked %d times, want 2", asked.Load())
	}
}

func TestNilKeeperIsANoOp(t *testing.T) {
	var k *Keeper
	k.Hold()()
	k.Touch(time.Second)
	if k.Active() {
		t.Fatal("nil keeper reports active")
	}
}
