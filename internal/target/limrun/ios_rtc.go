package limrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/bmcreations/loupe/internal/h264"
)

// ---- iOS video: WebRTC over the endpoint socket ----
//
// Limrun streams an iOS simulator's screen as WebRTC. The browser client
// (@limrun/ui) opens `status.endpointWebSocketUrl?token=<status.streamToken>`
// and trades JSON text frames on it, every one tagged with a sessionId the
// client picks:
//
//	-> requestRtcConfiguration
//	<- rtcConfiguration {iceServers: [...]}      (or signalingError)
//	-> offer {sdp, speakerAudio}
//	<- answer {sdp}
//	<- candidate / -> candidate {candidate, sdpMid, sdpMLineIndex}
//	-> keepAlive                                  every 10 s
//	-> requestFrame                               asks for a fresh picture
//
// The browser forces ICE onto TURN relays (iceTransportPolicy "relay"), and
// so does this receiver. The streamToken opens this socket only; the control
// token opens `<apiUrl>/signaling` (ios_ws.go) and is refused here, and the
// reverse holds too. The shape was read off the @limrun/ui 0.25.1 bundle and
// confirmed against a live instance (see live_test.go).
//
// Only H.264 is offered. The browser prefers HEVC, but the viewer path
// downstream (the session, the WebCodecs client, the MP4 writer) takes H.264.

// rtcKeepAliveEvery is the browser client's keepAlive period. A var so tests
// can shorten it.
var rtcKeepAliveEvery = 10 * time.Second

const (
	// rtcSetupTimeout bounds the signaling exchange up to the answer.
	rtcSetupTimeout = 30 * time.Second
	// rtcKeyRequestEvery spaces keyframe requests, so a burst of loss
	// does not become a burst of requests.
	rtcKeyRequestEvery = 500 * time.Millisecond

	rtcMsgRequestConfig = "requestRtcConfiguration"
	rtcMsgConfig        = "rtcConfiguration"
	rtcMsgOffer         = "offer"
	rtcMsgAnswer        = "answer"
	rtcMsgCandidate     = "candidate"
	rtcMsgKeepAlive     = "keepAlive"
	rtcMsgRequestFrame  = "requestFrame"
	rtcMsgError         = "signalingError"
)

// rtcMsg is the union of the signaling fields this receiver reads.
type rtcMsg struct {
	Type          string          `json:"type"`
	SessionID     string          `json:"sessionId"`
	SDP           string          `json:"sdp"`
	Candidate     string          `json:"candidate"`
	SDPMid        *string         `json:"sdpMid"`
	SDPMLineIndex *uint16         `json:"sdpMLineIndex"`
	RequestType   string          `json:"requestType"`
	Error         json.RawMessage `json:"error"`
	Config        *rtcServers     `json:"rtcConfiguration"`
}

type rtcServers struct {
	ICEServers []rtcICEServer `json:"iceServers"`
}

// rtcICEServer is the browser RTCIceServer shape: urls is a string or a list.
type rtcICEServer struct {
	URLs       json.RawMessage `json:"urls"`
	Username   string          `json:"username"`
	Credential string          `json:"credential"`
}

func (s rtcICEServer) toPion() (webrtc.ICEServer, bool) {
	var urls []string
	if err := json.Unmarshal(s.URLs, &urls); err != nil {
		var one string
		if json.Unmarshal(s.URLs, &one) != nil || one == "" {
			return webrtc.ICEServer{}, false
		}
		urls = []string{one}
	}
	if len(urls) == 0 {
		return webrtc.ICEServer{}, false
	}
	return webrtc.ICEServer{URLs: urls, Username: s.Username, Credential: s.Credential}, true
}

// rtcSink receives one H.264 access unit in Annex B, with its RTP timestamp.
// It returns false when the consumer is gone.
type rtcSink func(au []byte, rtpTS uint32) bool

// rtcReceiver is a live WebRTC receive session.
type rtcReceiver struct {
	conn      IOSConn
	pc        *webrtc.PeerConnection
	sessionID string
	sink      rtcSink
	trace     func(map[string]any)
	token     string

	ctx    context.Context
	cancel context.CancelFunc

	writeMu sync.Mutex

	mu         sync.Mutex
	ssrc       uint32
	haveSSRC   bool
	err        error
	lastKeyReq time.Time
	pendingICE []webrtc.ICECandidateInit
	haveAnswer bool

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	answerCh chan string
	configCh chan *rtcServers
	failCh   chan error
}

// rtcSettings lets a test change the ICE configuration (loopback, no TURN).
type rtcSettings struct {
	setting *webrtc.SettingEngine
	// direct allows every candidate type instead of relay only. Tests use it
	// against a loopback peer; the real instance only answers over TURN.
	direct bool
	// skipConfigRequest dials with the supplied servers instead of asking.
	servers []webrtc.ICEServer
}

var rtcH264Fmtps = []string{
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f",
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032",
	"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f",
	"level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42e01f",
}

// startRTC runs the signaling exchange on conn and returns once the answer is
// applied. Video then arrives on sink from a goroutine until Close. conn is
// owned from here: Close closes it, and so does a failed start.
func startRTC(ctx context.Context, conn IOSConn, token, sessionID string, sink rtcSink, trace func(map[string]any), set rtcSettings) (*rtcReceiver, error) {
	rctx, cancel := context.WithCancel(context.Background())
	r := &rtcReceiver{
		conn: conn, sessionID: sessionID, sink: sink, trace: trace, token: token,
		ctx: rctx, cancel: cancel,
		done:     make(chan struct{}),
		answerCh: make(chan string, 1),
		configCh: make(chan *rtcServers, 1),
		failCh:   make(chan error, 1),
	}
	r.wg.Add(1)
	go r.signalLoop()

	fail := func(err error) (*rtcReceiver, error) {
		r.finish(err)
		return nil, err
	}

	setupCtx, setupCancel := context.WithTimeout(ctx, rtcSetupTimeout)
	defer setupCancel()

	servers := set.servers
	if servers == nil {
		if err := r.send(map[string]any{"type": rtcMsgRequestConfig}); err != nil {
			return fail(err)
		}
		select {
		case cfg := <-r.configCh:
			for _, s := range cfg.ICEServers {
				if p, ok := s.toPion(); ok {
					servers = append(servers, p)
				}
			}
		case err := <-r.failCh:
			return fail(err)
		case <-setupCtx.Done():
			return fail(fmt.Errorf("limrun: iOS stream: no ICE configuration: %w", setupCtx.Err()))
		}
	}

	m := &webrtc.MediaEngine{}
	for i, fmtp := range rtcH264Fmtps {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:    webrtc.MimeTypeH264,
				ClockRate:   90000,
				SDPFmtpLine: fmtp,
				RTCPFeedback: []webrtc.RTCPFeedback{
					{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"},
					{Type: "nack"}, {Type: "nack", Parameter: "pli"},
				},
			},
			PayloadType: webrtc.PayloadType(102 + 2*i),
		}, webrtc.RTPCodecTypeVideo); err != nil {
			return fail(fmt.Errorf("limrun: iOS stream: register codec: %w", err))
		}
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return fail(fmt.Errorf("limrun: iOS stream: interceptors: %w", err))
	}
	opts := []func(*webrtc.API){webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir)}
	if set.setting != nil {
		opts = append(opts, webrtc.WithSettingEngine(*set.setting))
	}
	policy := webrtc.ICETransportPolicyRelay
	if set.direct {
		policy = webrtc.ICETransportPolicyAll
	}
	pc, err := webrtc.NewAPI(opts...).NewPeerConnection(webrtc.Configuration{
		ICEServers:         servers,
		ICETransportPolicy: policy,
	})
	if err != nil {
		return fail(fmt.Errorf("limrun: iOS stream: peer connection: %w", err))
	}
	r.pc = pc
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return fail(fmt.Errorf("limrun: iOS stream: transceiver: %w", err))
	}
	pc.OnTrack(r.onTrack)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		ci := c.ToJSON()
		msg := map[string]any{"type": rtcMsgCandidate, "candidate": ci.Candidate}
		if ci.SDPMid != nil {
			msg["sdpMid"] = *ci.SDPMid
		}
		if ci.SDPMLineIndex != nil {
			msg["sdpMLineIndex"] = *ci.SDPMLineIndex
		}
		_ = r.send(msg)
	})
	pc.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		r.traceEv("rtc-ice", map[string]any{"state": s.String()})
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		r.traceEv("rtc-state", map[string]any{"state": s.String()})
		switch s {
		case webrtc.PeerConnectionStateFailed:
			r.finish(errors.New("limrun: iOS stream: WebRTC connection failed"))
		case webrtc.PeerConnectionStateClosed:
			r.finish(errors.New("limrun: iOS stream: WebRTC connection closed"))
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fail(fmt.Errorf("limrun: iOS stream: offer: %w", err))
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return fail(fmt.Errorf("limrun: iOS stream: local description: %w", err))
	}
	if err := r.send(map[string]any{"type": rtcMsgOffer, "sdp": offer.SDP, "speakerAudio": false}); err != nil {
		return fail(err)
	}
	select {
	case sdp := <-r.answerCh:
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
			return fail(fmt.Errorf("limrun: iOS stream: answer: %w", err))
		}
		r.traceEv("rtc-answer", map[string]any{"codec": answerCodec(sdp)})
	case err := <-r.failCh:
		return fail(err)
	case <-setupCtx.Done():
		return fail(fmt.Errorf("limrun: iOS stream: no answer: %w", setupCtx.Err()))
	}
	r.mu.Lock()
	r.haveAnswer = true
	pend := r.pendingICE
	r.pendingICE = nil
	r.mu.Unlock()
	for _, c := range pend {
		_ = pc.AddICECandidate(c)
	}

	r.wg.Add(1)
	go r.keepAlive()
	return r, nil
}

// answerCodec names the video codec the server chose, from its answer's first
// rtpmap line, so a trace shows when it answered with something other than
// H.264.
func answerCodec(sdp string) string {
	for _, l := range splitLines(sdp) {
		if len(l) > 9 && l[:9] == "a=rtpmap:" {
			return l[9:]
		}
	}
	return ""
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			l := s[start:i]
			if len(l) > 0 && l[len(l)-1] == '\r' {
				l = l[:len(l)-1]
			}
			out = append(out, l)
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func (r *rtcReceiver) traceEv(op string, extra map[string]any) {
	if r.trace == nil {
		return
	}
	ev := map[string]any{"kind": "cloud", "provider": "limrun", "op": op}
	for k, v := range extra {
		ev[k] = v
	}
	r.trace(ev)
}

// send writes one signaling frame, stamped with the session id.
func (r *rtcReceiver) send(m map[string]any) error {
	m["sessionId"] = r.sessionID
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(r.ctx, iosWriteTimeout)
	defer cancel()
	if err := r.conn.Write(ctx, WSMessageText, b); err != nil {
		return fmt.Errorf("limrun: iOS stream: signaling write: %s", scrubToken(err.Error(), r.token))
	}
	return nil
}

func (r *rtcReceiver) signalLoop() {
	defer r.wg.Done()
	for {
		mt, data, err := r.conn.Read(r.ctx)
		if err != nil {
			r.finish(fmt.Errorf("limrun: iOS stream: signaling read: %s", scrubToken(err.Error(), r.token)))
			return
		}
		if mt != WSMessageText {
			continue
		}
		var m rtcMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.SessionID != "" && m.SessionID != r.sessionID {
			continue
		}
		switch m.Type {
		case rtcMsgConfig:
			if m.Config != nil {
				select {
				case r.configCh <- m.Config:
				default:
				}
			}
		case rtcMsgAnswer:
			select {
			case r.answerCh <- m.SDP:
			default:
			}
		case rtcMsgCandidate:
			r.addCandidate(m)
		case rtcMsgError:
			if m.RequestType == rtcMsgRequestConfig || m.RequestType == rtcMsgOffer {
				select {
				case r.failCh <- fmt.Errorf("limrun: iOS stream: %s refused: %s", m.RequestType, scrubToken(errorText(m.Error), r.token)):
				default:
				}
			}
		}
	}
}

func (r *rtcReceiver) addCandidate(m rtcMsg) {
	if m.Candidate == "" || r.pc == nil {
		return
	}
	init := webrtc.ICECandidateInit{Candidate: m.Candidate, SDPMid: m.SDPMid, SDPMLineIndex: m.SDPMLineIndex}
	r.mu.Lock()
	if !r.haveAnswer {
		r.pendingICE = append(r.pendingICE, init)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	_ = r.pc.AddICECandidate(init)
}

// keepAlive tells the instance a viewer is still here. Without it Limrun
// ends the instance after its inactivity timeout (three minutes by default),
// whatever else is happening.
func (r *rtcReceiver) keepAlive() {
	defer r.wg.Done()
	t := time.NewTicker(rtcKeepAliveEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := r.send(map[string]any{"type": rtcMsgKeepAlive}); err != nil {
				r.finish(err)
				return
			}
		case <-r.ctx.Done():
			return
		}
	}
}

// RequestKeyframe asks for a fresh picture, both as the browser does
// (requestFrame) and as an RTCP picture-loss indication.
func (r *rtcReceiver) RequestKeyframe() error {
	r.mu.Lock()
	if time.Since(r.lastKeyReq) < rtcKeyRequestEvery {
		r.mu.Unlock()
		return nil
	}
	r.lastKeyReq = time.Now()
	ssrc, have := r.ssrc, r.haveSSRC
	r.mu.Unlock()
	_ = r.send(map[string]any{"type": rtcMsgRequestFrame})
	if have && r.pc != nil {
		return r.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
	return nil
}

func (r *rtcReceiver) onTrack(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
	if tr.Kind() != webrtc.RTPCodecTypeVideo {
		return
	}
	r.mu.Lock()
	if r.haveSSRC {
		r.mu.Unlock()
		return
	}
	r.ssrc, r.haveSSRC = uint32(tr.SSRC()), true
	r.mu.Unlock()
	r.traceEv("rtc-track", map[string]any{"codec": tr.Codec().MimeType})
	r.wg.Add(1)
	go r.readRTP(tr)
}

// readRTP assembles RTP packets into access units, ended by the marker bit
// (RFC 6184 section 5.1), and hands each to the sink. A sequence gap drops
// the picture it hit and every one after it until a keyframe, which is
// requested at once: a decoder fed a hole shows garbage.
func (r *rtcReceiver) readRTP(tr *webrtc.TrackRemote) {
	defer r.wg.Done()
	var (
		depack  codecs.H264Packet
		au      []byte
		ts      uint32
		lastSeq uint16
		haveSeq bool
		broken  bool
		needKey = true
	)
	emit := func() bool {
		defer func() { au, broken = nil, false }()
		if len(au) == 0 || broken {
			return true
		}
		if needKey {
			if !auHasIDR(au) {
				_ = r.RequestKeyframe()
				return true
			}
			needKey = false
		}
		return r.sink(au, ts)
	}
	for {
		var pkt rtp.Packet
		buf := make([]byte, 1500)
		n, _, err := tr.Read(buf)
		if err != nil {
			r.finish(fmt.Errorf("limrun: iOS stream: video ended: %w", err))
			return
		}
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}
		if haveSeq && pkt.SequenceNumber != lastSeq+1 {
			au, broken, needKey = nil, true, true
			depack = codecs.H264Packet{}
			_ = r.RequestKeyframe()
		}
		lastSeq, haveSeq = pkt.SequenceNumber, true
		if len(au) > 0 && pkt.Timestamp != ts {
			if !emit() {
				return
			}
		}
		ts = pkt.Timestamp
		nal, err := depack.Unmarshal(pkt.Payload)
		if err != nil {
			broken, needKey = true, true
			depack = codecs.H264Packet{}
		} else {
			au = append(au, nal...)
		}
		if pkt.Marker {
			if !emit() {
				return
			}
		}
	}
}

// Err is why the session ended, nil while it runs or after a plain Close.
func (r *rtcReceiver) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Done closes when the session has ended.
func (r *rtcReceiver) Done() <-chan struct{} { return r.done }

func (r *rtcReceiver) finish(err error) {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
		r.cancel()
		close(r.done)
		go func() {
			if r.pc != nil {
				_ = r.pc.Close()
			}
			_ = r.conn.Close()
		}()
	})
}

// Close ends the session and waits for its goroutines.
func (r *rtcReceiver) Close() error {
	r.finish(nil)
	r.wg.Wait()
	return nil
}

func auHasIDR(au []byte) bool {
	idr := false
	h264.SplitAnnexB(au, func(nal []byte) {
		if h264.Type(nal) == h264.NALIDR {
			idr = true
		}
	})
	return idr
}
