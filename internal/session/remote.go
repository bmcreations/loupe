package session

import (
	"encoding/binary"
	"fmt"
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
)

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
	if !any {
		// Nobody on the track: the next viewer starts from the default.
		r.rate.Reset()
	}
	bps, reason := r.rate.Tick(now, vs, r.bytes.Load())
	if len(vs) == 0 {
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
