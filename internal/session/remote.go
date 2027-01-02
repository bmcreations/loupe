package session

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/target"
)

// The remote track is a second H.264 encode for viewers that are not on this
// machine and that ack their frames. simcap's encoder is gated: it encodes a
// capture only while every such viewer's link has room, so each frame it makes
// is delivered and none is dropped, which means no keyframe is needed to
// recover from a drop. See docs/superpowers/plans/2026-11-09-remote-encoder.md.
//
// An adb stream's remote encoder is a second scrcpy session, which cannot be
// held. Since a stuck viewer is written off before the gate is decided, the
// gate it sees is open exactly while a viewer is on the track, and it starts
// and stops the session on that. Its frames can be dropped, and the fan-out
// and viewer queues recover from a drop with a keyframe ask, as on the main
// track. See internal/target/device_remote.go.

const (
	// remoteGateTick is how often the gate is re-read.
	remoteGateTick = 10 * time.Millisecond
	// remoteSilence is how long a viewer may go without acking before the gate
	// stops waiting for it: a hidden tab stops acking and holding the gate
	// for it would freeze every other remote viewer.
	remoteSilence = 4 * time.Second
	// remoteSlack is how far past the path's base round trip the oldest
	// unacked frame may be before the viewer counts as stuck. It is a
	// backstop, not pacing: the cap paces the stream. At 120 ms on cellular
	// (13:58, base 57-70 ms, rtt 113-155 ms) the gate held 200-790 ms of every
	// second while scrolling; voxl has no delay gate at all.
	remoteSlack = 1000 // ms
	// remoteMaxBacklog is the most frames in flight, unacked, before the
	// viewer counts as stuck: one second at 60 fps. At 8 it sat at the normal
	// operating point (60 fps x 120 ms rtt is about 7 frames in flight).
	remoteMaxBacklog = 60
	// DefaultRemoteCapBps is the remote encoder's data-rate cap until rate
	// control sets one.
	DefaultRemoteCapBps = 4_000_000
	// remoteKeyInterval bounds how often the fan-out asks for a remote
	// keyframe on its own account (a full viewer queue).
	remoteKeyInterval = 500 * time.Millisecond
	// remoteSizeUpHold and remoteSizeDownHold are the least time between two
	// size changes of the remote encoder. Every change rebuilds the encoder
	// and sends each viewer a keyframe at the new size. A step up waits
	// longer than a step down: the cap has just recovered, and one that only
	// just fit would cost a second rebuild when the next cut arrived.
	remoteSizeUpHold   = 5 * time.Second
	remoteSizeDownHold = time.Second
	// A step up that a congestion cut, or a step back down, follows within
	// remoteSizeRegret was one the link could not carry. Its rung is held off
	// for remoteSizeRegretHold, and for twice as long after each repeat up to
	// remoteSizeHoldMax, so a link that cannot carry native is driven into it
	// about once in two minutes, not every 20 seconds. Staying at the rung for
	// remoteSizeStable forgives the earlier mistakes. These are the remote
	// counterpart of android's remoteRaiseRegret.
	remoteSizeRegret     = 30 * time.Second
	remoteSizeRegretHold = time.Minute
	remoteSizeHoldMax    = 2 * time.Minute
	remoteSizeStable     = 2 * time.Minute
	// remoteProbeEvery is how often a target is asked again for its native
	// size after a failed ask, and remoteProbeTimeout how long one ask waits.
	remoteProbeEvery   = 5 * time.Second
	remoteProbeTimeout = 3 * time.Second
)

// nativeProbe is the answer to one stream's ask for its target's native size.
type nativeProbe struct {
	edge atomic.Int64 // longest edge in pixels, 0 until known
	busy atomic.Bool  // an ask is in flight
}

// ask starts one ask of t in the background, unless one is in flight or t
// cannot say. The gate tick must not wait for it: simcap's answer is a round
// trip to its input helper. The ask ends with remoteProbeTimeout or when done
// closes, so a closed session does not leave one waiting on a helper.
func (p *nativeProbe) ask(t target.Target, done <-chan struct{}) {
	ss, ok := t.(target.ScreenSizer)
	if !ok || !p.busy.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer p.busy.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), remoteProbeTimeout)
		defer cancel()
		go func() {
			select {
			case <-done:
				cancel()
			case <-ctx.Done():
			}
		}()
		if w, h, err := ss.ScreenSize(ctx); err == nil && w > 0 && h > 0 {
			p.edge.Store(int64(max(w, h)))
		}
	}()
}

// remoteTrack is the remote track's state. Fields without a note are guarded
// by Session.mu.
type remoteTrack struct {
	stream target.RemoteStream
	codec  string  // RFC 6381 from the first SPS; empty until known
	cfg    *OutMsg // most recent parameter sets, replayed to joiners

	// gate state, owned by the gate loop.
	gateStream target.RemoteStream // the stream sentOpen and sentCap describe
	sentOpen   bool
	sentCap    int // the cap the encoder holds; a new encoder starts at the default
	rate       *remoteRate
	// adapted is set once rate control has moved the encoder for a viewer, and
	// cleared once it is back at the start cap and size for the next one.
	adapted bool
	// size state, owned by the gate loop; see remoteSizeTick. cfgSize and
	// fps are the stream's opening MaxSize and MaxFPS, read once per stream.
	// probe is the target's native size, asked for at most every
	// remoteProbeEvery until it answers; native is the longest edge the main
	// track has been seen at, the top rung when the probe has not answered
	// and cfgSize is 0. sentSize is the longest edge last sent to the
	// encoder, 0 until one is, and sizeAt when.
	cfgSize, fps int
	probe        *nativeProbe
	probeAt      time.Time
	native       int
	sentSize     int
	sizeAt       time.Time
	// upAt and upTo are the last step up of the size not yet judged (zero upAt
	// when none), and holds the rungs held off after one was cut, by the edge a
	// step up goes to. See judgeStepUp.
	upAt  time.Time
	upTo  int
	holds map[int]sizeHold

	lastKeyAsk atomic.Int64 // unix nanos of the last fan-out keyframe ask

	// Per-second trace counters.
	frames, keys   atomic.Uint64
	unstuck        atomic.Uint64 // stuck viewers written off and resynced
	openNs, heldNs atomic.Int64
	capBps         atomic.Int64
	bytes          atomic.Uint64 // cumulative media bytes the encoder made
	reasonMu       sync.Mutex
	reason         string // last cap decision, or the last change within the second
	reasonChanged  bool
	gateOpen       atomic.Bool
}

// sizeHold is a rung held off until a time; span is how long the last hold was.
type sizeHold struct {
	span  time.Duration
	until time.Time
}

// judgeStepUp holds off a rung whose step up the link could not carry: a
// congestion cut, or a step back down, within remoteSizeRegret of the step. The
// hold doubles with each repeat. A rung the encoder stays at for
// remoteSizeStable is forgiven.
func (r *remoteTrack) judgeStepUp(now time.Time) {
	if r.upAt.IsZero() {
		return
	}
	age := now.Sub(r.upAt)
	switch {
	case age < remoteSizeRegret && (r.rate.lastDec.After(r.upAt) || r.sentSize < r.upTo):
		span := remoteSizeRegretHold
		if h, ok := r.holds[r.upTo]; ok {
			span = min(h.span*2, remoteSizeHoldMax)
		}
		if r.holds == nil {
			r.holds = make(map[int]sizeHold)
		}
		r.holds[r.upTo] = sizeHold{span: span, until: now.Add(span)}
		r.upAt = time.Time{}
	case r.sentSize < r.upTo:
		r.upAt = time.Time{}
	case age >= remoteSizeStable:
		delete(r.holds, r.upTo)
		r.upAt = time.Time{}
	}
}

// stepUpBlocked reports whether the encoder may not step up to edge now: the
// rung is held off after a step up the link could not carry, or the link's
// recorded ceiling would not pick it.
func (r *remoteTrack) stepUpBlocked(now time.Time, edge, top, fps int, aspect float64) bool {
	if h, ok := r.holds[edge]; ok && now.Before(h.until) {
		return true
	}
	if c := r.rate.ceiling; !math.IsInf(c, 1) {
		return sizeForBitRate(int(c), r.rate.hi, top, fps, aspect, r.sentSize) < edge
	}
	return false
}

// RemoteSecond is one second of the remote track, for the trace.
type RemoteSecond struct {
	// Gate is the fraction of the second the gate was open.
	Gate float64
	// HeldMs is how long it was held.
	HeldMs float64
	// Frames and Keys are the media frames and keyframes the encoder made.
	Frames, Keys uint64
	// Unstuck is how many times a stuck viewer's in-flight frames were
	// written off and a keyframe asked for.
	Unstuck uint64
	// CapBps is the encoder's data-rate cap.
	CapBps int64
	// EncoderBps is the rate the encoder runs at, when it runs at a few fixed
	// rates rather than at CapBps (target.SteppedRemoteStream); zero
	// otherwise, or when none is running.
	EncoderBps int64
	// RateReason is why rate control last decided what it did this second:
	// slowstart, congested, recover, probe, idle or hold. A decision that
	// changed the cap wins over the holds after it.
	RateReason string
	// Viewers is how many viewers were on the track.
	Viewers int
}

// SetRemoteObserver installs the callback that receives the remote track's
// per-second reading. Like SetBitrateObserver it is set before viewers attach.
func (s *Session) SetRemoteObserver(fn func(RemoteSecond)) {
	s.mu.Lock()
	s.onRemote = fn
	s.mu.Unlock()
}

// replayCfgLocked queues the remote parameter sets to a joiner, stamped now.
// The caller holds mu.
func (r *remoteTrack) replayCfgLocked(v *viewer) {
	if r.cfg == nil {
		return
	}
	cfg := *r.cfg
	cfg.QueuedAt = time.Now()
	cfg.Data = append([]byte(nil), cfg.Data...)
	binary.BigEndian.PutUint64(cfg.Data[10:], uint64(cfg.QueuedAt.UnixMicro()))
	v.out <- cfg
}

// startRemote begins reading stream's remote track, if it has one. It is
// called for each stream the session reads, since a relaunched stream is a new
// simcap with a new, held, remote encoder.
func (s *Session) startRemote(stream target.Stream) {
	if s.attachRemote(stream) {
		go s.remoteLoop()
	}
}

// attachRemote is startRemote without the gate loop, which it reports whether
// the caller should start: true for the session's first remote stream.
func (s *Session) attachRemote(stream target.Stream) (first bool) {
	rs, ok := stream.(target.RemoteStream)
	if !ok {
		return false
	}
	frames := rs.Remote()
	if frames == nil {
		return false
	}
	s.mu.Lock()
	first = s.remote == nil
	if first {
		s.remote = &remoteTrack{}
		s.remote.capBps.Store(DefaultRemoteCapBps)
		s.remote.rate = newRemoteRate()
		s.remote.sentCap = DefaultRemoteCapBps
	}
	r := s.remote
	r.stream = rs
	r.cfg = nil
	for _, v := range s.viewers {
		if v.track == trackRemote {
			v.needsKey = true
		}
	}
	s.mu.Unlock()
	go s.pumpRemote(frames)
	return first
}

// pumpRemote is pump for the remote track. A remote viewer's own acks mean the
// frames are not offset onto the main track's clock.
//
// The codec string is read from every Config, not just the first. A stream
// whose remote track changes encoder settings (the adb track relaunches scrcpy
// for each one) changes its SPS, and the H.264 level with it, so the string a
// viewer configured its decoder from can stop describing the stream. A
// browser configures its decoder from init alone, so a changed string goes
// out in a new init, ahead of the Config that carries it. sendInitLocked
// skips viewers whose init is unchanged, so only remote viewers get it.
func (s *Session) pumpRemote(frames <-chan target.Frame) {
	var scratch []byte
	for frame := range frames {
		if frame.Config {
			s.resolveRemoteCodec(frame.Data)
		}
		sentAt := uint64(time.Now().UnixMicro())
		scratch = EncodeFrame(scratch, uint64(frame.PTS.Microseconds()), frame.Key, frame.Config, sentAt, frame.Data)
		msg := OutMsg{
			Data:      make([]byte, len(scratch)),
			Key:       frame.Key,
			Config:    frame.Config,
			QueuedAt:  time.Now(),
			PTSMicros: uint64(frame.PTS.Microseconds()),
			track:     trackRemote,
		}
		copy(msg.Data, scratch)
		if !frame.Config {
			s.remote.frames.Add(1)
			s.remote.bytes.Add(uint64(len(frame.Data)))
		}
		if frame.Key {
			s.remote.keys.Add(1)
		}
		if frame.Config {
			cfg := msg
			s.mu.Lock()
			s.remote.cfg = &cfg
			s.mu.Unlock()
		}
		s.broadcast(msg)
	}
}

// resolveRemoteCodec reads the codec string from a remote Config and, when it
// differs from the one remote viewers were told, tells them the new one.
func (s *Session) resolveRemoteCodec(cfg []byte) {
	sps := h264.FindSPS(cfg)
	if sps == nil {
		return
	}
	codec, err := h264.CodecString(sps)
	if err != nil {
		fmt.Printf("[session %s] remote codec string: %v\n", s.ID, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remote == nil || s.remote.codec == codec {
		return
	}
	if s.remote.codec != "" {
		fmt.Printf("[session %s] remote codec %s -> %s\n", s.ID, s.remote.codec, codec)
	}
	s.remote.codec = codec
	s.sendInitLocked()
}

// remoteStream is the live remote stream, nil without one.
func (s *Session) remoteStream() target.RemoteStream {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.remote == nil {
		return nil
	}
	return s.remote.stream
}

// RequestRemoteKeyframe asks the remote encoder for a keyframe. It does not
// rate limit: callers do, in the way that fits them.
func (s *Session) RequestRemoteKeyframe() error {
	rs := s.remoteStream()
	if rs == nil {
		return target.ErrNoControl
	}
	return rs.RemoteKeyframe()
}

// askRemoteKeyframeSoon is the fan-out's ask, at most one per remoteKeyInterval.
func (s *Session) askRemoteKeyframeSoon() {
	s.mu.RLock()
	r := s.remote
	s.mu.RUnlock()
	if r == nil {
		return
	}
	now := time.Now().UnixNano()
	last := r.lastKeyAsk.Load()
	if now-last < int64(remoteKeyInterval) || !r.lastKeyAsk.CompareAndSwap(last, now) {
		return
	}
	go func() { _ = s.RequestRemoteKeyframe() }()
}

// gateViewer is what the gate reads about one remote-track viewer.
type gateViewer struct {
	Acking     bool
	LastAckAgo time.Duration
	SinceJoin  time.Duration
	OldestMs   float64
	BaseMs     float64
	Backlog    int
}

// silent reports whether the gate should stop waiting for the viewer: no ack
// for remoteSilence, or, for one that has never acked, no ack since it joined.
func (g gateViewer) silent() bool {
	if g.Acking {
		return g.LastAckAgo > remoteSilence
	}
	return g.SinceJoin > remoteSilence
}

// stuck reports a viewer that has a frame in flight longer than its base
// round trip plus remoteSlack, or more than remoteMaxBacklog of them.
func (g gateViewer) stuck() bool {
	return g.OldestMs > g.BaseMs+remoteSlack || g.Backlog > remoteMaxBacklog
}

// remoteGateOpen is the gate decision: held with no viewers, otherwise open
// unless a viewer that has acked lately is stuck.
func remoteGateOpen(vs []gateViewer) bool {
	if len(vs) == 0 {
		return false
	}
	for _, g := range vs {
		if g.silent() {
			continue
		}
		if g.stuck() {
			return false
		}
	}
	return true
}

// remoteRateViewers reads rate control's inputs: every remote viewer that is
// acking and not silent. The second result is whether any viewer is on the
// track at all.
func (s *Session) remoteRateViewers(now time.Time) (vs []rateViewer, any bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, v := range s.viewers {
		if v.track != trackRemote {
			continue
		}
		// A paused viewer still counts here, so the rate learned about its
		// link is kept for when it resumes.
		any = true
		if v.pause.on {
			continue
		}
		f := v.flow.Snapshot(now)
		g := gateViewer{Acking: f.Acking, LastAckAgo: f.LastAckAgo, SinceJoin: now.Sub(v.joined)}
		if !f.Acking || g.silent() {
			continue
		}
		vs = append(vs, rateViewer{QueueMs: f.QueueMs, OldestMs: f.OldestMs, BaseMs: f.BaseMs, DeliveredBps: f.DeliveredBps})
	}
	return vs, any
}

// remoteRateTick runs rate control once and sends 0x84 if the cap changed.
// It never touches the main encoder or its adapter.
func (s *Session) remoteRateTick(now time.Time, r *remoteTrack, rs target.RemoteStream) {
	vs, any := s.remoteRateViewers(now)
	// Nobody on the track after one that was: the next viewer starts from the
	// default, and its opening keyframe is made before its first ack can say
	// otherwise. So the encoder goes back to the start cap and size now,
	// whatever the last viewer's link carried, without waiting out a size hold.
	// A stepped stream (adb) is not rewound: its rung table sets size and rate
	// together, and a rate sent in the linger would launch a new session with
	// nobody to watch it.
	_, stepped := rs.(target.SteppedRemoteStream)
	rewind := !any && r.adapted && !stepped
	if !any {
		r.rate.Reset()
		r.holds, r.upAt = nil, time.Time{}
	}
	if rewind {
		r.sizeAt = time.Time{}
	}
	bps, reason := r.rate.Tick(now, vs, r.bytes.Load())
	if len(vs) == 0 && !rewind {
		// No acking viewer to adapt to: leave the encoder where it is, and
		// trace what it is actually using.
		bps = r.sentCap
	}
	r.capBps.Store(int64(bps))
	r.reasonMu.Lock()
	changed := reason != rateHold && reason != rateIdle
	if changed || !r.reasonChanged {
		r.reason = reason
	}
	r.reasonChanged = r.reasonChanged || changed
	r.reasonMu.Unlock()
	if bps != r.sentCap {
		if err := rs.RemoteCap(bps); err == nil {
			r.sentCap = bps
		}
	}
	sized := true
	if len(vs) > 0 || rewind {
		sized = s.remoteSizeTick(now, r, rs, bps)
	}
	if len(vs) > 0 {
		r.adapted = !stepped
	} else if rewind && sized && r.sentCap == bps {
		r.adapted = false
	}
}

// remoteSizeTick moves the remote encoder's longest edge to the rung for the
// cap rate control holds, with the ladder the main track uses (sizeForBitRate).
// The top rung is the target's native size, so a clean link carries a
// simulator at native resolution, above the 1080 the ladder otherwise stops
// at, and a slow one steps down to 540. It needs simcap to take sizes above
// its -maxsize flag, which the main track opens at.
//
// Every remote viewer shares this one encoder, so the cap it reads is the
// worst viewer's (worstRateViewer), not an average: a phone on cellular holds
// a browser on the LAN at the phone's size. It runs without an acking viewer
// only once, to rewind an encoder the last viewer left adapted (see
// remoteRateTick), so the next viewer's opening keyframe is at the start size.
// A stepped stream (adb) is left alone: its rung table already sets size and
// rate together.
//
// settled reports whether the stream is where this tick wants it: false while
// a size hold or a failed RemoteMaxSize leaves it elsewhere, so the caller
// retries the rewind on a later tick. Each tick also sets the rate
// controller's size scale (sizeUpScale) so the cap can climb in step with the
// next rung's pixels.
func (s *Session) remoteSizeTick(now time.Time, r *remoteTrack, rs target.RemoteStream, bps int) (settled bool) {
	if _, ok := rs.(target.SteppedRemoteStream); ok {
		return true
	}
	s.mu.RLock()
	w, h := s.init.CodedWidth, s.init.CodedHeight
	s.mu.RUnlock()
	if w <= 0 || h <= 0 || bps <= 0 {
		return true
	}
	long, short := max(w, h), min(w, h)
	// The main track is opened at the configured MaxSize, 1080 by default, so
	// its size says nothing about the screen above it. Ask the target for its
	// native size instead. Until it answers, or when it cannot, the top rung
	// is what the main track opened at: the configured size, or for 0 the
	// largest it has been seen at, since it steps down on a slow link.
	r.native = max(r.native, long)
	if r.probe.edge.Load() == 0 && now.Sub(r.probeAt) >= remoteProbeEvery {
		r.probeAt = now
		r.probe.ask(s.target, s.done)
	}
	top := int(r.probe.edge.Load())
	if top <= 0 {
		if top = r.cfgSize; top <= 0 {
			top = r.native
		}
	} else if r.cfgSize > 0 && r.cfgSize != sizeRungs[0] {
		// A size other than the default was asked for, below the ladder's top
		// or above it, and bounds the remote too. The default, 1080, cannot be
		// told from asking for it, and is left to open up to native.
		top = min(top, r.cfgSize)
	}
	fps := r.fps
	if fps <= 0 {
		fps = target.DefaultMaxFPS
	}
	aspect := float64(short) / float64(long)
	// The cap is judged against the next rung's pixels while the encoder is
	// below it, unless that step up is held off: see remoteRate.SetUpScale.
	defer func() {
		scale := sizeUpScale(top, r.sentSize)
		if up := nextRungUp(top, r.sentSize); up > 0 && r.stepUpBlocked(now, up, top, fps, aspect) {
			scale = 1
		}
		r.rate.SetUpScale(scale)
	}()
	r.judgeStepUp(now)
	cur := r.sentSize
	if cur <= 0 {
		cur = top
	}
	// full is the cap's ceiling: at it the stream holds its top rung whatever
	// the ladder's bits-a-pixel says, as the main track does at its opening
	// rate.
	edge := sizeForBitRate(bps, r.rate.hi, top, fps, aspect, cur)
	if edge <= 0 || edge == r.sentSize {
		return true
	}
	if r.sentSize > 0 {
		hold := remoteSizeDownHold
		if edge > r.sentSize {
			hold = remoteSizeUpHold
		}
		if now.Sub(r.sizeAt) < hold {
			return false
		}
		if edge > r.sentSize && r.stepUpBlocked(now, edge, top, fps, aspect) {
			return false
		}
	}
	if err := rs.RemoteMaxSize(edge); err != nil {
		return false
	}
	if edge > r.sentSize && r.sentSize > 0 {
		r.upAt, r.upTo = now, edge
	}
	r.sentSize, r.sizeAt = edge, now
	return true
}

// remoteViewers reads the gate's inputs from the remote-track viewers.
// One whose video is paused is not among them, so the gate is held when no
// other is left. A stuck viewer's in-flight frames are written off, and the second result
// asks the caller for a keyframe.
func (s *Session) remoteViewers(now time.Time) (out []gateViewer, stuck bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, v := range s.viewers {
		if v.track != trackRemote || v.pause.on {
			continue
		}
		f := v.flow.Snapshot(now)
		g := gateViewer{
			Acking: f.Acking, LastAckAgo: f.LastAckAgo, SinceJoin: now.Sub(v.joined),
			OldestMs: f.OldestMs, BaseMs: f.BaseMs, Backlog: f.Backlog,
		}
		if !g.silent() && g.stuck() {
			// A stuck viewer would hold every remote viewer: write off what it
			// has in flight and resync it from a keyframe instead.
			v.flow.Reset()
			g.OldestMs, g.Backlog = 0, 0
			stuck = true
		}
		out = append(out, g)
	}
	return out, stuck
}

// remoteGateTick evaluates the gate once and sends 0x82 if it changed. dt is
// the time since the last tick, which the trace's open fraction is made of.
func (s *Session) remoteGateTick(now time.Time, dt time.Duration) {
	s.mu.RLock()
	r := s.remote
	var rs target.RemoteStream
	if r != nil {
		rs = r.stream
	}
	s.mu.RUnlock()
	if rs == nil {
		return
	}
	vs, stuck := s.remoteViewers(now)
	if stuck {
		r.unstuck.Add(1)
		s.askRemoteKeyframeSoon()
	}
	open := remoteGateOpen(vs)
	// A new stream's encoder starts held.
	if r.gateStream != rs {
		r.gateStream, r.sentOpen, r.sentCap = rs, false, DefaultRemoteCapBps
		r.native, r.sentSize, r.sizeAt = 0, 0, time.Time{}
		r.holds, r.upAt, r.adapted = nil, time.Time{}, false
		r.probe, r.probeAt = new(nativeProbe), time.Time{}
		s.streamMu.Lock()
		r.cfgSize, r.fps = s.opts.MaxSize, s.opts.MaxFPS
		s.streamMu.Unlock()
		lo, start, hi := remoteCapMin, remoteCapStart, remoteCapMax
		if st, ok := rs.(target.SteppedRemoteStream); ok {
			lo, start, hi = st.RemoteRateRange()
		}
		r.rate.SetRange(lo, start, hi)
	}
	if open != r.sentOpen {
		if err := rs.RemoteGate(open); err == nil {
			r.sentOpen = open
		}
	}
	s.remoteRateTick(now, r, rs)
	r.gateOpen.Store(r.sentOpen)
	if r.sentOpen {
		r.openNs.Add(int64(dt))
	} else {
		r.heldNs.Add(int64(dt))
	}
}

// remoteLoop runs the gate every remoteGateTick and reports each second.
func (s *Session) remoteLoop() {
	tick := time.NewTicker(remoteGateTick)
	defer tick.Stop()
	last := time.Now()
	report := last
	for {
		select {
		case <-s.done:
			return
		case now := <-tick.C:
			s.remoteGateTick(now, now.Sub(last))
			last = now
			if now.Sub(report) >= time.Second {
				report = now
				s.reportRemote()
			}
		}
	}
}

// reportRemote hands the observer the last second and starts the next.
func (s *Session) reportRemote() {
	s.mu.RLock()
	r, fn := s.remote, s.onRemote
	var stepped target.SteppedRemoteStream
	if r != nil {
		stepped, _ = r.stream.(target.SteppedRemoteStream)
	}
	n := 0
	for _, v := range s.viewers {
		if v.track == trackRemote {
			n++
		}
	}
	s.mu.RUnlock()
	if r == nil {
		return
	}
	open, held := r.openNs.Swap(0), r.heldNs.Swap(0)
	rec := RemoteSecond{
		HeldMs:  float64(held) / float64(time.Millisecond),
		Frames:  r.frames.Swap(0),
		Keys:    r.keys.Swap(0),
		Unstuck: r.unstuck.Swap(0),
		CapBps:  r.capBps.Load(),
		Viewers: n,
	}
	if stepped != nil {
		rec.EncoderBps = int64(stepped.RemoteEncoderBps())
	}
	r.reasonMu.Lock()
	rec.RateReason = r.reason
	r.reason, r.reasonChanged = "", false
	r.reasonMu.Unlock()
	if total := open + held; total > 0 {
		rec.Gate = float64(open) / float64(total)
	}
	if fn != nil {
		fn(rec)
	}
}
