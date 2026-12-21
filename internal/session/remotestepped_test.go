package session

import (
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// steppedCap is a stepped stream (adb) that records the caps sent to it.
type steppedCap struct{ *capRemote }

func (steppedCap) RemoteRateRange() (lo, start, hi int) { return 750_000, 750_000, 3_000_000 }
func (steppedCap) RemoteEncoderBps() int                { return 0 }

// A stepped stream is sent nothing when the last viewer leaves: a cap sent in
// its linger could launch a new scrcpy session with nobody to watch it.
func TestRemoteDoesNotRewindASteppedStream(t *testing.T) {
	fr := steppedCap{&capRemote{sizedRemote: &sizedRemote{fakeRemote: newFakeRemote()}}}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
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
	// Rate control moves the stream off its start rung while the viewer is there.
	s.remote.rate.cap, s.remote.rate.slowStart = 1_500_000, false
	step(100 * time.Millisecond)
	if caps := fr.sentCaps(); len(caps) == 0 || caps[len(caps)-1] == 750_000 {
		t.Fatalf("caps %v, want a cap above the start rung sent while the viewer is present", caps)
	}
	if s.remote.adapted {
		t.Errorf("adapted set for a stepped stream")
	}

	before := fr.sentCaps()
	sizes := fr.sent()
	s.RemoveViewer(id)
	for i := 0; i < 5; i++ {
		now = now.Add(100 * time.Millisecond)
		s.remoteGateTick(now, 100*time.Millisecond)
	}
	if got := fr.sentCaps(); !slices.Equal(got, before) {
		t.Errorf("caps %v after the last viewer left, want %v unchanged", got, before)
	}
	if got := fr.sent(); !slices.Equal(got, sizes) {
		t.Errorf("sizes %v after the last viewer left, want %v unchanged", got, sizes)
	}
}

// A replacement stream is a new encoder at its default: nothing of the old
// one's adaptation or held-off rungs carries over to it.
func TestRemoteReplacementStreamClearsAdaptation(t *testing.T) {
	first := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, first, target.Options{MaxFPS: 60})
	s.remote.adapted = true
	s.remote.upAt, s.remote.upTo = time.Now(), nativeH
	s.remote.holds = map[int]sizeHold{nativeH: {span: remoteSizeRegretHold, until: time.Now().Add(time.Minute)}}

	// A stepped stream is never rewound, so only the gate's reset on attach can
	// clear the flag.
	second := steppedSized{&sizedRemote{fakeRemote: newFakeRemote()}}
	s.attachRemote(second)
	now := time.Now()
	s.remoteGateTick(now.Add(10*time.Millisecond), 10*time.Millisecond)
	if s.remote.adapted {
		t.Errorf("adapted still set on the replacement stream")
	}
	if len(s.remote.holds) != 0 || !s.remote.upAt.IsZero() {
		t.Errorf("holds %v, upAt %v carried over to the replacement stream", s.remote.holds, s.remote.upAt)
	}
}

// A step up that is cut inside the regret window holds the rung off, longer
// each time up to remoteSizeHoldMax, and a long stable run forgives it.
func TestRemoteJudgeStepUpDoublesAndForgives(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	r := s.remote
	r.sentSize = nativeH
	now := time.Now()
	r.holds, r.upAt, r.upTo = nil, now, nativeH

	// First regret: cut 5 s after the step.
	r.rate.lastDec = now.Add(5 * time.Second)
	r.judgeStepUp(now.Add(6 * time.Second))
	h, ok := r.holds[nativeH]
	if !ok || h.span != remoteSizeRegretHold {
		t.Fatalf("hold %+v after the first cut, want span %v", h, remoteSizeRegretHold)
	}
	// Second: stepped up again, cut again.
	now = now.Add(2 * time.Minute)
	r.upAt, r.upTo = now, nativeH
	r.rate.lastDec = now.Add(5 * time.Second)
	r.judgeStepUp(now.Add(6 * time.Second))
	if h := r.holds[nativeH]; h.span != remoteSizeHoldMax {
		t.Errorf("hold span %v after the second cut, want %v", h.span, remoteSizeHoldMax)
	}
	// Third does not grow past the cap.
	now = now.Add(3 * time.Minute)
	r.upAt, r.upTo = now, nativeH
	r.rate.lastDec = now.Add(5 * time.Second)
	r.judgeStepUp(now.Add(6 * time.Second))
	if h := r.holds[nativeH]; h.span != remoteSizeHoldMax {
		t.Errorf("hold span %v after the third cut, want it capped at %v", h.span, remoteSizeHoldMax)
	}
	// Two stable minutes at the rung forgive it.
	r.upAt, r.upTo = now.Add(time.Minute), nativeH
	r.judgeStepUp(now.Add(time.Minute + remoteSizeStable + time.Second))
	if _, ok := r.holds[nativeH]; ok {
		t.Errorf("hold still set after %v stable at the rung", remoteSizeStable)
	}
}
