package limrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// IOSTarget is a Limrun cloud iOS simulator driven over the instance's
// signaling socket (the SDK's JSON request protocol) and `lim ios` commands.
type IOSTarget struct {
	instanceID string
	model      string
	osVersion  string
	// endpoint is `<status.apiUrl>/signaling` as wss; token is status.token,
	// sent as the `token` query parameter.
	endpoint string
	token    string
	// videoEndpoint is `status.endpointWebSocketUrl` as wss and videoToken is
	// status.streamToken: the WebRTC signaling socket (ios_rtc.go). Empty when
	// the instance reported none, which leaves the stream control-only.
	videoEndpoint string
	videoToken    string

	runCLI func(ctx context.Context, env []string, args ...string) ([]byte, error)
	envFn  func() []string
	dial   func(ctx context.Context, endpoint, token string) (IOSConn, error)
	now    func() time.Time
	trace  func(map[string]any)

	mu sync.Mutex
	// width and height are the native device pixels agents address: the size
	// from the create response, refined by a full-resolution screenshot. They
	// are NOT the open stream's size: the stream's picture ramps from a small
	// size to a larger one while it settles, and a space that moved under
	// /api/ui and /api/input would shift every target between two calls. The
	// stream's SPS only flips them when the orientation changes (noteStreamSize).
	// Limrun's touch, scroll and accessibility coordinates are in points, so
	// every coordinate that crosses the boundary is converted per axis with
	// scalesLocked; a viewer's coordinates are in the stream's own pixels and
	// go through streamPoint.
	width, height int
	// ptWidth and ptHeight are the logical size in points, learned from
	// deviceInfo or the accessibility root.
	ptWidth, ptHeight float64
	// scale is the native pixels per point Limrun reported, 0 if unknown. It
	// is only a fallback, used when no point size is known.
	scale float64
	// ptProbed is set once the point size has been requested in the
	// background, so a stream opened before any Inspect still learns it.
	ptProbed bool
	stream   *iosStream
	// nativeTried is when ensureNative last asked for a screenshot, so a
	// broken screenshot path is not retried on every input.
	nativeTried time.Time

	// rtc tunes the WebRTC receiver; zero in production, set by tests.
	rtc rtcSettings

	// keepAliveEvery is the headless keepAlive period; zero means
	// headlessKeepAliveEvery. Set before startKeepAlive.
	keepAliveEvery time.Duration
	kaMu           sync.Mutex
	kaStarted      bool
	kaStopped      bool
	kaCancel       context.CancelFunc
	kaDone         chan struct{}
}

var (
	_ target.Target        = (*IOSTarget)(nil)
	_ target.Describer     = (*IOSTarget)(nil)
	_ target.Actuator      = (*IOSTarget)(nil)
	_ target.ScreenSizer   = (*IOSTarget)(nil)
	_ target.Screenshotter = (*IOSTarget)(nil)
	_ target.Inspector     = (*IOSTarget)(nil)
	_ target.AppInstaller  = (*IOSTarget)(nil)
	_ target.Launcher      = (*IOSTarget)(nil)
	_ target.ButtonPresser = (*IOSTarget)(nil)
)

// ID returns "limrun:<instanceID>".
func (t *IOSTarget) ID() string { return "limrun:" + t.instanceID }

// Kind returns target.KindCloud.
func (t *IOSTarget) Kind() target.Kind { return target.KindCloud }

// Label returns a human-readable name for the simulator.
func (t *IOSTarget) Label() string {
	if strings.TrimSpace(t.model) == "" {
		return "Limrun iOS"
	}
	return "Limrun " + strings.TrimSpace(t.model)
}

func (t *IOSTarget) dialConn(ctx context.Context) (IOSConn, error) {
	dial := t.dial
	if dial == nil {
		dial = DialWSConn
	}
	return dial(ctx, t.endpoint, t.token)
}

// Open dials the signaling socket and returns a live target.Stream. Nothing is
// sent to start a stream: the control protocol has no such request, and
// video is a separate WebRTC session on the instance's stream endpoint, started
// here when the target has one (see startVideo).
func (t *IOSTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	conn, err := t.dialConn(ctx)
	if err != nil {
		return nil, err
	}

	codec := opts.VideoCodec
	if codec == "" {
		codec = "h264"
	}

	t.mu.Lock()
	meta := target.Meta{
		Codec:  codec,
		Width:  t.width,
		Height: t.height,
		Name:   t.Label(),
	}
	t.mu.Unlock()
	s := newIOSStream(conn, t, meta, t.token, t.now)

	// Video is part of what Open promises: a viewer stream with no picture
	// has nothing to show. A failure here ends only this new stream. It does
	// not touch the headless control path (Tap, Swipe, Inspect, Screenshot),
	// which runs over the CLI or a connection of its own while no stream is
	// registered, so t.stream is set only once video is up.
	if t.videoEndpoint != "" {
		r, err := t.startVideo(ctx, s)
		if err != nil {
			t.traceVideo("ios-video-error", err)
			_ = s.Close()
			return nil, err
		}
		go t.watchVideo(s, r)
	} else if t.trace != nil {
		t.trace(map[string]any{"kind": "cloud", "provider": "limrun", "op": "ios-no-video-endpoint"})
	}

	t.mu.Lock()
	t.stream = s
	probe := !t.havePointsLocked() && !t.ptProbed
	if probe {
		t.ptProbed = true
	}
	t.mu.Unlock()
	if probe {
		// Learn the size in points now, so touches from a viewer that never
		// calls Inspect still land where they were aimed.
		go t.learnPoints(s)
	}

	// A previous stream is not closed here. The session swaps in the stream
	// Open returns and then closes the old one itself; closing it first ends
	// the viewer session that is still reading from it.
	return s, nil
}

// startVideo opens the WebRTC receiver for s and attaches it, so its pictures
// feed the stream. It returns once the answer is applied; a later failure
// arrives through watchVideo.
func (t *IOSTarget) startVideo(ctx context.Context, s *iosStream) (*rtcReceiver, error) {
	dial := t.dial
	if dial == nil {
		dial = DialWSConn
	}
	conn, err := dial(ctx, t.videoEndpoint, t.videoToken)
	if err != nil {
		return nil, fmt.Errorf("limrun: iOS video: %s", scrubToken(err.Error(), t.videoToken))
	}
	r, err := startRTC(ctx, conn, t.videoToken, newReqID(), s.feedVideo, t.trace, t.rtc)
	if err != nil {
		return nil, fmt.Errorf("limrun: iOS video: %s", scrubToken(err.Error(), t.videoToken))
	}
	if !s.attachVideo(r) {
		_ = r.Close()
		return nil, errors.New("limrun: iOS video: stream closed during setup")
	}
	return r, nil
}

// watchVideo follows the receiver after Open returned. A TURN or ICE failure
// usually lands here, well after setup. It ends only the viewer stream: the
// stream is detached first, so Tap, Swipe, Inspect and Screenshot take the
// headless path from the next call on, and the session reopens the stream.
func (t *IOSTarget) watchVideo(s *iosStream, r *rtcReceiver) {
	select {
	case <-r.Done():
		if err := r.Err(); err != nil {
			t.traceVideo("ios-video-error", err)
			t.forgetStream(s)
			s.fail(err)
			_ = s.Close()
		}
	case <-s.ctx.Done():
	}
}

func (t *IOSTarget) traceVideo(op string, err error) {
	if t.trace == nil || err == nil {
		return
	}
	t.trace(map[string]any{
		"kind": "cloud", "provider": "limrun", "op": op,
		"err": scrubToken(err.Error(), t.videoToken),
	})
}

// learnPoints asks the instance for its size in points: deviceInfo on the
// open socket first, then `ios info`, then the accessibility tree.
func (t *IOSTarget) learnPoints(s *iosStream) {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	if r, err := s.deviceInfo(ctx); err == nil && t.setPointsFrom(r) {
		return
	}
	if t.runCLI == nil {
		return
	}
	if out, err := t.execCLI(ctx, t.iosArgs("info", nil, "--json")...); err == nil {
		var r wsReply
		if json.Unmarshal(out, &r) == nil && t.setPointsFrom(r) {
			return
		}
	}
	_, _ = t.Inspect(ctx)
}

// setPointsFrom records the point size from a deviceInfo-shaped reply,
// preferring the orientation-aware display size over the screen size.
func (t *IOSTarget) setPointsFrom(r wsReply) bool {
	w, h := r.DisplayWidth, r.DisplayHeight
	if w <= 0 || h <= 0 {
		w, h = r.ScreenWidth, r.ScreenHeight
	}
	if w <= 0 || h <= 0 {
		return false
	}
	t.mu.Lock()
	t.ptWidth, t.ptHeight = w, h
	t.mu.Unlock()
	return true
}

func (t *IOSTarget) havePointsLocked() bool { return t.ptWidth > 0 && t.ptHeight > 0 }

func (t *IOSTarget) activeStream() *iosStream {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stream
}

func (t *IOSTarget) forgetStream(s *iosStream) {
	t.mu.Lock()
	if t.stream == s {
		t.stream = nil
	}
	t.mu.Unlock()
}

// headlessKeepAliveEvery is how often an active target pings its instance with
// no viewer attached. Limrun stops an iOS instance after three minutes without
// activity, so a session driven only through /api/input, /api/ui and
// /api/screenshot would otherwise be reclaimed under the agent.
const headlessKeepAliveEvery = 20 * time.Second

// startKeepAlive begins pinging the instance over a control connection of its
// own, whether or not a viewer stream is open. It is idempotent, does nothing
// after shutdown, and ends only through shutdown.
func (t *IOSTarget) startKeepAlive() {
	t.kaMu.Lock()
	defer t.kaMu.Unlock()
	if t.kaStarted || t.kaStopped {
		return
	}
	t.kaStarted = true
	ctx, cancel := context.WithCancel(context.Background())
	t.kaCancel = cancel
	t.kaDone = make(chan struct{})
	every := t.keepAliveEvery
	if every <= 0 {
		every = headlessKeepAliveEvery
	}
	go t.keepAliveLoop(ctx, every, t.kaDone)
}

// shutdown ends everything the target runs on its own: the headless keepAlive
// loop and any open stream. It must not be called with the provider lock held,
// since it waits (bounded) for the loop to exit.
func (t *IOSTarget) shutdown() {
	t.kaMu.Lock()
	t.kaStopped = true
	cancel, done := t.kaCancel, t.kaDone
	t.kaMu.Unlock()
	if cancel != nil {
		cancel()
	}
	t.closeStream()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (t *IOSTarget) keepAliveLoop(ctx context.Context, every time.Duration, done chan<- struct{}) {
	defer close(done)
	var s *iosStream
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	tick := time.NewTicker(every)
	defer tick.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := func() error {
			if s != nil && s.ended() {
				_ = s.Close()
				s = nil
			}
			if s == nil {
				dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				conn, err := t.dialConn(dctx)
				if err != nil {
					return err
				}
				s = newStream(conn, t, target.Meta{}, t.token, t.now, true)
			}
			if err := s.write(newReqID(), "keepAlive", nil); err != nil {
				_ = s.Close()
				s = nil
				return err
			}
			return nil
		}()
		if err != nil && !failing && ctx.Err() == nil && t.trace != nil {
			t.trace(map[string]any{
				"kind": "cloud", "provider": "limrun", "op": "ios-keepalive-error",
				"err": scrubToken(err.Error(), t.token),
			})
		}
		failing = err != nil
	}
}

func (t *IOSTarget) closeStream() {
	if s := t.activeStream(); s != nil {
		_ = s.Close()
	}
}

// setNativeSize records the native pixel size read from a full-resolution
// screenshot.
func (t *IOSTarget) setNativeSize(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	t.mu.Lock()
	t.width, t.height = w, h
	t.mu.Unlock()
}

// noteStreamSize is what the stream's SPS tells the target. The stream's
// pixel size is deliberately not kept: it ramps (300x654, 450x978, 602x1310,
// 640x1398 on a live instance) and the native space must not move with it.
// Only a change of orientation carries over, since a rotation swaps the
// native axes too and the next screenshot may not have run yet.
func (t *IOSTarget) noteStreamSize(w, h int, scale float64) {
	t.mu.Lock()
	if scale > 0 {
		t.scale = scale
	}
	if w > 0 && h > 0 && t.width > 0 && t.height > 0 && (w >= h) != (t.width >= t.height) {
		t.width, t.height = t.height, t.width
	}
	t.mu.Unlock()
}

func saneScale(k float64) bool { return k >= 0.25 && k <= 8 }

// pointsLocked is the screen's size in points: the one learned from
// deviceInfo or the accessibility tree, else native pixels over the reported
// scale.
func (t *IOSTarget) pointsLocked() (pw, ph float64, ok bool) {
	if t.havePointsLocked() {
		return t.ptWidth, t.ptHeight, true
	}
	if t.width > 0 && t.height > 0 && saneScale(t.scale) {
		return float64(t.width) / t.scale, float64(t.height) / t.scale, true
	}
	return 0, 0, false
}

// streamPoint converts a coordinate in the open stream's pixel space (the
// size its SPS reported, mw x mh) to points. It is a fraction of the stream's
// frame, so it stays right at every step of the stream's resolution ramp.
func (t *IOSTarget) streamPoint(x, y, mw, mh int) (float64, float64) {
	t.mu.Lock()
	pw, ph, ok := t.pointsLocked()
	if ok && mw > 0 && mh > 0 {
		if (mw >= mh) != (pw >= ph) {
			pw, ph = ph, pw
		}
		t.mu.Unlock()
		return round2(float64(x) * pw / float64(mw)), round2(float64(y) * ph / float64(mh))
	}
	sx, sy := t.scalesLocked()
	t.mu.Unlock()
	return scaleDown(x, sx), scaleDown(y, sy)
}

func scaleDown(px int, k float64) float64 {
	if k == 1 {
		return float64(px)
	}
	return round2(float64(px) / k)
}

// scalesLocked is how many native pixels make one Limrun point, per axis:
// native width over point width, native height over point height. The two
// can differ when the points were read for another aspect (rounded sizes), and
// a single factor taken from the long side drifts the short axis. If the
// native size and the point size disagree about orientation (the device
// rotated after one of them was read) the point size is swapped, so the
// factors pair width with width. With no point size, the scale Limrun
// reported is used for both; with nothing known, 1 (coordinates pass
// through).
func (t *IOSTarget) scalesLocked() (sx, sy float64) {
	if t.havePointsLocked() && t.width > 0 && t.height > 0 {
		pw, ph := t.ptWidth, t.ptHeight
		if (t.width >= t.height) != (pw >= ph) {
			pw, ph = ph, pw
		}
		sx, sy = float64(t.width)/pw, float64(t.height)/ph
		if saneScale(sx) && saneScale(sy) {
			return sx, sy
		}
	}
	if saneScale(t.scale) {
		return t.scale, t.scale
	}
	return 1, 1
}

func (t *IOSTarget) scales() (float64, float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.scalesLocked()
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// pointX and pointY convert a coordinate in the native pixel space to Limrun
// points, each by its own axis factor.
func (t *IOSTarget) pointX(px int) float64 {
	sx, _ := t.scales()
	if sx == 1 {
		return float64(px)
	}
	return round2(float64(px) / sx)
}

func (t *IOSTarget) pointY(px int) float64 {
	_, sy := t.scales()
	if sy == 1 {
		return float64(px)
	}
	return round2(float64(px) / sy)
}

// Describe reports the iOS simulator metadata.
func (t *IOSTarget) Describe(context.Context) (target.Description, error) {
	form := "phone"
	if strings.Contains(strings.ToLower(t.model), "ipad") {
		form = "tablet"
	}
	return target.Description{
		Form:      form,
		OS:        "ios",
		OSVersion: t.osVersion,
		Transport: "cloud",
	}, nil
}

// ScreenSize returns the simulator's native screen size in device pixels: the
// create response's (or the last screenshot's), else the size of a
// full-resolution screenshot. It does not follow the stream, whose picture
// size ramps. (`ios info` and deviceInfo report points, not pixels.)
func (t *IOSTarget) ScreenSize(ctx context.Context) (int, int, error) {
	t.ensureNative(ctx)
	t.mu.Lock()
	w, h := t.width, t.height
	t.mu.Unlock()
	if w > 0 && h > 0 {
		return w, h, nil
	}
	return 0, 0, errors.New("limrun: iOS screen size not known yet")
}

// nativeRetry is how long a failed native-size read is left alone.
const nativeRetry = 10 * time.Second

// ensureNative reads the native size from a full-resolution screenshot when
// none is known (the create response of a live instance carries no pixel
// size), so input and the accessibility tree are always converted against
// native pixels and never against whatever the stream is showing.
func (t *IOSTarget) ensureNative(ctx context.Context) {
	if t.runCLI == nil {
		return
	}
	now := t.now
	if now == nil {
		now = time.Now
	}
	t.mu.Lock()
	if t.width > 0 && t.height > 0 || (!t.nativeTried.IsZero() && now().Sub(t.nativeTried) < nativeRetry) {
		t.mu.Unlock()
		return
	}
	t.nativeTried = now()
	t.mu.Unlock()
	if png, err := t.Screenshot(ctx); err == nil {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(png)); err == nil {
			t.setNativeSize(cfg.Width, cfg.Height)
		}
	}
}

// iosArgs is a `lim ios` command for this instance. --id is always passed:
// without it the CLI targets the workspace's most recent instance, which is
// not necessarily this one. --no-create stops a missing instance from being
// replaced with a new, billed one.
func (t *IOSTarget) iosArgs(verb string, positional []string, flags ...string) []string {
	args := append([]string{"ios", verb}, positional...)
	args = append(args, "--id", t.instanceID, "--no-create")
	return append(args, flags...)
}

// tapAction is a tap at native device-pixel coordinates. The wire tap is in
// points. With a known native size, screenWidth and screenHeight name the
// pixel space the coordinates are in, so the server converts with the
// screen's own geometry. Without one the coordinates are converted here with
// whatever scale is known, like every other input, and no pixel space is
// named: a tap is never left in pixels that the server would read as points.
func (t *IOSTarget) tapAction(x, y int) map[string]any {
	t.mu.Lock()
	w, h := t.width, t.height
	t.mu.Unlock()
	if w > 0 && h > 0 {
		return map[string]any{"type": "tap", "x": x, "y": y, "screenWidth": w, "screenHeight": h}
	}
	return map[string]any{"type": "tap", "x": t.pointX(x), "y": t.pointY(y)}
}

// Tap injects a tap at device-pixel coordinates (x, y).
func (t *IOSTarget) Tap(ctx context.Context, x, y int) error {
	t.ensureNative(ctx)
	return t.dispatch(ctx, []map[string]any{t.tapAction(x, y)}, func(ctx context.Context) error {
		// `ios tap X Y` takes integer points (oclif Args.integer), and a
		// negative number would parse as a flag, so round and clamp: no
		// screen has a point left of 0.
		px, py := int(math.Max(0, math.Round(t.pointX(x)))), int(math.Max(0, math.Round(t.pointY(y))))
		_, err := t.execCLI(ctx, t.iosArgs("tap", []string{strconv.Itoa(px), strconv.Itoa(py)})...)
		return err
	})
}

// swipeSteps is how many intermediate moves a swipe is drawn with.
const swipeSteps = 4

// swipeActions is a drag as touchDown, interpolated touchMoves with waits,
// and touchUp, in points. There is no swipe action.
func (t *IOSTarget) swipeActions(x1, y1, x2, y2, ms int) []map[string]any {
	ax, ay := t.pointX(x1), t.pointY(y1)
	bx, by := t.pointX(x2), t.pointY(y2)
	step := 0
	if ms > 0 {
		step = ms / swipeSteps
	}
	acts := []map[string]any{{"type": "touchDown", "x": ax, "y": ay}}
	for i := 1; i <= swipeSteps; i++ {
		f := float64(i) / swipeSteps
		if step > 0 {
			acts = append(acts, map[string]any{"type": "wait", "durationMs": step})
		}
		acts = append(acts, map[string]any{"type": "touchMove", "x": round2(ax + (bx-ax)*f), "y": round2(ay + (by-ay)*f)})
	}
	return append(acts, map[string]any{"type": "touchUp", "x": bx, "y": by})
}

// Swipe drags from (x1, y1) to (x2, y2) over ms milliseconds.
func (t *IOSTarget) Swipe(ctx context.Context, x1, y1, x2, y2 int, ms int) error {
	t.ensureNative(ctx)
	return t.dispatch(ctx, t.swipeActions(x1, y1, x2, y2, ms), nil)
}

// TypeText types text into the currently focused field on the simulator.
func (t *IOSTarget) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	err := t.dispatch(ctx, []map[string]any{{"type": "typeText", "text": text}}, nil)
	return redactTextError(err, text)
}

// PressKey presses a hardware or navigation key on the simulator.
func (t *IOSTarget) PressKey(ctx context.Context, keycode int) error {
	acts, err := pressActions(keycode)
	if err != nil {
		return err
	}
	name, isKey := iosKeyName(keycode)
	return t.dispatch(ctx, acts, func(ctx context.Context) error {
		if isKey {
			_, err := t.execCLI(ctx, t.iosArgs("press-key", []string{name})...)
			return err
		}
		return t.performFile(ctx, acts)
	})
}

// iosButtons are the names PressButton takes, the same set as a local iOS
// simulator's, so the viewer's corner buttons work on either.
var iosButtons = []string{"appSwitcher", "home", "lock"}

// Buttons implements target.ButtonPresser.
func (t *IOSTarget) Buttons() []string { return iosButtons }

// appSwitcherHold is how long the finger rests mid-screen before it lifts, in
// milliseconds. iOS opens the switcher on a swipe up that pauses; lifting at
// once is the home gesture instead.
const appSwitcherHold = 600

// appSwitcherActions is the swipe-up-and-hold gesture for a screen pw x ph
// points, as touch actions: from the bottom edge to 40% of the way up, then
// a wait before lifting. The SDK has no switcher button (its buttons are
// home, lock, side, applePay, softwareKeyboard and the volume keys), and a
// simulator without a home button has no double-press either.
func appSwitcherActions(pw, ph float64) []map[string]any {
	x := round2(pw / 2)
	y0 := round2(ph - 4)
	y1 := round2(ph * 0.6)
	acts := []map[string]any{{"type": "touchDown", "x": x, "y": y0}}
	for i := 1; i <= swipeSteps; i++ {
		f := float64(i) / swipeSteps
		acts = append(acts,
			map[string]any{"type": "wait", "durationMs": 40},
			map[string]any{"type": "touchMove", "x": x, "y": round2(y0 + (y1-y0)*f)})
	}
	return append(acts,
		map[string]any{"type": "wait", "durationMs": appSwitcherHold},
		map[string]any{"type": "touchUp", "x": x, "y": y1})
}

// PressButton implements target.ButtonPresser: home and lock are the
// hardware buttons, pressed and released; appSwitcher is a gesture.
func (t *IOSTarget) PressButton(ctx context.Context, name string) error {
	var acts []map[string]any
	switch name {
	case "home", "lock":
		acts = []map[string]any{{"type": "buttonDown", "button": name}, {"type": "buttonUp", "button": name}}
	case "appSwitcher":
		t.ensureNative(ctx)
		t.mu.Lock()
		pw, ph, ok := t.pointsLocked()
		t.mu.Unlock()
		if !ok {
			return errors.New("limrun: iOS screen size not known yet")
		}
		acts = appSwitcherActions(pw, ph)
	default:
		return fmt.Errorf("%w %q; want %s", target.ErrUnknownButton, name, strings.Join(iosButtons, ", "))
	}
	return t.dispatch(ctx, acts, nil)
}

// dispatch runs actions on the open stream; failing that through the CLI
// (viaCLI if given, else `ios perform -f`); failing that over a connection
// opened for the purpose.
func (t *IOSTarget) dispatch(ctx context.Context, actions []map[string]any, viaCLI func(context.Context) error) error {
	if s := t.activeStream(); s != nil {
		err := s.perform(ctx, actions...)
		if !errors.Is(err, errStreamNotSent) {
			return err
		}
		// The stream ended before the batch was written (its video failed, or
		// the viewer left), so the headless path can still send it.
	}
	if t.runCLI != nil {
		if viaCLI != nil {
			return viaCLI(ctx)
		}
		return t.performFile(ctx, actions)
	}
	return t.oneShot(ctx, actions)
}

// oneShot sends a batch over a connection of its own and waits for the reply,
// so an error from the instance reaches the caller.
func (t *IOSTarget) oneShot(ctx context.Context, actions []map[string]any) error {
	conn, err := t.dialConn(ctx)
	if err != nil {
		return err
	}
	s := newStream(conn, t, target.Meta{}, t.token, t.now, true)
	defer s.Close()
	return s.perform(ctx, actions...)
}

// performFile runs a batch with `ios perform -f`. The actions go in a file,
// not argv: typed text must stay out of the process list, and a leading "-"
// in it would otherwise parse as a flag.
func (t *IOSTarget) performFile(ctx context.Context, actions []map[string]any) error {
	dir, err := os.MkdirTemp("", "loupe-limrun-perform-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "actions.json")
	b, err := json.Marshal(actions)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	_, err = t.execCLI(ctx, t.iosArgs("perform", nil, "--file", path, "--json")...)
	return err
}

// Screenshot captures a PNG screenshot from the Limrun iOS simulator.
func (t *IOSTarget) Screenshot(ctx context.Context) ([]byte, error) {
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for screenshot")
	}
	dir, err := os.MkdirTemp("", "loupe-limrun-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	outPath := filepath.Join(dir, "screen.png")

	// --size full is native pixels, the space /api/input is addressed in.
	stdout, err := t.execCLI(ctx, t.iosArgs("screenshot", []string{outPath}, "--format", "png", "--size", "full")...)
	if err != nil {
		return nil, err
	}
	if b, rerr := os.ReadFile(outPath); rerr == nil && len(b) > 0 {
		return asPNG(b)
	}
	if len(stdout) > 0 {
		if bytes.HasPrefix(stdout, target.PNGMagic) {
			return stdout, nil
		}
		var resp struct {
			Data  string `json:"data"`
			PNG   string `json:"png"`
			Image string `json:"image"`
		}
		if json.Unmarshal(stdout, &resp) == nil {
			b64 := firstNonEmpty(resp.PNG, resp.Data, resp.Image)
			if b64 != "" {
				dec, derr := base64.StdEncoding.DecodeString(b64)
				if derr != nil {
					return nil, fmt.Errorf("limrun ios screenshot: decode base64: %w", derr)
				}
				return asPNG(dec)
			}
		}
		return asPNG(stdout)
	}
	return nil, errors.New("limrun ios screenshot: empty output")
}

func asPNG(b []byte) ([]byte, error) {
	if bytes.HasPrefix(b, target.PNGMagic) {
		return b, nil
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("limrun ios screenshot: not an image (%d bytes)", len(b))
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Inspect returns the simulator's current accessibility tree as *target.UI,
// in device pixels.
func (t *IOSTarget) Inspect(ctx context.Context) (*target.UI, error) {
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for inspect")
	}
	out, err := t.execCLI(ctx, t.iosArgs("ax", []string{"tree"}, "--json")...)
	if err != nil {
		return nil, err
	}
	ui, err := parseIOSHierarchy(out)
	if err != nil {
		return nil, fmt.Errorf("limrun ios ax tree: %w", err)
	}
	t.ensureNative(ctx)
	if t.orientationConflict(ui) {
		// The native size we hold (create response, or a stream that has not
		// reported since the rotation) and the tree disagree about which way
		// is up. A per-axis scale cannot fix that: the tree's rectangles are
		// laid out for the other orientation. Re-read the native size from a
		// full screenshot, which is the device as it is now; the stream's
		// size plays no part in it. Refuse the tree if they still disagree:
		// the device may be mid-rotation.
		if png, err := t.Screenshot(ctx); err == nil {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(png)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
				t.setNativeSize(cfg.Width, cfg.Height)
			}
		}
		if t.orientationConflict(ui) {
			return nil, errors.New("limrun: the accessibility tree and the screen disagree about orientation (the device may be rotating); retry")
		}
	}
	return t.toPixelUI(ui), nil
}

// orientationConflict reports whether the tree is landscape where the known
// pixel size is portrait, or the reverse. With either size unknown there is
// nothing to disagree with.
func (t *IOSTarget) orientationConflict(ui *target.UI) bool {
	t.mu.Lock()
	w, h := t.width, t.height
	t.mu.Unlock()
	if w <= 0 || h <= 0 || ui.Width <= 0 || ui.Height <= 0 {
		return false
	}
	return (w >= h) != (ui.Width >= ui.Height)
}

// toPixelUI converts an accessibility tree from Limrun points to device
// pixels, so /api/ui and /api/input agree with the stream and screenshots.
// Each axis uses its own factor.
func (t *IOSTarget) toPixelUI(ui *target.UI) *target.UI {
	t.mu.Lock()
	if ui.Width > 0 && ui.Height > 0 {
		t.ptWidth, t.ptHeight = float64(ui.Width), float64(ui.Height)
	}
	if ui.Scale > 0 && t.scale == 0 {
		t.scale = ui.Scale
	}
	sx, sy := t.scalesLocked()
	sw, sh := t.width, t.height
	t.mu.Unlock()

	if sx != 1 || sy != 1 {
		scaleNode(ui.Root, sx, sy)
		ui.Width = int(math.Round(float64(ui.Width) * sx))
		ui.Height = int(math.Round(float64(ui.Height) * sy))
	}
	// The header is the space the nodes were just scaled into.
	if sw > 0 && sh > 0 && ui.Width > 0 && ((ui.Width >= ui.Height) == (sw >= sh)) {
		ui.Width, ui.Height = sw, sh
	}
	ui.Scale = sx
	return ui
}

// scaleNode scales a node's bounds: x edges by sx, y edges by sy.
func scaleNode(n *target.Node, sx, sy float64) {
	if n == nil {
		return
	}
	for i := range n.Bounds {
		k := sx
		if i%2 == 1 {
			k = sy
		}
		n.Bounds[i] = int(math.Round(float64(n.Bounds[i]) * k))
	}
	n.Center = [2]int{(n.Bounds[0] + n.Bounds[2]) / 2, (n.Bounds[1] + n.Bounds[3]) / 2}
	for _, c := range n.Children {
		scaleNode(c, sx, sy)
	}
}

// InstallApp installs an iOS .ipa or zipped .app archive onto the simulator.
func (t *IOSTarget) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	if strings.TrimSpace(archive) == "" {
		return nil, errors.New("limrun ios install: archive path is required")
	}
	if strings.HasPrefix(archive, "-") {
		// The path is a positional; a leading "-" would parse as a flag.
		return nil, errors.New("limrun ios install: archive path must not start with '-'")
	}
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for install")
	}
	out, err := t.execCLI(ctx, t.iosArgs("install", []string{archive}, "--json")...)
	if err != nil {
		msg := err.Error()
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "invalid") || strings.Contains(lower, "refused") || strings.Contains(lower, "signature") {
			return nil, &target.InstallError{Code: "INSTALL_FAILED", Reason: msg, Output: t.sanitizeOutput(string(out))}
		}
		return nil, err
	}
	var resp struct {
		BundleID    string `json:"bundleId"`
		BundleIDAlt string `json:"bundle_id"`
		Output      string `json:"output"`
	}
	if json.Unmarshal(out, &resp) == nil {
		return &target.AppInstallResult{
			BundleID: firstNonEmpty(resp.BundleID, resp.BundleIDAlt),
			Output:   t.sanitizeOutput(firstNonEmpty(resp.Output, strings.TrimSpace(string(out)))),
		}, nil
	}
	return &target.AppInstallResult{Output: t.sanitizeOutput(strings.TrimSpace(string(out)))}, nil
}

// CheckLaunch validates an iOS bundle ID and rejects non-empty Android activities.
func (t *IOSTarget) CheckLaunch(app, activity string) error {
	if !ios.ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	if activity != "" {
		return fmt.Errorf("%w: an iOS app has no activity", target.ErrBadLaunchName)
	}
	return nil
}

// Launch opens an installed app by its bundle ID.
func (t *IOSTarget) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	if t.runCLI == nil {
		return nil, errors.New("limrun: CLI unavailable for launch")
	}
	// --detach: without it launch-app streams the app's logs until the app
	// exits, so a successful launch would sit until the call timed out.
	out, err := t.execCLI(ctx, t.iosArgs("launch-app", []string{app}, "--json", "--detach")...)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not installed") {
			return nil, fmt.Errorf("%w: %v", target.ErrAppNotInstalled, err)
		}
		return nil, err
	}
	var resp struct {
		PID int `json:"pid"`
	}
	_ = json.Unmarshal(out, &resp)
	return &target.LaunchResult{PID: resp.PID}, nil
}

func (t *IOSTarget) cliEnv() []string {
	if t.envFn != nil {
		return t.envFn()
	}
	return nil
}

// sanitizeOutput bounds CLI output returned to API callers and redacts the
// stream token and the API key in every encoded form.
func (t *IOSTarget) sanitizeOutput(s string) string {
	secrets := []string{t.token}
	for _, kv := range t.cliEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok && (strings.HasPrefix(k, "LIM_") || strings.HasPrefix(k, "LIMRUN_")) {
			secrets = append(secrets, v)
		}
	}
	return cloud.Sanitize(s, secrets...)
}

func (t *IOSTarget) execCLI(ctx context.Context, args ...string) ([]byte, error) {
	return t.runCLI(ctx, t.cliEnv(), args...)
}

// parseIOSHierarchy parses Limrun's iOS accessibility JSON into *target.UI.
func parseIOSHierarchy(raw []byte) (*target.UI, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty hierarchy")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	var width, height int
	var scale float64
	if m, ok := v.(map[string]any); ok {
		width = int(math.Round(numOf(m["width"])))
		height = int(math.Round(numOf(m["height"])))
		scale = numOf(m["scale"])
		// Unwrap common container keys when the outer object wraps a nested
		// element object or array rather than being a leaf UI element itself.
		unwrapped := false
		for _, k := range []string{"root", "tree", "hierarchy", "elements", "value"} {
			if inner, exists := m[k]; exists && inner != nil {
				switch inner.(type) {
				case map[string]any, []any:
					v = inner
					unwrapped = true
				}
				if unwrapped {
					break
				}
			}
		}
	}

	root, err := parseIOSValue(v)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errors.New("empty hierarchy")
	}
	if width <= 0 {
		width = root.Bounds[2]
	}
	if height <= 0 {
		height = root.Bounds[3]
	}
	return &target.UI{
		Width:  width,
		Height: height,
		Scale:  scale,
		Root:   root,
	}, nil
}

const maxIOSDepth = 200

func parseIOSValue(v any) (*target.Node, error) {
	switch x := v.(type) {
	case []any:
		root := &target.Node{Class: "Application"}
		for _, elem := range x {
			m, ok := elem.(map[string]any)
			if !ok {
				return nil, errors.New("hierarchy list contains non-object element")
			}
			root.Children = append(root.Children, iosJSONNode(m, 1))
		}
		switch len(root.Children) {
		case 0:
			return nil, nil
		case 1:
			return root.Children[0], nil
		}
		for _, c := range root.Children {
			root.Bounds[2] = max(root.Bounds[2], c.Bounds[2])
			root.Bounds[3] = max(root.Bounds[3], c.Bounds[3])
		}
		root.Center = [2]int{root.Bounds[2] / 2, root.Bounds[3] / 2}
		return root, nil
	case map[string]any:
		return iosJSONNode(x, 0), nil
	default:
		return nil, errors.New("hierarchy must be a JSON object or array")
	}
}

func iosJSONNode(m map[string]any, depth int) *target.Node {
	get := func(k string) (string, bool) {
		v, ok := m[k]
		if !ok || v == nil {
			return "", false
		}
		switch x := v.(type) {
		case string:
			return x, true
		case bool:
			return strconv.FormatBool(x), true
		case json.Number:
			return x.String(), true
		}
		return "", false
	}

	rawClass := firstKey(get, "type", "elementType", "role", "AXRole", "class", "className")
	class := strings.TrimPrefix(rawClass, "XCUIElementType")
	class = strings.TrimPrefix(class, "AX")

	n := &target.Node{
		Class: class,
		ID:    firstKey(get, "AXUniqueId", "identifier", "accessibilityIdentifier", "rawIdentifier", "id"),
		Text:  strings.TrimSpace(firstKey(get, "AXLabel", "label", "title", "text")),
		Value: firstKey(get, "AXValue", "value"),
	}
	if desc := firstKey(get, "AXDescription", "description", "name"); desc != "" && desc != n.Text && desc != n.ID {
		n.Desc = desc
	}
	if v, ok := get("enabled"); ok && (v == "false" || v == "0") {
		n.Disabled = true
	}
	if v, ok := get("isEnabled"); ok && (v == "false" || v == "0") {
		n.Disabled = true
	}
	if v, ok := get("selected"); ok && v == "true" {
		n.Selected = true
	}
	if v, ok := get("focused"); ok && v == "true" {
		n.Focused = true
	}
	if v, ok := get("hasFocus"); ok && v == "true" {
		n.Focused = true
	}

	switch class {
	case "Button", "Cell", "Link", "Switch", "TextField", "SecureTextField", "SearchField",
		"TextView", "Tab", "MenuItem", "SegmentedControl", "Slider", "Stepper", "Key", "Toggle":
		n.Clickable = true
	case "ScrollView", "Table", "CollectionView", "WebView":
		n.Scrollable = true
	}
	if class == "SecureTextField" {
		n.Password = true
	}

	f, _ := frameOf(m)
	x0, y0 := int(math.Round(f[0])), int(math.Round(f[1]))
	x1, y1 := int(math.Round(f[0]+f[2])), int(math.Round(f[1]+f[3]))
	n.Bounds = [4]int{x0, y0, x1, y1}
	n.Center = [2]int{(x0 + x1) / 2, (y0 + y1) / 2}

	if depth >= maxIOSDepth {
		return n
	}
	for _, key := range []string{"children", "subelements", "elements"} {
		if kids, ok := m[key].([]any); ok {
			for _, k := range kids {
				if km, ok := k.(map[string]any); ok {
					n.Children = append(n.Children, iosJSONNode(km, depth+1))
				}
			}
			break
		}
	}
	return n
}

func firstKey(get func(string) (string, bool), keys ...string) string {
	for _, k := range keys {
		if v, ok := get(k); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func frameOf(m map[string]any) ([4]float64, bool) {
	for _, k := range []string{"frame", "rect", "bounds", "AXFrame"} {
		switch f := m[k].(type) {
		case map[string]any:
			w := numOf(f["width"])
			if w == 0 {
				w = numOf(f["w"])
			}
			h := numOf(f["height"])
			if h == 0 {
				h = numOf(f["h"])
			}
			return [4]float64{numOf(f["x"]), numOf(f["y"]), w, h}, true
		case string:
			// "{{x, y}, {w, h}}", NSStringFromCGRect.
			var r [4]float64
			s := strings.NewReplacer("{", " ", "}", " ", ",", " ").Replace(f)
			if fs := strings.Fields(s); len(fs) == 4 {
				for i, p := range fs {
					r[i], _ = strconv.ParseFloat(p, 64)
				}
				return r, true
			}
		}
	}
	if _, ok := m["width"]; ok {
		return [4]float64{numOf(m["x"]), numOf(m["y"]), numOf(m["width"]), numOf(m["height"])}, true
	}
	return [4]float64{}, false
}

func numOf(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}
