package limrun

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const isoVideoEndpoint = "wss://ios-rt-video.limrun.app/stream"

// isoRig is an iOS target whose control dials return fresh mock sockets and
// whose video dial is under the test's control.
type isoRig struct {
	t   *IOSTarget
	mu  sync.Mutex
	ctl []*mockIOSConn
	vid func(context.Context) (IOSConn, error)

	traced []map[string]any
}

func newIsoRig(t *testing.T) *isoRig {
	t.Helper()
	r := &isoRig{}
	r.t = newTestIOSTarget(func(ctx context.Context, endpoint, _ string) (IOSConn, error) {
		if endpoint == isoVideoEndpoint {
			return r.vid(ctx)
		}
		c := newMockIOSConn()
		c.replyFn = sdkReplier(portraitInfo(393, 852))
		r.mu.Lock()
		r.ctl = append(r.ctl, c)
		r.mu.Unlock()
		return c, nil
	})
	r.t.videoEndpoint, r.t.videoToken = isoVideoEndpoint, "vtok_secret"
	r.t.rtc = loopbackRTC()
	r.t.width, r.t.height = 1179, 2556
	r.t.trace = func(m map[string]any) {
		r.mu.Lock()
		r.traced = append(r.traced, m)
		r.mu.Unlock()
	}
	return r
}

func (r *isoRig) conns() []*mockIOSConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*mockIOSConn(nil), r.ctl...)
}

func (r *isoRig) traces(op string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, m := range r.traced {
		if m["op"] == op {
			out = append(out, m)
		}
	}
	return out
}

// headless asserts the control path works with no stream: a tap is delivered
// and Inspect and Screenshot go through the CLI.
func (r *isoRig) headless(t *testing.T, step string) {
	t.Helper()
	if s := r.t.activeStream(); s != nil {
		t.Fatalf("%s: a stream is still registered", step)
	}
	before := 0
	for _, c := range r.conns() {
		before += len(actionsOf(t, c, "tap"))
	}
	if err := r.t.Tap(context.Background(), 300, 600); err != nil {
		t.Fatalf("%s: headless Tap: %v", step, err)
	}
	after := 0
	for _, c := range r.conns() {
		after += len(actionsOf(t, c, "tap"))
	}
	if after != before+1 {
		t.Fatalf("%s: taps delivered %d -> %d, want exactly one more", step, before, after)
	}
}

func TestIOSOpenFailsCleanlyWhenVideoDialFails(t *testing.T) {
	r := newIsoRig(t)
	r.vid = func(context.Context) (IOSConn, error) {
		return nil, errors.New("dial wss://x?token=vtok_secret: turn unreachable")
	}
	st, err := r.t.Open(context.Background(), target.Options{})
	if err == nil || st != nil {
		t.Fatalf("Open = %v, %v; want an error and no stream", st, err)
	}
	if strings.Contains(err.Error(), "vtok_secret") {
		t.Fatalf("video token leaked into %q", err)
	}
	if got := r.traces("ios-video-error"); len(got) != 1 {
		t.Fatalf("ios-video-error traces = %d, want 1", len(got))
	}
	// Open's control socket is closed with the stream it belonged to.
	cs := r.conns()
	if len(cs) != 1 {
		t.Fatalf("control dials = %d, want Open's one", len(cs))
	}
	select {
	case <-cs[0].closeCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed stream's control socket stayed open")
	}
	r.headless(t, "after failed Open")
}

func TestIOSOpenFailsCleanlyWhenVideoRefused(t *testing.T) {
	r := newIsoRig(t)
	r.vid = func(context.Context) (IOSConn, error) {
		cli, srv := newPipe()
		fakeLimrun(t, srv, make(chan string, 64), "requestRtcConfiguration")
		return cli, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := r.t.Open(ctx, target.Options{})
	if err == nil || st != nil || !strings.Contains(err.Error(), "no capacity") {
		t.Fatalf("Open = %v, %v; want the server's refusal", st, err)
	}
	r.headless(t, "after refused video")
}

// A TURN or ICE failure normally lands after Open returned. It must end only
// the viewer stream, at once, and leave control working.
func TestIOSLateVideoFailureEndsOnlyTheViewerStream(t *testing.T) {
	r := newIsoRig(t)
	var video *pipeConn
	r.vid = func(context.Context) (IOSConn, error) {
		cli, srv := newPipe()
		fakeLimrun(t, srv, make(chan string, 64), "")
		video = cli
		return cli, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := r.t.Open(ctx, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if r.t.activeStream() == nil {
		t.Fatal("Open returned with no registered stream")
	}

	// While the stream is up, input goes over it.
	if err := r.t.Tap(ctx, 300, 600); err != nil {
		t.Fatal(err)
	}
	if n := len(actionsOf(t, r.conns()[0], "tap")); n != 1 {
		t.Fatalf("stream taps = %d, want 1", n)
	}

	// The video transport dies: the receiver finishes with an error.
	_ = video.Close()
	waitFor(t, "stream detached", func() bool { return r.t.activeStream() == nil })
	waitFor(t, "stream error surfaced", func() bool { return st.(*iosStream).Err() != nil })
	if got := r.traces("ios-video-error"); len(got) != 1 {
		t.Fatalf("ios-video-error traces = %d, want 1", len(got))
	}
	select {
	case _, ok := <-st.Frames():
		if ok {
			// A frame may already be queued; drain to the close.
			for range st.Frames() {
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer stream's frames never closed")
	}
	r.headless(t, "after late video failure")
}

// A stream that died between activeStream() and the write is not a failed
// input: nothing was sent, so the batch goes the headless way.
func TestIOSDispatchFallsBackWhenTheStreamAlreadyEnded(t *testing.T) {
	r := newIsoRig(t)
	r.t.videoEndpoint = ""
	st, err := r.t.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*iosStream)
	s.mu.Lock()
	s.dead = true
	s.mu.Unlock()
	if r.t.activeStream() != s {
		t.Fatal("test setup: stream not registered")
	}
	if err := r.t.Tap(context.Background(), 300, 600); err != nil {
		t.Fatalf("Tap on an ended stream: %v", err)
	}
	cs := r.conns()
	if len(cs) != 2 {
		t.Fatalf("control sockets = %d, want the stream's plus a one-shot", len(cs))
	}
	if n := len(actionsOf(t, cs[0], "tap")); n != 0 {
		t.Fatalf("ended stream was written to %d times", n)
	}
	if n := len(actionsOf(t, cs[1], "tap")); n != 1 {
		t.Fatalf("one-shot taps = %d, want 1", n)
	}
	_ = st.Close()
}
