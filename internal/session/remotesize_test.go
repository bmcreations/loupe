package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// sizedRemote records the longest edges sent to the remote encoder.
type sizedRemote struct {
	*fakeRemote
	mu    sync.Mutex
	sizes []int
}

func (f *sizedRemote) RemoteMaxSize(px int) error {
	f.mu.Lock()
	f.sizes = append(f.sizes, px)
	f.mu.Unlock()
	return f.fakeRemote.RemoteMaxSize(px)
}

func (f *sizedRemote) sent() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sizes)
}

// steppedSized is a sizedRemote whose encoder runs at fixed rates, as adb's does.
type steppedSized struct{ *sizedRemote }

func (steppedSized) RemoteRateRange() (lo, start, hi int) { return 750_000, 750_000, 3_000_000 }
func (steppedSized) RemoteEncoderBps() int                { return 0 }

// sizerTarget is a target that reports a screen size, or fails to.
type sizerTarget struct {
	target.Target
	w, h int
	err  error
}

func (t sizerTarget) ScreenSize(context.Context) (int, int, error) { return t.w, t.h, t.err }

// iPhone 17 at native: 1206x2622, aspect 0.46.
const (
	nativeW, nativeH = 1206, 2622
	phoneAspect      = float64(nativeW) / float64(nativeH)
)

type remoteStreamT interface {
	target.Stream
	target.RemoteStream
}

func sizeSession(t *testing.T, rs remoteStreamT, opts target.Options) *Session {
	t.Helper()
	s := newTestSession(t)
	s.init = InitPayload{CodedWidth: nativeW, CodedHeight: nativeH}
	s.opts = opts
	s.stream = rs
	s.attachRemote(rs)
	// The gate tick reads the stream's opening options once per stream.
	s.remoteGateTick(time.Now(), 10*time.Millisecond)
	return s
}

// The remote ladder on a phone: below the cap ceiling it is the main ladder's
// 1080 and below, at the ceiling it is native, and native holds down to the
// rate where it still gives each pixel targetBitsPerPixel.
func TestRemoteSizeForCap(t *testing.T) {
	const native, fps = 2622, 60
	cases := []struct {
		name     string
		bps, cur int
		want     int
	}{
		{"the start cap is 1080", remoteCapStart, native, 1080},
		{"the ceiling is native", remoteCapMax, 1080, native},
		{"native holds just under the ceiling", 17_000_000, native, native},
		{"1080 does not step up to native without the ceiling", 17_000_000, 1080, 1080},
		{"native steps down below its bits a pixel", 13_000_000, native, 1080},
		{"a slow cap steps down the main ladder", 1_600_000, 1080, 900},
	}
	for _, c := range cases {
		if got := sizeForBitRate(c.bps, remoteCapMax, native, fps, phoneAspect, c.cur); got != c.want {
			t.Errorf("%s: %d bps from %d gives %d, want %d", c.name, c.bps, c.cur, got, c.want)
		}
	}
	if remoteCapMax < 20_000_000 {
		t.Errorf("remoteCapMax %d: native on an iPhone needs about 20 Mbps", remoteCapMax)
	}
}

func TestRemoteSizeTickSteps(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	r := s.remote
	now := time.Now()
	tick := func(d time.Duration, bps int) {
		now = now.Add(d)
		s.remoteSizeTick(now, r, fr, bps)
	}

	// A new encoder's size is not known, so the first pick is always sent.
	tick(0, remoteCapStart)
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("first size %v, want [1080]", got)
	}
	// The same pick is not sent again.
	tick(time.Second, remoteCapStart)
	// Native is the pick at the ceiling, but a step up waits remoteSizeUpHold.
	tick(time.Second, remoteCapMax)
	if got := fr.sent(); len(got) != 1 {
		t.Fatalf("stepped up after 2s: %v", got)
	}
	tick(remoteSizeUpHold, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080, nativeH}) {
		t.Fatalf("sizes %v, want a step up to native %d", got, nativeH)
	}
	// A cut below native's bits a pixel steps down, after remoteSizeDownHold.
	tick(100*time.Millisecond, 8_000_000)
	if got := fr.sent(); len(got) != 2 {
		t.Fatalf("stepped down inside the hold: %v", got)
	}
	tick(remoteSizeDownHold, 8_000_000)
	if got := fr.sent(); !slices.Equal(got, []int{1080, nativeH, 1080}) {
		t.Fatalf("sizes %v, want a step down to 1080", got)
	}
}

// A size other than the default was asked for on purpose and bounds the remote
// ladder in both directions: under the target's native size it is the top rung,
// and over the ladder's 1080 it is reached, but never past what the target has.
// The target answers in each case, so it is the configured size doing the
// bounding. 1080 itself cannot be told from the default and leaves native open
// (TestRemoteSizeTickUsesTheTargetsNativeSize).
func TestRemoteSizeTickHonoursConfiguredSize(t *testing.T) {
	cases := []struct {
		name         string
		maxSize      int
		w, h         int // the target's native size
		want         []int
		wantAtTheCap int // the last size once the cap has reached the ceiling
	}{
		{"below the default", 720, nativeW, nativeH, []int{720}, 720},
		// The first pick, before the probe answers, is the configured size.
		{"below the default on a small target", 720, 400, 640, []int{720, 640}, 640},
		{"above the default", 1440, nativeW, nativeH, []int{1080, 1440}, 1440},
		{"above the default on a smaller target", 2000, 640, 1280, []int{1080, 1280}, 1280},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fr := &sizedRemote{fakeRemote: newFakeRemote()}
			s := sizeSession(t, fr, target.Options{MaxFPS: 60, MaxSize: c.maxSize})
			s.target = sizerTarget{w: c.w, h: c.h}
			now := time.Now()
			s.remoteSizeTick(now, s.remote, fr, remoteCapStart)
			waitFor(t, "the native size probe", func() bool { return s.remote.probe.edge.Load() == int64(max(c.w, c.h)) })
			s.remoteSizeTick(now.Add(remoteSizeUpHold), s.remote, fr, remoteCapMax)
			got := fr.sent()
			if !slices.Equal(got, c.want) {
				t.Fatalf("sizes %v with MaxSize %d on a %dx%d target, want %v", got, c.maxSize, c.w, c.h, c.want)
			}
			if last := got[len(got)-1]; last != c.wantAtTheCap {
				t.Fatalf("size %d at the ceiling, want %d", last, c.wantAtTheCap)
			}
		})
	}
}

// A simulator opens its main track at the configured 1080, so the remote
// ladder's top rung is the size the target reports, not the one it opened at.
func TestRemoteSizeTickUsesTheTargetsNativeSize(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60, MaxSize: 1080})
	s.init = InitPayload{CodedWidth: 497, CodedHeight: 1080}
	s.target = sizerTarget{w: nativeW, h: nativeH}
	r := s.remote
	now := time.Now()

	// Until the target answers, the top is what the main track opened at.
	s.remoteSizeTick(now, r, fr, remoteCapStart)
	waitFor(t, "the native size probe", func() bool { return r.probe.edge.Load() == nativeH })
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("sizes %v before the probe answers, want [1080]", got)
	}
	s.remoteSizeTick(now.Add(remoteSizeUpHold), r, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080, nativeH}) {
		t.Fatalf("sizes %v at the ceiling, want native %d", got, nativeH)
	}
}

// A target that cannot say its size, or fails to, leaves the top rung where it
// was, and is asked again.
func TestRemoteSizeTickProbeFailureFallsBack(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60, MaxSize: 1080})
	s.target = sizerTarget{err: errors.New("no helper")}
	now := time.Now()
	s.remoteSizeTick(now, s.remote, fr, remoteCapMax)
	waitFor(t, "the failed probe to finish", func() bool { return !s.remote.probe.busy.Load() })
	if got := s.remote.probe.edge.Load(); got != 0 {
		t.Fatalf("probe edge %d after a failed ask", got)
	}
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("sizes %v with no native size, want the configured [1080]", got)
	}
	s.target = sizerTarget{w: nativeW, h: nativeH}
	s.remoteSizeTick(now.Add(remoteProbeEvery), s.remote, fr, remoteCapMax)
	waitFor(t, "the native size probe", func() bool { return s.remote.probe.edge.Load() == nativeH })
}

// The native edge is the largest the main track has been: it steps down on a
// slow link, and the remote ladder must still reach native when it recovers.
func TestRemoteSizeTickRemembersNative(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	now := time.Now()
	s.remoteSizeTick(now, s.remote, fr, remoteCapStart)
	s.mu.Lock()
	s.init.CodedWidth, s.init.CodedHeight = 540*nativeW/nativeH, 540
	s.mu.Unlock()
	s.remoteSizeTick(now.Add(remoteSizeUpHold), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080, nativeH}) {
		t.Fatalf("sizes %v, want native %d once the cap recovers", got, nativeH)
	}
}

// A stepped stream (adb) sets size and rate together; the session sends it none.
func TestRemoteSizeTickSkipsSteppedStream(t *testing.T) {
	fr := steppedSized{&sizedRemote{fakeRemote: newFakeRemote()}}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	s.remoteSizeTick(time.Now(), s.remote, fr, 3_000_000)
	if got := fr.sent(); len(got) != 0 {
		t.Fatalf("sizes %v sent to a stepped stream", got)
	}
}

// A new stream's encoder is a new encoder: its size is sent afresh.
func TestRemoteSizeResetsWithTheStream(t *testing.T) {
	first := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, first, target.Options{MaxFPS: 60})
	now := time.Now()
	s.remoteSizeTick(now, s.remote, first, remoteCapStart)

	second := &sizedRemote{fakeRemote: newFakeRemote()}
	s.attachRemote(second)
	s.remoteGateTick(now.Add(10*time.Millisecond), 10*time.Millisecond)
	s.remoteSizeTick(now.Add(20*time.Millisecond), s.remote, second, remoteCapStart)
	if got := second.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("new stream sizes %v, want [1080]", got)
	}
}

// capRemote records the caps sent to the remote encoder.
type capRemote struct {
	*sizedRemote
	cmu  sync.Mutex
	caps []int
}

func (f *capRemote) RemoteCap(bps int) error {
	f.cmu.Lock()
	f.caps = append(f.caps, bps)
	f.cmu.Unlock()
	return f.sizedRemote.RemoteCap(bps)
}

func (f *capRemote) sentCaps() []int {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	return slices.Clone(f.caps)
}

// When the last remote viewer leaves, the encoder goes back to the start cap
// and size at once, so the next viewer's opening keyframe is not made at the
// native size and 20 Mbps its predecessor's link carried.
func TestRemoteRewindsWhenTheLastViewerLeaves(t *testing.T) {
	fr := &capRemote{sizedRemote: &sizedRemote{fakeRemote: newFakeRemote()}}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	s.target = sizerTarget{w: nativeW, h: nativeH}
	id, _ := s.AddViewerWith(ViewerOptions{Acks: true})
	s.mu.RLock()
	v := s.viewers[id]
	s.mu.RUnlock()

	now := time.Now()
	seq := uint64(0)
	step := func(d time.Duration) {
		now = now.Add(d)
		seq++
		v.flow.Sent(seq, 1000, now)
		v.flow.Ack(seq, now.Add(10*time.Millisecond))
		s.remoteGateTick(now, d)
	}
	step(100 * time.Millisecond)
	waitFor(t, "the native size probe", func() bool { return s.remote.probe.edge.Load() == nativeH })
	// The link has carried the encoder to the ceiling and the ladder to native.
	s.remote.rate.cap, s.remote.rate.slowStart = remoteCapMax, false
	step(remoteSizeUpHold)
	if caps, sizes := fr.sentCaps(), fr.sent(); caps[len(caps)-1] != remoteCapMax || sizes[len(sizes)-1] != nativeH {
		t.Fatalf("caps %v sizes %v, want the ceiling and native before the viewer leaves", caps, sizes)
	}

	s.RemoveViewer(id)
	// No size hold applies: the encoder was just set to native.
	now = now.Add(10 * time.Millisecond)
	s.remoteGateTick(now, 10*time.Millisecond)
	caps, sizes := fr.sentCaps(), fr.sent()
	if caps[len(caps)-1] != remoteCapStart {
		t.Errorf("caps %v after the last viewer left, want the start cap %d", caps, remoteCapStart)
	}
	if sizes[len(sizes)-1] != sizeRungs[0] {
		t.Errorf("sizes %v after the last viewer left, want %d", sizes, sizeRungs[0])
	}
	if got := s.remote.capBps.Load(); got != remoteCapStart {
		t.Errorf("traced cap %d, want %d", got, remoteCapStart)
	}

	// It is done once: an empty track sends nothing more.
	nc, ns := len(fr.sentCaps()), len(fr.sent())
	for i := 0; i < 5; i++ {
		now = now.Add(10 * time.Millisecond)
		s.remoteGateTick(now, 10*time.Millisecond)
	}
	if len(fr.sentCaps()) != nc || len(fr.sent()) != ns {
		t.Errorf("empty track kept sending: caps %v sizes %v", fr.sentCaps(), fr.sent())
	}
}

// A probe ends when its session does, rather than waiting out its timeout on a
// helper that is gone.
func TestNativeProbeEndsWithTheSession(t *testing.T) {
	entered := make(chan struct{})
	tgt := blockingSizer{entered: entered}
	done := make(chan struct{})
	var p nativeProbe
	p.ask(tgt, done)
	<-entered
	if !p.busy.Load() {
		t.Fatal("the ask finished before the session ended")
	}
	start := time.Now()
	close(done)
	waitFor(t, "the ask to end", func() bool { return !p.busy.Load() })
	if d := time.Since(start); d >= remoteProbeTimeout/2 {
		t.Fatalf("ask took %v to end after the session closed", d)
	}
	if got := p.edge.Load(); got != 0 {
		t.Fatalf("probe edge %d from a cancelled ask", got)
	}
}

// blockingSizer waits for its context to end, as a helper that never answers.
type blockingSizer struct {
	target.Target
	entered chan struct{}
}

func (b blockingSizer) ScreenSize(ctx context.Context) (int, int, error) {
	close(b.entered)
	<-ctx.Done()
	return 0, 0, ctx.Err()
}

// ladderRun drives rate control and the remote size ladder together against a
// clean link, with an encoder whose output follows the content: what a screen
// makes at 1080 scaled by the pixels of the size it is encoded at, up to the
// cap. It is the controller's own inputs, as remoteRateTick and remoteSizeTick
// give them, without the session around them.
func ladderRun(content1080 float64, d time.Duration, useScale bool) (size, cap int) {
	const fps = 60
	r := newRemoteRate()
	now := time.Unix(1000, 0)
	var bytes uint64
	cur, changedAt := sizeRungs[0], now
	for end := now.Add(d); now.Before(end); {
		now = now.Add(100 * time.Millisecond)
		px := float64(cur) / float64(sizeRungs[0])
		prod := min(content1080*px*px, float64(r.Cap()))
		bytes += uint64(prod / 8 / 10)
		if useScale {
			r.SetUpScale(sizeUpScale(nativeH, cur))
		}
		c, _ := r.Tick(now, []rateViewer{{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: prod}}, bytes)
		if edge := sizeForBitRate(c, r.hi, nativeH, fps, phoneAspect, cur); edge != cur {
			hold := remoteSizeDownHold
			if edge > cur {
				hold = remoteSizeUpHold
			}
			if now.Sub(changedAt) >= hold {
				cur, changedAt = edge, now
			}
		}
	}
	return cur, r.Cap()
}

// The ladder's step to native needs a cap near 20 Mbps, and rate control raises
// the cap only while the encoder fills half of it. At 497x1080 a screen making
// 2 Mbps, a modest scroll, cannot fill 9.5 Mbps, so the cap stalled near
// 2.5 Mbps and native was out of reach on any link. Judged at the next rung's
// pixels, it climbs.
func TestRemoteLadderReachesNativeOnACleanLink(t *testing.T) {
	if size, cap := ladderRun(2_000_000, 60*time.Second, false); size == nativeH {
		t.Fatalf("native reached without the size scale (cap %d): the stall this guards is gone", cap)
	}
	size, cap := ladderRun(2_000_000, 60*time.Second, true)
	if size != nativeH || cap != remoteCapMax {
		t.Fatalf("a 2 Mbps screen on a clean link ends at %d with cap %d, want native %d at %d", size, cap, nativeH, remoteCapMax)
	}
}

// A still screen says nothing about the path, whatever the next rung would make
// of it: the cap and the size stay at the start.
func TestRemoteLadderStaysPutOnAnIdleScreen(t *testing.T) {
	size, cap := ladderRun(50_000, 60*time.Second, true)
	if size != sizeRungs[0] || cap != remoteCapStart {
		t.Fatalf("an idle screen ends at %d with cap %d, want %d at %d", size, cap, sizeRungs[0], remoteCapStart)
	}
}
