package apksim

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// fakeGlosControl answers each line with the reply for its first word and
// records every line it saw.
type fakeGlosControl struct {
	ln      net.Listener
	mu      sync.Mutex
	lines   []string
	replies map[string]string
}

// set changes the reply for a command word while the server runs.
func (f *fakeGlosControl) set(word, reply string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[word] = reply
}

func newFakeGlosControl(t *testing.T, replies map[string]string) *fakeGlosControl {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGlosControl{ln: ln, replies: replies}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					l, err := br.ReadString('\n')
					if err != nil {
						return
					}
					l = strings.TrimSpace(l)
					f.mu.Lock()
					f.lines = append(f.lines, l)
					r, ok := f.replies[strings.Fields(l)[0]]
					f.mu.Unlock()
					if !ok {
						r = "ok"
					}
					c.Write([]byte(r + "\n"))
				}
			}()
		}
	}()
	return f
}

func (f *fakeGlosControl) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...)
}

func (f *fakeGlosControl) client() *glosClient {
	return &glosClient{dial: func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", f.ln.Addr().String())
	}}
}

func TestGlosClientRefusesNewlineAndSurfacesErrors(t *testing.T) {
	f := newFakeGlosControl(t, map[string]string{"bad": "error: nope"})
	c := f.client()
	defer c.close()
	if _, err := c.do(context.Background(), "tap 1 2\nquit"); err == nil {
		t.Fatal("a line with a newline was sent")
	}
	if r, err := c.do(context.Background(), "tap 1 2"); err != nil || r != "ok" {
		t.Fatalf("tap = %q, %v", r, err)
	}
	if _, err := c.do(context.Background(), "bad"); err == nil {
		t.Fatal("an error reply was not an error")
	}
	for _, l := range f.seen() {
		if l == "quit" {
			t.Fatal("the second command of an injected line reached apksim")
		}
	}
}

// Interfaces the HTTP layer asserts on: a missing method is a silent 501.
var (
	_ target.Target        = (*GlosTarget)(nil)
	_ target.Actuator      = (*GlosTarget)(nil)
	_ target.Pincher       = (*GlosTarget)(nil)
	_ target.LongPresser   = (*GlosTarget)(nil)
	_ target.ModKeyPresser = (*GlosTarget)(nil)
	_ target.Inspector     = (*GlosTarget)(nil)
	_ target.Screenshotter = (*GlosTarget)(nil)
	_ target.Rotator       = (*GlosTarget)(nil)
	_ target.URLOpener     = (*GlosTarget)(nil)
	_ target.ScreenSizer   = (*GlosTarget)(nil)
	_ target.Starter       = (*GlosTarget)(nil)
	_ target.Stopper       = (*GlosTarget)(nil)
	_ target.Booter        = (*GlosTarget)(nil)
	_ target.BootReporter  = (*GlosTarget)(nil)
	_ target.Describer     = (*GlosTarget)(nil)
	_ target.AppInfo       = (*GlosTarget)(nil)
	_ target.AppLister     = (*GlosTarget)(nil)
	_ target.AppPIDFinder  = (*GlosTarget)(nil)
	_ target.Stream        = (*glosStream)(nil)
	_ target.TextTyper     = (*glosStream)(nil)
)

func TestGlosActRequiresOK(t *testing.T) {
	f := newFakeGlosControl(t, map[string]string{"key": "unknown key: X", "rotate": "ok, 1 activity updated (portrait, rotation 0)"})
	c := f.client()
	defer c.close()
	if err := c.act(context.Background(), "key X"); err == nil {
		t.Fatal("an unknown-key reply was taken as success")
	}
	if err := c.act(context.Background(), "rotate portrait"); err != nil {
		t.Fatalf("an ok reply with detail failed: %v", err)
	}
}

func TestGlosTypeLinesSplitsNewlines(t *testing.T) {
	f := newFakeGlosControl(t, nil)
	c := f.client()
	defer c.close()
	if err := typeLines(c, "hi there\r\nsecond\x01"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(f.seen(), "|")
	if want := "type hi there|key ENTER|type second"; got != want {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

func TestGlosKeyLine(t *testing.T) {
	for _, tc := range []struct {
		code int
		mods target.Mods
		want string
	}{
		{target.KeycodeHome, 0, "home"},
		{target.KeycodeBack, 0, "back"},
		{66, 0, "key ENTER"},
		{67, 0, "key DEL"},
		{29, 0, "type a"},
		{29, target.ModShift, "type A"},
		{29, target.ModCtrl, "key A 1 ctrl"},
		{7, 0, "type 0"},
	} {
		got, err := glosKeyLine(tc.code, tc.mods)
		if err != nil || got != tc.want {
			t.Errorf("glosKeyLine(%d, %v) = %q, %v; want %q", tc.code, tc.mods, got, err, tc.want)
		}
	}
	if got, _ := glosKeyLine(187, 0); got != "key APP_SWITCH" {
		t.Errorf("app switch = %q", got)
	}
	if _, err := glosKeyLine(27, 0); err == nil {
		t.Error("camera has no apksim key but did not error")
	}
}

func TestGlosStreamInput(t *testing.T) {
	f := newFakeGlosControl(t, nil)
	s := &glosStream{input: f.client()}
	defer s.input.close()
	_ = s.Touch(target.Touch{Action: target.TouchDown, X: 10, Y: 20})
	_ = s.Touch(target.Touch{Action: target.TouchMove, X: 11, Y: 21})
	_ = s.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: 1, Y: 1}) // second finger: dropped
	_ = s.Touch(target.Touch{Action: target.TouchUp, X: 11, Y: 21})
	_ = s.Scroll(target.Scroll{X: 5, Y: 6, VScroll: -2})
	_ = s.Key(target.Key{Action: target.KeyUp, Keycode: 66}) // release: dropped
	_ = s.Key(target.Key{Action: target.KeyDown, Keycode: 66})
	got := strings.Join(f.seen(), "|")
	want := "touch down 10 20|touch move 11 21|touch up 11 21|wheel 5 6 -2|key ENTER"
	if got != want {
		t.Fatalf("lines = %q\nwant      %q", got, want)
	}
}

func TestParseGlosSize(t *testing.T) {
	w, h, err := parseGlosSize("phone 411x891 dp (822x1782 px)")
	if err != nil || w != 822 || h != 1782 {
		t.Fatalf("size = %d x %d, %v", w, h, err)
	}
	if _, _, err := parseGlosSize("ok"); err == nil {
		t.Fatal("no error for an unparseable size")
	}
}

func TestParseGlosTree(t *testing.T) {
	const tree = `{"display":{"width":822,"height":1782,"density":2},"windows":[
	 {"type":"window","class":"Window","title":"App","bounds":[0,0,822,1782],"children":[
	  {"type":"view","class":"android.widget.FrameLayout","bounds":[0,0,822,1782],"children":[
	   {"type":"compose","class":"Button","bounds":[100,200,300,260],"semantics":{"text":"Go","clickable":true}},
	   {"type":"compose","bounds":[0,300,822,900],"semantics":{"scrollable":true}},
	   {"type":"compose","bounds":[0,0,10,10],"visibility":"gone","semantics":{"text":"hidden"}},
	   {"type":"compose","bounds":[20,20,200,80],"semantics":{"editable":true,"desc":"Name"}}]}]}]}`
	ui, err := parseGlosTree([]byte(tree))
	if err != nil {
		t.Fatal(err)
	}
	if ui.Width != 822 || ui.Height != 1782 {
		t.Fatalf("size %dx%d", ui.Width, ui.Height)
	}
	var all []*target.Node
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		all = append(all, n)
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(ui.Root)
	byText := map[string]*target.Node{}
	for _, n := range all {
		byText[n.Text+"/"+n.Desc] = n
		if n.Text == "hidden" {
			t.Error("a gone node was kept")
		}
	}
	b := byText["Go/"]
	if b == nil || !b.Clickable || b.Center != [2]int{200, 230} {
		t.Fatalf("button = %+v", b)
	}
	if e := byText["/Name"]; e == nil || e.Class != "EditText" {
		t.Fatalf("field = %+v", e)
	}
	// The structural FrameLayout has no label or behaviour: it is not a node.
	for _, n := range all {
		if n.Class == "FrameLayout" {
			t.Error("a structural container was kept")
		}
	}
}

func TestScopedReadCannotStartGlos(t *testing.T) {
	g := NewGlosTarget("test", "missing.apk", "/missing/launcher")
	if _, err := g.ctl(target.WithRunningOnly(t.Context())); err != target.ErrNotRunning {
		t.Fatalf("stopped control: %v", err)
	}
}
