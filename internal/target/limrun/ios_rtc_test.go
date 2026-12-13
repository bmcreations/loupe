package limrun

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/target"
)

// pipeConn is one end of an in-memory text-frame socket.
type pipeConn struct {
	in     chan []byte
	out    chan []byte
	done   chan struct{}
	once   sync.Once
	peer   *pipeConn
	mu     sync.Mutex
	sentTo []string // types written by this end, in order
}

func newPipe() (client, server *pipeConn) {
	a := &pipeConn{in: make(chan []byte, 64), done: make(chan struct{})}
	b := &pipeConn{in: make(chan []byte, 64), done: make(chan struct{})}
	a.out, b.out = b.in, a.in
	a.peer, b.peer = b, a
	return a, b
}

func (p *pipeConn) Read(ctx context.Context) (WSMessageType, []byte, error) {
	select {
	case b := <-p.in:
		return WSMessageText, b, nil
	case <-p.done:
		return 0, nil, errors.New("closed")
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (p *pipeConn) Write(ctx context.Context, _ WSMessageType, data []byte) error {
	var m struct{ Type string }
	_ = json.Unmarshal(data, &m)
	p.mu.Lock()
	p.sentTo = append(p.sentTo, m.Type)
	p.mu.Unlock()
	select {
	case p.out <- append([]byte(nil), data...):
		return nil
	case <-p.done:
		return errors.New("closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pipeConn) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

func (p *pipeConn) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sentTo...)
}

var (
	testSPS = []byte{0x67, 0x42, 0xc0, 0x15, 0xd9, 0x01, 0x41, 0xfb, 0x01, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x07, 0x80, 0xf1, 0x62, 0xe4, 0x80}
	testPPS = []byte{0x68, 0xce, 0x3c, 0x80}
	testIDR = append([]byte{0x65, 0x88, 0x84, 0x00}, make([]byte, 64)...)
)

func annexB(nals ...[]byte) []byte { return joinAnnexB(nals) }

// fakeLimrun answers the signaling the way the live instance does: it replies
// to requestRtcConfiguration, answers an offer with H.264 and sends pictures.
// It reports every message type it saw on seen.
func fakeLimrun(t *testing.T, srv *pipeConn, seen chan<- string, refuse string) {
	t.Helper()
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"},
		PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Error(err)
		return
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Error(err)
		return
	}
	t.Cleanup(func() { _ = pc.Close() })
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000}, "video", "loupe")
	if err != nil {
		t.Error(err)
		return
	}
	if _, err := pc.AddTrack(track); err != nil {
		t.Error(err)
		return
	}
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		_ = srv.Write(context.Background(), WSMessageText, b)
	}
	var early []webrtc.ICECandidateInit
	go func() {
		for {
			_, data, err := srv.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			typ, _ := m["type"].(string)
			sid, _ := m["sessionId"].(string)
			select {
			case seen <- typ:
			default:
			}
			switch typ {
			case "requestRtcConfiguration":
				if refuse == typ {
					send(map[string]any{"type": "signalingError", "requestType": typ, "sessionId": sid, "error": "no capacity"})
					continue
				}
				send(map[string]any{"type": "rtcConfiguration", "sessionId": sid,
					"rtcConfiguration": map[string]any{"iceServers": []any{}}})
			case "candidate":
				c, _ := m["candidate"].(string)
				mid, _ := m["sdpMid"].(string)
				idx, _ := m["sdpMLineIndex"].(float64)
				i := uint16(idx)
				ci := webrtc.ICECandidateInit{Candidate: c, SDPMid: &mid, SDPMLineIndex: &i}
				if pc.RemoteDescription() == nil {
					early = append(early, ci)
				} else {
					_ = pc.AddICECandidate(ci)
				}
			case "offer":
				_ = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: m["sdp"].(string)})
				for _, ci := range early {
					_ = pc.AddICECandidate(ci)
				}
				early = nil
				ans, _ := pc.CreateAnswer(nil)
				g := webrtc.GatheringCompletePromise(pc)
				_ = pc.SetLocalDescription(ans)
				<-g
				send(map[string]any{"type": "answer", "sessionId": sid, "sdp": pc.LocalDescription().SDP})
				go func() {
					for i := 0; i < 200; i++ {
						nals := [][]byte{testSPS, testPPS, testIDR}
						if i%10 != 0 {
							nals = [][]byte{{0x41, 0x9a, 0x00, 0x01}}
						}
						if err := track.WriteSample(media.Sample{Data: annexB(nals...), Duration: 33 * time.Millisecond}); err != nil {
							return
						}
						time.Sleep(33 * time.Millisecond)
					}
				}()
			}
		}
	}()
}

func loopbackRTC() rtcSettings {
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return rtcSettings{setting: &se, direct: true}
}

func TestRTCReceivesH264FromLimrunSignaling(t *testing.T) {
	cli, srv := newPipe()
	seen := make(chan string, 64)
	fakeLimrun(t, srv, seen, "")

	type au struct {
		data []byte
		key  bool
	}
	got := make(chan au, 64)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := startRTC(ctx, cli, "tok", "sess-1", func(b []byte, _ uint32) bool {
		select {
		case got <- au{append([]byte(nil), b...), auHasIDR(b)}:
		default:
		}
		return true
	}, nil, loopbackRTC())
	if err != nil {
		t.Fatalf("startRTC: %v", err)
	}
	defer r.Close()

	select {
	case a := <-got:
		if !a.key {
			t.Fatalf("first picture handed to the sink is not an IDR")
		}
		var sps []byte
		h264.SplitAnnexB(a.data, func(n []byte) {
			if h264.Type(n) == h264.NALSPS {
				sps = append([]byte(nil), n...)
			}
		})
		if w, h, err := h264.SPSDimensions(sps); err != nil || w == 0 || h == 0 {
			t.Fatalf("SPS not carried through: %dx%d %v", w, h, err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no picture arrived")
	}

	var types []string
loop:
	for {
		select {
		case s := <-seen:
			types = append(types, s)
		default:
			break loop
		}
	}
	if len(types) < 2 || types[0] != "requestRtcConfiguration" || types[1] != "offer" {
		t.Fatalf("signaling order = %v, want requestRtcConfiguration then offer", types)
	}
}

func TestRTCFeedsAnIOSStreamConfigThenKey(t *testing.T) {
	cli, srv := newPipe()
	fakeLimrun(t, srv, make(chan string, 64), "")
	control, _ := newPipe()
	s := newIOSStream(control, nil, target.Meta{Codec: "h264"}, "tok", nil)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := startRTC(ctx, cli, "tok", "sess-2", s.feedVideo, nil, loopbackRTC())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !s.attachVideo(r) {
		t.Fatal("attachVideo refused")
	}
	var sawConfig, sawKey bool
	deadline := time.After(15 * time.Second)
	for !(sawConfig && sawKey) {
		select {
		case f := <-s.Frames():
			sawConfig = sawConfig || f.Config
			if f.Key && !sawConfig {
				t.Fatal("keyframe emitted before its Config")
			}
			sawKey = sawKey || f.Key
		case <-deadline:
			t.Fatalf("config=%v key=%v", sawConfig, sawKey)
		}
	}
	if m := s.Meta(); m.Width == 0 || m.Height == 0 {
		t.Fatalf("Meta not sized from the SPS: %+v", m)
	}
}

func TestRTCRefusedConfigurationFails(t *testing.T) {
	cli, srv := newPipe()
	fakeLimrun(t, srv, make(chan string, 64), "requestRtcConfiguration")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := startRTC(ctx, cli, "secret-token", "sess-3", func([]byte, uint32) bool { return true }, nil, loopbackRTC())
	if err == nil || !strings.Contains(err.Error(), "no capacity") {
		t.Fatalf("err = %v, want the server's reason", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatal("token leaked into the error")
	}
}

func TestRTCKeepAliveIsSentWithTheSessionID(t *testing.T) {
	old := rtcKeepAliveEvery
	rtcKeepAliveEvery = 50 * time.Millisecond
	defer func() { rtcKeepAliveEvery = old }()

	cli, srv := newPipe()
	fakeLimrun(t, srv, make(chan string, 64), "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := startRTC(ctx, cli, "tok", "sess-4", func([]byte, uint32) bool { return true }, nil, loopbackRTC())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	time.Sleep(300 * time.Millisecond)
	n := 0
	for _, ty := range cli.sent() {
		if ty == "keepAlive" {
			n++
		}
	}
	if n < 2 {
		t.Fatalf("keepAlive sent %d times, want a steady stream", n)
	}
}

func TestIOSStreamKeepAliveOnControlSocket(t *testing.T) {
	old := rtcKeepAliveEvery
	rtcKeepAliveEvery = 30 * time.Millisecond
	defer func() { rtcKeepAliveEvery = old }()
	c, _ := newPipe()
	s := newIOSStream(c, nil, target.Meta{Codec: "h264"}, "tok", nil)
	time.Sleep(200 * time.Millisecond)
	_ = s.Close()
	n := 0
	for _, ty := range c.sent() {
		if ty == "keepAlive" {
			n++
		}
	}
	if n < 2 {
		t.Fatalf("control socket keepAlive sent %d times", n)
	}
}

func TestSocketURLFromKeepsPathDropsQuery(t *testing.T) {
	cases := map[string]string{
		"https://instances.us-east1.limrun.net/v1/ios_x/endpointWebSocket?token=abc": "wss://instances.us-east1.limrun.net/v1/ios_x/endpointWebSocket",
		"wss://h.limrun.net/p": "wss://h.limrun.net/p",
		"ftp://h/p":            "",
		"":                     "",
	}
	for in, want := range cases {
		if got := socketURLFrom(in); got != want {
			t.Errorf("socketURLFrom(%q) = %q, want %q", in, got, want)
		}
	}
}
