package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	return &target.UI{Width: 100, Height: 200, Root: &target.Node{AndroidPackage: readyPkg, Class: "FrameLayout", Bounds: [4]int{0, 0, 100, 200}, Text: text}}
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
		if _, ok := a.raw["spans"]; ok {
			t.Errorf("%s: answered timings unasked", name)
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
			if path == "install" {
				var spans InstallSpans
				var launch LaunchResponse
				if json.Unmarshal(a.raw["spans"], &spans) != nil || json.Unmarshal(a.raw["launch"], &launch) != nil ||
					spans.LaunchMs != launch.TookMs {
					t.Fatalf("install spans must time the launch separately from ready: %s %s", a.raw["spans"], a.raw["launch"])
				}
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

type emulatorReadyFake struct{ *readyFake }

func (emulatorReadyFake) Kind() target.Kind { return target.KindEmulator }

func TestAndroidReadyRequiresTheLaunchedAppsTree(t *testing.T) {
	const app = `<node package="` + readyPkg + `" bounds="[0,0][100,200]" />`
	// The activity stays top-resumed. Even the resource id and expected text
	// look right, but the window belongs to another package.
	const overlay = `<node package="com.example.overlay" resource-id="` + readyPkg + `:id/title" text="Login" bounds="[0,0][100,200]" />`
	for _, tc := range []struct{ name, nodes string }{
		{"overlay", overlay},
		{"overlay above app", app + overlay},
		{"overlay behind app", overlay + app},
		{"foreign child", `<node package="` + readyPkg + `">` + overlay + `</node>`},
		{"unknown package", `<node resource-id="` + readyPkg + `:id/title" text="Login" bounds="[0,0][100,200]" />`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ui, err := target.ParseUI([]byte(`<hierarchy>` + tc.nodes + `</hierarchy>`))
			if err != nil {
				t.Fatal(err)
			}
			f := newReadyFake()
			f.tree = func(int) (*target.UI, error) { return ui, nil }
			for _, tg := range []target.Target{f, emulatorReadyFake{f}} {
				s := newReadyServer(t, tg)
				for _, q := range []string{`{"ms":500}`, `{"ms":500,"expect":"Login"}`} {
					a := launchReady(t, s, q)
					if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeNoTree {
						t.Errorf("%s %s: got %d %q, want noTree", tg.Kind(), q, a.status, a.failed.Code)
						continue
					}
					sig := a.failed.Signals
					if sig == nil || !sig.Foreground || sig.Tree || sig.Settled || (sig.Text != nil && *sig.Text) {
						t.Errorf("%s %s: signals = %+v", tg.Kind(), q, sig)
					}
				}
			}
		})
	}
}

func TestAndroidReadyStartsTheHoldOverAfterAnOverlay(t *testing.T) {
	// The package is the only difference. It must break the readiness hold
	// without changing the ordinary UI response or its settle signature.
	parse := func(pkg string) *target.UI {
		t.Helper()
		ui, err := target.ParseUI([]byte(`<hierarchy><node package="` + pkg + `" resource-id="android:id/content" bounds="[0,0][100,200]" text="Login" /></hierarchy>`))
		if err != nil {
			t.Fatal(err)
		}
		return ui
	}
	app, overlay := parse(readyPkg), parse("com.example.overlay")
	if treeSignature(app) != treeSignature(overlay) {
		t.Fatal("package leaked into the UI JSON")
	}
	f := newReadyFake()
	f.tree = func(n int) (*target.UI, error) {
		if n == 3 {
			return overlay, nil
		}
		return app, nil
	}
	a := installReadyQuery(t, newReadyServer(t, emulatorReadyFake{f}), "&launch=1&expect=Login")
	if a.status != http.StatusOK || a.ready == nil || a.ready.SettledMs < (3*matchPollEvery+previewHold).Milliseconds() {
		t.Fatalf("status %d, ready = %+v, want a full hold from sample 4", a.status, a.ready)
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
					ui.Root.AndroidPackage = "com.android.permissioncontroller"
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
		{"android without the adapter", func(f *readyFake) target.Target { return f }, nil, "noFrameSource"},
		{"simulator", func(f *readyFake) target.Target {
			f.tree = func(int) (*target.UI, error) {
				ui := readyUI("Welcome")
				ui.Root.AndroidPackage = ""
				return ui, nil
			}
			return simReadyFake{f}
		}, nil, ""},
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

// relaunchFake is a drawnFake that stops a running app before it launches it.
type relaunchFake struct{ *drawnFake }

func (f relaunchFake) CheckLaunchOptions(o target.LaunchOptions) error { return o.Check() }

func (f relaunchFake) LaunchWithOptions(ctx context.Context, pkg, activity string, _ target.LaunchOptions) (*target.LaunchResult, bool, error) {
	res, err := f.Launch(ctx, pkg, activity)
	return res, true, err
}

// A baseline that could not be read says nothing about the app or the device:
// the app may have started cold, and the next read may have a frame source.
// The draw stays required and unproven, however still the tree is.
func TestAFailedFrameBaselineNeverWaivesTheDraw(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		body string
	}{
		"error":      {errors.New("no gfxinfo"), ""},
		"timeout":    {context.DeadlineExceeded, ""},
		"relaunched": {errors.New("no gfxinfo"), `,"relaunch":true`},
	} {
		t.Run(name, func(t *testing.T) {
			tg := relaunchFake{&drawnFake{readyFake: newReadyFake(), watchErr: c.err}}
			a := decodeReady(t, serveOn(newReadyServer(t, tg), http.MethodPost, "/api/input?target=dev1",
				`{"action":"launch","package":"`+readyPkg+`","ready":{"ms":600}`+c.body+`}`, nil))
			if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeNotDrawn {
				t.Fatalf("answer = %d: %v", a.status, a.raw)
			}
			sig := a.failed.Signals
			if sig == nil || !sig.Foreground || !sig.Tree || sig.Drawn == nil || *sig.Drawn {
				t.Errorf("signals = %+v, want a shown tree in front and drawn false", sig)
			}
		})
	}
}

// promptCanceler's prompt probe, on sample at, outlives the request.
type promptCanceler struct {
	*readyFake
	at     int
	cancel context.CancelFunc
}

func (f *promptCanceler) PromptIn(context.Context, *target.UI) *target.Prompt {
	if f.sample() == f.at {
		f.cancel()
	}
	return nil
}

func (f *promptCanceler) FindPrompt(context.Context) (*target.Prompt, error) { return nil, nil }

// A canceled probe did not rule a prompt out, so the sample it decides must
// not be the one that settles.
func TestCancelDuringTheDecidingPromptProbeIsNotReady(t *testing.T) {
	// Which sample settles an app that was ready from the first.
	settling := launchReady(t, newReadyServer(t, &promptCanceler{readyFake: newReadyFake()}), `{}`)
	if settling.status != http.StatusOK || settling.ready == nil {
		t.Fatalf("answer = %d: %v", settling.status, settling.raw)
	}
	for name, c := range map[string]struct{ path, body string }{
		"input":   {"/api/input?target=dev1", `{"action":"launch","package":"` + readyPkg + `","ready":{}}`},
		"install": {"/api/install?target=dev1&launch=1&ready=1", apk},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := newReadyServer(t, &promptCanceler{readyFake: newReadyFake(), at: settling.ready.Samples, cancel: cancel})
			r := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer secret")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			a := decodeReady(t, w)
			if a.status != http.StatusConflict || a.failed.Code != ErrCodeCanceled || !a.failed.Launched {
				t.Errorf("answer = %d: %v", a.status, a.raw)
			}
		})
	}
}

// peerReadyCases are successes an owner might send for a launch with ready,
// each made from the one a wait that got there sends. A nil edit removes ready.
var peerReadyCases = []struct {
	name   string
	expect bool
	edit   func(ready map[string]any) any
}{
	{"no ready", false, nil},
	{"null", false, func(map[string]any) any { return nil }},
	{"empty", false, func(map[string]any) any { return map[string]any{} }},
	{"not an object", false, func(map[string]any) any { return true }},
	{"no samples", false, set("samples", 0)},
	{"another readiness", false, set("readiness", "text")},
	{"text unasked", false, signal("text", true)},
	{"auto for expect", true, set("readiness", "auto")},
	{"text not read", true, signal("text", false)},
	{"no expectMs", true, set("expectMs", nil)},
	{"not alive", false, signal("alive", false)},
	{"not in front", false, signal("foreground", false)},
	{"no tree", false, signal("tree", false)},
	{"not settled", false, signal("settled", false)},
	{"not drawn", false, signal("drawn", false)},
	{"drawn and omitted", false, signal("drawn", true)},
	{"neither drawn nor omitted", false, set("drawnOmitted", nil)},
	{"drawnMs without drawn", false, set("drawnMs", 10)},
}

// set is an edit that puts v at key, or removes key for a nil v.
func set(key string, v any) func(map[string]any) any {
	return func(m map[string]any) any {
		if v == nil {
			delete(m, key)
		} else {
			m[key] = v
		}
		return m
	}
}

func signal(key string, v bool) func(map[string]any) any {
	return func(m map[string]any) any {
		m["signals"].(map[string]any)[key] = v
		return m
	}
}

// peerAnswer is an owner's 200 for a launch: answer with the ready of a wait
// that got there, on an Android target with no frame source, after edit.
func peerAnswer(answer map[string]any, expect bool, edit func(map[string]any) any) []byte {
	ready := map[string]any{
		"readiness": "auto", "drawnOmitted": "noFrameSource",
		"signals": map[string]any{"alive": true, "foreground": true, "tree": true, "settled": true},
		"samples": 6, "tookMs": 250, "foregroundMs": 0, "settledMs": 250,
	}
	if expect {
		ready["readiness"], ready["expectMs"] = "text", 0
		ready["signals"].(map[string]any)["text"] = true
	}
	if edit != nil {
		answer["ready"] = edit(ready)
	}
	b, _ := json.Marshal(answer)
	return b
}

// An owner that says it can wait and then answers success without evidence
// that it did must not pass for one that did.
func TestAPeersLaunchSuccessNeedsAValidReady(t *testing.T) {
	var body []byte
	owner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			writeJSON(w, http.StatusOK, VersionResponse{Capabilities: []string{capLaunchReady}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	var seen []string
	hub := peerOf(owner, &seen)
	launch := func(expect bool) (input, sequence *httptest.ResponseRecorder) {
		ready := `{}`
		if expect {
			ready = `{"expect":"Welcome"}`
		}
		step := `{"action":"launch","package":"` + readyPkg + `","ready":` + ready + `}`
		return serveOn(hub, http.MethodPost, "/api/input?target=mb/dev1", step, nil),
			serveOn(hub, http.MethodPost, "/api/sequence?target=mb/dev1", `{"steps":[`+step+`]}`, nil)
	}
	for _, expect := range []bool{false, true} {
		body = peerAnswer(map[string]any{"ok": true, "pid": 4242}, expect, func(m map[string]any) any { return m })
		input, sequence := launch(expect)
		if a := decodeReady(t, input); a.status != http.StatusOK || a.ready == nil {
			t.Fatalf("a valid ready, expect %v: %d %v", expect, a.status, a.raw)
		}
		if sequence.Code != http.StatusOK {
			t.Fatalf("a valid ready in a sequence, expect %v: %d %s", expect, sequence.Code, sequence.Body)
		}
	}
	for _, c := range peerReadyCases {
		t.Run(c.name, func(t *testing.T) {
			body = peerAnswer(map[string]any{"ok": true, "pid": 4242}, c.expect, c.edit)
			input, sequence := launch(c.expect)
			if input.Code != http.StatusBadGateway {
				t.Errorf("input = %d %s", input.Code, input.Body)
			}
			if sequence.Code != http.StatusBadGateway {
				t.Errorf("sequence = %d %s", sequence.Code, sequence.Body)
			}
		})
	}
	t.Run("not launched", func(t *testing.T) {
		body = []byte(`{"ok":false}`)
		input, sequence := launch(false)
		if input.Code != http.StatusBadGateway || sequence.Code != http.StatusBadGateway {
			t.Errorf("input = %d %s; sequence = %d %s", input.Code, input.Body, sequence.Code, sequence.Body)
		}
	})
}

// peerInstallHub is a hub with the server owner added as mb.
func peerInstallHub(t *testing.T, owner http.Handler) *hub {
	t.Helper()
	ts := startTLS(t, "", testCert(t), owner)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "secret"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	eventually(t, "mb/dev1 listed", func() bool { return find(h.targets(t, ""), "mb/dev1") != nil })
	return h
}

func TestAPeerInstallIsWaitedOnByItsOwner(t *testing.T) {
	h := peerInstallHub(t, newReadyServer(t, newReadyFake()).Handler())
	for query, readiness := range map[string]string{"&ready=1": "auto", "&expect=Welcome": "text"} {
		a := decodeReady(t, h.do(http.MethodPost, "/api/install?target=mb/dev1&launch=1"+query, apk))
		if a.status != http.StatusOK || a.ready == nil || a.ready.Readiness != readiness || !a.ready.Signals.Settled {
			t.Errorf("%s: answer = %d: %v", query, a.status, a.raw)
		}
	}
}

func TestAPeerInstallSuccessNeedsAValidReady(t *testing.T) {
	var body []byte
	real := newReadyServer(t, newReadyFake()).Handler()
	h := peerInstallHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/install" {
			real.ServeHTTP(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	install := func(query string) *httptest.ResponseRecorder {
		return h.do(http.MethodPost, "/api/install?target=mb/dev1"+query, apk)
	}
	answer := func(launched bool) map[string]any {
		return map[string]any{"target": "dev1", "ok": true, "launch": map[string]any{"ok": launched, "tookMs": 1}}
	}
	valid := func(m map[string]any) any { return m }

	for _, c := range peerReadyCases {
		t.Run(c.name, func(t *testing.T) {
			body = peerAnswer(answer(true), c.expect, c.edit)
			query := "&launch=1&ready=1"
			if c.expect {
				query += "&expect=Welcome"
			}
			if w := install(query); w.Code != http.StatusBadGateway {
				t.Errorf("answer = %d %s", w.Code, w.Body)
			}
		})
	}
	for name, b := range map[string][]byte{
		"not JSON":                   []byte("ok"),
		"no launch":                  []byte(`{"target":"dev1","ok":true}`),
		"not installed":              []byte(`{"target":"dev1","ok":false,"launch":{"ok":false}}`),
		"ready for a failed launch":  peerAnswer(answer(false), false, valid),
		"ready for an unsent launch": peerAnswer(map[string]any{"target": "dev1", "ok": true}, false, valid),
	} {
		body = b
		if w := install("&launch=1&ready=1"); w.Code != http.StatusBadGateway {
			t.Errorf("%s: answer = %d %s", name, w.Code, w.Body)
		}
	}

	// A launch that failed had nothing to wait for, as on this server.
	body = peerAnswer(answer(false), false, nil)
	if a := decodeReady(t, install("&launch=1&ready=1")); a.status != http.StatusOK || a.ready != nil {
		t.Errorf("failed launch: %d %v", a.status, a.raw)
	}
	// Without ready nothing is asked of the answer.
	if w := install("&launch=1"); w.Code != http.StatusOK {
		t.Errorf("without ready: %d %s", w.Code, w.Body)
	}
}

// Six samples through 250 ms establish a still tree. Only 1 ms remains
// when the seventh starts, so the deadline interrupts its tree read.
func TestReadyMissingTextAtInterruptedRead(t *testing.T) {
	f := newReadyFake()
	release := make(chan struct{})
	defer close(release)
	f.tree = func(n int) (*target.UI, error) {
		if n >= 7 {
			<-release
		}
		return readyUI("Welcome"), nil
	}
	a := launchReady(t, newReadyServer(t, f), `{"expect":"Missing","ms":301}`)
	if a.status != http.StatusGatewayTimeout || a.failed.Code != ErrCodeExpectMissing || a.failed.Samples != 7 {
		t.Fatalf("interrupted read after a settled tree: %d %+v", a.status, a.failed)
	}
}
