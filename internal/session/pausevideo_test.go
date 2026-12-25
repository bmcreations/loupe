package session

import (
	"testing"
	"time"
)

// watchMain attaches an H.264 viewer that has its first keyframe.
func watchMain(t *testing.T, s *Session, o ViewerOptions) (uint64, <-chan OutMsg) {
	t.Helper()
	id, ch := s.AddViewerWith(o)
	s.broadcast(OutMsg{Key: true, PTSMicros: 1, Data: []byte{MsgFrame}})
	pending(ch)
	return id, ch
}

// frames is the picture messages in ms, parameter sets included.
func frames(ms []OutMsg) (out []OutMsg) {
	for _, m := range ms {
		if !m.Control {
			out = append(out, m)
		}
	}
	return out
}

// A client that is drawing nowhere says so and is sent no more pictures. It
// stays attached, so it still hears control messages, and nobody else's
// picture changes.
func TestPausedViewerGetsNoFramesButStaysAttached(t *testing.T) {
	s := newTestSession(t)
	s.lastCfg = &OutMsg{Config: true, Data: make([]byte, FrameHeaderLen+1)}
	id, paused := watchMain(t, s, ViewerOptions{})
	_, other := watchMain(t, s, ViewerOptions{})
	pending(paused)

	s.ViewerPauseVideo(id, true)
	s.broadcast(OutMsg{Config: true, Data: []byte{MsgFrame}})
	s.broadcast(OutMsg{Key: true, Data: []byte{MsgFrame}})
	s.broadcast(OutMsg{Data: []byte{MsgFrame}})
	s.PublishEvent(Event{Kind: "button"})

	if got := frames(pending(paused)); len(got) != 0 {
		t.Fatalf("paused viewer was sent %d frames", len(got))
	}
	if got := frames(pending(other)); len(got) != 3 {
		t.Fatalf("other viewer was sent %d frames, want 3", len(got))
	}
	s.PublishEvent(Event{Kind: "button"})
	nextControl(t, paused, MsgEvent)
	if !s.HasViewer(id) || !s.ViewerVideoPaused(id) {
		t.Fatal("paused viewer should still be attached, and read as paused")
	}

	// Back on screen: what a joiner gets, then the stream from a keyframe.
	s.ViewerPauseVideo(id, false)
	got := pending(paused)
	if len(got) != 2 || got[0].Data[0] != MsgInit || !got[1].Config {
		t.Fatalf("resume sent %d messages, want init then config", len(got))
	}
	s.broadcast(OutMsg{Data: []byte{MsgFrame}})
	if got := pending(paused); len(got) != 0 {
		t.Fatal("resumed viewer was sent an inter-frame it cannot decode")
	}
	s.broadcast(OutMsg{Key: true, Data: []byte{MsgFrame}})
	s.broadcast(OutMsg{Data: []byte{MsgFrame}})
	if got := pending(paused); len(got) != 2 {
		t.Fatalf("resumed viewer was sent %d frames, want the keyframe and the one after", len(got))
	}
}

// The client also sends MsgReplay when it comes back, for a server without the
// pause. A replay just before the pause must not swallow the one that follows
// it, and the client's own then adds nothing.
func TestResumeReplaysInsideReplayInterval(t *testing.T) {
	s := newTestSession(t)
	id, ch := watchMain(t, s, ViewerOptions{})
	s.ViewerReplay(id)
	pending(ch)

	s.ViewerPauseVideo(id, true)
	s.ViewerReplay(id)
	if n := len(pending(ch)); n != 0 {
		t.Fatalf("replay while paused sent %d messages", n)
	}
	s.ViewerPauseVideo(id, false)
	if n := len(pending(ch)); n == 0 {
		t.Fatal("resume inside replayInterval of the last replay sent nothing")
	}
	s.ViewerReplay(id)
	if n := len(pending(ch)); n != 0 {
		t.Fatalf("the client's replay after the resume sent %d more messages", n)
	}
	// Resuming a viewer that is not paused is not a replay.
	s.mu.Lock()
	s.viewers[id].lastReplay = time.Time{}
	s.mu.Unlock()
	s.ViewerPauseVideo(id, false)
	if n := len(pending(ch)); n != 0 {
		t.Fatalf("resume of a watching viewer sent %d messages", n)
	}
	s.ViewerPauseVideo(9999, true) // gone: nothing to do, and no panic
}

// With its only viewer paused the remote encoder is held, and it opens again
// on resume without giving up what rate control learned about the link.
func TestPausedViewerHoldsRemoteEncoder(t *testing.T) {
	s, fr := remoteSession(t)
	now := time.Now()
	step := func() { now = now.Add(10 * time.Millisecond); s.remoteGateTick(now, 10*time.Millisecond) }
	id, _ := s.AddViewerWith(ViewerOptions{Acks: true})
	waitOps(t, fr, "key")
	step()
	s.mu.RLock()
	v := s.viewers[id]
	s.mu.RUnlock()
	v.flow.Sent(1, 1000, now.Add(-20*time.Millisecond))
	v.flow.Ack(1, now)
	step()
	waitOps(t, fr, "key", "open", "cap")
	learned := s.remote.sentCap

	// A frame in flight at the pause is never a stuck viewer's.
	v.flow.Sent(2, 1000, now.Add(-2*time.Second))
	s.ViewerPauseVideo(id, true)
	v.flow.Sent(3, 1000, now.Add(-2*time.Second))
	step()
	step()
	waitOps(t, fr, "key", "open", "cap", "hold")
	if n := s.remote.unstuck.Load(); n != 0 {
		t.Fatalf("unstuck = %d for a paused viewer", n)
	}

	s.ViewerPauseVideo(id, false)
	waitOps(t, fr, "key", "open", "cap", "hold", "key")
	step()
	waitOps(t, fr, "key", "open", "cap", "hold", "key", "open")
	if s.remote.sentCap != learned {
		t.Fatalf("cap %d after the pause, want the learned %d", s.remote.sentCap, learned)
	}
}

// A paused viewer receives nothing, which the bitrate controller must not read
// as a link that carries nothing: not while paused, nor over the interval it
// came back in.
func TestPausedViewerIsNotASlowLink(t *testing.T) {
	s := newTestSession(t)
	watching, _ := watchMain(t, s, ViewerOptions{Local: true})
	id, _ := watchMain(t, s, ViewerOptions{Local: true})
	s.mu.Lock()
	for _, v := range s.viewers {
		v.joined = time.Now().Add(-time.Hour)
	}
	s.mu.Unlock()
	seen, offered := map[uint64]uint64{}, map[uint64]uint64{}
	since := time.Now().Add(-time.Second)
	s.NoteSent(watching, 100)
	s.NoteSent(id, 100)
	s.intervalBytes(seen, offered, since)

	s.ViewerPauseVideo(id, true)
	s.NoteSent(watching, 5000)
	if low, _, ok := s.intervalBytes(seen, offered, since); !ok || low != 5000 {
		t.Fatalf("slowest viewer read %d %v, want the watching one's 5000", low, ok)
	}
	s.ViewerPauseVideo(id, false)
	s.NoteSent(watching, 5000)
	s.NoteSent(id, 10)
	if low, _, ok := s.intervalBytes(seen, offered, since); !ok || low != 5000 {
		t.Fatalf("slowest viewer read %d %v over the interval the other resumed in, want 5000", low, ok)
	}
}

// Health compares frames made with frames decoded, so the ones made while a
// viewer was paused are not its frames.
func TestViewerMediaLeavesOutPausedFrames(t *testing.T) {
	s := newTestSession(t)
	id, _ := watchMain(t, s, ViewerOptions{})
	s.mediaIn.Store(100)
	if n := s.ViewerMediaCount(id); n != 100 {
		t.Fatalf("media = %d, want 100", n)
	}
	s.ViewerPauseVideo(id, true)
	s.mediaIn.Store(160)
	if n := s.ViewerMediaCount(id); n != 100 {
		t.Fatalf("media while paused = %d, want 100", n)
	}
	s.ViewerPauseVideo(id, false)
	s.mediaIn.Store(170)
	if n := s.ViewerMediaCount(id); n != 110 {
		t.Fatalf("media after the pause = %d, want 110", n)
	}
}
