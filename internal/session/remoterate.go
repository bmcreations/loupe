package session

import (
	"math"
	"time"
)

// remoteRate is the delay-based data-rate cap for the remote encoder. It is a
// pure state machine: the session feeds it one reading per gate tick and sends
// 0x84 when the cap it returns changes.
//
// The rules and constants are ported from voxl (github.com/tembo/voxl, MIT,
// src/video.rs RateCtl). Back off toward the measured delivery rate when acks
// show queueing; probe upward slowly when the path is clear.
//
// Differences from voxl: the start is remoteCapStart, not 8 Mbps; the
// congestion thresholds are wider for cellular jitter (see below); the bounds
// are 2 and 20 Mbps; "the content uses the cap" is the remote encoder's own
// output rate rather than the best delivered rate, because the gate holds the
// encoder while the link is full and a held encoder would otherwise read as an
// idle screen forever.
type remoteRate struct {
	// lo, start and hi are the floor, the start and the ceiling: by default
	// remoteCapMin, remoteCapStart and remoteCapMax, or what a
	// target.SteppedRemoteStream asks for.
	lo, start, hi int

	cap int

	lastEval, lastDec, lastInc time.Time
	// slowStart ramps x1.5 until the first congestion.
	slowStart bool
	// ceiling is the delivery rate seen at the last congestion: the path's
	// likely capacity. +Inf means unknown, as in voxl, so a forgotten ceiling
	// lets the cap recover quickly rather than crawl.
	ceiling   float64
	ceilingAt time.Time

	// upScale is how many times more pixels the next rung up of the size
	// ladder has than the one the encoder runs at (sizeUpScale), 1 when there
	// is none. See SetUpScale.
	upScale float64

	// produced rate, measured over windows of at least remoteRateWindow.
	prodBytes uint64
	prodAt    time.Time
	prodBps   float64
	haveProd  bool
}

const (
	// remoteCapMin is the floor. At 12:25 on cellular the phone received
	// 0.5-1.7 Mbps of a 1.5 Mbps floor: the cap could not go under the link,
	// frames queued 150-430 ms and the gate held half of every second.
	// Holding the gate does not shrink the stream, since the encoder spends
	// the same budget on fewer, larger frames; only the cap does. voxl on the
	// same link delivered 0.3-0.8 Mbps.
	// The 13:10 run, with the encoder at constant quality, showed a 500 kbps
	// ceiling smearing the picture while voxl carried 1-2.6 Mbps on the same
	// link (12:37); the limit also undershoots, holding 500 kbps to about
	// 170 kbps offline.
	// At 1 Mbps (13:58) the browser smeared while scrolling and the cap sat
	// there marked congested; voxl's default floor (min-kbps) is 2 Mbps and it
	// carried 1-2.6 Mbps on the same link.
	remoteCapMin = 2_000_000
	// remoteCapMax was 8 Mbps, which held a phone at 1080 but is 0.04 bits a
	// pixel at an iPhone 17's native 1206x2622 and 60 fps, too few to keep
	// text sharp in motion. At 20 Mbps the remote size ladder (remoteSizeTick)
	// reaches native on a LAN or a fast Tailscale path. The delay-based
	// controller still cuts to the delivery rate when acks show queueing, so a
	// link below it never sees the ceiling.
	remoteCapMax = 20_000_000
	// remoteCapStart is where a new remote viewer starts. The 12:09 cellular
	// run carried 1.3-1.7 Mbps; starting at 4 Mbps queued 270 ms of frames on
	// every join before the first cut. Slow start reaches the 8 Mbps this was
	// sized for in about a second, and the 20 Mbps ceiling in about 1.5.
	remoteCapStart = 2_500_000

	remoteRateEval      = 100 * time.Millisecond
	remoteRateCutEvery  = 300 * time.Millisecond
	remoteRateSlowEvery = 250 * time.Millisecond
	remoteRateStepEvery = 200 * time.Millisecond
	remoteRateProbe     = time.Second
	remoteRateForget    = 15 * time.Second
	remoteRateWindow    = 500 * time.Millisecond

	// A queue above remoteQueueCongested is congestion; above
	// remoteQueueClear the path is not clear enough to raise the cap. The
	// base is a windowed minimum, so on cellular the queue reads 15-110 ms
	// from jitter alone (12:09 run, 38-63 fps decoded). voxl's 30 ms pinned
	// the cap to the floor for the whole run; real congestion there read
	// 500-2000 ms.
	remoteQueueCongested = 100.0
	remoteQueueClear     = 50.0
	// remoteOldestSlack is how far past the base rtt the oldest unacked frame
	// may be before it counts as congestion. Jitter put it 30-200 ms over a
	// 60-70 ms base in the 12:09 run; congestion put it 300-600 ms over.
	remoteOldestSlack = 150.0
	// remoteDefaultRttMs stands in for an unmeasured base.
	remoteDefaultRttMs = 40.0
)

// Reasons for a rate decision, as traced.
const (
	rateSlowStart = "slowstart"
	rateCongested = "congested"
	rateRecover   = "recover"
	rateProbe     = "probe"
	rateIdle      = "idle"
	rateHold      = "hold"
)

// rateViewer is what the controller reads about one remote viewer.
type rateViewer struct {
	QueueMs, OldestMs, BaseMs, DeliveredBps float64
}

func (v rateViewer) congested() bool {
	rtt := v.BaseMs
	if rtt <= 0 {
		rtt = remoteDefaultRttMs
	}
	return v.QueueMs > remoteQueueCongested || v.OldestMs > rtt+remoteOldestSlack
}

// worstRateViewer picks the viewer the cap follows: a congested one with the
// lowest delivery rate, else the one with the longest queue.
func worstRateViewer(vs []rateViewer) rateViewer {
	var w rateViewer
	for i, v := range vs {
		if i == 0 {
			w = v
			continue
		}
		wc, vc := w.congested(), v.congested()
		switch {
		case vc && !wc:
			w = v
		case vc && wc:
			if v.DeliveredBps > 0 && (w.DeliveredBps <= 0 || v.DeliveredBps < w.DeliveredBps) {
				w = v
			}
		case !vc && !wc && v.QueueMs > w.QueueMs:
			w = v
		}
	}
	return w
}

func newRemoteRate() *remoteRate {
	return newRemoteRateIn(remoteCapMin, remoteCapStart, remoteCapMax)
}

// newRemoteRateIn is a controller that runs from lo to hi and starts at start.
func newRemoteRateIn(lo, start, hi int) *remoteRate {
	r := &remoteRate{lo: lo, start: start, hi: hi}
	r.Reset()
	return r
}

// SetRange moves the controller to another range, and restarts it only if
// that changed anything.
func (r *remoteRate) SetRange(lo, start, hi int) {
	if lo == r.lo && start == r.start && hi == r.hi {
		return
	}
	r.lo, r.start, r.hi = lo, start, hi
	r.Reset()
}

// Reset returns to the start state, for a session with no remote viewers.
func (r *remoteRate) Reset() {
	*r = remoteRate{lo: r.lo, start: r.start, hi: r.hi, cap: r.start, slowStart: true, ceiling: math.Inf(1)}
}

// SetUpScale tells the controller how many times more pixels the encoder's
// next size rung has than the size it runs at now.
//
// "The content uses the cap" is judged at the encoder's current size, and a
// small size cannot fill a large cap: at 497x1080 a phone needs 6-9 Mbps of
// output to use the 12-19 Mbps caps that the ladder's step up to 2622 needs,
// which normal UI never makes, so the cap would stall at about 2.5 Mbps and
// the stream would never leave 1080. While the encoder is below the cap's
// half, it therefore judges its demand at what the next rung would make of the
// same content (x scale).
//
// Only the demand is scaled. The link's delivery is not: it has carried what
// the encoder makes now, which says nothing about the larger rung's output,
// and crediting it x scale let any link carrying 1.7 Mbps raise the cap to
// 20 Mbps. It must still keep up with what is made, or an under-delivering
// link (the 14:11 overshoot) could raise. Whether the larger rung fits the
// link is for the size ladder to find out, with a hold after a step up that
// is cut (remoteTrack.judgeStepUp) and the ceiling this records.
func (r *remoteRate) SetUpScale(scale float64) { r.upScale = max(scale, 1) }

// raisable reports whether content and link support raising a cap of cap bps:
// the encoder fills at least half of it and the link carries at least half.
// Below that, the demand at the next rung's size stands in for the encoder's,
// and the link need only keep up with what the encoder makes. idle is true
// when even the next size rung's output would not fill half the cap.
func (r *remoteRate) raisable(delivered, cap float64) (ok, idle bool) {
	need := cap * 0.5
	if r.prodBps >= need {
		return delivered >= need, false
	}
	idle = r.prodBps*max(r.upScale, 1) < need
	return !idle && delivered >= r.prodBps*0.9, idle
}

// Cap is the current cap in bits per second.
func (r *remoteRate) Cap() int { return r.cap }

// produced folds the encoder's cumulative output bytes into a smoothed rate.
func (r *remoteRate) produced(now time.Time, total uint64) {
	if r.prodAt.IsZero() {
		r.prodAt, r.prodBytes = now, total
		return
	}
	if dt := now.Sub(r.prodAt); dt >= remoteRateWindow {
		rate := float64(total-r.prodBytes) * 8 / dt.Seconds()
		if r.haveProd {
			rate = 0.6*r.prodBps + 0.4*rate
		}
		r.prodBps, r.haveProd = rate, true
		r.prodAt, r.prodBytes = now, total
	}
}

// Tick takes one reading and returns the cap and why. vs is every non-silent
// acking remote viewer; none means there is nothing to adapt to. producedTotal
// is the remote encoder's cumulative output in bytes.
func (r *remoteRate) Tick(now time.Time, vs []rateViewer, producedTotal uint64) (int, string) {
	r.produced(now, producedTotal)
	if len(vs) == 0 {
		return r.cap, rateIdle
	}
	if !r.lastEval.IsZero() && now.Sub(r.lastEval) < remoteRateEval {
		return r.cap, rateHold
	}
	r.lastEval = now

	w := worstRateViewer(vs)
	congested := w.congested()
	clear := w.QueueMs <= remoteQueueClear
	cap := float64(r.cap)
	canRaise, idle := r.raisable(w.DeliveredBps, cap)

	since := func(t time.Time) time.Duration {
		if t.IsZero() {
			return time.Hour
		}
		return now.Sub(t)
	}

	// Paths change: forget a capacity that has not been confirmed lately. Also
	// while the cap is not being raised, since the size ladder reads it too
	// (remoteTrack.stepUpBlocked).
	if since(r.ceilingAt) >= remoteRateForget {
		r.ceiling = math.Inf(1)
	}

	// Congestion always cuts, as voxl's RateCtl does; the delivered rate
	// sets the ceiling only when the link was being pushed. Holding instead
	// when the encoder was not filling the cap (8f3b7b27) left the 14:11 app
	// run at 6.8 Mbps after slow start, on a link carrying about 2 Mbps,
	// with 680 ms queued. The 2 Mbps floor keeps the cut from pinning a
	// thin picture.
	switch {
	case congested && since(r.lastDec) >= remoteRateCutEvery:
		t := cap * 0.85
		// Delivery says something about capacity only when the link was
		// being pushed, by a cap it half filled or by an encoder making
		// more than arrived: congestion from one big frame on an idle
		// screen would otherwise pin the ceiling at a few kbps. The
		// second is a step up to a size the link cannot carry, which
		// leaves delivery under half of the cap.
		if w.DeliveredBps > 0 && (w.DeliveredBps >= cap*0.5 || r.prodBps > w.DeliveredBps*1.2) {
			r.ceiling, r.ceilingAt = w.DeliveredBps, now
			if d := w.DeliveredBps * 0.85; d < t {
				t = d
			}
		}
		r.setCap(t)
		r.lastDec = now
		r.slowStart = false
		return r.cap, rateCongested
	case congested:
		return r.cap, rateHold
	case !clear || !r.haveProd || !canRaise:
		// Raise only while the content uses the cap and the link carries at
		// least half of it, as voxl does: an idle screen says nothing about
		// the path, and raising on what the encoder made rather than what
		// arrived took the 14:11 app run to 8 Mbps on a ~2 Mbps link.
		if r.haveProd && idle {
			return r.cap, rateIdle
		}
		return r.cap, rateHold
	case r.slowStart:
		if since(r.lastInc) >= remoteRateSlowEvery {
			r.setCap(cap * 1.5)
			r.lastInc = now
			return r.cap, rateSlowStart
		}
	case since(r.lastDec) >= time.Second:
		// Recover quickly to just under the known capacity, then probe past
		// it gently so a busy link is not driven into the queue every
		// couple of seconds.
		switch {
		case cap < r.ceiling*0.9 && since(r.lastInc) >= remoteRateStepEvery:
			t := cap*1.06 + 100_000
			if m := r.ceiling * 0.9; t > m {
				t = m
			}
			r.setCap(t)
			r.lastInc = now
			return r.cap, rateRecover
		case cap >= r.ceiling*0.9 && since(r.lastInc) >= remoteRateProbe:
			r.setCap(cap * 1.02)
			r.lastInc = now
			return r.cap, rateProbe
		}
	}
	return r.cap, rateHold
}

func (r *remoteRate) setCap(bps float64) {
	if bps < float64(r.lo) {
		bps = float64(r.lo)
	}
	if bps > float64(r.hi) {
		bps = float64(r.hi)
	}
	r.cap = int(bps)
}
