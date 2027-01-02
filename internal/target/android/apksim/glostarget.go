package apksim

// GlosTarget is one APK run by aglose's apksim (https://apksim.dev) as a loupe
// target. It is separate from Target, which drives Google's droidsim through
// the android CLI: the two programs share a name and nothing else (different
// launcher, different control protocol, different video path).
//
// One instance runs one APK, so a row is an APK file and installing another
// app means a different row. The launcher process is the instance: loupe
// starts it, reads "[apksim] control port N" from its output, and ends it by
// ending the launcher.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// GlosPrefix is the id prefix of every GlosTarget.
const GlosPrefix = "glos:"

// glosBootTimeout bounds the wait for the launcher to print its control port.
const glosBootTimeout = 120 * time.Second

var glosPortRe = lazyregexp.New(`control port (\d+)`)

// glosLimitations are the codes every row carries. Each names something the
// control port does not offer; the matrix is in docs/targets.md.
var glosLimitations = []string{
	"singleApp", "noInstall", "noUninstall", "noLogcat", "singleTouch", "noLiveResize",
}

// GlosTarget is one APK as a target.
type GlosTarget struct {
	name  string
	apk   string
	bin   string
	aapt2 string

	mu      sync.Mutex
	inst    *glosInstance
	booting chan struct{}
	lastErr string
	rot     int
}

// NewGlosTarget returns the target for apk. bin is the apksim binary. aapt2
// reads the APK's versions at boot; "" leaves them out.
func NewGlosTarget(name, apk, bin, aapt2 string) *GlosTarget {
	return &GlosTarget{name: name, apk: apk, bin: bin, aapt2: aapt2}
}

// ID implements target.Target.
func (g *GlosTarget) ID() string { return GlosPrefix + g.name }

// Kind implements target.Target. It reuses KindAPKSim: the web client and
// the device ordering group both programs as apksim; the id prefix tells
// them apart.
func (g *GlosTarget) Kind() target.Kind { return target.KindAPKSim }

// Label implements target.Target.
func (g *GlosTarget) Label() string { return g.name }

// APK is the file this row runs.
func (g *GlosTarget) APK() string { return g.apk }

// Describe implements target.Describer.
func (g *GlosTarget) Describe(context.Context) (target.Description, error) {
	return target.Description{Form: "phone", OS: "android", Transport: "apksim"}, nil
}

// Limitations implements the optional limitations list agents read.
func (g *GlosTarget) Limitations() []string { return append([]string(nil), glosLimitations...) }

// instance returns the running instance, or nil.
func (g *GlosTarget) instance() *glosInstance {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inst != nil && g.inst.alive() {
		return g.inst
	}
	return nil
}

// BootsOnOpen implements target.Booter.
func (g *GlosTarget) BootsOnOpen() bool { return g.instance() == nil }

// BootStatus implements target.BootReporter.
func (g *GlosTarget) BootStatus(context.Context) target.BootStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	bs := target.BootStatus{Target: g.ID(), State: "stopped", LastError: g.lastErr}
	switch {
	case g.inst != nil && g.inst.alive():
		bs.State, bs.ProcessAlive, bs.BootCompleted = "up", true, true
	case g.booting != nil:
		bs.State, bs.ProcessAlive = "booting", true
	}
	return bs
}

// Boot implements target.Starter. Concurrent calls join one launch.
func (g *GlosTarget) Boot(ctx context.Context) error {
	g.mu.Lock()
	if g.inst != nil && g.inst.alive() {
		g.mu.Unlock()
		return nil
	}
	if w := g.booting; w != nil {
		g.mu.Unlock()
		select {
		case <-w:
		case <-ctx.Done():
			return ctx.Err()
		}
		if g.instance() == nil {
			return errors.New("apksim: boot failed: " + g.lastError())
		}
		return nil
	}
	done := make(chan struct{})
	g.booting = done
	g.lastErr = ""
	g.mu.Unlock()

	inst, err := startGlosSnapshot(ctx, g.bin, g.apk, g.aapt2)

	g.mu.Lock()
	g.booting = nil
	if err != nil {
		g.lastErr = err.Error()
	} else {
		g.inst = inst
	}
	g.mu.Unlock()
	close(done)
	return err
}

func (g *GlosTarget) lastError() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastErr
}

// Stop implements target.Stopper: it ends the launcher, which ends the instance.
func (g *GlosTarget) Stop(context.Context) error {
	g.mu.Lock()
	inst := g.inst
	g.inst = nil
	g.mu.Unlock()
	if inst != nil {
		inst.stop()
	}
	return nil
}

// ctl returns the instance, booting it first when it is not running.
func (g *GlosTarget) ctl(ctx context.Context) (*glosInstance, error) {
	if i := g.instance(); i != nil {
		return i, nil
	}
	if target.RunningOnly(ctx) {
		return nil, target.ErrNotRunning
	}
	if err := g.Boot(ctx); err != nil {
		return nil, err
	}
	if i := g.instance(); i != nil {
		return i, nil
	}
	return nil, errors.New("apksim: instance is not running")
}

// Open implements target.Target.
func (g *GlosTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	inst, err := g.ctl(ctx)
	if err != nil {
		return nil, err
	}
	fps := opts.MaxFPS
	if fps <= 0 {
		fps = target.DefaultMaxFPS
	}
	vs, err := OpenGlosStream(ctx, GlosStreamConfig{
		Dial:    inst.dialAuthed,
		Name:    g.name,
		BitRate: opts.BitRate,
		MaxFPS:  fps,
	})
	if err != nil {
		return nil, err
	}
	return &glosStream{GlosStream: vs, input: inst.newClient()}, nil
}

// --- target.Actuator and friends -------------------------------------------

// Tap implements target.Actuator.
func (g *GlosTarget) Tap(ctx context.Context, x, y int) error {
	return g.input(ctx, fmt.Sprintf("tap %d %d", x, y))
}

// Swipe implements target.Actuator.
func (g *GlosTarget) Swipe(ctx context.Context, x1, y1, x2, y2, ms int) error {
	if ms <= 0 {
		ms = 300
	}
	return g.input(ctx, fmt.Sprintf("swipe %d %d %d %d %d", x1, y1, x2, y2, ms))
}

// TypeText implements target.Actuator. A newline is an Enter key, because a
// newline inside the line would end the command.
func (g *GlosTarget) TypeText(ctx context.Context, s string) error {
	inst, err := g.ctl(ctx)
	if err != nil {
		return err
	}
	return typeLines(inst.query, s)
}

// PressKey implements target.Actuator.
func (g *GlosTarget) PressKey(ctx context.Context, keycode int) error {
	line, err := glosKeyLine(keycode, 0)
	if err != nil {
		return err
	}
	return g.input(ctx, line)
}

func (g *GlosTarget) input(ctx context.Context, line string) error {
	inst, err := g.ctl(ctx)
	if err != nil {
		return err
	}
	return inst.query.act(ctx, line)
}

// typeLines sends s through c, one `type` per line and an Enter between.
func typeLines(c *glosClient, s string) error {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	parts := strings.Split(s, "\n")
	for i, p := range parts {
		if i > 0 {
			if err := c.act(context.Background(), "key ENTER"); err != nil {
				return err
			}
		}
		p = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, p)
		if p == "" {
			continue
		}
		if err := c.act(context.Background(), "type "+p); err != nil {
			return err
		}
	}
	return nil
}

// glosKeyNames maps Android keycodes to the key names apksim's `key` takes.
var glosKeyNames = map[int]string{
	66: "ENTER", 67: "DEL", 112: "FORWARD_DEL", 62: "SPACE", 61: "TAB", 111: "ESCAPE",
	19: "DPAD_UP", 20: "DPAD_DOWN", 21: "DPAD_LEFT", 22: "DPAD_RIGHT", 23: "DPAD_CENTER",
	122: "MOVE_HOME", 123: "MOVE_END", 92: "PAGE_UP", 93: "PAGE_DOWN",
	187: "APP_SWITCH", 82: "MENU",
}

// glosKeyLine turns a keycode and modifiers into a control line.
func glosKeyLine(keycode int, mods target.Mods) (string, error) {
	switch keycode {
	case target.KeycodeHome:
		return "home", nil
	case target.KeycodeBack:
		return "back", nil
	}
	name, ok := glosKeyNames[keycode]
	if !ok {
		// Letters and digits are text.
		switch {
		case keycode >= 29 && keycode <= 54: // KEYCODE_A..Z
			c := rune('a' + keycode - 29)
			if mods&target.ModShift != 0 {
				c -= 'a' - 'A'
				mods &^= target.ModShift
			}
			if mods == 0 {
				return "type " + string(c), nil
			}
			name = strings.ToUpper(string(c))
		case keycode >= 7 && keycode <= 16: // KEYCODE_0..9
			if mods == 0 {
				return "type " + strconv.Itoa(keycode-7), nil
			}
			name = strconv.Itoa(keycode - 7)
		default:
			return "", fmt.Errorf("apksim: keycode %d has no apksim key name", keycode)
		}
	}
	line := "key " + name
	if mods != 0 {
		line += " 1"
		if mods&target.ModShift != 0 {
			line += " shift"
		}
		if mods&target.ModCtrl != 0 {
			line += " ctrl"
		}
		if mods&target.ModAlt != 0 {
			line += " alt"
		}
		if mods&target.ModMeta != 0 {
			line += " meta"
		}
	}
	return line, nil
}

// PressKeyMods implements target.ModKeyPresser.
func (g *GlosTarget) PressKeyMods(ctx context.Context, keycode int, mods target.Mods) error {
	line, err := glosKeyLine(keycode, mods)
	if err != nil {
		return err
	}
	return g.input(ctx, line)
}

// LongPress implements target.LongPresser: a touch held for ms.
func (g *GlosTarget) LongPress(ctx context.Context, x, y, ms int) error {
	if ms <= 0 {
		ms = 600
	}
	inst, err := g.ctl(ctx)
	if err != nil {
		return err
	}
	if err := inst.query.act(ctx, fmt.Sprintf("touch down %d %d", x, y)); err != nil {
		return err
	}
	select {
	case <-time.After(time.Duration(ms) * time.Millisecond):
	case <-ctx.Done():
	}
	// The release goes out even when ctx ended, or the finger stays down.
	return inst.query.act(context.WithoutCancel(ctx), fmt.Sprintf("touch up %d %d", x, y))
}

// glosPinchBase is the finger distance, in pixels, a pinch of scale 1 starts
// from. apksim's pinch takes the distance before and after.
const glosPinchBase = 200

// Pinch implements target.Pincher.
func (g *GlosTarget) Pinch(ctx context.Context, x, y int, scale float64, ms int) error {
	if scale <= 0 {
		return errors.New("apksim: pinch scale must be above 0")
	}
	if ms <= 0 {
		ms = 300
	}
	return g.input(ctx, fmt.Sprintf("pinch %d %d %d %d %d", x, y, glosPinchBase, int(glosPinchBase*scale), ms))
}

// ScreenSize implements target.ScreenSizer, in the stream's pixel space.
func (g *GlosTarget) ScreenSize(ctx context.Context) (int, int, error) {
	inst, err := g.ctl(ctx)
	if err != nil {
		return 0, 0, err
	}
	r, err := inst.query.do(ctx, "size")
	if err != nil {
		return 0, 0, err
	}
	return parseGlosSize(r)
}

var glosSizeRe = lazyregexp.New(`\((\d+)x(\d+) px\)`)

func parseGlosSize(reply string) (int, int, error) {
	m := glosSizeRe.FindStringSubmatch(reply)
	if m == nil {
		return 0, 0, fmt.Errorf("apksim: cannot read size from %q", reply)
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	return w, h, nil
}

// Rotate implements target.Rotator for 0 (portrait), 1 (ROTATION_90) and 3
// (ROTATION_270). apksim has no upside-down.
func (g *GlosTarget) Rotate(ctx context.Context, to int) error {
	var arg string
	switch to {
	case 0:
		arg = "portrait"
	case 1:
		arg = "landscape" // ROTATION_90
	case 3:
		arg = "left" // ROTATION_270; "right" turns the display back instead
	default:
		return fmt.Errorf("apksim: rotation %d is not offered (0, 1 or 3)", to)
	}
	if err := g.input(ctx, "rotate "+arg); err != nil {
		return err
	}
	g.mu.Lock()
	g.rot = to
	g.mu.Unlock()
	return nil
}

// Rotation implements target.Rotator.
func (g *GlosTarget) Rotation(ctx context.Context) (int, error) {
	w, h, err := g.ScreenSize(ctx)
	if err != nil {
		return 0, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if w <= h {
		g.rot = 0
	} else if g.rot == 0 || g.rot == 2 {
		g.rot = 1
	}
	return g.rot, nil
}

// CheckURL implements target.URLOpener.
func (g *GlosTarget) CheckURL(u string) error {
	if strings.ContainsAny(u, " \t\r\n") {
		return errors.New("apksim opens a URL with no spaces")
	}
	return target.CheckURL(u)
}

// OpenURL implements target.URLOpener.
func (g *GlosTarget) OpenURL(ctx context.Context, u string) (*target.LaunchResult, error) {
	if err := g.CheckURL(u); err != nil {
		return nil, err
	}
	if err := g.input(ctx, "open "+u); err != nil {
		return nil, target.RedactErr(err, u)
	}
	return &target.LaunchResult{}, nil
}

// Screenshot implements target.Screenshotter. apksim writes the PNG to a path
// of ours, which has to be outside $HOME on macOS.
func (g *GlosTarget) Screenshot(ctx context.Context) ([]byte, error) {
	inst, err := g.ctl(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "loupe-glos-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	f := filepath.Join(dir, "shot.png")
	if err := inst.query.act(ctx, "shot "+f); err != nil {
		return nil, err
	}
	return os.ReadFile(f)
}

// Inspect implements target.Inspector from apksim's `ui tree`.
func (g *GlosTarget) Inspect(ctx context.Context) (*target.UI, error) {
	inst, err := g.ctl(ctx)
	if err != nil {
		return nil, err
	}
	r, err := inst.query.do(ctx, "ui tree")
	if err != nil {
		return nil, err
	}
	ui, err := parseGlosTree([]byte(r))
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	ui.Rotation = g.rot
	g.mu.Unlock()
	return ui, nil
}

type glosNode struct {
	Type     string     `json:"type"`
	Class    string     `json:"class"`
	ResID    string     `json:"resId"`
	Bounds   []int      `json:"bounds"`
	Focused  bool       `json:"focused"`
	Title    string     `json:"title"`
	Vis      string     `json:"visibility"`
	Children []glosNode `json:"children"`
	Sem      struct {
		Text       string `json:"text"`
		Desc       string `json:"desc"`
		Role       string `json:"role"`
		TestTag    string `json:"testTag"`
		Clickable  bool   `json:"clickable"`
		LongClick  bool   `json:"longClickable"`
		Scrollable bool   `json:"scrollable"`
		Editable   bool   `json:"editable"`
		Selected   bool   `json:"selected"`
		Toggle     any    `json:"toggle"`
	} `json:"semantics"`
}

type glosTree struct {
	Display struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"display"`
	Windows []glosNode `json:"windows"`
}

// parseGlosTree converts apksim's tree to loupe's. A node with no text, label,
// id or behaviour is structure: its children move up into its parent.
func parseGlosTree(b []byte) (*target.UI, error) {
	var t glosTree
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("apksim: ui tree: %w", err)
	}
	if t.Display.Width <= 0 || t.Display.Height <= 0 {
		return nil, errors.New("apksim: ui tree has no display size")
	}
	root := &target.Node{
		Class:  "Display",
		Bounds: [4]int{0, 0, t.Display.Width, t.Display.Height},
		Center: [2]int{t.Display.Width / 2, t.Display.Height / 2},
	}
	for i := range t.Windows {
		root.Children = append(root.Children, convertGlos(&t.Windows[i])...)
	}
	return &target.UI{Width: t.Display.Width, Height: t.Display.Height, Root: root}, nil
}

func convertGlos(n *glosNode) []*target.Node {
	if n.Vis == "gone" {
		return nil
	}
	var kids []*target.Node
	for i := range n.Children {
		kids = append(kids, convertGlos(&n.Children[i])...)
	}
	s := n.Sem
	text, desc := s.Text, s.Desc
	if text == "" && n.Type == "window" {
		text = n.Title
	}
	id := n.ResID
	if id == "" {
		id = s.TestTag
	}
	keep := text != "" || desc != "" || id != "" || s.Clickable || s.Scrollable || s.Editable || s.LongClick
	if !keep || len(n.Bounds) != 4 {
		return kids
	}
	b := [4]int{n.Bounds[0], n.Bounds[1], n.Bounds[2], n.Bounds[3]}
	class := n.Class
	if i := strings.LastIndexByte(class, '.'); i >= 0 {
		class = class[i+1:]
	}
	if class == "" {
		class = n.Type
	}
	if s.Editable {
		class = "EditText"
	}
	node := &target.Node{
		Class: class, ID: id, Text: text, Desc: desc, Bounds: b,
		Center:     [2]int{(b[0] + b[2]) / 2, (b[1] + b[3]) / 2},
		Clickable:  s.Clickable,
		Scrollable: s.Scrollable,
		Selected:   s.Selected,
		Focused:    n.Focused,
		Children:   kids,
	}
	if s.Toggle != nil {
		node.Checkable = true
		if v, ok := s.Toggle.(bool); ok {
			node.Checked = v
		}
	}
	return []*target.Node{node}
}

// --- the instance ----------------------------------------------------------

// glosInstance is one running launcher and the way to reach its control port.
type glosInstance struct {
	cmd      *exec.Cmd
	port     int
	token    string
	tokenDir string
	done     chan struct{}
	query    *glosClient
	// apk is what the APK declared at boot, zero when it was not read.
	// apkStat and apkPath are the file as it was then.
	apk     target.InstalledApp
	apkStat os.FileInfo
	apkPath string

	// mu guards what follows, which the app reads change.
	mu sync.Mutex
	// bootPID is the first process seen running the app, and lastPID the
	// latest. restarted is set once a process other than the first ran a
	// replaced file, and stays set.
	bootPID, lastPID int
	restarted        bool
	// seen is the package the last activity window named, for as long as
	// the process that showed it runs.
	seen string
}

func (i *glosInstance) alive() bool {
	select {
	case <-i.done:
		return false
	default:
		return true
	}
}

// startGlosInstance launches bin on apk and waits for its control port. The
// launcher is not given --adb, so adb never lists the instance as a device.
func startGlosInstance(ctx context.Context, bin, apk string) (*glosInstance, error) {
	if bin == "" {
		return nil, errors.New("apksim: the apksim binary was not found")
	}
	tb := make([]byte, 16)
	if _, err := rand.Read(tb); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tb)
	dir, err := os.MkdirTemp("", "loupe-glos-tok-")
	if err != nil {
		return nil, err
	}
	tf := filepath.Join(dir, "token")
	if err := os.WriteFile(tf, []byte(token), 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	cmd := exec.Command(bin, "--headless", "--no-network", "--control", "auto", "--control-token-file", tf, apk)
	pr, pw, err := os.Pipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	pw.Close()
	inst := &glosInstance{cmd: cmd, token: token, tokenDir: dir, done: make(chan struct{})}
	ports := make(chan int, 1)
	var tail glosTail
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		sent := false
		for sc.Scan() {
			line := sc.Text()
			tail.add(line)
			if !sent {
				if m := glosPortRe.FindStringSubmatch(line); m != nil {
					p, _ := strconv.Atoi(m[1])
					ports <- p
					sent = true
				}
			}
		}
		pr.Close()
	}()
	go func() {
		_ = cmd.Wait()
		close(inst.done)
		os.RemoveAll(dir)
	}()
	select {
	case inst.port = <-ports:
	case <-inst.done:
		return nil, fmt.Errorf("apksim exited before offering a control port: %s", tail.String())
	case <-time.After(glosBootTimeout):
		inst.stop()
		return nil, fmt.Errorf("apksim did not offer a control port in %s: %s", glosBootTimeout, tail.String())
	case <-ctx.Done():
		inst.stop()
		return nil, ctx.Err()
	}
	inst.query = inst.newClient()
	return inst, nil
}

// stop ends the launcher, which ends the instance.
func (i *glosInstance) stop() {
	if i.cmd.Process == nil {
		return
	}
	_ = i.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-i.done:
	case <-time.After(5 * time.Second):
		_ = i.cmd.Process.Kill()
		<-i.done
	}
	if i.query != nil {
		i.query.close()
	}
}

// dialAuthed opens a control connection and authenticates it.
func (i *glosInstance) dialAuthed(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(i.port)))
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(c, "auth %s\n", i.token); err != nil {
		c.Close()
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	_ = c.SetReadDeadline(time.Time{})
	if err != nil || strings.TrimSpace(line) != "ok" {
		c.Close()
		return nil, fmt.Errorf("apksim: control auth failed: %q %v", strings.TrimSpace(line), err)
	}
	return c, nil
}

func (i *glosInstance) newClient() *glosClient { return &glosClient{dial: i.dialAuthed} }

// glosTail keeps the last few launcher lines for an error message.
type glosTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *glosTail) add(l string) {
	t.mu.Lock()
	t.lines = append(t.lines, l)
	if len(t.lines) > 8 {
		t.lines = t.lines[1:]
	}
	t.mu.Unlock()
}

func (t *glosTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, " | ")
}

// --- control client --------------------------------------------------------

// glosClient is one request-reply control connection: a line out, a line
// back. It dials on first use and again after an error.
type glosClient struct {
	dial func(context.Context) (net.Conn, error)

	mu   sync.Mutex
	conn net.Conn
	br   *bufio.Reader
}

// do sends one line and returns the reply. A reply starting "error" is an
// error. A line with a newline in it is refused: it would be two commands.
func (c *glosClient) do(ctx context.Context, line string) (string, error) {
	if strings.ContainsAny(line, "\r\n") {
		return "", errors.New("apksim: control line contains a newline")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		cn, err := c.dial(ctx)
		if err != nil {
			return "", err
		}
		c.conn, c.br = cn, bufio.NewReaderSize(cn, 256<<10)
	}
	dl := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	_ = c.conn.SetDeadline(dl)
	fail := func(err error) (string, error) {
		c.conn.Close()
		c.conn, c.br = nil, nil
		return "", err
	}
	if _, err := fmt.Fprintf(c.conn, "%s\n", line); err != nil {
		return fail(err)
	}
	r, err := c.br.ReadString('\n')
	if err != nil {
		return fail(err)
	}
	r = strings.TrimRight(r, "\r\n")
	if strings.HasPrefix(r, "error") {
		return r, errors.New("apksim: " + r)
	}
	return r, nil
}

// act sends an action command and requires an "ok" reply. apksim answers a
// refused action in prose ("unknown key: X"), not with an "error" prefix, so
// an action that is not acknowledged is an error.
func (c *glosClient) act(ctx context.Context, line string) error {
	r, err := c.do(ctx, line)
	if err != nil {
		return err
	}
	if r != "ok" && !strings.HasPrefix(r, "ok ") && !strings.HasPrefix(r, "ok,") {
		return fmt.Errorf("apksim: %s: %s", strings.Fields(line)[0], r)
	}
	return nil
}

func (c *glosClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.Close()
		c.conn, c.br = nil, nil
	}
}

// --- stream with input -----------------------------------------------------

// glosStream is a GlosStream that also takes touch, scroll and key input.
type glosStream struct {
	*GlosStream
	input *glosClient
}

// Touch implements target.Stream. apksim takes one pointer; a second one is
// dropped rather than sent as a second finger on the first.
func (s *glosStream) Touch(t target.Touch) error {
	if t.PointerID != 0 {
		return nil
	}
	var verb string
	switch t.Action {
	case target.TouchDown:
		verb = "down"
	case target.TouchMove:
		verb = "move"
	case target.TouchUp:
		verb = "up"
	case target.TouchCancel:
		verb = "cancel"
	default:
		return nil
	}
	return s.input.act(context.Background(), fmt.Sprintf("touch %s %d %d", verb, t.X, t.Y))
}

// Scroll implements target.Stream: a wheel step at the point.
func (s *glosStream) Scroll(sc target.Scroll) error {
	if sc.VScroll == 0 {
		return nil
	}
	return s.input.act(context.Background(), fmt.Sprintf("wheel %d %d %s", sc.X, sc.Y,
		strconv.FormatFloat(float64(sc.VScroll), 'f', -1, 32)))
}

// Key implements target.Stream. Only the press is sent; apksim's key command
// is a whole press.
func (s *glosStream) Key(k target.Key) error {
	if k.Action == target.KeyUp {
		return nil
	}
	line, err := glosKeyLine(int(k.Keycode), k.Mods)
	if err != nil {
		return err
	}
	return s.input.act(context.Background(), line)
}

// Text implements target.TextTyper.
func (s *glosStream) Text(text string) error { return typeLines(s.input, text) }

// Close implements target.Stream.
func (s *glosStream) Close() error {
	s.input.close()
	return s.GlosStream.Close()
}
