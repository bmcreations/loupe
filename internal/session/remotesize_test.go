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

// A stream opened at a configured size is capped by it, whatever the link.
func TestRemoteSizeTickHonoursConfiguredSize(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60, MaxSize: 1080})
	s.remoteSizeTick(time.Now(), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("sizes %v at the ceiling with MaxSize 1080, want [1080]", got)
	}
}

// The native edge is the largest the main track has been: it steps down on a
// slow link, and the remote ladder must still reach native when it recovers.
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

// A size below 1080 was asked for on purpose, and bounds the remote too.
func TestRemoteSizeTickKeepsASmallerConfiguredSize(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60, MaxSize: 720})
	s.target = sizerTarget{w: nativeW, h: nativeH}
	now := time.Now()
	s.remoteSizeTick(now, s.remote, fr, remoteCapStart)
	waitFor(t, "the native size probe", func() bool { return s.remote.probe.edge.Load() == nativeH })
	s.remoteSizeTick(now.Add(remoteSizeUpHold), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{720}) {
		t.Fatalf("sizes %v with MaxSize 720, want [720]", got)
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
