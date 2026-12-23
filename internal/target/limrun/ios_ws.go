package limrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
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

// IOSConn is the minimal WebSocket connection used by IOSTarget. Both of its
// sockets carry JSON text frames only: control requests and replies on the
// instance's /signaling socket, WebRTC signaling on endpointWebSocketUrl (see
// ios_rtc.go). Production uses DialWSConn; tests inject an in-memory
// implementation.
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

// streamOrigins lists the Limrun hosts a viewer or console URL may point at.
// It also bounds the control token: instanceOrigin requires the apiUrl host to
// fall under these suffixes before narrowing the policy to that one host, so a
// foreign hostname the API returns never receives the token. Tests swap in a
// policy that admits loopback, and instanceOrigin honours that flag;
// production never sets it.
var streamOrigins = cloud.OriginPolicy{Suffixes: []string{"limrun.com", "limrun.app", "limrun.net", "limrun.dev"}}

// dialTransport is the round tripper DialWSConn dials through. Nil (the
// default transport) in production; a test sets one to observe whether a
// request was ever made.
var dialTransport http.RoundTripper

// DialWSConn opens the instance's control socket.
//
// endpoint is `<status.apiUrl>/signaling` as wss, and the credential is the
// `token` query parameter, exactly as the Limrun SDK dials it (no
// Authorization header). Because the token is in the URL, it is scrubbed from
// every error this returns, raw and percent-encoded, since the websocket
// library and net/http put the request URL into their errors.
func DialWSConn(ctx context.Context, endpoint, token string) (IOSConn, error) {
	if endpoint == "" {
		return nil, errors.New("limrun: missing iOS stream endpoint")
	}
	pol, err := instanceOrigin(endpoint)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("limrun: unparsable iOS stream endpoint")
	}
	if token != "" {
		q := u.Query()
		q.Set("token", token)
		u.RawQuery = q.Encode()
	}
	opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: dialTransport, CheckRedirect: pol.CheckRedirect}}
	conn, _, err := websocket.Dial(ctx, u.String(), opts)
	if err != nil {
		return nil, fmt.Errorf("limrun: dial iOS stream: %s", scrubToken(err.Error(), token))
	}
	conn.SetReadLimit(16 << 20)
	return &wsConnAdapter{conn: conn}, nil
}

// scrubToken redacts the token in the forms it takes in a URL error: raw,
// query-escaped and path-escaped, then any remaining URL.
func scrubToken(s, token string) string {
	var secrets []string
	if token != "" {
		secrets = []string{token, url.QueryEscape(token), url.PathEscape(token)}
	}
	return cloud.Sanitize(redactSecrets(s, secrets...), secrets...)
}

// ---- Control protocol ----
//
// Frames are JSON text messages {"type": T, "id": ID, ...fields}. The server
// answers each with a frame carrying the same id; `error` is a string (or an
// object with a message) and performActions replies carry a per-action
// results[] that may hold errors of their own. This is the wire format of the
// Limrun Go SDK (limrun-inc/go-sdk, websocket.go and actions.go). The one
// thing it does NOT carry is video.

const (
	msgPerformActions = "performActions"
	msgDeviceInfo     = "deviceInfo"

	// iosCallTimeout is the SDK's default per-request timeout.
	iosCallTimeout = 30 * time.Second
	// maxPendingPosts bounds the bookkeeping for requests whose reply nobody
	// waits on (viewer touches), so a server that never replies cannot grow it.
	maxPendingPosts = 256
	// iosScrollUnit is how many points one wheel notch is worth.
	iosScrollUnit = 100.0
)

// wsReply is the union of the reply fields loupe reads.
type wsReply struct {
	Type    string           `json:"type"`
	ID      string           `json:"id"`
	Error   json.RawMessage  `json:"error"`
	Code    string           `json:"code"`
	Written string           `json:"written"`
	Results []wsActionResult `json:"results"`

	// deviceInfo: the size in points and the interface orientation.
	ScreenWidth  float64 `json:"screenWidth"`
	ScreenHeight float64 `json:"screenHeight"`
	Orientation  string  `json:"orientation"`
	// DisplayWidth and DisplayHeight are in points too, but follow the
	// orientation; they are preferred over ScreenWidth and ScreenHeight.
	DisplayWidth  float64 `json:"displayWidth"`
	DisplayHeight float64 `json:"displayHeight"`
}

type wsActionResult struct {
	Type    string `json:"type"`
	Error   string `json:"error"`
	Code    string `json:"code"`
	Written string `json:"written"`
}

// commandError is a request the instance rejected. Written is "none" when
// nothing reached the app (a retry cannot double typed text) and "unknown"
// when input had started.
type commandError struct {
	Message string
	Code    string
	Written string
}

func (e *commandError) Error() string {
	msg := e.Message
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	return msg
}

// errorText reads the `error` field in either of its two shapes.
func errorText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Message != "" {
		return o.Message
	}
	return "request failed"
}

// failure is the error a reply carries: its own, else the first failing
// action's. A performActions batch stops at the first failure.
func (r wsReply) failure(token string) error {
	if msg := errorText(r.Error); msg != "" {
		return &commandError{Message: cloud.Sanitize(msg, token), Code: r.Code, Written: r.Written}
	}
	for _, res := range r.Results {
		if res.Error != "" {
			return &commandError{Message: cloud.Sanitize(res.Type+": "+res.Error, token), Code: res.Code, Written: res.Written}
		}
	}
	if r.Type == "error" {
		return &commandError{Message: "request failed", Code: r.Code}
	}
	return nil
}

type pendingResult struct {
	reply wsReply
	err   error
}

// pendingReq is a request awaiting its reply. ch is nil for a post: nobody
// waits, and a failing reply is traced instead.
type pendingReq struct {
	ch chan pendingResult
	op string
	at time.Time
}

// errStreamNotSent marks an error from a stream that had already ended before
// the request reached the wire, so the request can safely be sent another way.
var errStreamNotSent = errors.New("request not sent")

func newReqID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// iosStream is a live control session over the instance's signaling socket,
// and the carrier for video if the server sends any on it (see VIDEO).
type iosStream struct {
	conn      IOSConn
	owner     *IOSTarget
	now       func() time.Time
	startedAt time.Time
	token     string

	// controlOnly marks a connection opened for one request: binary frames
	// are dropped instead of queued, so a reply is never stuck behind video.
	controlOnly bool

	ctx    context.Context
	cancel context.CancelFunc

	frames  chan target.Frame
	stopped chan struct{}

	writeMu sync.Mutex

	// touchMu guards the one finger the wire carries: hasTouch is set while
	// it is down, and touchID is the viewer pointer that put it there. It is
	// held across the send so a down, its moves and its up reach the
	// instance in the order they were accepted.
	touchMu  sync.Mutex
	hasTouch bool
	touchID  uint64

	mu      sync.Mutex
	meta    target.Meta
	closed  bool
	dead    bool // readLoop has ended; no reply can arrive
	err     error
	pending map[string]*pendingReq

	closeOnce sync.Once

	// video is the WebRTC receiver feeding this stream, if one started.
	// videoMu orders its pictures against each other; the parameter-set
	// caches below are only touched under it or by readLoop.
	video   *rtcReceiver
	videoMu sync.Mutex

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
	iosFrameBuffer  = 64
	iosWriteTimeout = 10 * time.Second
	// Android keycodes the viewer sends for the keys iOS can press.
	keycodeEnter     = 66
	keycodeBackspace = 67
	keycodeTab       = 61
	keycodeEscape    = 111
)

func newIOSStream(conn IOSConn, owner *IOSTarget, meta target.Meta, token string, nowFn func() time.Time) *iosStream {
	return newStream(conn, owner, meta, token, nowFn, false)
}

// newStream starts the read loop. controlOnly is fixed before it starts so the
// loop never races a later write to the field.
func newStream(conn IOSConn, owner *IOSTarget, meta target.Meta, token string, nowFn func() time.Time, controlOnly bool) *iosStream {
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
		pending:   map[string]*pendingReq{},

		controlOnly: controlOnly,
	}
	go s.readLoop()
	if !controlOnly {
		go s.keepAlive()
	}
	return s
}

func (s *iosStream) Meta() target.Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta
}

func (s *iosStream) Frames() <-chan target.Frame { return s.frames }

func (s *iosStream) AcceptsInput() bool { return true }

// ended reports whether the stream can no longer carry a request.
func (s *iosStream) ended() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dead || s.closed
}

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
		v := s.video
		s.mu.Unlock()
		s.cancel()
		closeErr = s.conn.Close()
		if v != nil {
			_ = v.Close()
		}
	})
	<-s.stopped
	return closeErr
}

// write sends one frame.
func (s *iosStream) write(id, typ string, fields map[string]any) error {
	msg := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		msg[k] = v
	}
	msg["type"], msg["id"] = typ, id
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return fmt.Errorf("limrun: iOS stream closed: %w", errStreamNotSent)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(s.ctx, iosWriteTimeout)
	defer cancel()
	if err := s.conn.Write(wctx, WSMessageText, b); err != nil {
		return fmt.Errorf("limrun: write control message: %s", scrubToken(err.Error(), s.token))
	}
	return nil
}

// register records a request so its reply can be matched by id. A post that
// would push the table past maxPendingPosts first evicts stale posts and, if
// that frees nothing, goes untracked.
func (s *iosStream) register(id string, p *pendingReq) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return fmt.Errorf("limrun: iOS stream is closed: %w", errStreamNotSent)
	}
	if p.ch == nil && len(s.pending) >= maxPendingPosts {
		cutoff := s.now().Add(-iosCallTimeout)
		for k, v := range s.pending {
			if v.ch == nil && v.at.Before(cutoff) {
				delete(s.pending, k)
			}
		}
		if len(s.pending) >= maxPendingPosts {
			return nil
		}
	}
	p.at = s.now()
	s.pending[id] = p
	return nil
}

func (s *iosStream) forget(id string) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

// call sends a request and waits for the reply with its id, returning the
// reply's error when it carries one.
func (s *iosStream) call(ctx context.Context, typ string, fields map[string]any) (wsReply, error) {
	id := newReqID()
	ch := make(chan pendingResult, 1)
	if err := s.register(id, &pendingReq{ch: ch, op: typ}); err != nil {
		return wsReply{}, err
	}
	if err := s.write(id, typ, fields); err != nil {
		s.forget(id)
		return wsReply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, iosCallTimeout)
	defer cancel()
	select {
	case res := <-ch:
		return res.reply, res.err
	case <-ctx.Done():
		s.forget(id)
		return wsReply{}, fmt.Errorf("limrun: %s: %w", typ, ctx.Err())
	case <-s.ctx.Done():
		s.forget(id)
		return wsReply{}, errors.New("limrun: iOS stream closed")
	}
}

// post sends a request nobody waits on, for viewer touches that must not
// block on a round trip. A failing reply is traced.
func (s *iosStream) post(typ string, fields map[string]any) error {
	id := newReqID()
	if err := s.register(id, &pendingReq{op: typ}); err != nil {
		return err
	}
	if err := s.write(id, typ, fields); err != nil {
		s.forget(id)
		return err
	}
	return nil
}

// resolve hands a reply to whoever sent the request. It reports whether the
// id was known.
func (s *iosStream) resolve(r wsReply) bool {
	s.mu.Lock()
	p, ok := s.pending[r.ID]
	if ok {
		delete(s.pending, r.ID)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	err := r.failure(s.token)
	if p.ch != nil {
		p.ch <- pendingResult{reply: r, err: err}
		return true
	}
	if err != nil {
		s.traceErr(p.op, err.Error())
	}
	return true
}

// failPending ends every waiting call once no reply can arrive.
func (s *iosStream) failPending(err error) {
	s.mu.Lock()
	s.dead = true
	pend := s.pending
	s.pending = map[string]*pendingReq{}
	s.mu.Unlock()
	for _, p := range pend {
		if p.ch != nil {
			p.ch <- pendingResult{err: err}
		}
	}
}

func (s *iosStream) traceErr(op, msg string) {
	if s.owner == nil || s.owner.trace == nil || msg == "" {
		return
	}
	s.owner.trace(map[string]any{
		"kind":     "cloud",
		"provider": "limrun",
		"op":       "ios-ws-error",
		"request":  op,
		"err":      scrubToken(msg, s.token),
	})
}

// perform runs a batch of actions and waits for the result.
func (s *iosStream) perform(ctx context.Context, actions ...map[string]any) error {
	_, err := s.call(ctx, msgPerformActions, map[string]any{"actions": actions})
	return err
}

// performAsync sends a batch without waiting.
func (s *iosStream) performAsync(actions ...map[string]any) error {
	return s.post(msgPerformActions, map[string]any{"actions": actions})
}

// deviceInfo asks for the screen size in points and the orientation.
func (s *iosStream) deviceInfo(ctx context.Context) (wsReply, error) {
	return s.call(ctx, msgDeviceInfo, nil)
}

// Touch maps a viewer pointer onto touchDown/touchMove/touchUp. The wire
// carries one touch, so it follows the first pointer that goes down, by
// whatever id the viewer gave it (the web viewer numbers pointers from 1),
// and ignores every other pointer until that one lifts. A cancel lifts.
func (s *iosStream) Touch(t target.Touch) error {
	var typ string
	switch t.Action {
	case target.TouchDown, target.TouchMove, target.TouchUp, target.TouchCancel:
	default:
		return fmt.Errorf("limrun: unsupported touch action %d", t.Action)
	}
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	switch t.Action {
	case target.TouchDown:
		if s.hasTouch {
			return nil // a second finger: multi-touch is not supported
		}
		s.hasTouch, s.touchID = true, t.PointerID
		typ = "touchDown"
	case target.TouchMove:
		if !s.hasTouch || t.PointerID != s.touchID {
			return nil
		}
		typ = "touchMove"
	default: // TouchUp, TouchCancel
		if !s.hasTouch || t.PointerID != s.touchID {
			return nil
		}
		s.hasTouch = false
		typ = "touchUp"
	}
	x, y := s.point(int(t.X), int(t.Y))
	return s.performAsync(map[string]any{"type": typ, "x": x, "y": y})
}

// Scroll turns a wheel event into one scroll action on its dominant axis.
func (s *iosStream) Scroll(sc target.Scroll) error {
	dir, amount := "", 0.0
	switch {
	case sc.VScroll == 0 && sc.HScroll == 0:
		return nil
	case math.Abs(float64(sc.VScroll)) >= math.Abs(float64(sc.HScroll)):
		// Positive is the wheel moving away from the user, which shows
		// what is above, as in scrcpy's scroll message. UNVERIFIED: the
		// meaning of Limrun's "up" and "down" is not documented.
		dir, amount = "down", -float64(sc.VScroll)
		if sc.VScroll > 0 {
			dir, amount = "up", float64(sc.VScroll)
		}
	default:
		dir, amount = "left", -float64(sc.HScroll)
		if sc.HScroll > 0 {
			dir, amount = "right", float64(sc.HScroll)
		}
	}
	x, y := s.point(int(sc.X), int(sc.Y))
	return s.performAsync(map[string]any{
		"type":       "scroll",
		"direction":  dir,
		"pixels":     math.Max(1, math.Round(amount*iosScrollUnit)),
		"coordinate": []float64{x, y},
	})
}

// point converts stream-pixel coordinates to points, as a fraction of the
// frame the viewer is looking at (this stream's own size, not the native one).
func (s *iosStream) point(x, y int) (float64, float64) {
	if s.owner == nil {
		return float64(x), float64(y)
	}
	m := s.Meta()
	return s.owner.streamPoint(x, y, m.Width, m.Height)
}

// Key sends a key. Home and lock are hardware buttons; enter, backspace, tab
// and escape are key presses, sent on key-down only (there is no held-key
// action). The volume keys and app switcher have no known button name on
// iOS, so they are refused instead of guessed.
func (s *iosStream) Key(k target.Key) error {
	acts, err := keyActions(int(k.Keycode), k.Mods.Names(), k.Action == target.KeyUp)
	if err != nil {
		return err
	}
	if len(acts) == 0 {
		return nil
	}
	return s.performAsync(acts...)
}

// keyActions is the action list for one key edge. For buttons, up is the
// release; for key presses it is empty, since the press is a single action
// sent on key-down.
func keyActions(keycode int, mods []string, up bool) ([]map[string]any, error) {
	if b, ok := iosButtonName(keycode); ok {
		typ := "buttonDown"
		if up {
			typ = "buttonUp"
		}
		return []map[string]any{{"type": typ, "button": b}}, nil
	}
	name, ok := iosKeyName(keycode)
	if !ok {
		return nil, fmt.Errorf("limrun: keycode %d not supported on iOS: %w", keycode, target.ErrNoControl)
	}
	if up {
		return nil, nil
	}
	a := map[string]any{"type": "pressKey", "key": name}
	if len(mods) > 0 {
		a["modifiers"] = mods
	}
	return []map[string]any{a}, nil
}

// pressActions is a full press: down and up for a button, one pressKey.
func pressActions(keycode int) ([]map[string]any, error) {
	down, err := keyActions(keycode, nil, false)
	if err != nil {
		return nil, err
	}
	up, _ := keyActions(keycode, nil, true)
	return append(down, up...), nil
}

// Text types into the focused field and waits, so a rejected write is
// reported to the caller.
func (s *iosStream) Text(text string) error {
	if text == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.ctx, iosCallTimeout)
	defer cancel()
	if err := s.perform(ctx, map[string]any{"type": "typeText", "text": text}); err != nil {
		return redactTextError(err, text)
	}
	return nil
}

// RequestKeyframe asks the video receiver for a fresh picture; without one it
// does nothing, since the control protocol has no keyframe request.
func (s *iosStream) RequestKeyframe() error {
	s.mu.Lock()
	v := s.video
	s.mu.Unlock()
	if v == nil {
		return nil
	}
	return v.RequestKeyframe()
}

// attachVideo records the receiver so Close stops it and RequestKeyframe
// reaches it. It reports false if the stream closed first.
func (s *iosStream) attachVideo(r *rtcReceiver) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.video = r
	return true
}

// fail ends the stream with err unless it already ended.
func (s *iosStream) fail(err error) {
	s.mu.Lock()
	if !s.closed && s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	s.cancel()
}

// feedVideo takes one access unit from the receiver.
func (s *iosStream) feedVideo(au []byte, _ uint32) bool {
	s.videoMu.Lock()
	defer s.videoMu.Unlock()
	return s.handleVideoPayload(au)
}

// keepAlive tells the instance a viewer is attached, as the SDK's signaling
// transport does, until the stream ends.
func (s *iosStream) keepAlive() {
	t := time.NewTicker(rtcKeepAliveEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := s.write(newReqID(), "keepAlive", nil); err != nil {
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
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
	defer s.failPending(errors.New("limrun: iOS stream closed"))

	for {
		mt, data, err := s.conn.Read(s.ctx)
		if err != nil {
			s.mu.Lock()
			if !s.closed && s.err == nil {
				s.err = fmt.Errorf("limrun: iOS stream read: %s", scrubToken(err.Error(), s.token))
			}
			s.mu.Unlock()
			return
		}
		switch mt {
		case WSMessageBinary:
			if s.controlOnly {
				continue
			}
			if !s.handleVideoPayload(data) {
				return
			}
		case WSMessageText:
			s.handleTextPayload(data)
		}
	}
}

func (s *iosStream) handleTextPayload(data []byte) {
	var r wsReply
	if err := json.Unmarshal(data, &r); err != nil {
		return
	}
	if r.ID != "" && s.resolve(r) {
		return
	}
	// An unsolicited frame: nothing was waiting for it.
	if r.Type == "error" {
		s.traceErr("unsolicited", errorText(r.Error))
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
		s.owner.noteStreamSize(w, h, scale)
	}
}

// ---- VIDEO ----
//
// The control socket carries no video. Frames arrive over WebRTC, negotiated
// on the instance's endpointWebSocketUrl with its streamToken (ios_rtc.go,
// observed against a live lim 0.78 iOS instance). The receiver reassembles
// RTP into Annex B access units and hands them to feedVideo, which lands here.
// The binary-frame path below is kept because handleVideoPayload is the one
// place that classifies H.264 for the stream, whatever carried it.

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

// iosButtonName maps a viewer keycode to a hardware button. The SDK lists
// home, lock, side, applePay and softwareKeyboard; only the first two have a
// counterpart among the keycodes a viewer sends.
func iosButtonName(keycode int) (string, bool) {
	switch keycode {
	case target.KeycodeHome:
		return "home", true
	case target.KeycodePower:
		return "lock", true
	}
	return "", false
}

// iosKeyName maps a viewer keycode to the key name `pressKey` takes. The CLI
// documents "enter" and "backspace"; "tab" and "escape" are the same style
// and UNVERIFIED.
func iosKeyName(keycode int) (string, bool) {
	switch keycode {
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
