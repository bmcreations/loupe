package android

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// APKSimPrefix starts every apksim target id: apksim:<name>.
const APKSimPrefix = "apksim:"

// apksimLimitations are the codes every apksim row carries, in the order the
// spec lists them. LimitNoVideo is added while a capability check fails.
var apksimLimitations = []string{
	"android17Only", "noPlayServices", "noCamera", "noWindowBlur",
	"noUIAutomator", "singleApp", "fakedServices",
}

// LimitNoVideo is the conditional limitation: the picture is unavailable,
// while screenshots and input still work.
const LimitNoVideo = "noVideo"

// apksimSwipeStep is the gap between the moves of an agent swipe, one frame
// at 60 Hz.
const apksimSwipeStep = 16 * time.Millisecond

// APKSim is one apksim simulator as a loupe target. It holds no process of
// its own: the runtime's ApksimProcess for its name does, and every APKSim
// built for that name shares it.
type APKSim struct {
	rt      *ApksimRuntime
	proc    *ApksimProcess
	name    string
	profile ApksimProfile

	// ctl reaches the running simulator's control connection. Tests replace
	// it; it is proc.Control otherwise.
	ctl func() (*ApksimControl, error)

	// idleMu orders the idle stop against new use: StopIfIdle holds it from
	// its check to the end of the stop, and a call or stream takes it to
	// reserve its count, so none starts inside that window.
	idleMu sync.Mutex

	mu       sync.Mutex
	lastUsed time.Time
	streams  int
	calls    int
	// packDir is the last pack a run used, so Limitations can still say
	// noVideo for a stopped simulator whose pack failed the check.
	packDir string
}

// NewAPKSim is the target for sim. An unknown profile id keeps the id and
// leaves the size zero, so the row still lists and Describe has no form.
func NewAPKSim(rt *ApksimRuntime, sim ApksimSimulator) *APKSim {
	p, ok := ApksimProfileByID(sim.Profile)
	if !ok {
		p = ApksimProfile{ID: sim.Profile}
	}
	a := &APKSim{rt: rt, proc: rt.Process(sim.Name), name: sim.Name, profile: p, lastUsed: time.Now()}
	a.ctl = a.proc.Control
	return a
}

// ID implements target.Target.
func (a *APKSim) ID() string { return APKSimPrefix + a.name }

// Kind implements target.Target.
func (a *APKSim) Kind() target.Kind { return target.KindAPKSim }

// Label implements target.Target.
func (a *APKSim) Label() string { return a.name }

// Name is the simulator's name.
func (a *APKSim) Name() string { return a.name }

// Profile is the profile id the simulator was created with.
func (a *APKSim) Profile() string { return a.profile.ID }

// Process is the runtime process this target drives.
func (a *APKSim) Process() *ApksimProcess { return a.proc }

// Describe implements target.Describer. It reads nothing from the engine:
// every apksim runs the one Android 17 image.
func (a *APKSim) Describe(context.Context) (target.Description, error) {
	return target.Description{
		Form:      a.profile.Form,
		OS:        "android",
		OSVersion: ApksimOSVersion,
		APILevel:  ApksimAPILevel,
		Transport: "apksim",
	}, nil
}

// Limitations are the codes an agent reads before claiming. It reads memory
// only (the video cache and the process state), so a listing under the
// manager's lock may call it.
func (a *APKSim) Limitations() []string {
	out := append([]string(nil), apksimLimitations...)
	if a.noVideo() {
		out = append(out, LimitNoVideo)
	}
	return out
}

func (a *APKSim) noVideo() bool {
	v := a.rt.cfg.Video
	if v == nil {
		return true
	}
	if v.FilesErr() != nil {
		return true
	}
	packDir := a.lastPackDir()
	if run := a.proc.current(); run != nil && run.videoErr != nil {
		return true
	}
	return packDir != "" && v.NoVideo(packDir) != ""
}

// lastPackDir is the running pack, remembered for when the run ends.
func (a *APKSim) lastPackDir() string {
	run := a.proc.current()
	a.mu.Lock()
	defer a.mu.Unlock()
	if run != nil && run.packDir != "" {
		a.packDir = run.packDir
	}
	return a.packDir
}

// Serial is the adb serial while the simulator runs, else "".
func (a *APKSim) Serial() string {
	st := a.proc.Status()
	if st.State != "running" {
		return ""
	}
	return st.Serial
}

// LastError is the last boot or engine error, kept until the next boot.
func (a *APKSim) LastError() string { return a.proc.Status().LastError }

// OwnedSerial is the serial this simulator runs, so the manager leaves it
// out of the plain device rows.
func (a *APKSim) OwnedSerial() string { return a.proc.OwnedSerial() }

// SyncSerial records adb's view of the serial. Called under the manager's
// lock; it takes only the process's own lock.
func (a *APKSim) SyncSerial(d DeviceInfo, listed bool) { a.proc.SyncSerial(d, listed) }

// BootsOnOpen implements target.Booter: Open boots a stopped simulator.
func (a *APKSim) BootsOnOpen() bool { return a.proc.Status().State != "running" }

// Boot implements target.Starter. A first boot, which downloads the engine
// pack, outlives ctx; see bootDetached.
func (a *APKSim) Boot(ctx context.Context) error {
	a.MarkUsed()
	return a.proc.bootDetached(ctx, a.MarkUsed)
}

// Stop implements target.Stopper.
func (a *APKSim) Stop(ctx context.Context) error { return a.proc.Stop(ctx) }

// Delete implements target.Deleter: it stops the simulator and removes its
// file and instance directory.
func (a *APKSim) Delete(ctx context.Context) error { return a.rt.Delete(ctx, a.name) }

// BootStatus implements target.BootReporter.
func (a *APKSim) BootStatus(context.Context) target.BootStatus {
	st := a.proc.Status()
	bs := target.BootStatus{
		Target:    a.ID(),
		State:     "stopped",
		Serial:    st.Serial,
		Stage:     st.Stage,
		LastError: st.LastError,
	}
	switch st.State {
	case "running":
		bs.State, bs.ProcessAlive, bs.BootCompleted = "up", true, true
	case "booting":
		bs.State, bs.ProcessAlive = "booting", true
	}
	if st.Serial != "" {
		bs.ADBState = "absent"
		if st.Listed {
			bs.ADBState = st.ADB.State
		}
	}
	return bs
}

// MarkUsed records that a call reached the simulator, for the idle stop.
func (a *APKSim) MarkUsed() {
	a.mu.Lock()
	a.lastUsed = time.Now()
	a.mu.Unlock()
}

// IdleFor is how long since a call last reached the simulator.
func (a *APKSim) IdleFor(now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Sub(a.lastUsed)
}

// InUse reports an open stream or an agent call in flight.
func (a *APKSim) InUse() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams > 0 || a.calls > 0
}

// StopIfIdle stops a running simulator that has been idle for idle and is
// not in use. It reports whether it stopped one. apksim has no pause: there
// is no VM to freeze, so idle means shut down.
func (a *APKSim) StopIfIdle(ctx context.Context, idle time.Duration) (bool, error) {
	a.idleMu.Lock()
	defer a.idleMu.Unlock()
	if a.proc.Status().State != "running" {
		return false, nil
	}
	if a.InUse() || a.IdleFor(time.Now()) < idle {
		return false, nil
	}
	if err := a.proc.Stop(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// begin marks an agent call in flight and returns its end. It waits out an
// idle stop already under way, so the call finds the simulator stopped
// rather than losing it halfway.
func (a *APKSim) begin() func() {
	a.idleMu.Lock()
	a.mu.Lock()
	a.calls++
	a.lastUsed = time.Now()
	a.mu.Unlock()
	a.idleMu.Unlock()
	return func() {
		a.mu.Lock()
		a.calls--
		a.lastUsed = time.Now()
		a.mu.Unlock()
	}
}

// do sends one command over the control connection as an agent call.
func (a *APKSim) do(ctx context.Context, cmd string) ([]byte, error) {
	defer a.begin()()
	ctl, err := a.ctl()
	if err != nil {
		return nil, err
	}
	return ctl.Do(ctx, cmd)
}

// Open implements target.Target. It boots a stopped simulator, then opens
// its picture with input over the control connection. With video
// unavailable it fails, while the agent calls keep working.
func (a *APKSim) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	// Reserve the stream before reading the state: an idle stop then either
	// finished first, and the boot below starts the simulator again, or sees
	// the stream and leaves it running. The boot runs outside idleMu, which
	// the idle loop takes for every simulator.
	a.idleMu.Lock()
	a.mu.Lock()
	a.streams++
	a.lastUsed = time.Now()
	a.mu.Unlock()
	a.idleMu.Unlock()
	opened := false
	defer func() {
		if !opened {
			a.mu.Lock()
			a.streams--
			a.lastUsed = time.Now()
			a.mu.Unlock()
		}
	}()
	if a.proc.Status().State != "running" {
		// A viewer that leaves during a first boot leaves the download
		// running, and the next Open joins it.
		if err := a.proc.bootDetached(ctx, a.MarkUsed); err != nil {
			return nil, err
		}
	}
	ctl, err := a.ctl()
	if err != nil {
		return nil, err
	}
	v, err := a.proc.OpenVideo(ctx, opts, a.foreground)
	if err != nil {
		return nil, err
	}
	opened = true
	s := &apksimStream{ApksimVideoStream: v, a: a}
	s.in = newApksimInput(ctl, s.toDevice, a.MarkUsed)
	return s, nil
}

// foreground reports whether an app window is up and drawn, from the
// `windows` reply. Any error counts as no: a wrong yes marks the whole pack
// noVideo.
func (a *APKSim) foreground() bool {
	ctl, err := a.ctl()
	if err != nil {
		return false
	}
	// Background: the connection's own 2 s deadline bounds it, and a
	// cancelled context would drop and rebuild the connection.
	out, err := ctl.Do(context.Background(), "windows")
	return err == nil && windowsForeground(out)
}

// apksimWindows is the part of the `windows` reply foreground reads.
type apksimWindows struct {
	Windows []struct {
		Activity      *string `json:"activity"`
		Shown         *bool   `json:"shown"`
		DrawsFinished *int    `json:"drawsFinished"`
	} `json:"windows"`
}

func windowsForeground(out []byte) bool {
	var w apksimWindows
	if err := json.Unmarshal(out, &w); err != nil {
		return false
	}
	for _, win := range w.Windows {
		if win.Activity != nil && *win.Activity != "" &&
			win.Shown != nil && *win.Shown &&
			win.DrawsFinished != nil && *win.DrawsFinished > 0 {
			return true
		}
	}
	return false
}

// Tap implements target.Actuator. Coordinates are device pixels.
func (a *APKSim) Tap(ctx context.Context, x, y int) error {
	_, err := a.do(ctx, fmt.Sprintf("input tap %d %d", x, y))
	return err
}

// Swipe implements target.Actuator as a down, a move every 16 ms along the
// line and an up, timed here. The engine's own `input swipe` holds the
// connection for the whole gesture, which would block every other caller.
func (a *APKSim) Swipe(ctx context.Context, x1, y1, x2, y2, ms int) error {
	defer a.begin()()
	ctl, err := a.ctl()
	if err != nil {
		return err
	}
	if _, err := ctl.Do(ctx, fmt.Sprintf("input down %d %d", x1, y1)); err != nil {
		return err
	}
	// Every failure from here on, including a move or up that never left the
	// queue because ctx ended, cancels the touch the down left held.
	if err := a.swipeFrom(ctx, ctl, x1, y1, x2, y2, ms); err != nil {
		_ = ctl.CancelHeld(context.Background())
		return err
	}
	return nil
}

// swipeFrom moves a held touch from (x1,y1) to (x2,y2) and lifts it.
func (a *APKSim) swipeFrom(ctx context.Context, ctl *ApksimControl, x1, y1, x2, y2, ms int) error {
	steps := ms / int(apksimSwipeStep/time.Millisecond)
	if steps < 1 {
		steps = 1
	}
	t := time.NewTicker(apksimSwipeStep)
	defer t.Stop()
	for i := 1; i <= steps; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		x := x1 + (x2-x1)*i/steps
		y := y1 + (y2-y1)*i/steps
		if _, err := ctl.Do(ctx, fmt.Sprintf("input move %d %d", x, y)); err != nil {
			return err
		}
	}
	_, err := ctl.Do(ctx, fmt.Sprintf("input up %d %d", x2, y2))
	return err
}

// TypeText implements target.Actuator through the host IME's commitText.
// The text goes as a JSON string, so a newline or a quote cannot end the
// command early.
func (a *APKSim) TypeText(ctx context.Context, s string) error {
	if s == "" {
		return nil
	}
	_, err := a.do(ctx, apksimTextCommand(s))
	return err
}

func apksimTextCommand(s string) string {
	b, _ := json.Marshal(s)
	return "input text " + string(b)
}

// PressKey implements target.Actuator: a press and release of an Android
// keycode.
func (a *APKSim) PressKey(ctx context.Context, keycode int) error {
	_, err := a.do(ctx, "input key "+strconv.Itoa(keycode))
	return err
}

// Screenshot implements target.Screenshotter with the engine's PNG.
func (a *APKSim) Screenshot(ctx context.Context) ([]byte, error) {
	out, err := a.do(ctx, "screenshot")
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(out, target.PNGMagic) {
		return nil, fmt.Errorf("apksim %s: screenshot is not a PNG: %q", a.name, target.LastLine(string(out[:min(len(out), 200)])))
	}
	return out, nil
}

// Inspect implements target.Inspector from `dump-views`, the engine's own
// view tree. uiautomator does not run on apksim.
func (a *APKSim) Inspect(ctx context.Context) (*target.UI, error) {
	out, err := a.do(ctx, "dump-views")
	if err != nil {
		return nil, err
	}
	root, err := parseApksimViews(out)
	if err != nil {
		return nil, fmt.Errorf("apksim %s: dump-views: %w", a.name, err)
	}
	return &target.UI{Width: a.profile.Width, Height: a.profile.Height, Root: root}, nil
}

// apksimView is one node of the `dump-views` reply. Fields the parse does
// not use are left out, and the optional ones are pointers so a null reads
// as absent.
type apksimView struct {
	Class      string       `json:"class"`
	ID         *string      `json:"id"`
	ResourceID *string      `json:"resourceId"`
	Bounds     []float64    `json:"bounds"`
	Shown      *bool        `json:"shown"`
	Text       *string      `json:"text"`
	Desc       *string      `json:"desc"`
	Focused    bool         `json:"focused"`
	Enabled    *bool        `json:"enabled"`
	Clickable  bool         `json:"clickable"`
	Children   []apksimView `json:"children"`
}

type apksimViewDump struct {
	Windows []struct {
		Root *apksimView `json:"root"`
	} `json:"windows"`
}

// parseApksimViews turns the reply into one tree: a lone window's root, or
// a node holding every window's root.
func parseApksimViews(out []byte) (*target.Node, error) {
	var d apksimViewDump
	if err := json.Unmarshal(out, &d); err != nil {
		return nil, err
	}
	var roots []*target.Node
	for _, w := range d.Windows {
		if w.Root == nil {
			continue
		}
		if n := convertApksimView(*w.Root); n != nil {
			roots = append(roots, n)
		}
	}
	switch len(roots) {
	case 0:
		return nil, errors.New("no window has a view tree")
	case 1:
		return roots[0], nil
	}
	top := &target.Node{Children: roots}
	for i, r := range roots {
		if i == 0 {
			top.Bounds = r.Bounds
			continue
		}
		top.Bounds[0] = min(top.Bounds[0], r.Bounds[0])
		top.Bounds[1] = min(top.Bounds[1], r.Bounds[1])
		top.Bounds[2] = max(top.Bounds[2], r.Bounds[2])
		top.Bounds[3] = max(top.Bounds[3], r.Bounds[3])
	}
	top.Center = [2]int{(top.Bounds[0] + top.Bounds[2]) / 2, (top.Bounds[1] + top.Bounds[3]) / 2}
	return top, nil
}

// convertApksimView maps a node, or returns nil for one the engine says is
// not shown, which takes its children with it.
func convertApksimView(v apksimView) *target.Node {
	if v.Shown != nil && !*v.Shown {
		return nil
	}
	n := &target.Node{
		Class:     v.Class,
		Clickable: v.Clickable,
		Focused:   v.Focused,
		Disabled:  v.Enabled != nil && !*v.Enabled,
	}
	switch {
	case v.ResourceID != nil && *v.ResourceID != "":
		n.ID = *v.ResourceID
	case v.ID != nil && !strings.HasPrefix(*v.ID, "#"):
		n.ID = *v.ID
	}
	if v.Text != nil {
		n.Text = *v.Text
	}
	if v.Desc != nil {
		n.Desc = *v.Desc
	}
	if len(v.Bounds) == 4 {
		for i, b := range v.Bounds {
			n.Bounds[i] = int(b)
		}
	}
	n.Center = [2]int{(n.Bounds[0] + n.Bounds[2]) / 2, (n.Bounds[1] + n.Bounds[3]) / 2}
	for _, c := range v.Children {
		if cn := convertApksimView(c); cn != nil {
			n.Children = append(n.Children, cn)
		}
	}
	return n
}

// adbDevice is the simulator's adb entry as a Device, for the calls that go
// through adb (install, logcat, launch). It refuses before adb lists the
// serial.
func (a *APKSim) adbDevice() (*Device, error) {
	st := a.proc.Status()
	if st.State != "running" {
		return nil, fmt.Errorf("%w: %s", ErrApksimNotRunning, a.name)
	}
	if !st.Listed || !st.ADB.Ready() {
		return nil, fmt.Errorf("%w: apksim %s is not listed by adb yet", target.ErrDeviceUnreachable, a.name)
	}
	return NewDevice(a.rt.cfg.ADB, st.ADB, "", ""), nil
}

// Install implements target.Installer with `adb install -r`.
func (a *APKSim) Install(ctx context.Context, apks []string, opts target.InstallOptions) (*target.InstallResult, error) {
	defer a.begin()()
	d, err := a.adbDevice()
	if err != nil {
		return nil, err
	}
	return d.Install(ctx, apks, opts)
}

// Logcat implements target.Logcatter with `adb logcat`.
func (a *APKSim) Logcat(ctx context.Context, q target.LogcatQuery) (*target.Logcat, error) {
	a.MarkUsed()
	d, err := a.adbDevice()
	if err != nil {
		return nil, err
	}
	return d.Logcat(ctx, q)
}

// CheckLaunch implements target.Launcher. A launch without an activity is
// refused as unsupported: the launcher-activity lookup Android targets use
// (`cmd package resolve-activity`) is broken on apksim.
func (a *APKSim) CheckLaunch(app, activity string) error {
	if err := checkAndroidLaunch(app, activity); err != nil {
		return err
	}
	if activity == "" {
		return fmt.Errorf("%w: an apksim launch needs an activity", target.ErrNoControl)
	}
	return nil
}

// Launch implements target.Launcher with `adb shell am start -n
// pkg/activity`, the adb path Install takes. It does not need the control
// connection: right after the first install the engine had no control.sock
// yet, and a launch over it failed while adb's am start worked. CheckLaunch
// has limited both names to package and class characters, and the
// component reaches the device's shell through shellQuote.
//
// It sends no -W and asks no pidof, neither of which has been checked on
// apksim, so the result names the component asked for and no pid.
func (a *APKSim) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := a.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	defer a.begin()()
	d, err := a.adbDevice()
	if err != nil {
		return nil, err
	}
	component := app + "/" + activity
	out, err := d.adb.Shell(ctx, d.info.Serial, "am", "start", "-n", shellQuote(component))
	return parseAmStarting(component, out, err)
}

// apksimStream is a simulator's picture with input over the control
// connection. Video comes from the embedded stream; Touch, Scroll, Key and
// Text go through one ordered sender.
type apksimStream struct {
	*ApksimVideoStream
	a         *APKSim
	in        *apksimInput
	closeOnce sync.Once
	closeErr  error
}

// toDevice maps a point in stream space to device pixels. The video can be
// downscaled or rotated relative to the profile's size.
func (s *apksimStream) toDevice(x, y int32) (int, int) {
	m := s.Meta()
	return scaleToDevice(int(x), int(y), m.Width, m.Height, s.a.profile.Width, s.a.profile.Height)
}

func scaleToDevice(x, y, mw, mh, dw, dh int) (int, int) {
	if mw <= 0 || mh <= 0 || dw <= 0 || dh <= 0 {
		return x, y
	}
	if (mw > mh) != (dw > dh) {
		dw, dh = dh, dw
	}
	x, y = x*dw/mw, y*dh/mh
	return min(max(x, 0), dw-1), min(max(y, 0), dh-1)
}

// Touch implements target.Stream. It never blocks on the engine.
func (s *apksimStream) Touch(t target.Touch) error { return s.in.touch(t) }

// Scroll implements target.Stream as a mouse wheel at the point.
func (s *apksimStream) Scroll(sc target.Scroll) error {
	x, y := s.toDevice(sc.X, sc.Y)
	return s.in.send(fmt.Sprintf("input scroll %d %d %s %s", x, y, fmtFloat(sc.VScroll), fmtFloat(sc.HScroll)))
}

func fmtFloat(f float32) string { return strconv.FormatFloat(float64(f), 'f', -1, 32) }

// Key implements target.Stream with keydown and keyup. The engine takes
// modifiers only in `input key CTRL+A` form, which a held key cannot use.
func (s *apksimStream) Key(k target.Key) error {
	if k.Mods != 0 {
		return target.ErrModsUnsupported
	}
	verb := "keydown"
	if k.Action == target.KeyUp {
		verb = "keyup"
	}
	return s.in.send(fmt.Sprintf("input %s %d", verb, k.Keycode))
}

// Text implements target.TextTyper.
func (s *apksimStream) Text(str string) error {
	if str == "" {
		return nil
	}
	return s.in.send(apksimTextCommand(str))
}

// Close implements target.Stream: input first, so a touch still down is
// cancelled, then the picture.
func (s *apksimStream) Close() error {
	s.closeOnce.Do(func() {
		s.in.close()
		s.closeErr = s.ApksimVideoStream.Close()
		s.a.mu.Lock()
		s.a.streams--
		s.a.lastUsed = time.Now()
		s.a.mu.Unlock()
	})
	return s.closeErr
}

var errApksimInputClosed = errors.New("apksim: stream closed")

// apksimCmd is one queued command. touch is set for down, move, up and
// cancel, with the device point it carries.
type apksimCmd struct {
	line  string
	touch string
	x, y  int
}

// apksimInput sends a stream's input in arrival order on its own goroutine,
// so a caller never waits on the engine. Only a move may be replaced: a newer
// move takes the place of one still waiting at the tail. One pointer is live
// at a time, since the commands carry no pointer id.
type apksimInput struct {
	ctl     *ApksimControl
	scale   func(x, y int32) (int, int)
	onSend  func()
	mu      sync.Mutex
	queue   []apksimCmd
	closed  bool
	wake    chan struct{}
	done    chan struct{}
	down    bool // a pointer is down on intake
	pointer uint64
	// The sender's view: the last touch it sent, and whether it left a
	// touch down.
	sentDown     bool
	sentX, sentY int
}

func newApksimInput(ctl *ApksimControl, scale func(x, y int32) (int, int), onSend func()) *apksimInput {
	in := &apksimInput{ctl: ctl, scale: scale, onSend: onSend, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go in.run()
	return in
}

func (in *apksimInput) touch(t target.Touch) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return errApksimInputClosed
	}
	var verb string
	switch t.Action {
	case target.TouchDown:
		if in.down {
			return nil // a second pointer, or a repeated down
		}
		in.down, in.pointer, verb = true, t.PointerID, "down"
	case target.TouchMove:
		if !in.down || t.PointerID != in.pointer {
			return nil
		}
		verb = "move"
	case target.TouchUp, target.TouchCancel:
		if !in.down || t.PointerID != in.pointer {
			return nil
		}
		in.down = false
		verb = "up"
		if t.Action == target.TouchCancel {
			verb = "cancel"
		}
	default:
		return nil
	}
	x, y := in.scale(t.X, t.Y)
	c := apksimCmd{line: fmt.Sprintf("input %s %d %d", verb, x, y), touch: verb, x: x, y: y}
	if verb == "move" && len(in.queue) > 0 && in.queue[len(in.queue)-1].touch == "move" {
		in.queue[len(in.queue)-1] = c
	} else {
		in.queue = append(in.queue, c)
	}
	in.signal()
	return nil
}

func (in *apksimInput) send(line string) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return errApksimInputClosed
	}
	in.queue = append(in.queue, apksimCmd{line: line})
	in.signal()
	return nil
}

func (in *apksimInput) signal() {
	select {
	case in.wake <- struct{}{}:
	default:
	}
}

func (in *apksimInput) run() {
	defer close(in.done)
	for {
		in.mu.Lock()
		if in.closed {
			in.mu.Unlock()
			return
		}
		if len(in.queue) == 0 {
			in.mu.Unlock()
			<-in.wake
			continue
		}
		c := in.queue[0]
		in.queue = in.queue[1:]
		in.mu.Unlock()
		in.sendOne(c)
	}
}

// sendOne sends c with no caller's context: cancelling one would drop the
// connection every other caller shares. The connection's own deadline
// bounds it.
func (in *apksimInput) sendOne(c apksimCmd) {
	if in.onSend != nil {
		in.onSend()
	}
	if _, err := in.ctl.Do(context.Background(), c.line); err != nil {
		return
	}
	switch c.touch {
	case "down", "move":
		in.sentDown, in.sentX, in.sentY = true, c.x, c.y
	case "up", "cancel":
		in.sentDown = false
	}
}

// close stops intake, waits for the command in flight and drops the rest. A
// touch the sender left down is cancelled at the last point it sent.
func (in *apksimInput) close() {
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	in.closed = true
	in.queue = nil
	in.signal()
	in.mu.Unlock()
	<-in.done
	if in.sentDown {
		_, _ = in.ctl.Do(context.Background(), fmt.Sprintf("input cancel %d %d", in.sentX, in.sentY))
		in.sentDown = false
	}
}
