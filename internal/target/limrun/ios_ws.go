package limrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/target"
)

// WSMessageType mirrors WebSocket frame types so callers and unit tests do not
// need to import the underlying WebSocket library.
type WSMessageType int

const (
	WSMessageText   WSMessageType = 1
	WSMessageBinary WSMessageType = 2
)

// IOSConn is the minimal multiplexed WebSocket connection used by IOSTarget for
// H.264 video frames (binary messages) and JSON control commands (text messages).
// Production uses DialWSConn; tests inject an in-memory implementation.
type IOSConn interface {
	Read(ctx context.Context) (WSMessageType, []byte, error)
	Write(ctx context.Context, typ WSMessageType, data []byte) error
	Close() error
}

// wsConnAdapter adapts *websocket.Conn to IOSConn.
type wsConnAdapter struct {
	conn *websocket.Conn
}

func (a *wsConnAdapter) Read(ctx context.Context) (WSMessageType, []byte, error) {
	mt, data, err := a.conn.Read(ctx)
	if err != nil {
		return 0, nil, err
	}
	if mt == websocket.MessageBinary {
		return WSMessageBinary, data, nil
	}
	return WSMessageText, data, nil
}

func (a *wsConnAdapter) Write(ctx context.Context, typ WSMessageType, data []byte) error {
	mt := websocket.MessageText
	if typ == WSMessageBinary {
		mt = websocket.MessageBinary
	}
	return a.conn.Write(ctx, mt, data)
}

func (a *wsConnAdapter) Close() error {
	return a.conn.Close(websocket.StatusNormalClosure, "closed")
}

// streamOrigins lists the hosts the iOS stream token may be sent to. Tests
// swap in a policy that admits loopback; production never does.
var streamOrigins = cloud.OriginPolicy{Suffixes: []string{"limrun.com", "limrun.app", "limrun.net", "limrun.dev"}}

// DialWSConn opens a multiplexed WebSocket connection to a Limrun iOS worker.
func DialWSConn(ctx context.Context, endpoint, token string) (IOSConn, error) {
	if endpoint == "" {
		return nil, errors.New("limrun: missing iOS stream endpoint")
	}
	// The token rides in a header: only send it to Limrun's own hosts over
	// TLS, and refuse redirects that change host or drop TLS.
	if err := streamOrigins.Check(endpoint); err != nil {
		return nil, err
	}
	opts := &websocket.DialOptions{HTTPClient: &http.Client{CheckRedirect: streamOrigins.CheckRedirect}}
	if token != "" {
		opts.HTTPHeader = http.Header{
			"Authorization": []string{"Bearer " + token},
		}
	}
	conn, _, err := websocket.Dial(ctx, endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("limrun: dial iOS stream: %s", cloud.Sanitize(redactSecrets(err.Error(), token), token))
	}
	conn.SetReadLimit(16 << 20)
	return &wsConnAdapter{conn: conn}, nil
}

// Control messages sent over the multiplexed iOS WebSocket.
type wsStreamStartMsg struct {
	Type    string `json:"type"`
	Codec   string `json:"codec,omitempty"`
	MaxSize int    `json:"maxSize,omitempty"`
	MaxFPS  int    `json:"maxFps,omitempty"`
	BitRate int    `json:"bitRate,omitempty"`
}

type wsTouchMsg struct {
	Type      string  `json:"type"`
	Action    string  `json:"action"`
	PointerID uint64  `json:"pointerId"`
	X         int32   `json:"x"`
	Y         int32   `json:"y"`
	Pressure  float32 `json:"pressure,omitempty"`
}

type wsScrollMsg struct {
	Type string  `json:"type"`
	X    int32   `json:"x"`
	Y    int32   `json:"y"`
	DX   float32 `json:"dx"`
	DY   float32 `json:"dy"`
}

type wsKeyMsg struct {
	Type      string   `json:"type"`
	Action    string   `json:"action"`
	Key       string   `json:"key,omitempty"`
	Keycode   int32    `json:"keycode,omitempty"`
	Modifiers []string `json:"modifiers,omitempty"`
}

type wsTextMsg struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wsTapMsg struct {
	Type string `json:"type"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
}

type wsSwipeMsg struct {
	Type       string `json:"type"`
	X1         int    `json:"x1"`
	Y1         int    `json:"y1"`
	X2         int    `json:"x2"`
	Y2         int    `json:"y2"`
	DurationMs int    `json:"durationMs,omitempty"`
}

type wsKeyframeMsg struct {
	Type string `json:"type"`
}

type wsInboundMsg struct {
	Type    string  `json:"type"`
	Width   int     `json:"width,omitempty"`
	Height  int     `json:"height,omitempty"`
	Scale   float64 `json:"scale,omitempty"`
	Message string  `json:"message,omitempty"`
}

// iosStream is a live H.264 video and control session over Limrun's multiplexed
// iOS WebSocket.
type iosStream struct {
	conn      IOSConn
	owner     *IOSTarget
	now       func() time.Time
	startedAt time.Time
	token     string

	ctx    context.Context
	cancel context.CancelFunc

	frames  chan target.Frame
	stopped chan struct{}

	writeMu sync.Mutex

	mu     sync.Mutex
	meta   target.Meta
	closed bool
	err    error

	closeOnce sync.Once

	// Latest parameter sets seen on the wire, and the combined config last
	// emitted. Only readLoop touches them.
	sps, pps, cfgSent []byte
}

var (
	_ target.Stream        = (*iosStream)(nil)
	_ target.TextTyper     = (*iosStream)(nil)
	_ target.InputReporter = (*iosStream)(nil)
)

const (
	iosFrameBuffer   = 64
	iosWriteTimeout  = 10 * time.Second
	keycodeEnter     = 66
	keycodeBackspace = 67
	keycodeTab       = 61
	keycodeEscape    = 111
)

func newIOSStream(conn IOSConn, owner *IOSTarget, meta target.Meta, token string, nowFn func() time.Time) *iosStream {
	if nowFn == nil {
		nowFn = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &iosStream{
		conn:      conn,
		owner:     owner,
		now:       nowFn,
		startedAt: nowFn(),
		token:     token,
		ctx:       ctx,
		cancel:    cancel,
		frames:    make(chan target.Frame, iosFrameBuffer),
		stopped:   make(chan struct{}),
		meta:      meta,
	}
	go s.readLoop()
	return s
}

func (s *iosStream) Meta() target.Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

func (s *iosStream) Frames() <-chan target.Frame { return s.frames }

func (s *iosStream) AcceptsInput() bool { return true }

func (s *iosStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *iosStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.owner != nil {
			s.owner.forgetStream(s)
		}
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancel()
		closeErr = s.conn.Close()
	})
	<-s.stopped
	return closeErr
}

func (s *iosStream) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("limrun: iOS stream closed")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(s.ctx, iosWriteTimeout)
	defer cancel()
	if err := s.conn.Write(wctx, WSMessageText, b); err != nil {
		return fmt.Errorf("limrun: write control message: %s", redactSecrets(err.Error(), s.token))
	}
	return nil
}

func (s *iosStream) Touch(t target.Touch) error {
	var action string
	switch t.Action {
	case target.TouchDown:
		action = "down"
	case target.TouchUp:
		action = "up"
	case target.TouchMove:
		action = "move"
	case target.TouchCancel:
		action = "cancel"
	default:
		return fmt.Errorf("limrun: unsupported touch action %d", t.Action)
	}
	pressure := t.Pressure
	if t.Action == target.TouchDown && pressure <= 0 {
		pressure = 1
	}
	return s.sendJSON(wsTouchMsg{
		Type:      "touch",
		Action:    action,
		PointerID: t.PointerID,
		X:         s.toPoints(t.X),
		Y:         s.toPoints(t.Y),
		Pressure:  pressure,
	})
}

func (s *iosStream) Scroll(sc target.Scroll) error {
	return s.sendJSON(wsScrollMsg{
		Type: "scroll",
		X:    s.toPoints(sc.X),
		Y:    s.toPoints(sc.Y),
		DX:   sc.HScroll,
		DY:   sc.VScroll,
	})
}

func (s *iosStream) Key(k target.Key) error {
	action := "down"
	if k.Action == target.KeyUp {
		action = "up"
	}
	name, ok := iosKeyName(int(k.Keycode))
	if !ok {
		return fmt.Errorf("limrun: keycode %d not supported on iOS: %w", k.Keycode, target.ErrNoControl)
	}
	return s.sendJSON(wsKeyMsg{
		Type:      "key",
		Action:    action,
		Key:       name,
		Keycode:   k.Keycode,
		Modifiers: k.Mods.Names(),
	})
}

func (s *iosStream) Text(text string) error {
	if text == "" {
		return nil
	}
	if err := s.sendJSON(wsTextMsg{Type: "text", Text: text}); err != nil {
		return redactTextError(err, text)
	}
	return nil
}

func (s *iosStream) RequestKeyframe() error {
	return s.sendJSON(wsKeyframeMsg{Type: "keyframe"})
}

// toPoints converts stream-pixel coordinates to Limrun points.
func (s *iosStream) toPoints(px int32) int32 {
	if s.owner == nil {
		return px
	}
	return int32(s.owner.toPoints(int(px)))
}

// tap and swipe take coordinates already in points.
func (s *iosStream) tap(x, y int) error {
	return s.sendJSON(wsTapMsg{Type: "tap", X: x, Y: y})
}

func (s *iosStream) swipe(x1, y1, x2, y2, ms int) error {
	return s.sendJSON(wsSwipeMsg{Type: "swipe", X1: x1, Y1: y1, X2: x2, Y2: y2, DurationMs: ms})
}

func (s *iosStream) pressKey(keycode int) error {
	if err := s.Key(target.Key{Action: target.KeyDown, Keycode: int32(keycode)}); err != nil {
		return err
	}
	return s.Key(target.Key{Action: target.KeyUp, Keycode: int32(keycode)})
}

func (s *iosStream) readLoop() {
	// Deferred first so it runs last, after stopped is closed: Close waits
	// on stopped, and forgetStream takes the owner's lock, so detaching
	// earlier could deadlock against a closer holding that lock.
	defer func() {
		if s.owner != nil {
			s.owner.forgetStream(s)
		}
	}()
	defer close(s.stopped)
	defer close(s.frames)

	for {
		mt, data, err := s.conn.Read(s.ctx)
		if err != nil {
			s.mu.Lock()
			if !s.closed {
				s.err = fmt.Errorf("limrun: iOS stream read: %s", redactSecrets(err.Error(), s.token))
			}
			s.mu.Unlock()
			return
		}
		switch mt {
		case WSMessageBinary:
			if !s.handleVideoPayload(data) {
				return
			}
		case WSMessageText:
			s.handleTextPayload(data)
		}
	}
}

func (s *iosStream) handleTextPayload(data []byte) {
	var msg wsInboundMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	switch msg.Type {
	case "meta", "screen", "dimensions", "resize":
		if msg.Width > 0 && msg.Height > 0 {
			s.updateDimensions(msg.Width, msg.Height, msg.Scale)
		}
	case "error":
		if s.owner != nil && s.owner.trace != nil && msg.Message != "" {
			s.owner.trace(map[string]any{
				"kind":     "cloud",
				"provider": "limrun",
				"op":       "ios-ws-error",
				"err":      redactSecrets(msg.Message, s.token),
			})
		}
	}
}

func (s *iosStream) updateDimensions(w, h int, scale float64) {
	if w <= 0 || h <= 0 {
		return
	}
	s.mu.Lock()
	s.meta.Width = w
	s.meta.Height = h
	s.mu.Unlock()
	if s.owner != nil {
		s.owner.setDimensions(w, h, scale)
	}
}

// handleVideoPayload classifies an Annex B H.264 payload using internal/h264
// and emits Config (SPS+PPS) and picture (IDR keyframe / delta) frames onto
// s.frames. Returns false if the stream context was cancelled.
//
// Limrun may send the SPS, the PPS and the IDR as separate messages. The
// session caches only the latest Config frame for recordings and late
// viewers, so a lone SPS followed by a lone PPS would leave it holding the
// PPS alone. The latest SPS and PPS are therefore cached here and always
// emitted together as one [SPS][PPS] Config frame, ahead of the picture
// that needs them.
func (s *iosStream) handleVideoPayload(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	now := s.now()
	pts := now.Sub(s.startedAt)
	if pts < 0 {
		pts = 0
	}

	var (
		vclUnits  [][]byte
		hasConfig bool
		hasIDR    bool
		hasVCL    bool
		newSPS    []byte
	)

	h264.SplitAnnexB(data, func(nal []byte) {
		switch h264.Type(nal) {
		case h264.NALSPS:
			hasConfig = true
			newSPS = append([]byte(nil), nal...)
			s.sps = newSPS
		case h264.NALPPS:
			hasConfig = true
			s.pps = append([]byte(nil), nal...)
		case h264.NALIDR:
			hasIDR = true
			hasVCL = true
			vclUnits = append(vclUnits, nal)
		case h264.NALSlice:
			hasVCL = true
			vclUnits = append(vclUnits, nal)
		default:
			if hasVCL {
				vclUnits = append(vclUnits, nal)
			}
		}
	})

	if newSPS != nil {
		if w, h, err := h264.SPSDimensions(newSPS); err == nil && w > 0 && h > 0 {
			s.updateDimensions(w, h, 0)
		}
	}

	// Emit the combined config when both parameter sets are known and it
	// differs from what was last sent, or when an IDR arrives carrying
	// parameter sets of its own.
	if s.sps != nil && s.pps != nil {
		cfg := joinAnnexB([][]byte{s.sps, s.pps})
		if !bytes.Equal(cfg, s.cfgSent) || (hasIDR && hasConfig) {
			s.cfgSent = cfg
			if !s.emit(target.Frame{PTS: pts, Config: true, Data: cfg, Captured: now}) {
				return false
			}
		}
	}
	if !hasVCL {
		return true
	}
	// A payload without parameter sets goes out untouched; one that carried
	// them is rebuilt without, since they went out in the Config frame.
	pic := append([]byte(nil), data...)
	if hasConfig {
		pic = joinAnnexB(vclUnits)
	}
	return s.emit(target.Frame{PTS: pts, Key: hasIDR, Data: pic, Captured: now})
}

func (s *iosStream) emit(f target.Frame) bool {
	select {
	case s.frames <- f:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func joinAnnexB(nals [][]byte) []byte {
	n := 0
	for _, nal := range nals {
		n += 4 + len(nal)
	}
	out := make([]byte, 0, n)
	for _, nal := range nals {
		out = append(out, 0x00, 0x00, 0x00, 0x01)
		out = append(out, nal...)
	}
	return out
}

func iosKeyName(keycode int) (string, bool) {
	switch keycode {
	case target.KeycodeHome:
		return "home", true
	case target.KeycodePower:
		return "lock", true
	case target.KeycodeVolumeUp:
		return "volume_up", true
	case target.KeycodeVolumeDown:
		return "volume_down", true
	case target.KeycodeAppSwitch:
		return "app_switch", true
	case keycodeEnter:
		return "enter", true
	case keycodeBackspace:
		return "backspace", true
	case keycodeTab:
		return "tab", true
	case keycodeEscape:
		return "escape", true
	default:
		return "", false
	}
}
