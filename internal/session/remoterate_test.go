package session

import (
	"math"
	"testing"
	"time"
)

// feed runs the controller at 100 ms ticks for d, with the encoder producing
// prodBps and v as the worst viewer, and returns the cap after each tick.
type rateRun struct {
	r     *remoteRate
	now   time.Time
	bytes uint64
}

func newRateRun() *rateRun {
	return &rateRun{r: newRemoteRate(), now: time.Unix(1000, 0)}
}

func (x *rateRun) run(d time.Duration, v rateViewer, prodBps float64) (caps []int, reasons []string) {
	for end := x.now.Add(d); x.now.Before(end); {
		x.now = x.now.Add(100 * time.Millisecond)
		x.bytes += uint64(prodBps / 8 / 10)
		c, why := x.r.Tick(x.now, []rateViewer{v}, x.bytes)
		caps = append(caps, c)
		reasons = append(reasons, why)
	}
	return
}

func maxInt(xs []int) int {
	m := xs[0]
	for _, x := range xs {
		if x > m {
			m = x
		}
	}
	return m
}

func minInt(xs []int) int {
	m := xs[0]
	for _, x := range xs {
		if x < m {
			m = x
		}
	}
	return m
}

// The 11:59 cellular trace: cap 4 Mbps, the phone receiving 2-2.8 Mbps, the
// queue growing from 375 ms to 2 s. The cap must fall below 2.5 Mbps within 2 s
// of congestion and never below the floor.
func TestRemoteRateFollowsCellularCollapse(t *testing.T) {
	x := newRateRun()
	good := rateViewer{QueueMs: 5, OldestMs: 100, BaseMs: 120, DeliveredBps: 3_500_000}
	x.run(2*time.Second, good, 3_800_000)
	if got := x.r.Cap(); got < remoteCapStart {
		t.Fatalf("clean link lowered the cap to %d", got)
	}
	// Slow start has pushed the cap up; pin it to the traced 4 Mbps.
	x.r.cap = 4_000_000

	bad := []rateViewer{
		{QueueMs: 375, OldestMs: 500, BaseMs: 120, DeliveredBps: 2_800_000},
		{QueueMs: 900, OldestMs: 1000, BaseMs: 120, DeliveredBps: 2_400_000},
		{QueueMs: 1500, OldestMs: 1400, BaseMs: 120, DeliveredBps: 2_000_000},
		{QueueMs: 2000, OldestMs: 1500, BaseMs: 120, DeliveredBps: 2_000_000},
	}
	var caps []int
	reasons := map[string]bool{}
	for _, v := range bad {
		c, why := x.run(500*time.Millisecond, v, 2_500_000)
		caps = append(caps, c...)
		for _, w := range why {
			reasons[w] = true
		}
	}
	// caps covers 2 s of congestion; the cap is under 2.5 Mbps by the end.
	if last := caps[len(caps)-1]; last >= 2_500_000 {
		t.Errorf("cap after 2 s of congestion = %d, want < 2.5 Mbps", last)
	}
	if m := minInt(caps); m < remoteCapMin {
		t.Errorf("cap fell to %d, below the floor", m)
	}
	if !reasons[rateCongested] {
		t.Errorf("no congested decision: %v", reasons)
	}
}

// The first cut after the evidence's first congested sample already lands
// near delivery.
func TestRemoteRateCutsTowardDelivery(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 4_000_000, false
	caps, why := x.run(300*time.Millisecond, rateViewer{QueueMs: 375, OldestMs: 500, BaseMs: 120, DeliveredBps: 2_400_000}, 3_000_000)
	if caps[0] != 2_040_000 || why[0] != rateCongested {
		t.Errorf("first cut = %d %s, want 2040000 congested", caps[0], why[0])
	}
}

// Congestion while the stream uses a small part of the cap still cuts 15%,
// as voxl does, but the low delivered rate does not set the ceiling: one big
// frame on a quiet screen must not pin the cap at a few kbps.
func TestRemoteRateCutsAnUnusedCapWithoutCeiling(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 4_000_000, false
	caps, why := x.run(300*time.Millisecond, rateViewer{QueueMs: 200, OldestMs: 400, BaseMs: 50, DeliveredBps: 100_000}, 100_000)
	if caps[0] != 3_400_000 || why[0] != rateCongested {
		t.Errorf("first cut = %d %s, want 3400000 congested", caps[0], why[0])
	}
	if !math.IsInf(x.r.ceiling, 1) {
		t.Errorf("ceiling = %v, want unset", x.r.ceiling)
	}
}

// The 14:11 app run: slow start took the cap to 8 Mbps and one cut left it at
// 6.8 Mbps while the phone received about 2 Mbps and 680 ms queued. Each
// congested reading must cut, reaching under 3 Mbps within 3 s, and slow
// start must not raise a cap the link does not carry half of.
func TestRemoteRateCellularAppOvershootComesDown(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 6_800_000, false
	run := []rateViewer{
		{QueueMs: 110, OldestMs: 405, BaseMs: 61, DeliveredBps: 1_518_000},
		{QueueMs: 680, OldestMs: 879, BaseMs: 61, DeliveredBps: 718_000},
		{QueueMs: 680, OldestMs: 342, BaseMs: 61, DeliveredBps: 718_000},
	}
	for _, v := range run {
		x.run(time.Second, v, 2_000_000)
	}
	if got := x.r.Cap(); got >= 3_000_000 {
		t.Errorf("cap = %d after 3 s congested, want under 3000000", got)
	}

	y := newRateRun()
	y.r.cap = 4_000_000
	caps, _ := y.run(time.Second, rateViewer{QueueMs: 20, OldestMs: 60, BaseMs: 56, DeliveredBps: 1_500_000}, 4_000_000)
	if m := maxInt(caps); m > 4_000_000 {
		t.Errorf("slow start raised the cap to %d with 1.5 of 4 Mbps delivered", m)
	}
}

// The 12:09 cellular run, handset-ios on the remote track decoding 38-63 fps:
// per-second queue and oldest readings from jitter alone. None of them is
// congestion, so the cap must not fall.
func TestRemoteRateCellularJitterIsNotCongestion(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 2_500_000, false
	jitter := []rateViewer{
		{QueueMs: 15.2, OldestMs: 90.1, BaseMs: 70.7, DeliveredBps: 1_695_000},
		{QueueMs: 17, OldestMs: 92.5, BaseMs: 70.7, DeliveredBps: 1_314_000},
		{QueueMs: 31, OldestMs: 75.8, BaseMs: 70.7, DeliveredBps: 1_524_000},
		{QueueMs: 65.9, OldestMs: 0, BaseMs: 70.7, DeliveredBps: 894_000},
		{QueueMs: 72, OldestMs: 106.7, BaseMs: 70.7, DeliveredBps: 1_419_000},
		{QueueMs: 58.4, OldestMs: 60.2, BaseMs: 60.1, DeliveredBps: 1_598_000},
	}
	for _, v := range jitter {
		caps, why := x.run(time.Second, v, 1_500_000)
		for i, w := range why {
			if w == rateCongested {
				t.Fatalf("%+v read as congestion, cap %d", v, caps[i])
			}
		}
	}
	if got := x.r.Cap(); got < 2_500_000 {
		t.Errorf("cap fell to %d on jitter", got)
	}
}

// The 12:25 cellular run: the phone receiving about 1 Mbps with frames
// queued 150-430 ms while pushing the cap. The cap must fall to the floor.
func TestRemoteRateFallsBelowAThinLink(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 1_500_000, false
	thin := []rateViewer{
		{QueueMs: 181.9, OldestMs: 259.3, BaseMs: 71.8, DeliveredBps: 897_000},
		{QueueMs: 165.7, OldestMs: 104.4, BaseMs: 71.8, DeliveredBps: 1_304_000},
		{QueueMs: 217, OldestMs: 314.4, BaseMs: 71.8, DeliveredBps: 1_257_000},
		{QueueMs: 349.3, OldestMs: 0, BaseMs: 71.8, DeliveredBps: 1_084_000},
	}
	for _, v := range thin {
		x.run(time.Second, v, float64(x.r.Cap()))
	}
	if got := x.r.Cap(); got != remoteCapMin {
		t.Errorf("cap = %d after 4 s queued on a ~1 Mbps link, want the floor %d", got, remoteCapMin)
	}
	if got := x.r.Cap(); got < remoteCapMin {
		t.Errorf("cap %d below the floor", got)
	}
}

// A still screen produces next to nothing, so the cap stays where it is.
func TestRemoteRateIdleScreenDoesNotRaise(t *testing.T) {
	x := newRateRun()
	clean := rateViewer{QueueMs: 2, OldestMs: 30, BaseMs: 40, DeliveredBps: 50_000}
	caps, why := x.run(20*time.Second, clean, 50_000)
	if m := minInt(caps); m != remoteCapStart || caps[len(caps)-1] != remoteCapStart {
		t.Errorf("idle screen moved the cap: %d..%d", m, caps[len(caps)-1])
	}
	if why[len(why)-1] != rateIdle {
		t.Errorf("reason = %s, want idle", why[len(why)-1])
	}
}

// A busy, clean link ramps to the ceiling; after a cut it recovers to 90% of
// the ceiling, then creeps.
func TestRemoteRateCleanLinkRampsUp(t *testing.T) {
	x := newRateRun()
	clean := rateViewer{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: 6_000_000}
	// Content fills whatever the cap is, and a clean link carries it: the
	// controller raises only while delivery is at least half the cap.
	for i := 0; i < 100; i++ {
		v := clean
		v.DeliveredBps = float64(x.r.Cap())
		x.run(100*time.Millisecond, v, float64(x.r.Cap()))
	}
	if got := x.r.Cap(); got != remoteCapMax {
		t.Fatalf("clean busy link: cap %d, want %d", got, remoteCapMax)
	}

	// Congestion while delivering 12 Mbps, over half the cap, sets that as
	// the ceiling and cuts to 85% of it.
	x.run(300*time.Millisecond, rateViewer{QueueMs: 100, OldestMs: 300, BaseMs: 40, DeliveredBps: 12_000_000}, 20_000_000)
	cut := x.r.Cap()
	if cut >= remoteCapMax {
		t.Fatalf("no cut: %d", cut)
	}
	sawRecover := false
	for i := 0; i < 100; i++ {
		_, why := x.run(100*time.Millisecond, clean, float64(x.r.Cap()))
		sawRecover = sawRecover || why[0] == rateRecover
	}
	if !sawRecover || x.r.Cap() <= cut {
		t.Errorf("cap did not recover: %d -> %d", cut, x.r.Cap())
	}
	if x.r.Cap() < int(12_000_000*0.9) {
		t.Errorf("cap %d below 90%% of the ceiling", x.r.Cap())
	}
}

// With no viewer reading acks the controller changes nothing.
func TestRemoteRateNoViewersIdle(t *testing.T) {
	r := newRemoteRate()
	if c, why := r.Tick(time.Unix(1, 0), nil, 0); c != remoteCapStart || why != rateIdle {
		t.Errorf("got %d %s", c, why)
	}
}

// The worst viewer is the congested one with the least delivery.
func TestWorstRateViewer(t *testing.T) {
	ok := rateViewer{QueueMs: 5, OldestMs: 50, BaseMs: 40, DeliveredBps: 9e6}
	slow := rateViewer{QueueMs: 400, OldestMs: 600, BaseMs: 40, DeliveredBps: 2e6}
	slower := rateViewer{QueueMs: 100, OldestMs: 300, BaseMs: 40, DeliveredBps: 1e6}
	if got := worstRateViewer([]rateViewer{ok, slow, slower}); got != slower {
		t.Errorf("got %+v", got)
	}
}

// The session sends 0x84 only when the cap changes, and only 0x84 to the
// remote encoder.
func TestSessionSendsCapOnChangeOnly(t *testing.T) {
	s, fr := remoteSession(t)
	id, _ := s.AddViewerWith(ViewerOptions{Acks: true})
	waitOps(t, fr, "key")
	s.mu.RLock()
	v := s.viewers[id]
	s.mu.RUnlock()
	now := time.Now()
	step := func() { now = now.Add(100 * time.Millisecond); s.remoteGateTick(now, 100*time.Millisecond) }

	caps := func() (n int) {
		for _, op := range fr.opsNow() {
			if op == "cap" {
				n++
			}
		}
		return
	}
	// The encoder starts at DefaultRemoteCapBps; the first tick moves it to
	// the controller's start, once.
	v.flow.Sent(1, 1000, now)
	v.flow.Ack(1, now.Add(10*time.Millisecond))
	step()
	if n := caps(); n != 1 {
		t.Fatalf("start cap ops = %d, want 1: %v", n, fr.opsNow())
	}
	// Steady and quiet: no further cap op.
	for i := 1; i < 5; i++ {
		v.flow.Sent(uint64(i+1), 1000, now)
		v.flow.Ack(uint64(i+1), now.Add(10*time.Millisecond))
		step()
	}
	if n := caps(); n != 1 {
		t.Fatalf("cap sent on a quiet link: %v", fr.opsNow())
	}
	// A 500 ms ack with a 10 ms base on a stream filling the cap: congested,
	// the cap is cut once.
	s.remote.bytes.Add(1_000_000)
	v.flow.Sent(100, 1000, now)
	v.flow.Ack(100, now.Add(500*time.Millisecond))
	for i := 0; i < 3; i++ {
		step()
	}
	if n := caps(); n != 2 {
		t.Fatalf("cap ops = %d, want 2 (start, cut): %v", n, fr.opsNow())
	}
	if got := s.remote.capBps.Load(); got >= remoteCapStart {
		t.Errorf("capBps = %d", got)
	}
}

// An adb remote track runs from 300 kbps to 3 Mbps (adbRemoteRate* in
// internal/target). On the ~1 Mbps link of the 12:25 run its cap falls under
// the link, rather than stopping at the default 2 Mbps floor.
func TestRemoteRateInARangeFallsUnderTheLink(t *testing.T) {
	x := &rateRun{r: newRemoteRateIn(300_000, 300_000, 3_000_000), now: time.Unix(1000, 0)}
	x.r.cap, x.r.slowStart = 1_500_000, false
	thin := []rateViewer{
		{QueueMs: 181.9, OldestMs: 259.3, BaseMs: 71.8, DeliveredBps: 897_000},
		{QueueMs: 165.7, OldestMs: 104.4, BaseMs: 71.8, DeliveredBps: 1_304_000},
		{QueueMs: 217, OldestMs: 314.4, BaseMs: 71.8, DeliveredBps: 1_257_000},
		{QueueMs: 349.3, OldestMs: 0, BaseMs: 71.8, DeliveredBps: 1_084_000},
	}
	for _, v := range thin {
		x.run(time.Second, v, float64(x.r.Cap()))
	}
	if got := x.r.Cap(); got < 300_000 || got >= 900_000 {
		t.Errorf("cap = %d after 4 s queued on a ~1 Mbps link, want 300000..900000", got)
	}
}

// The adb rungs are picked from 0.6, 1.2 and 2.4 Mbps of cap, and rate control
// raises only while the encoder fills half the cap. On a clean link each
// rung's measured rate (0.42, 0.9 and 1.5 Mbps) must take the cap past the
// next rung's, or the track never leaves a rung. The cap stays inside the
// range throughout.
func TestRemoteRateInARangeClimbsOffEachRung(t *testing.T) {
	x := &rateRun{r: newRemoteRateIn(300_000, 300_000, 3_000_000), now: time.Unix(1000, 0)}
	if got := x.r.Cap(); got != 300_000 {
		t.Fatalf("starts at %d, want 300000", got)
	}
	var caps []int
	for _, rung := range []struct{ prod, past int }{{420_000, 600_000}, {900_000, 1_200_000}, {1_500_000, 2_400_000}} {
		clean := rateViewer{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: float64(rung.prod)}
		c, _ := x.run(20*time.Second, clean, float64(rung.prod))
		caps = append(caps, c...)
		if got := x.r.Cap(); got < rung.past {
			t.Errorf("encoder at %d bps on a clean link: cap %d, want past %d", rung.prod, got, rung.past)
		}
	}
	if lo, hi := minInt(caps), maxInt(caps); lo < 300_000 || hi > 3_000_000 {
		t.Errorf("cap ran %d..%d, outside 300000..3000000", lo, hi)
	}
}

// SetRange restarts the controller only when the range changes.
func TestRemoteRateSetRange(t *testing.T) {
	r := newRemoteRate()
	r.cap = 5_000_000
	r.SetRange(remoteCapMin, remoteCapStart, remoteCapMax)
	if r.Cap() != 5_000_000 {
		t.Fatalf("the same range reset the cap to %d", r.Cap())
	}
	r.SetRange(750_000, 1_000_000, 3_000_000)
	if r.Cap() != 1_000_000 {
		t.Fatalf("cap %d after a new range, want its start", r.Cap())
	}
	r.Reset()
	if r.Cap() != 1_000_000 {
		t.Fatalf("Reset lost the range: cap %d", r.Cap())
	}
	r.setCap(100_000)
	if r.Cap() != 750_000 {
		t.Fatalf("cap %d under the floor", r.Cap())
	}
	r.setCap(9_000_000)
	if r.Cap() != 3_000_000 {
		t.Fatalf("cap %d over the ceiling", r.Cap())
	}
}

// The size scale applies while the encoder is below half the cap. While it is
// pressing the cap, the link carrying under half of it is the 14:11 overshoot
// and still blocks a raise, however large the next rung is.
func TestRemoteRateSizeScaleDoesNotRaiseOnAnUnderdeliveringLink(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 4_000_000, false
	x.r.SetUpScale(5.9)
	stuck := rateViewer{QueueMs: 20, OldestMs: 60, BaseMs: 56, DeliveredBps: 1_500_000}
	caps, _ := x.run(5*time.Second, stuck, 3_500_000)
	if m := maxInt(caps); m > 4_000_000 {
		t.Errorf("raised to %d with 1.5 of 4 Mbps delivered while the encoder pressed the cap", m)
	}
	// The same link below the cap is a screen with room to grow: it raises.
	y := newRateRun()
	y.r.SetUpScale(5.9)
	caps, _ = y.run(2*time.Second, rateViewer{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: 1_500_000}, 1_500_000)
	if m := maxInt(caps); m <= remoteCapStart {
		t.Errorf("cap stayed at %d with 1.5 Mbps made and a rung of 5.9x pixels ahead", m)
	}
}

// A rung's pixel scale raises the cap for a screen with room to grow only
// when the link carries what the encoder already makes. A link delivering 1.0
// of the 2.5 Mbps made, at a 6 Mbps cap with a rung of 5.9x pixels ahead, is
// the 2 Mbps link the scale must not drive to 20 Mbps.
func TestRemoteRateSizeScaleNeedsDeliveryToCoverProduction(t *testing.T) {
	x := newRateRun()
	x.r.cap, x.r.slowStart = 6_000_000, false
	x.r.SetUpScale(5.9)
	short := rateViewer{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: 1_000_000}
	caps, _ := x.run(10*time.Second, short, 2_500_000)
	if m := maxInt(caps); m > 6_000_000 {
		t.Errorf("raised to %d with 1.0 of the 2.5 Mbps made delivered", m)
	}
	// The same screen with the link carrying all of it does raise.
	y := newRateRun()
	y.r.cap, y.r.slowStart = 6_000_000, false
	y.r.SetUpScale(5.9)
	caps, _ = y.run(10*time.Second, rateViewer{QueueMs: 2, OldestMs: 40, BaseMs: 40, DeliveredBps: 2_500_000}, 2_500_000)
	if m := maxInt(caps); m <= 6_000_000 {
		t.Errorf("cap stayed at %d with all 2.5 Mbps delivered and a rung of 5.9x pixels ahead", m)
	}
}
