package session

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// flapStats is what a constrainedRun saw.
type flapStats struct {
	// nativeUps are the times the encoder stepped up to native, from the start.
	nativeUps []time.Duration
	// cuts are the starts of congestion episodes: a congested tick more than
	// two seconds after the last one.
	cuts []time.Duration
	// stuck counts the times the queue passed remoteSlack and the viewer was
	// written off and resynced.
	stuck int
	// under1080 counts the steps to a size below the ladder's top rung.
	under1080 int
	// congestedFor is how long the queue sat above remoteQueueCongested.
	congestedFor time.Duration
}

// head is the first few times, for a message.
func head(ts []time.Duration) []time.Duration {
	if len(ts) > 5 {
		ts = ts[:5]
	}
	return ts
}

// upsAfter is how many native step-ups fall in [from, from+d).
func (f flapStats) upsAfter(from, d time.Duration) (n int) {
	for _, u := range f.nativeUps {
		if u >= from && u < from+d {
			n++
		}
	}
	return n
}

// constrainedRun drives the remote controller and the session's size ladder
// against a link that carries at most linkBps, with an encoder whose output is
// what the content makes at 1080 scaled by the pixels of the size it runs at,
// up to the cap. The queue is the bits made and not yet carried; past
// remoteSlack the viewer is written off and its queue starts again, as the
// gate does. The inputs are those remoteRateTick feeds the controller, without
// viewers and acks around them.
func constrainedRun(t *testing.T, content1080, linkBps float64, d time.Duration) flapStats {
	t.Helper()
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	r := s.remote
	r.probe.edge.Store(nativeH)
	const dt = 100 * time.Millisecond
	const base = 40.0

	var st flapStats
	var queue float64 // bits
	var bytes uint64
	var lastCongested time.Duration = -time.Hour
	seen := 0
	now := time.Now() // sizeSession ticked the controller at the real time
	start := now
	for el := time.Duration(0); el < d; el += dt {
		now = now.Add(dt)
		cur := r.sentSize
		if cur <= 0 {
			cur = sizeRungs[0]
		}
		px := float64(cur) / float64(sizeRungs[0])
		prod := min(content1080*px*px, float64(r.rate.Cap()))
		bytes += uint64(prod / 8 * dt.Seconds())
		queue += (prod - linkBps) * dt.Seconds()
		delivered := prod
		if queue > 0 {
			delivered = linkBps
		} else {
			queue = 0
		}
		qMs := queue / linkBps * 1000
		if qMs > remoteSlack {
			st.stuck++
			queue, qMs = 0, 0
		}
		if qMs > remoteQueueCongested {
			st.congestedFor += dt
		}
		c, reason := r.rate.Tick(now, []rateViewer{{QueueMs: qMs, OldestMs: base + qMs, BaseMs: base, DeliveredBps: delivered}}, bytes)
		if reason == rateCongested {
			if el-lastCongested > 2*time.Second {
				st.cuts = append(st.cuts, el)
			}
			lastCongested = el
		}
		s.remoteSizeTick(now, r, fr, c)
		sent := fr.sent()
		for ; seen < len(sent); seen++ {
			switch {
			case sent[seen] == nativeH && seen > 0 && sent[seen-1] < nativeH:
				st.nativeUps = append(st.nativeUps, now.Sub(start))
			case sent[seen] < sizeRungs[0]:
				st.under1080++
			}
		}
	}
	return st
}

// A link that cannot carry native must not be driven into it again and again.
// At 1080 a 2 Mbps screen makes about 2 Mbps; at native it makes about 5.9
// times that, so on a 2-8 Mbps link the size's step up queues past remoteSlack
// and is cut. Left alone, the controller read the scaled output as demand,
// raised the cap to 20 Mbps and made the same step every 20-40 seconds. Now a
// step up that is cut or stepped back down within 30 seconds holds that rung
// off for a minute, doubling to two, and the cap does not climb for a rung that
// is held off.
func TestRemoteLadderDoesNotFlapOnAConstrainedLink(t *testing.T) {
	const window = 120 * time.Second
	for _, link := range []float64{2e6, 4e6, 8e6} {
		st := constrainedRun(t, 2e6, link, 10*time.Minute)
		t.Logf("link %.0f Mbps: %d native step-ups %v, %d congestion episodes, stuck %d, steps under 1080: %d, congested %v",
			link/1e6, len(st.nativeUps), head(st.nativeUps), len(st.cuts), st.stuck, st.under1080, st.congestedFor.Round(time.Second))
		if len(st.nativeUps) == 0 {
			continue // never tried native: nothing to flap
		}
		first := st.nativeUps[0]
		// Anything past the first attempt is a repeat: one in the next two minutes
		// at most, about one every two minutes after.
		if n := st.upsAfter(first+time.Second, window); n > 1 {
			t.Errorf("link %.0f Mbps: %d more native step-ups within %v of the first at %v: %v", link/1e6, n, window, first, head(st.nativeUps))
		}
		if n := len(st.nativeUps); n > 1+int((10*time.Minute-first)/(110*time.Second)) {
			t.Errorf("link %.0f Mbps: %d native step-ups in 10 minutes: %v", link/1e6, n, head(st.nativeUps))
		}
		// Congestion cuts do not come every 20 seconds.
		for i := 1; i < len(st.cuts); i++ {
			if gap := st.cuts[i] - st.cuts[i-1]; gap < 30*time.Second && st.cuts[i] > first+window {
				t.Errorf("link %.0f Mbps: congestion cuts %v apart at %v after the ladder settled: %v", link/1e6, gap, st.cuts[i], head(st.cuts))
				break
			}
		}
		// Each failed attempt may write the viewer off a few times before the cap
		// comes down; at most two are written off per attempt.
		if n := len(st.nativeUps); st.stuck > 2*n {
			t.Errorf("link %.0f Mbps: viewer written off %d times in %d native attempts", link/1e6, st.stuck, n)
		}
		// The 900p/1080p baseline is not left again and again: at most one dip
		// to a smaller size per native attempt.
		if n := len(st.nativeUps); st.under1080 > n {
			t.Errorf("link %.0f Mbps: %d steps below 1080 in %d native attempts", link/1e6, st.under1080, n)
		}
	}
}

// The link's recorded ceiling keeps the ladder off a rung the ceiling would
// not pick, and lets it go once the ceiling is forgotten.
func TestRemoteSizeStepUpIsBoundedByTheLinkCeiling(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	now := time.Now()
	s.remoteSizeTick(now, s.remote, fr, remoteCapStart)
	s.remote.rate.ceiling = 4_000_000
	s.remoteSizeTick(now.Add(remoteSizeUpHold), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("sizes %v with a 4 Mbps ceiling, want native held off", got)
	}
	s.remote.rate.ceiling = math.Inf(1)
	s.remoteSizeTick(now.Add(2*remoteSizeUpHold), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080, nativeH}) {
		t.Fatalf("sizes %v after the ceiling was forgotten, want native", got)
	}
}

// A held-off rung stays held through a viewer that has gone quiet (written off
// by the gate): only the last viewer leaving, or a new stream, clears it.
func TestRemoteSizeHoldSurvivesAQuietViewer(t *testing.T) {
	fr := &sizedRemote{fakeRemote: newFakeRemote()}
	s := sizeSession(t, fr, target.Options{MaxFPS: 60})
	id, _ := s.AddViewerWith(ViewerOptions{Acks: true})
	now := time.Now()
	s.remoteSizeTick(now, s.remote, fr, remoteCapStart)
	s.remote.holds = map[int]sizeHold{nativeH: {span: remoteSizeRegretHold, until: now.Add(remoteSizeRegretHold)}}
	for i := 0; i < 10; i++ { // longer than remoteSilence with no ack at all
		now = now.Add(time.Second)
		s.remoteGateTick(now, time.Second)
	}
	if _, ok := s.remote.holds[nativeH]; !ok {
		t.Fatalf("hold cleared while the viewer was only quiet")
	}
	s.remoteSizeTick(now.Add(remoteSizeUpHold), s.remote, fr, remoteCapMax)
	if got := fr.sent(); !slices.Equal(got, []int{1080}) {
		t.Fatalf("sizes %v inside the hold, want native held off", got)
	}
	s.RemoveViewer(id)
	now = now.Add(time.Second)
	s.remoteGateTick(now, time.Second)
	if len(s.remote.holds) != 0 {
		t.Errorf("holds %v after the last viewer left, want none", s.remote.holds)
	}
}
