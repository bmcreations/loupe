package argent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/target"
)

// Argent Cloud Viewer WebSocket endpoint negotiation:
//
// An acquired Argent Cloud iOS simulator lease may report a dedicated
// stream_url (ws:// or wss://) and/or a browser viewer_url (http:// or
// https://). DialWebSocketStream prefers stream_url directly; when only
// viewer_url is present it upgrades the scheme (https -> wss, http -> ws) and
// connects to the /stream path under that origin. Authentication is sent in
// the HTTP Authorization header ("Bearer <ARGENT_CLOUD_API_KEY>") during the
// WebSocket handshake and never placed in the URL query string.
//
// Wire format:
//   - Server -> Client binary messages carry raw H.264 Annex B NAL units
//     (access units or standalone SPS/PPS parameter sets).
//   - Server -> Client text messages carry optional JSON metadata/control
//     envelopes (e.g. {"type":"meta","width":1179,"height":2556} or pings).
//   - Client -> Server text messages carry JSON InputEvent payloads for touch,
//     scroll, key, text, and keyframe requests.
//
// Any future wire-format adjustment against a live Argent Cloud runner (for
// example, a different WebSocket path, subprotocol, binary packet header, or
// control JSON schema) is isolated to this file.

// StreamConfig carries everything a StreamDialer needs to attach to a remote
// Argent Cloud iOS simulator stream.
type StreamConfig struct {
	LeaseID   string
	UDID      string
	StreamURL string
	ViewerURL string
	APIKey    string
	Name      string
	Options   target.Options
	Width     int
	Height    int
}

// InputEvent is one control message sent from loupe to the remote Argent Cloud
// simulator runner over ViewerStream.
type InputEvent struct {
	Type      string  `json:"type"` // "touch", "scroll", "key", "text", "keyframe"
	Action    string  `json:"action,omitempty"`
	PointerID uint64  `json:"pointerId,omitempty"`
	X         int32   `json:"x,omitempty"`
	Y         int32   `json:"y,omitempty"`
	Pressure  float32 `json:"pressure,omitempty"`
	HScroll   float32 `json:"hScroll,omitempty"`
	VScroll   float32 `json:"vScroll,omitempty"`
	Keycode   int32   `json:"keycode,omitempty"`
	Mods      uint8   `json:"mods,omitempty"`
	Text      string  `json:"text,omitempty"`
}

// ViewerStream is the low-level transport connection to an Argent Cloud Viewer
// session. ReadPacket yields raw H.264 Annex B payloads and their presentation
// timestamps; SendInput writes viewer control events to the remote runner.
type ViewerStream interface {
	ReadPacket(ctx context.Context) (payload []byte, pts time.Duration, err error)
	SendInput(ctx context.Context, ev InputEvent) error
	Close() error
}

// StreamDialer opens a ViewerStream for a leased Argent Cloud simulator.
type StreamDialer func(ctx context.Context, cfg StreamConfig) (ViewerStream, error)

const (
	wsReadLimit     = 16 << 20 // 16 MiB, matches Safari's rotation ceiling
	wsWriteTimeout  = 5 * time.Second
	streamQueueSize = 64
)

// WSViewerStream implements ViewerStream over a coder/websocket connection to
// an Argent Cloud Viewer endpoint.
type WSViewerStream struct {
	conn      *websocket.Conn
	startedAt time.Time
	writeMu   sync.Mutex
	closeOnce sync.Once
}

// viewerOrigins lists the hosts the viewer stream may carry the API key to:
// Software Mansion's own (argent.swmansion.com, dashboard.argent.swmansion.com
// and the like). Tests swap in a policy that admits loopback; production
// never does.
var viewerOrigins = cloud.OriginPolicy{Suffixes: []string{"swmansion.com"}}

// DialWebSocketStream is the default StreamDialer. It negotiates the viewer
// WebSocket endpoint and authenticates via the Authorization header.
func DialWebSocketStream(ctx context.Context, cfg StreamConfig) (ViewerStream, error) {
	wsURL, err := resolveViewerWSURL(cfg.StreamURL, cfg.ViewerURL)
	if err != nil {
		return nil, err
	}
	// The API key rides in a header: only send it to Argent's own hosts
	// over TLS, and refuse redirects that change host or drop TLS.
	if err := viewerOrigins.Check(wsURL); err != nil {
		return nil, err
	}
	hdr := make(http.Header)
	if cfg.APIKey != "" {
		hdr.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	if cfg.LeaseID != "" {
		hdr.Set("X-Argent-Lease-ID", cfg.LeaseID)
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: hdr,
		HTTPClient: &http.Client{CheckRedirect: viewerOrigins.CheckRedirect},
	})
	if err != nil {
		return nil, fmt.Errorf("argent viewer dial %s: %s", target.RedactURL(wsURL), cloud.Sanitize(redactSecrets(err.Error(), cfg.APIKey), cfg.APIKey))
	}
	conn.SetReadLimit(wsReadLimit)
	return &WSViewerStream{
		conn:      conn,
		startedAt: time.Now(),
	}, nil
}

// resolveViewerWSURL derives a ws:// or wss:// endpoint from StreamURL (when
// provided) or ViewerURL.
func resolveViewerWSURL(streamURL, viewerURL string) (string, error) {
	raw := strings.TrimSpace(streamURL)
	derived := false
	if raw == "" {
		raw = strings.TrimSpace(viewerURL)
		derived = true
	}
	if raw == "" {
		return "", errors.New("argent viewer: lease has no stream or viewer URL")
	}
	if err := ValidHTTPOrWSURL(raw); err != nil {
		return "", fmt.Errorf("argent viewer: invalid URL: %w", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("argent viewer: parse URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("argent viewer: unsupported scheme %q", u.Scheme)
	}
	if derived {
		if u.Path == "" || u.Path == "/" {
			u.Path = "/stream"
		} else if !strings.HasSuffix(u.Path, "/stream") {
			u.Path = strings.TrimRight(u.Path, "/") + "/stream"
		}
	}
	return u.String(), nil
}

// ReadPacket reads the next binary H.264 Annex B message from the WebSocket,
// skipping JSON control/keepalive text envelopes.
func (w *WSViewerStream) ReadPacket(ctx context.Context) ([]byte, time.Duration, error) {
	for {
		typ, data, err := w.conn.Read(ctx)
		if err != nil {
			return nil, 0, err
		}
		if typ == websocket.MessageBinary && len(data) > 0 {
			return data, time.Since(w.startedAt), nil
		}
		// Text frames carry optional JSON metadata/ping messages; ignore and
		// keep reading for the next H.264 access unit.
	}
}

// SendInput encodes ev as JSON and writes it as a text message on the viewer
// WebSocket.
func (w *WSViewerStream) SendInput(ctx context.Context, ev InputEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("argent viewer encode input: %w", err)
	}
	wctx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return w.conn.Write(wctx, websocket.MessageText, b)
}

// Close closes the underlying WebSocket connection cleanly.
func (w *WSViewerStream) Close() error {
	var err error
	w.closeOnce.Do(func() {
		err = w.conn.Close(websocket.StatusNormalClosure, "closed")
	})
	return err
}

// argentStream bridges a ViewerStream into Loupe's target.Stream,
// target.TextTyper, and target.InputReporter interfaces.
type argentStream struct {
	vs      ViewerStream
	owner   *Target
	now     func() time.Time
	frames  chan target.Frame
	ctx     context.Context
	cancel  context.CancelFunc
	stopped chan struct{}

	metaMu sync.RWMutex
	meta   target.Meta

	errMu sync.Mutex
	err   error

	closeOnce  sync.Once
	detachOnce sync.Once
	closing    atomic.Bool
}

var (
	_ target.Stream        = (*argentStream)(nil)
	_ target.TextTyper     = (*argentStream)(nil)
	_ target.InputReporter = (*argentStream)(nil)
)

func newArgentStream(vs ViewerStream, owner *Target, name string, initW, initH int, now func() time.Time) *argentStream {
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &argentStream{
		vs:      vs,
		owner:   owner,
		now:     now,
		frames:  make(chan target.Frame, streamQueueSize),
		ctx:     ctx,
		cancel:  cancel,
		stopped: make(chan struct{}),
		meta: target.Meta{
			Codec:  "h264",
			Width:  initW,
			Height: initH,
			Name:   name,
		},
	}
	go s.pump()
	return s
}

func (s *argentStream) Meta() target.Meta {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.meta
}

func (s *argentStream) Frames() <-chan target.Frame {
	return s.frames
}

func (s *argentStream) AcceptsInput() bool {
	return true
}

func (s *argentStream) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *argentStream) setErr(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

// detach removes the stream from its owner, so input stops going to a stream
// that can no longer carry it. It runs once, from whichever of Close and the
// reader's exit comes first, and neither waits on the other.
func (s *argentStream) detach() {
	s.detachOnce.Do(func() {
		if s.owner != nil {
			s.owner.forgetStream(s)
		}
	})
}

// Close ends the stream. It cancels the reader and closes the connection,
// which unblocks a read in flight, and returns without waiting for the reader
// to finish: the frame channel closes when it does.
func (s *argentStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		s.cancel()
		closeErr = s.vs.Close()
	})
	s.detach()
	return closeErr
}

// pump reads raw H.264 Annex B packets from ViewerStream and forwards
// pictures on s.frames.
//
// Parameter sets are cached one by one, since a server may send the SPS and
// the PPS in separate messages. They are not forwarded as they arrive: a
// Config frame carries both, [SPS][PPS], and goes out immediately before each
// IDR keyframe, once both are known. Only packets that carry a VCL NAL (types
// 1..5) become picture frames; an access-unit delimiter or SEI on its own is
// not a sample.
func (s *argentStream) pump() {
	defer close(s.stopped)
	defer close(s.frames)
	// A reader that exits for any reason, a remote EOF included, leaves the
	// owner's stream list so input falls back to the CLI instead of going to
	// a dead stream.
	defer s.detach()

	var lastSPS, lastPPS []byte

	for {
		payload, pts, err := s.vs.ReadPacket(s.ctx)
		if err != nil {
			if !s.closing.Load() && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				s.setErr(err)
			}
			return
		}
		if len(payload) == 0 {
			continue
		}
		captured := s.now()

		var (
			newSPS  bool
			hasVCL  bool
			hasIDR  bool
			picture []byte
		)
		h264.SplitAnnexB(payload, func(nal []byte) {
			switch t := h264.Type(nal); {
			case t == h264.NALSPS:
				if !bytes.Equal(lastSPS, nal) {
					lastSPS = append([]byte(nil), nal...)
					newSPS = true
				}
			case t == h264.NALPPS:
				if !bytes.Equal(lastPPS, nal) {
					lastPPS = append([]byte(nil), nal...)
				}
			default:
				if t >= h264.NALSlice && t <= h264.NALIDR {
					hasVCL = true
					if t == h264.NALIDR {
						hasIDR = true
					}
				}
				picture = append(picture, 0, 0, 0, 1)
				picture = append(picture, nal...)
			}
		})

		// Update Meta dimensions before emitting Config so the session reads
		// the updated picture geometry when it sees the Config frame.
		if newSPS {
			if w, h, dimErr := h264.SPSDimensions(lastSPS); dimErr == nil && w > 0 && h > 0 {
				s.metaMu.Lock()
				s.meta.Width = w
				s.meta.Height = h
				s.metaMu.Unlock()
			}
		}
		if !hasVCL {
			continue
		}

		if hasIDR && len(lastSPS) > 0 && len(lastPPS) > 0 {
			cfg := make([]byte, 0, 8+len(lastSPS)+len(lastPPS))
			cfg = append(cfg, 0, 0, 0, 1)
			cfg = append(cfg, lastSPS...)
			cfg = append(cfg, 0, 0, 0, 1)
			cfg = append(cfg, lastPPS...)
			if !s.emit(target.Frame{
				PTS:      pts,
				Config:   true,
				Data:     cfg,
				Captured: captured,
			}) {
				return
			}
		}
		if !s.emit(target.Frame{
			PTS:      pts,
			Key:      hasIDR,
			Data:     picture,
			Captured: captured,
		}) {
			return
		}
	}
}

func (s *argentStream) emit(f target.Frame) bool {
	select {
	case s.frames <- f:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *argentStream) Touch(t target.Touch) error {
	if s.closing.Load() {
		return errors.New("argent: stream closed")
	}
	action := touchActionName(t.Action)
	if action == "" {
		return nil
	}
	pressure := t.Pressure
	if t.Action == target.TouchDown && pressure <= 0 {
		pressure = 1
	}
	return s.vs.SendInput(s.ctx, InputEvent{
		Type:      "touch",
		Action:    action,
		PointerID: t.PointerID,
		X:         t.X,
		Y:         t.Y,
		Pressure:  pressure,
	})
}

func (s *argentStream) Scroll(sc target.Scroll) error {
	if s.closing.Load() {
		return errors.New("argent: stream closed")
	}
	return s.vs.SendInput(s.ctx, InputEvent{
		Type:    "scroll",
		X:       sc.X,
		Y:       sc.Y,
		HScroll: sc.HScroll,
		VScroll: sc.VScroll,
	})
}

func (s *argentStream) Key(k target.Key) error {
	if s.closing.Load() {
		return errors.New("argent: stream closed")
	}
	action := "down"
	if k.Action == target.KeyUp {
		action = "up"
	}
	return s.vs.SendInput(s.ctx, InputEvent{
		Type:    "key",
		Action:  action,
		Keycode: k.Keycode,
		Mods:    uint8(k.Mods),
	})
}

func (s *argentStream) Text(str string) error {
	if s.closing.Load() {
		return errors.New("argent: stream closed")
	}
	if str == "" {
		return nil
	}
	return s.vs.SendInput(s.ctx, InputEvent{
		Type: "text",
		Text: str,
	})
}

func (s *argentStream) RequestKeyframe() error {
	if s.closing.Load() {
		return errors.New("argent: stream closed")
	}
	return s.vs.SendInput(s.ctx, InputEvent{
		Type: "keyframe",
	})
}

func touchActionName(a target.TouchAction) string {
	switch a {
	case target.TouchDown:
		return "down"
	case target.TouchUp:
		return "up"
	case target.TouchMove:
		return "move"
	case target.TouchCancel:
		return "cancel"
	default:
		return ""
	}
}
