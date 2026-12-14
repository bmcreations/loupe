package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func TestResetStreamKeepsSessionAliveWhenOldStreamDiesDuringFn(t *testing.T) {
	first, second := newSwapStream(), newSwapStream()
	s, _ := openSwap(t, first, second)
	_, out := s.AddViewer()

	first.frames <- target.Frame{PTS: 10 * time.Millisecond, Key: true, Data: []byte{1}, Captured: time.Now()}
	if got := drainPTS(out, 1); len(got) != 1 {
		t.Fatalf("first stream frame never arrived: %v", got)
	}

	// Simulate snapshot load: fn closes first stream mid-flight (just like scrcpy
	// dying on adb emu avd snapshot load), then returns nil so ResetStream opens second.
	err := s.ResetStream(context.Background(), func(context.Context) error {
		_ = first.Close()
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatalf("ResetStream: %v", err)
	}

	select {
	case <-s.Done():
		t.Fatal("ResetStream ended the session; viewers must stay connected")
	default:
	}

	second.frames <- target.Frame{PTS: 5 * time.Millisecond, Key: true, Data: []byte{2}, Captured: time.Now()}
	if got := drainPTS(out, 1); len(got) != 1 {
		t.Fatal("no frame from the swapped stream reached the viewer")
	}
}

func TestResetStreamPropagatesFnError(t *testing.T) {
	first := newSwapStream()
	s, _ := openSwap(t, first)

	want := errors.New("load failed")
	if err := s.ResetStream(context.Background(), func(context.Context) error { return want }); !errors.Is(err, want) {
		t.Fatalf("ResetStream = %v, want %v", err, want)
	}
}
