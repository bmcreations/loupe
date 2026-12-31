package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// What a server that waited answers as "ready", without and with expect.
const (
	readyAuto = `{"readiness":"auto","signals":{"alive":true,"foreground":true,"tree":true,"settled":true},"samples":3,"tookMs":300,"foregroundMs":10,"settledMs":300}`
	readyText = `{"readiness":"text","signals":{"alive":true,"foreground":true,"tree":true,"settled":true,"text":true},"samples":3,"tookMs":300,"foregroundMs":10,"settledMs":300,"expectMs":200}`
)

// answerVersion serves /api/version listing caps, and reports whether r asked.
func answerVersion(w http.ResponseWriter, r *http.Request, caps ...string) bool {
	if r.URL.Path != "/api/version" {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(httpapi.VersionResponse{Capabilities: caps})
	return true
}

func testAPK(t *testing.T) string {
	t.Helper()
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return apk
}

// readyCalls is one call of each tool that can ask for a wait.
func readyCalls(t *testing.T) map[string]map[string]any {
	return map[string]map[string]any{
		"launch":  {"target": "dev1", "package": "com.example.app", "ready": true},
		"install": {"target": "dev1", "paths": []string{testAPK(t)}, "launch": true, "expect": "Welcome"},
		"sequence": {"target": "dev1", "steps": []map[string]any{
			{"action": "tap", "x": 1, "y": 1},
			{"action": "launch", "package": "com.example.app", "ready": map[string]any{}},
			{"action": "tap", "x": 1, "y": 1},
		}},
	}
}

// A server without launch-ready ignores ready and answers 200, so a call that
// asks for it sends that server nothing at all.
func TestReadyNeedsAServerThatCanWait(t *testing.T) {
	servers := map[string]func(http.ResponseWriter, *http.Request) bool{
		"no capability": func(w http.ResponseWriter, r *http.Request) bool { return answerVersion(w, r, "claims") },
		"no /api/version": func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/version" {
				return false
			}
			http.NotFound(w, r)
			return true
		},
	}
	for server, handle := range servers {
		for tool, args := range readyCalls(t) {
			fake := &fakeLoupe{handle: handle}
			cs, stop := connect(t, fake)
			res := call(t, cs, tool, args)
			stop()
			if !res.IsError || !strings.Contains(text(res), `no "launch-ready"`) || !strings.Contains(text(res), "nothing was sent") {
				t.Errorf("%s, %s: %v %q", server, tool, res.IsError, text(res))
			}
			if got := fake.requests(); !slices.Equal(got, []string{"GET /api/version"}) {
				t.Errorf("%s, %s: sent %v, want the version read alone", server, tool, got)
			}
		}
	}
}

// A version that cannot be read is not a yes.
func TestReadyIsRefusedWhenTheVersionCannotBeRead(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":"boom"}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "launch", readyCalls(t)["launch"])
	if !res.IsError || !strings.Contains(text(res), "nothing was sent") || !strings.Contains(text(res), "boom") {
		t.Errorf("%v %q", res.IsError, text(res))
	}
	if got := fake.requests(); !slices.Equal(got, []string{"GET /api/version"}) {
		t.Errorf("sent %v", got)
	}
}

// Calls without ready are what they were: no version read, and any 200 is one.
func TestCallsWithoutReadyAreUnchanged(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	for tool, args := range readyCalls(t) {
		delete(args, "ready")
		delete(args, "expect")
		if tool == "sequence" {
			delete(args["steps"].([]map[string]any)[1], "ready")
		}
		if res := call(t, cs, tool, args); res.IsError {
			t.Errorf("%s: %s", tool, text(res))
		}
	}
	if got := fake.requests(); slices.Contains(got, "GET /api/version") {
		t.Errorf("sent %v", got)
	}
}

// posts counts the requests that sent path something.
func posts(fake *fakeLoupe, path string) (n int) {
	for _, r := range fake.requests() {
		if strings.HasPrefix(r, "POST "+path) {
			n++
		}
	}
	return n
}

// A 200 that does not show the wait that was asked for is an error, and the
// launch is not sent again.
func TestReadyNeedsAResultThatMatchesTheRequest(t *testing.T) {
	auto := func(old, new string) string { return `,"ready":` + strings.Replace(readyAuto, old, new, 1) }
	for name, c := range map[string]struct{ expect, ready, why string }{
		"missing":               {ready: ``, why: "no ready result"},
		"null":                  {ready: `,"ready":null`, why: "no ready result"},
		"empty":                 {ready: `,"ready":{}`, why: "empty"},
		"not settled":           {ready: auto(`"settled":true`, `"settled":false`), why: "signals.settled"},
		"not alive":             {ready: auto(`"alive":true`, `"alive":false`), why: "signals.alive"},
		"not in front":          {ready: auto(`"foreground":true`, `"foreground":false`), why: "signals.foreground"},
		"no tree":               {ready: auto(`"tree":true`, `"tree":false`), why: "signals.tree"},
		"not drawn":             {ready: auto(`"tree":true`, `"tree":true,"drawn":false`), why: "signals.drawn"},
		"text unasked":          {ready: `,"ready":` + readyText, why: "readiness"},
		"expect ignored":        {expect: "Welcome", ready: `,"ready":` + readyAuto, why: "readiness"},
		"expect without signal": {expect: "Welcome", ready: `,"ready":` + strings.Replace(readyText, `,"text":true`, ``, 1), why: "signals.text"},
		"expect not seen":       {expect: "Welcome", ready: `,"ready":` + strings.Replace(readyText, `"text":true`, `"text":false`, 1), why: "signals.text"},
	} {
		fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
			if answerVersion(w, r, "launch-ready") {
				return true
			}
			if r.URL.Path != "/api/input" {
				return false
			}
			io.WriteString(w, `{"ok":true`+c.ready+`}`)
			return true
		}}
		cs, stop := connect(t, fake)
		args := map[string]any{"target": "dev1", "package": "com.example.app", "ready": true}
		if c.expect != "" {
			args["expect"] = c.expect
		}
		res := call(t, cs, "launch", args)
		stop()
		for _, s := range []string{c.why, "may already have been launched", "not retried"} {
			if !res.IsError || !strings.Contains(text(res), s) {
				t.Errorf("%s: %v %q lacks %q", name, res.IsError, text(res), s)
			}
		}
		if n := posts(fake, "/api/input"); n != 1 {
			t.Errorf("%s: launched %d times", name, n)
		}
	}
}

func TestInstallAndSequenceNeedTheReadyResult(t *testing.T) {
	for name, c := range map[string]struct{ tool, path, body, why string }{
		"install": {"install", "/api/install", `{"ok":true,"launch":{"ok":true}}`, "may already have been launched"},
		"install launch failed": {"install", "/api/install",
			`{"ok":true,"launch":{"ok":false,"code":"noLaunchActivity","error":"nothing to open"}}`, "installed, but the launch failed (noLaunchActivity: nothing to open)"},
		"sequence":       {"sequence", "/api/sequence", `{"ok":true,"steps":[{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}},{"status":200,"body":{"ok":true}}]}`, "step 1: "},
		"sequence short": {"sequence", "/api/sequence", `{"ok":true,"steps":[{"status":200,"body":{"ok":true}}]}`, "step 1: "},
		"sequence empty": {"sequence", "/api/sequence", `{}`, "step 1: "},
	} {
		fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
			if answerVersion(w, r, "launch-ready") {
				return true
			}
			if r.URL.Path != c.path {
				return false
			}
			io.WriteString(w, c.body)
			return true
		}}
		cs, stop := connect(t, fake)
		res := call(t, cs, c.tool, readyCalls(t)[c.tool])
		stop()
		if !res.IsError || !strings.Contains(text(res), c.why) {
			t.Errorf("%s: %v %q lacks %q", name, res.IsError, text(res), c.why)
		}
		if n := posts(fake, c.path); n != 1 {
			t.Errorf("%s: sent %d times", name, n)
		}
	}
}

// readyDevice is a device whose app is ready as soon as it is launched, and
// which counts what reaches it.
type readyDevice struct{ launches, taps atomic.Int32 }

func (*readyDevice) ID() string        { return "dev1" }
func (*readyDevice) Kind() target.Kind { return target.KindDevice }
func (*readyDevice) Label() string     { return "dev1" }
func (*readyDevice) Open(context.Context, target.Options) (target.Stream, error) {
	return nil, context.Canceled
}
func (*readyDevice) ScreenSize(context.Context) (int, int, error) { return 100, 200, nil }
func (d *readyDevice) Launch(context.Context, string, string) (*target.LaunchResult, error) {
	d.launches.Add(1)
	return &target.LaunchResult{PID: 42}, nil
}
func (*readyDevice) CheckLaunch(string, string) error { return nil }
func (*readyDevice) CheckReady(context.Context) error { return nil }
func (*readyDevice) FrontApp(context.Context) (string, error) {
	return "com.example.app", nil
}
func (*readyDevice) AppAlive(context.Context, string, int) (bool, error) { return true, nil }
func (*readyDevice) Inspect(context.Context) (*target.UI, error) {
	return &target.UI{Width: 100, Height: 200, Root: &target.Node{AndroidPackage: "com.example.app", Text: "Welcome", Bounds: [4]int{0, 0, 100, 200}}}, nil
}
func (d *readyDevice) Tap(context.Context, int, int) error                { d.taps.Add(1); return nil }
func (*readyDevice) Swipe(context.Context, int, int, int, int, int) error { return nil }
func (*readyDevice) TypeText(context.Context, string) error               { return nil }
func (*readyDevice) PressKey(context.Context, int) error                  { return nil }

// connectReal connects to a real server with d registered.
func connectReal(t *testing.T, d *readyDevice) (*mcp.ClientSession, func()) {
	t.Helper()
	mgr := httpapi.NewManager(target.Options{})
	mgr.Register(d)
	srv := httpapi.NewServer(mgr, fstest.MapFS{}, nil)
	srv.SetToken("tok")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	c, err := NewClient(ts.URL, "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.noPush = true
	ctx, cancel := context.WithCancel(context.Background())
	st, ct := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cs, func() {
		cs.Close()
		cancel()
		<-done
	}
}

// Against a real server: a sequence's failed wait stops the tap after it and
// says the app was launched, and what a real wait answers passes the check.
func TestSequenceReadyAgainstAServer(t *testing.T) {
	d := &readyDevice{}
	cs, stop := connectReal(t, d)
	defer stop()
	sequence := func(ready map[string]any) *mcp.CallToolResult {
		return call(t, cs, "sequence", map[string]any{"target": "dev1", "steps": []map[string]any{
			{"action": "launch", "package": "com.example.app", "ready": ready},
			{"action": "tap", "x": 1, "y": 1},
		}})
	}

	res := sequence(map[string]any{"expect": "Never shown", "ms": 400})
	for _, s := range []string{"504", "step 0", "expectMissing", "the app was launched and left as it is"} {
		if !res.IsError || !strings.Contains(text(res), s) {
			t.Errorf("failed wait: %v %q lacks %q", res.IsError, text(res), s)
		}
	}
	if d.launches.Load() != 1 || d.taps.Load() != 0 {
		t.Errorf("failed wait: %d launches, %d taps", d.launches.Load(), d.taps.Load())
	}

	for i, ready := range []map[string]any{{}, {"expect": "Welcome"}} {
		if res := sequence(ready); res.IsError {
			t.Fatalf("%v: %s", ready, text(res))
		}
		if n := d.taps.Load(); n != int32(i+1) {
			t.Errorf("%v: %d taps", ready, n)
		}
	}
	for _, args := range []map[string]any{{"ready": true}, {"expect": "Welcome"}} {
		args["target"], args["package"] = "dev1", "com.example.app"
		if res := call(t, cs, "launch", args); res.IsError {
			t.Errorf("launch %v: %s", args, text(res))
		}
	}
}
