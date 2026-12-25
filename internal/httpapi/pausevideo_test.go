package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
)

// TestViewerPausesItsVideo sends the pause and the resume through the real read
// loop and reads what the connection was sent.
func TestViewerPausesItsVideo(t *testing.T) {
	if !answeredInline(session.MsgPauseVideo) {
		t.Fatal("a pause waits behind queued touches")
	}
	ft := &flowTarget{frames: make(chan target.Frame, 8)}
	m := NewManager(target.Options{})
	m.Register(ft)
	s := &Server{mgr: m}
	sess, err := m.Acquire(t.Context(), "flow")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	conn := newAckConn()
	done := make(chan struct{})
	go func() { s.serveViewer("flow", sess, conn); close(done) }()
	defer func() {
		_ = conn.Close()
		sess.Close()
		<-done
	}()

	const viewerID = 1
	waitUntil(t, "viewer attach", func() bool { return sess.HasViewer(viewerID) })
	ft.frames <- target.Frame{Config: true, Data: []byte{0, 0, 0, 1, 0x67}}
	ft.frames <- target.Frame{Key: true, PTS: time.Millisecond, Data: []byte{0, 0, 0, 1, 0x65, 1}}
	waitUntil(t, "two frames sent", func() bool { return len(conn.sentFrames()) == 2 })

	conn.recv <- []byte{session.MsgPauseVideo, 1}
	waitUntil(t, "pause applied", func() bool { return sess.ViewerVideoPaused(viewerID) })
	before := sess.MediaCount()
	ft.frames <- target.Frame{Key: true, PTS: 2 * time.Millisecond, Data: []byte{0, 0, 0, 1, 0x65, 2}}
	waitUntil(t, "a frame made while paused", func() bool { return sess.MediaCount() == before+1 })
	time.Sleep(20 * time.Millisecond)
	if n := len(conn.sentFrames()); n != 2 {
		t.Fatalf("paused connection was sent %d frames, want 2", n)
	}

	conn.recv <- []byte{session.MsgPauseVideo, 0}
	waitUntil(t, "parameter sets again", func() bool { return len(conn.sentFrames()) == 3 })
	ft.frames <- target.Frame{Key: true, PTS: 3 * time.Millisecond, Data: []byte{0, 0, 0, 1, 0x65, 3}}
	waitUntil(t, "the picture again", func() bool { return len(conn.sentFrames()) == 4 })
	if f := conn.sentFrames()[3]; !f.Key || f.PTSMicros != 3000 {
		t.Fatalf("first frame after the pause: key %v pts %d, want the 3ms keyframe", f.Key, f.PTSMicros)
	}
}

func TestDispatchPauseVideoNeedsABody(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&stubTarget{})
	sess, err := m.Acquire(t.Context(), "stub")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	id, out := sess.AddViewer()
	<-out
	s := &Server{mgr: m}
	if err := s.dispatch(nil, sess, id, []byte{session.MsgPauseVideo}); err == nil {
		t.Fatal("a pause with no body was accepted")
	}
	if sess.ViewerVideoPaused(id) {
		t.Fatal("a malformed pause paused the viewer")
	}
}

// stillTarget is a device showing a screen that does not change: one keyframe
// when it opens, and after that a frame only when it is asked for one.
type stillTarget struct{ asked chan struct{} }

func (t *stillTarget) ID() string        { return "still" }
func (t *stillTarget) Kind() target.Kind { return target.KindDevice }
func (t *stillTarget) Label() string     { return "Still device" }
func (t *stillTarget) Open(context.Context, target.Options) (target.Stream, error) {
	s := &stillStream{
		recStream: recStream{t: &recTarget{}, frames: make(chan target.Frame, 4), stop: make(chan struct{})},
		asked:     t.asked,
	}
	go s.pump()
	return s, nil
}

type stillStream struct {
	recStream
	asked chan struct{}
}

func (s *stillStream) RequestKeyframe() error {
	select {
	case s.asked <- struct{}{}:
	default:
	}
	return nil
}

func (s *stillStream) pump() {
	defer close(s.frames)
	s.frames <- target.Frame{Config: true, Data: []byte{0, 0, 0, 1, 0x67, 1, 2, 3, 0, 0, 0, 1, 0x68, 4}, Captured: time.Now()}
	for i := 1; ; i++ {
		s.frames <- target.Frame{Key: true, PTS: time.Duration(i) * time.Millisecond, Data: []byte{0, 0, 0, 1, 0x65, byte(i)}, Captured: time.Now()}
		select {
		case <-s.asked:
		case <-s.stop:
			return
		}
	}
}

// TestPausedPeerViewerGetsItsPictureBack resumes a viewer of another server's
// device. Its screen is still, so the only keyframe is one the hub asks the
// owner for.
func TestPausedPeerViewerGetsItsPictureBack(t *testing.T) {
	o := startQUICOwner(t, serveReal)
	o.mgr.Register(&stillTarget{asked: make(chan struct{}, 1)})
	h := quicHub(t)
	if w := h.add(t, "mini", o.url, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	eventually(t, "mini/still listed", func() bool { return find(h.targets(t, ""), "mini/still") != nil })
	sess, err := h.mgr.Acquire(t.Context(), "mini/still")
	if err != nil {
		t.Fatal(err)
	}
	defer h.mgr.Release("mini/still")

	id, out := sess.AddViewer()
	keyframe := func(what string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case m := <-out:
				if m.Key && !m.Control {
					return
				}
			case <-deadline:
				t.Fatalf("no keyframe %s", what)
			}
		}
	}
	keyframe("on joining")

	sess.ViewerPauseVideo(id, true)
	// Handset pauses no sooner than a second after the device was left, and
	// both servers bound how often a keyframe may be asked for.
	time.Sleep(600 * time.Millisecond)
	for len(out) > 0 {
		<-out
	}
	sess.ViewerPauseVideo(id, false)
	keyframe("after the pause")
}
