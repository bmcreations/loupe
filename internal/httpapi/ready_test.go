package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

const readyPkg = "com.example.pr"

// readyFake is a target that reports readiness signals. Each hook answers one
// read of sample n, counted from 1; a nil hook answers as a ready app does.
type readyFake struct {
	launchTarget

	mu       sync.Mutex
	n        int
	events   []string
	checkErr error
	alive    func(n int) (bool, error)
	front    func(n int) (string, error)
	tree     func(n int) (*target.UI, error)
}

func newReadyFake() *readyFake {
	return &readyFake{launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}}}
}

func (f *readyFake) note(e string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *readyFake) sample() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *readyFake) Launch(ctx context.Context, pkg, activity string) (*target.LaunchResult, error) {
	f.note("launch")
	return f.launchTarget.Launch(ctx, pkg, activity)
}

func (f *readyFake) CheckReady(context.Context) error {
	f.note("check")
	return f.checkErr
}

// AppAlive is the first read of a sample, so it starts one.
func (f *readyFake) AppAlive(_ context.Context, pkg string, pid int) (bool, error) {
	f.mu.Lock()
	f.n++
	n := f.n
	f.mu.Unlock()
	if pkg != readyPkg || pid != 4242 {
		return false, errors.New("asked about another process")
	}
	if f.alive != nil {
		return f.alive(n)
	}
	return true, nil
}

func (f *readyFake) FrontApp(context.Context) (string, error) {
	if f.front != nil {
		return f.front(f.sample())
	}
	return readyPkg, nil
}

func (f *readyFake) Inspect(context.Context) (*target.UI, error) {
	if f.tree != nil {
		return f.tree(f.sample())
	}
	return readyUI("Welcome"), nil
}

func readyUI(text string) *target.UI {
	return &target.UI{Width: 100, Height: 200, Root: &target.Node{Class: "FrameLayout", Bounds: [4]int{0, 0, 100, 200}, Text: text}}
}

// drawnFake is a readyFake with a frame source.
type drawnFake struct {
	*readyFake
	cold     bool
	noSource bool
	watchErr error
	fresh    func(n int) bool
}

func (f *drawnFake) WatchDraw(_ context.Context, pkg string) (target.DrawWatch, error) {
	f.note("watch")
	if f.watchErr != nil {
		return target.DrawWatch{}, f.watchErr
	}
	w := target.DrawWatch{Cold: f.cold}
	if !f.noSource {
		w.Fresh = func(context.Context, int) (bool, error) {
			return f.fresh != nil && f.fresh(f.sample()), nil
		}
	}
	return w, nil
}

// simReadyFake is a readyFake of a simulator's kind, which has no drawn
// signal and no reason to give for it.
type simReadyFake struct{ *readyFake }

func (simReadyFake) Kind() target.Kind { return target.KindSimulator }

// newReadyServer serves t on a clock that only the wait's own sleeps move.
func newReadyServer(t *testing.T, tg target.Target) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(tg)
	s := &Server{mgr: m, token: "secret", aapt2: fakeAAPT2(t, readyPkg)}
	var clock atomic.Int64
	s.previews.now = func() time.Time { return time.Unix(0, clock.Load()) }
	s.previews.sleep = func(ctx context.Context, d time.Duration) error {
		clock.Add(int64(d))
		return ctx.Err()
	}
	return s
}

type readyAnswer struct {
	status int
	raw    map[string]json.RawMessage
	ready  *LaunchReady
	failed ReadyFailed
}

func decodeReady(t *testing.T, w *httptest.ResponseRecorder) readyAnswer {
	t.Helper()
	a := readyAnswer{status: w.Code}
	if err := json.Unmarshal(w.Body.Bytes(), &a.raw); err != nil {
		t.Fatalf("answer %d is not JSON: %s", w.Code, w.Body)
	}
	if b, ok := a.raw["ready"]; ok {
		if err := json.Unmarshal(b, &a.ready); err != nil {
			t.Fatal(err)
		}
	}
	if w.Code != http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &a.failed); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

// launchReady is POST /api/input's launch with ready as its "ready".
func launchReady(t *testing.T, s *Server, ready string) readyAnswer {
	t.Helper()
	body := `{"action":"launch","package":"` + readyPkg + `"`
	if ready != "" {
		body += `,"ready":` + ready
	}
	return decodeReady(t, serveOn(s, http.MethodPost, "/api/input?target=dev1", body+"}", nil))
}

func installReadyQuery(t *testing.T, s *Server, query string) readyAnswer {
	t.Helper()
	return decodeReady(t, serveOn(s, http.MethodPost, "/api/install?target=dev1"+query, apk, nil))
}

func TestLaunchWithoutReadyIsUnchanged(t *testing.T) {
	f := newReadyFake()
	s := newReadyServer(t, &drawnFake{readyFake: f, cold: true})
	for name, a := range map[string]readyAnswer{
		"input":   launchReady(t, s, ""),
		"install": installReadyQuery(t, s, "&launch=1"),
		"ready=0": installReadyQuery(t, s, "&launch=1&ready=0"),
	} {
		if a.status != http.StatusOK {
			t.Errorf("%s: status %d: %v", name, a.status, a.raw)
		}
		if _, ok := a.raw["ready"]; ok {
			t.Errorf("%s: answered ready unasked", name)
		}
	}
	if f.n != 0 || slices.Contains(f.events, "check") || slices.Contains(f.events, "watch") {
		t.Errorf("a launch without ready read the adapter: %d samples, %v", f.n, f.events)
	}
}

func TestLaunchWaitsUntilTheAppHoldsStill(t *testing.T) {
	for _, path := range []string{"input", "install"} {
		t.Run(path, func(t *testing.T) {
			f := newReadyFake()
			// In front from the third sample.
			f.front = func(n int) (string, error) {
				if n < 3 {
					return "com.android.launcher", nil
				}
				return readyPkg, nil
			}
			s := newReadyServer(t, &drawnFake{readyFake: f, cold: true, fresh: func(n int) bool { return n >= 2 }})
			var a readyAnswer
			if path == "input" {
				a = launchReady(t, s, `{}`)
			} else {
				a = installReadyQuery(t, s, "&launch=1&ready=1")
			}
			if a.status != http.StatusOK || a.ready == nil {
				t.Fatalf("status %d: %v", a.status, a.raw)
			}
			got := *a.ready
			sig := got.Signals
			if got.Readiness != "auto" || !sig.Alive || !sig.Foreground || !sig.Tree || !sig.Settled ||
				sig.Drawn == nil || !*sig.Drawn || sig.Text != nil || got.ExpectMs != nil || got.DrawnOmitted != "" {
				t.Errorf("ready = %+v", got)
			}
			if got.ForegroundMs != 100 || got.DrawnMs == nil || *got.DrawnMs != 50 {
				t.Errorf("foregroundMs %d drawnMs %v, want 100 and 50", got.ForegroundMs, got.DrawnMs)
			}
			// The hold runs from the first sample that passed.
			if got.SettledMs < 100+previewHold.Milliseconds() || got.TookMs != got.SettledMs {
				t.Errorf("settledMs %d tookMs %d", got.SettledMs, got.TookMs)
			}
			// The frame baseline is taken before the launch is sent.
			if want := []string{"check", "watch", "launch"}; !slices.Equal(f.events, want) {
				t.Errorf("events = %v, want %v", f.events, want)
			}
		})
	}
}

func TestLaunchWaitsForExpectedText(t *testing.T) {
	f := newReadyFake()
	f.tree = func(n int) (*target.UI, error) {
		if n < 4 {
			return readyUI("Loading"), nil
		}
		return readyUI("Wi-Fi"), nil
	}
	a := launchReady(t, newReadyServer(t, f), `{"expect":"Wi-Fi"}`)
	if a.status != http.StatusOK || a.ready == nil {
		t.Fatalf("status %d: %v", a.status, a.raw)
	}
	if a.ready.Readiness != "text" || a.ready.Signals.Text == nil || !*a.ready.Signals.Text ||
		a.ready.ExpectMs == nil || *a.ready.ExpectMs != 150 {
		t.Errorf("ready = %+v", *a.ready)
	}
}

func TestAWaitThatFailsSaysWhy(t *testing.T) {
	changing := func(n int) (*target.UI, error) { return readyUI(strconv.Itoa(n)), nil }
	for _, c := range []struct {
		name   string
		set    func(f *readyFake) target.Target
		ready  string
		status int
		code   string
	}{
		{"not in front", func(f *readyFake) target.Target {
			f.front = func(int) (string, error) { return "com.apple.springboard", nil }
			return f
		}, `{}`, 504, ErrCodeNotForeground},
		{"no foreground answer", func(f *readyFake) target.Target {
			f.front = func(int) (string, error) { return readyPkg, errors.New("cannot say") }
			return f
		}, `{}`, 504, ErrCodeNotForeground},
		{"tree fails", func(f *readyFake) target.Target {
			f.tree = func(int) (*target.UI, error) { return nil, errors.New("no frontmost application") }
			return f
		}, `{}`, 504, ErrCodeNoTree},
		{"empty tree", func(f *readyFake) target.Target {
			f.tree = func(int) (*target.UI, error) { return &target.UI{Root: &target.Node{}}, nil }
			return f
		}, `{}`, 504, ErrCodeNoTree},
		{"tree keeps changing", func(f *readyFake) target.Target {
			f.tree = changing
			return f
		}, `{}`, 504, ErrCodeUnsettled},
		{"never alive long enough", func(f *readyFake) target.Target {
			f.alive = func(n int) (bool, error) { return false, errors.New("cannot say") }
			return f
		}, `{}`, 504, ErrCodeUnsettled},
		{"text never there", func(f *readyFake) target.Target { return f },
			`{"expect":"NoSuchText"}`, 504, ErrCodeExpectMissing},
		{"text wanted, tree keeps changing", func(f *readyFake) target.Target {
			f.tree = changing
			return f
		}, `{"expect":"NoSuchText"}`, 504, ErrCodeUnsettled},
		{"cold start draws nothing", func(f *readyFake) target.Target {
			return &drawnFake{readyFake: f, cold: true}
		}, `{}`, 504, ErrCodeNotDrawn},
		{"process ends", func(f *readyFake) target.Target {
			f.alive = func(n int) (bool, error) { return n < 3, nil }
			return f
		}, `{}`, 504, ErrCodeExited},
		{"prompt in the way", func(f *readyFake) target.Target {
			f.tree = func(n int) (*target.UI, error) {
				ui := readyUI("Allow?")
				if n >= 2 {
					ui.Prompt = &target.Prompt{ID: "p_1", Permission: "contacts", Choices: []target.PromptChoice{{Name: "allow"}, {Name: "deny"}}}
				}
				return ui, nil
			}
			return f
		}, `{}`, 409, ErrCodePromptBlocked},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReadyFake()
			a := launchReady(t, newReadyServer(t, c.set(f)), c.ready)
			got := a.failed
			if a.status != c.status || got.Code != c.code {
				t.Fatalf("answer = %d %q, want %d %q: %v", a.status, got.Code, c.status, c.code, a.raw)
			}
			if got.Stage != "ready" || !got.Launched || got.Launch == nil || got.Signals == nil || got.Signals.Settled || got.Samples == 0 {
				t.Errorf("failure = %+v", got)
			}
			if a.ready != nil {
				t.Error("a failed wait carries a ready object")
			}
			if len(f.launched) != 1 {
				t.Errorf("launched %d times, want 1", len(f.launched))
			}
			switch c.code {
			case ErrCodeExited:
				if got.Signals.Alive || !got.Signals.Foreground || got.TookMs >= previewReadyDefault.Milliseconds() {
					t.Errorf("exited: signals %+v after %d ms", *got.Signals, got.TookMs)
				}
			case ErrCodePromptBlocked:
				if got.Prompt == nil || got.Prompt.ID != "p_1" {
					t.Errorf("prompt = %+v", got.Prompt)
				}
			case ErrCodeNotForeground:
				if c.name == "not in front" && got.Front != "com.apple.springboard" {
					t.Errorf("front = %q", got.Front)
				}
			}
		})
	}
}

// install keeps the launch object when the wait fails.
func TestInstallWithAFailedWaitKeepsTheLaunch(t *testing.T) {
	f := newReadyFake()
	f.front = func(int) (string, error) { return "com.android.launcher", nil }
	a := installReadyQuery(t, newReadyServer(t, f), "&launch=1&readyMs=500")
	if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeNotForeground || !a.failed.Launched {
		t.Fatalf("answer = %d: %v", a.status, a.raw)
	}
	launch, _ := a.failed.Launch.(map[string]any)
	if launch["ok"] != true || launch["pid"] != float64(4242) {
		t.Errorf("launch = %v", a.failed.Launch)
	}
}

// The launch's trace record carries what the wait found, ready or not.
func TestTheWaitIsOnTheTraceRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f := newReadyFake()
	s := newReadyServer(t, f)
	s.trace = tw
	launchReady(t, s, `{}`)
	installReadyQuery(t, s, "&launch=1&ready=1")
	f.front = func(int) (string, error) { return "com.android.launcher", nil }
	launchReady(t, s, `{"ms":200}`)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(b)) {
		var rec struct {
			Ready *struct {
				Readiness string `json:"readiness"`
				Code      string `json:"code"`
			} `json:"ready"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Ready != nil {
			got = append(got, rec.Ready.Readiness+rec.Ready.Code)
		}
	}
	if want := []string{"auto", "auto", ErrCodeNotForeground}; !slices.Equal(got, want) {
		t.Errorf("ready on the trace = %v, want %v\n%s", got, want, b)
	}
}

// A launch that fails answers as it does without ready, and nothing waits.
func TestAFailedLaunchIsNotWaitedOn(t *testing.T) {
	f := newReadyFake()
	f.launchErr = errors.New("am start failed")
	a := installReadyQuery(t, newReadyServer(t, f), "&launch=1&ready=1")
	if a.status != http.StatusOK || a.ready != nil || f.n != 0 {
		t.Errorf("answer = %d, %d samples: %v", a.status, f.n, a.raw)
	}
}

func TestDrawnSignal(t *testing.T) {
	never := func(int) bool { return false }
	always := func(int) bool { return true }
	for _, c := range []struct {
		name    string
		tg      func(f *readyFake) target.Target
		drawn   *bool
		omitted string
	}{
		{"already running and drawing", func(f *readyFake) target.Target {
			return &drawnFake{readyFake: f, fresh: always}
		}, new(true), ""},
		{"already running and still", func(f *readyFake) target.Target {
			return &drawnFake{readyFake: f, fresh: never}
		}, nil, "alreadyRunning"},
		{"no frame source", func(f *readyFake) target.Target {
			return &drawnFake{readyFake: f, cold: true, noSource: true}
		}, nil, "noFrameSource"},
		{"baseline failed", func(f *readyFake) target.Target {
			return &drawnFake{readyFake: f, watchErr: errors.New("no gfxinfo")}
		}, nil, "noFrameSource"},
		{"android without the adapter", func(f *readyFake) target.Target { return f }, nil, "noFrameSource"},
		{"simulator", func(f *readyFake) target.Target { return simReadyFake{f} }, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := launchReady(t, newReadyServer(t, c.tg(newReadyFake())), `{}`)
			if a.status != http.StatusOK || a.ready == nil {
				t.Fatalf("status %d: %v", a.status, a.raw)
			}
			got := a.ready.Signals.Drawn
			if (got == nil) != (c.drawn == nil) || got != nil && *got != *c.drawn || a.ready.DrawnOmitted != c.omitted {
				t.Errorf("drawn = %v omitted %q, want %v %q", got, a.ready.DrawnOmitted, c.drawn, c.omitted)
			}
		})
	}
}

// ready is refused before anything is installed or launched.
func TestReadyIsRefusedBeforeTheTargetIsTouched(t *testing.T) {
	long := strings.Repeat("x", previewExpectMax+1)
	for _, c := range []struct {
		name, query, ready string
		status             int
		code               string
	}{
		{"empty expect", "&launch=1&expect=", `{"expect":""}`, 400, ErrCodeExpectInvalid},
		{"long expect", "&launch=1&expect=" + long, `{"expect":"` + long + `"}`, 400, ErrCodeExpectInvalid},
		{"long deadline", "&launch=1&readyMs=120001", `{"ms":120001}`, 400, ""},
		{"zero deadline", "&launch=1&readyMs=0", `{"ms":0}`, 400, ""},
		{"bad deadline", "&launch=1&readyMs=soon", "", 400, ""},
		{"no launch", "&ready=1", "", 400, ""},
		{"bad ready", "&launch=1&ready=yes", "", 400, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReadyFake()
			s := newReadyServer(t, f)
			check := func(a readyAnswer) {
				t.Helper()
				if a.status != c.status || a.failed.Code != c.code {
					t.Errorf("answer = %d %q, want %d %q: %v", a.status, a.failed.Code, c.status, c.code, a.raw)
				}
			}
			check(installReadyQuery(t, s, c.query))
			if c.ready != "" {
				check(launchReady(t, s, c.ready))
			}
			if f.gotAPK != nil || len(f.launched) != 0 {
				t.Errorf("the target was touched: apk %v, launched %v", f.gotAPK != nil, f.launched)
			}
		})
	}

	f := newReadyFake()
	s := newReadyServer(t, f)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"tap","x":1,"y":1,"ready":{}}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("ready on a tap = %d: %s", w.Code, w.Body)
	}
}

func TestATargetThatCannotWaitAnswersReadyUnsupported(t *testing.T) {
	noAdapter := &launchTarget{androidTarget: androidTarget{id: "dev1"}}
	unable := newReadyFake()
	unable.checkErr = errors.New("this iPhone's front app cannot be read")
	for name, c := range map[string]struct {
		tg      target.Target
		touched func() bool
	}{
		"no adapter":   {noAdapter, func() bool { return noAdapter.gotAPK != nil || len(noAdapter.launched) != 0 }},
		"check failed": {unable, func() bool { return unable.gotAPK != nil || len(unable.launched) != 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newReadyServer(t, c.tg)
			for _, a := range []readyAnswer{installReadyQuery(t, s, "&launch=1&ready=1"), launchReady(t, s, `{}`)} {
				if a.status != http.StatusNotImplemented || a.failed.Code != ErrCodeReadyUnsupported || a.failed.Launched {
					t.Errorf("answer = %d: %v", a.status, a.raw)
				}
			}
			if c.touched() {
				t.Error("installed or launched before saying it cannot wait")
			}
		})
	}
}

// A read that ignores its context cannot hold the answer past the deadline.
func TestAReadThatHangsDoesNotOutlastTheDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f := newReadyFake()
	f.tree = func(int) (*target.UI, error) {
		<-release
		return nil, errors.New("released")
	}
	s := newReadyServer(t, f)
	s.previews.now, s.previews.sleep = nil, nil // the real clock

	start := time.Now()
	a := launchReady(t, s, `{"ms":300}`)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("answered after %s with a 300 ms deadline", took)
	}
	if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeNoTree {
		t.Errorf("answer = %d: %v", a.status, a.raw)
	}
}

// peerOf is a hub's server with owner's target dev1 behind it. seen records
// what the hub forwards.
func peerOf(owner http.Handler, seen *[]string) *Server {
	call := func(_ context.Context, _ string, req target.PeerRequest) (*target.PeerResponse, error) {
		*seen = append(*seen, req.Method+" "+req.Path)
		r := httptest.NewRequest(req.Method, req.Path, bytes.NewReader(req.Body))
		r.Header = req.Header.Clone()
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		owner.ServeHTTP(w, r)
		if w.Code/100 != 2 {
			return nil, &target.PeerError{Status: w.Code, Body: w.Body.Bytes()}
		}
		return &target.PeerResponse{Status: w.Code, Body: w.Body.Bytes()}, nil
	}
	m := NewManager(target.Options{})
	m.Register(target.NewPeerTarget("mb", "dev1", target.KindDevice, "dev1", nil, call))
	return &Server{mgr: m, token: "secret"}
}

func TestAPeersLaunchIsWaitedOnByItsOwner(t *testing.T) {
	f := newReadyFake()
	var seen []string
	hub := peerOf(newReadyServer(t, f).Handler(), &seen)
	a := decodeReady(t, serveOn(hub, http.MethodPost, "/api/input?target=mb/dev1",
		`{"action":"launch","package":"`+readyPkg+`","ready":{}}`, nil))
	if a.status != http.StatusOK || a.ready == nil || !a.ready.Signals.Settled {
		t.Fatalf("answer = %d: %v; forwarded %v", a.status, a.raw, seen)
	}

	f.front = func(int) (string, error) { return "com.android.launcher", nil }
	a = decodeReady(t, serveOn(hub, http.MethodPost, "/api/input?target=mb/dev1",
		`{"action":"launch","package":"`+readyPkg+`","ready":{"ms":200}}`, nil))
	if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeNotForeground || !a.failed.Launched {
		t.Errorf("answer = %d: %v", a.status, a.raw)
	}
}

// An owner from before the wait would ignore ready and answer 200, so the hub
// sends it nothing.
func TestAnOlderOwnerIsNotSentReady(t *testing.T) {
	old := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" {
			t.Errorf("an older owner was sent %s", r.URL.Path)
		}
		writeJSON(w, http.StatusOK, VersionResponse{Capabilities: []string{"launch-inject"}})
	})
	var seen []string
	hub := peerOf(old, &seen)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"input": serveOn(hub, http.MethodPost, "/api/input?target=mb/dev1",
			`{"action":"launch","package":"`+readyPkg+`","ready":{}}`, nil),
		"install": serveOn(hub, http.MethodPost, "/api/install?target=mb/dev1&launch=1&ready=1", apk, nil),
	} {
		if a := decodeReady(t, w); a.status != http.StatusNotImplemented || a.failed.Code != ErrCodeReadyUnsupported {
			t.Errorf("%s: answer = %d: %v", name, a.status, a.raw)
		}
	}
}
