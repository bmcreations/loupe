package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// injectTarget is a launchTarget that can launch with extensions, recording
// what it was handed.
// injectCore is what every target that launches with extensions has:
// facts and LaunchWith.
type injectCore struct {
	launchTarget
	facts    target.LaunchFacts
	factsErr error
	err      error
	got      [][]target.LaunchExtension
	results  *target.LaunchWithResult
	// log is Terminate and LaunchWith, in the order they ran.
	log        []string
	factsCalls int
}

func (f *injectCore) LaunchFacts(context.Context) (target.LaunchFacts, error) {
	f.factsCalls++
	return f.facts, f.factsErr
}

func (f *injectCore) LaunchWith(ctx context.Context, pkg, activity string, exts []target.LaunchExtension) (*target.LaunchWithResult, error) {
	f.got = append(f.got, exts)
	f.log = append(f.log, "launchWith "+pkg)
	if f.err != nil {
		return nil, f.err
	}
	if f.results != nil {
		return f.results, nil
	}
	res := &target.LaunchWithResult{LaunchResult: target.LaunchResult{Activity: pkg + "/.Main"}}
	for _, e := range exts {
		res.With = append(res.With, target.LaunchedExtension{Name: e.Name, PID: 1234, Attached: true})
	}
	return res, nil
}

// injectTarget is an Android target: injectCore with run-as's checks,
// Terminate and launch options.
type injectTarget struct {
	injectCore
	gotOpts []target.LaunchOptions

	// pid is AppPID's answer, 0 for an app that is not running; pidErr
	// replaces it.
	pid    int
	pidErr error
	// notDebuggable and debugErr are Debuggable's answer.
	notDebuggable bool
	debugErr      error
	// terminated lists Terminate's apps; termErr fails Terminate.
	terminated []string
	termErr    error

	pidCalls, debugCalls int
}

func (f *injectTarget) AppPID(_ context.Context, app string) (int, error) {
	f.pidCalls++
	if f.pidErr != nil {
		return 0, f.pidErr
	}
	if f.pid == 0 {
		return 0, target.ErrAppNotRunning
	}
	return f.pid, nil
}

func (f *injectTarget) Debuggable(_ context.Context, app string) (bool, error) {
	f.debugCalls++
	return !f.notDebuggable, f.debugErr
}

func (f *injectTarget) Terminate(_ context.Context, app string) error {
	f.terminated = append(f.terminated, app)
	f.log = append(f.log, "terminate "+app)
	return f.termErr
}

func (f *injectTarget) CheckLaunchOptions(o target.LaunchOptions) error { return o.Check() }

func (f *injectTarget) LaunchWithOptions(ctx context.Context, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	f.gotOpts = append(f.gotOpts, o)
	return &target.LaunchResult{PID: 4343}, o.Relaunch, nil
}

// phoneTarget is a physical iPhone, whose facts name the team that signed
// the app. Like the real one, it has no pid lookup, run-as check,
// Terminate or launch options: it tells whether the app runs with
// AppRunning.
type phoneTarget struct {
	injectCore
	factsErr  error
	factsFor  []string
	budget    time.Duration // LaunchWithBudget
	factsLeft time.Duration // what the facts' deadline left them
	// running and runErr are AppRunning's answer; runLeft is what its
	// deadline left it.
	running  bool
	runErr   error
	runCalls int
	runLeft  time.Duration
}

func (f *phoneTarget) AppRunning(ctx context.Context, app string) (bool, error) {
	if dl, ok := ctx.Deadline(); ok {
		f.runLeft = time.Until(dl)
	}
	f.runCalls++
	return f.running, f.runErr
}

func (f *phoneTarget) Kind() target.Kind { return target.KindIOSDevice }

func (f *phoneTarget) LaunchWithBudget() time.Duration { return f.budget }

func (f *phoneTarget) AppLaunchFacts(ctx context.Context, app string) (target.LaunchFacts, error) {
	if dl, ok := ctx.Deadline(); ok {
		f.factsLeft = time.Until(dl)
	}
	f.factsFor = append(f.factsFor, app)
	if f.factsErr != nil {
		return target.LaunchFacts{}, f.factsErr
	}
	return target.LaunchFacts{Platform: target.LaunchIOSDevice, UDID: "00008140-0004583C22D8801C", IOSVersion: "27.2", Team: "2X56L589EV"}, nil
}

func phoneInject() *phoneTarget {
	return &phoneTarget{injectCore: injectCore{launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}}}}
}

// stubExtension answers /launch-spec with status and body, and records each
// request it got.
type stubExtension struct {
	srv    *httptest.Server
	status int
	body   string
	reqs   []*http.Request
	bodies []string
}

func newStubExtension(t *testing.T, status int, body string) *stubExtension {
	t.Helper()
	x := &stubExtension{status: status, body: body}
	x.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		x.reqs = append(x.reqs, r)
		x.bodies = append(x.bodies, string(b))
		if x.status == http.StatusFound {
			http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
			return
		}
		w.WriteHeader(x.status)
		_, _ = io.WriteString(w, x.body)
	}))
	t.Cleanup(x.srv.Close)
	return x
}

func (x *stubExtension) port(t *testing.T) int {
	u, _ := url.Parse(x.srv.URL)
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// agentSpec is an Android answer naming real files.
func agentSpec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	so, dex := filepath.Join(dir, "agent.so"), filepath.Join(dir, "agent.dex")
	for _, p := range []string{so, dex} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(map[string]any{
		"agent":   map[string]any{"so": so, "dex": dex, "options": map[string]string{"runtime": "@dex", "server": "local:ext-sock"}},
		"reverse": "ext-sock",
	})
	return string(b)
}

func newInjectServer(t *testing.T, f target.Target, exts map[string]*stubExtension, launch bool) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(f)
	s := &Server{mgr: m, token: "secret", exts: newExtensionRegistry()}
	for name, x := range exts {
		if _, err := s.exts.register(ExtensionRequest{Name: name, URL: x.srv.URL + "/base", Launch: launch}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func androidInject() *injectTarget {
	return &injectTarget{injectCore: injectCore{
		launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}},
		facts:        target.LaunchFacts{Platform: target.LaunchAndroid, ABI: "arm64-v8a", SDK: 36},
	}}
}

func TestLaunchWithAsksTheExtensionAndLaunches(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var resp InputResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.With) != 1 || resp.With[0].Name != "ext" || resp.With[0].PID != 1234 || resp.With[0].Attached != true {
		t.Errorf("with = %+v", resp.With)
	}

	if len(x.reqs) != 1 {
		t.Fatalf("extension got %d requests", len(x.reqs))
	}
	r := x.reqs[0]
	if r.Method != http.MethodPost || r.URL.Path != "/base/launch-spec" {
		t.Errorf("extension got %s %s", r.Method, r.URL.Path)
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		t.Errorf("extension got loupe's credentials: %v", r.Header)
	}
	var asked map[string]any
	_ = json.Unmarshal([]byte(x.bodies[0]), &asked)
	want := map[string]any{"target": "dev1", "platform": "android", "package": "com.example.app", "abi": "arm64-v8a", "sdk": float64(36)}
	if !jsonEqual(asked, want) {
		t.Errorf("extension was asked %v, want %v", asked, want)
	}

	if len(f.got) != 1 || len(f.got[0]) != 1 {
		t.Fatalf("LaunchWith got %+v", f.got)
	}
	e := f.got[0][0]
	if e.Reverse != "ext-sock" || e.ReversePort != x.port(t) || e.Agent == nil || e.Agent.Options["runtime"] != "@dex" {
		t.Errorf("LaunchWith got %+v (agent %+v); want the reverse to the registered port %d", e, e.Agent, x.port(t))
	}
	if len(f.launched) != 0 {
		t.Errorf("plain Launch ran too: %v", f.launched)
	}
}

func jsonEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Every refusal is an error with a reason, and nothing is launched: not
// with the extension, and not plainly without it.
func TestLaunchWithRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  func() target.Target
		status  int
		body    string // the extension's answer
		code    int    // the extension's status
		launch  bool   // registered with launch
		request string
		want    string
	}{
		{name: "unregistered", status: http.StatusBadRequest, launch: true,
			request: `{"action":"launch","package":"com.example.app","with":["other"]}`, want: `extension "other" is not registered`},
		{name: "registered without launch", status: http.StatusBadRequest, launch: false,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: `did not register with "launch": true`},
		{name: "named twice", status: http.StatusBadRequest, launch: true,
			request: `{"action":"launch","package":"com.example.app","with":["ext","ext"]}`, want: "named twice"},
		{name: "with on a tap", status: http.StatusBadRequest, launch: true,
			request: `{"action":"tap","x":1,"y":1,"with":["ext"]}`, want: "only for the launch action"},
		{name: "a target that cannot", status: http.StatusNotImplemented, launch: true,
			target:  func() target.Target { return &launchTarget{androidTarget: androidTarget{id: "dev1"}} },
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "cannot launch with extensions"},
		{name: "a Mac library on a phone", status: http.StatusBadGateway, launch: true, code: http.StatusOK,
			target:  func() target.Target { return phoneInject() },
			body:    `{"env":{"DYLD_INSERT_LIBRARIES":"/usr/lib/libz.dylib"}}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "is not @home/"},
		{name: "files off a phone", status: http.StatusBadGateway, launch: true, code: http.StatusOK,
			body:    `{"reverse":"ext-sock","marker":"Library/x"}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "physical iPhone only"},
		{name: "extension refuses", status: http.StatusBadGateway, launch: true, code: http.StatusInternalServerError, body: "no build for\nsdk 36",
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "extension ext: no build for sdk 36"},
		{name: "extension redirects", status: http.StatusBadGateway, launch: true, code: http.StatusFound,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "extension ext: 302 Found"},
		{name: "not JSON", status: http.StatusBadGateway, launch: true, code: http.StatusOK, body: "<html>",
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "extension ext: launch spec"},
		{name: "nothing for the platform", status: http.StatusBadGateway, launch: true, code: http.StatusOK, body: `{}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "no agent or reverse for Android"},
		{name: "env for android", status: http.StatusBadGateway, launch: true, code: http.StatusOK, body: `{"env":{"A":"b"}}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "not env"},
		{name: "a bad file", status: http.StatusBadGateway, launch: true, code: http.StatusOK,
			body:    `{"agent":{"so":"relative.so","dex":"/nope.dex"}}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "not a clean absolute path"},
		{name: "a bad option", status: http.StatusBadGateway, launch: true, code: http.StatusOK,
			body:    `{"reverse":"Bad Name"}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "reverse"},
		{name: "a spec that is too big", status: http.StatusBadGateway, launch: true, code: http.StatusOK,
			body:    `{"reverse":"` + strings.Repeat("a", maxLaunchSpecBody) + `"}`,
			request: `{"action":"launch","package":"com.example.app","with":["ext"]}`, want: "over 64 KiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newStubExtension(t, tc.code, tc.body)
			var tg target.Target = androidInject()
			if tc.target != nil {
				tg = tc.target()
			}
			s := newInjectServer(t, tg, map[string]*stubExtension{"ext": x}, tc.launch)
			w := serveOn(s, http.MethodPost, "/api/input?target=dev1", tc.request, nil)
			var resp ErrorResponse
			_ = json.Unmarshal(w.Body.Bytes(), &resp)
			if w.Code != tc.status || !strings.Contains(resp.Error, tc.want) {
				t.Errorf("status %d %q; want %d containing %q", w.Code, resp.Error, tc.status, tc.want)
			}
			switch f := tg.(type) {
			case *injectTarget:
				if len(f.got) != 0 || len(f.launched) != 0 {
					t.Errorf("launched: with %+v, plain %v", f.got, f.launched)
				}
			case *phoneTarget:
				if len(f.got) != 0 || len(f.launched) != 0 {
					t.Errorf("launched: with %+v, plain %v", f.got, f.launched)
				}
			case *launchTarget:
				if len(f.launched) != 0 {
					t.Errorf("plain launch ran: %v", f.launched)
				}
			}
		})
	}
}

// One bad answer among several stops the launch, after the good ones were
// asked.
func TestLaunchWithStopsAtTheFirstBadAnswer(t *testing.T) {
	good := newStubExtension(t, http.StatusOK, agentSpec(t))
	bad := newStubExtension(t, http.StatusServiceUnavailable, "warming up")
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"good": good, "bad": bad}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["good","bad"]}`, nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "extension bad: warming up") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(good.reqs) != 1 || len(f.got) != 0 {
		t.Errorf("good asked %d times, launched %+v", len(good.reqs), f.got)
	}
}

func TestLaunchWithDeviceErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		want   string
	}{
		{android.ErrNotDebuggable, http.StatusBadRequest, "com.example.app is not debuggable"},
		{target.ErrAppNotInstalled, http.StatusNotFound, "not installed"},
		{target.ErrBadLaunchSpec, http.StatusBadGateway, "bad launch spec"},
	} {
		x := newStubExtension(t, http.StatusOK, agentSpec(t))
		f := androidInject()
		f.err = tc.err
		s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
		w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
		var resp ErrorResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != tc.status || !strings.Contains(resp.Error, tc.want) {
			t.Errorf("%v: status %d %q; want %d containing %q", tc.err, w.Code, resp.Error, tc.status, tc.want)
		}
	}
}

func TestLaunchWithSaysRelaunched(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "loader.dylib")
	if err := os.WriteFile(lib, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"env": map[string]string{"DYLD_INSERT_LIBRARIES": lib}})
	x := newStubExtension(t, http.StatusOK, string(b))
	f := androidInject()
	f.facts = target.LaunchFacts{Platform: target.LaunchIOSSimulator, UDID: "U", IOSVersion: "27.0"}
	f.results = &target.LaunchWithResult{Relaunched: true, With: []target.LaunchedExtension{{Name: "ext", PID: 9}}}
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"relaunched":true`) || !strings.Contains(w.Body.String(), `"with":[{"name":"ext","pid":9}]`) {
		t.Errorf("body = %s", w.Body)
	}
	var asked map[string]any
	_ = json.Unmarshal([]byte(x.bodies[0]), &asked)
	if asked["udid"] != "U" || asked["iosVersion"] != "27.0" || asked["platform"] != "ios-simulator" {
		t.Errorf("extension was asked %v", asked)
	}
	if got := f.got[0][0].Env["DYLD_INSERT_LIBRARIES"]; got != lib {
		t.Errorf("env = %q", got)
	}
}

func TestExtensionPortDefaults(t *testing.T) {
	for raw, want := range map[string]int{
		"http://127.0.0.1:18492": 18492,
		"http://localhost":       80,
		"https://[::1]/x":        443,
	} {
		u, _ := url.Parse(raw)
		if got := extensionPort(&registeredExtension{target: u}); got != want {
			t.Errorf("%s: port %d, want %d", raw, got, want)
		}
	}
}

// A launch registration shows in the list, so a client can tell which
// extensions take part in a launch.
func TestExtensionRegistersLaunch(t *testing.T) {
	x := newExtensionRegistry()
	e, err := x.register(ExtensionRequest{Name: "ext", URL: "http://127.0.0.1:1", Launch: true})
	if err != nil || !e.Launch {
		t.Fatalf("register = %+v, %v", e, err)
	}
	if l := x.list(); len(l) != 1 || !l[0].Launch {
		t.Errorf("list = %+v", l)
	}
}

// An empty with, or ["none"], launches with no extension: none is asked
// and the plain launch runs.
func TestWithEmptyListMeansNone(t *testing.T) {
	for _, with := range []string{`[]`, `["none"]`} {
		x := newStubExtension(t, http.StatusOK, agentSpec(t))
		f := androidInject()
		s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
		w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":`+with+`}`, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("with %s: status = %d: %s", with, w.Code, w.Body)
		}
		if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 1 {
			t.Errorf("with %s: extension asked %d times, LaunchWith %+v, plain %v", with, len(x.reqs), f.got, f.launched)
		}
		if strings.Contains(w.Body.String(), `"with"`) {
			t.Errorf("with %s: body = %s", with, w.Body)
		}
	}
}

func TestWithNoneAndNameIs400(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["none","ext"]}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "none cannot be combined with other names") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 0 {
		t.Errorf("launched: with %+v, plain %v", f.got, f.launched)
	}
}

func TestWithArgsStillIs400(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"],"args":["-a"]}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "args and env do not combine with with") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

// relaunch alone combines with with: the launch with extensions starts a
// new process.
func TestRelaunchWithWithPassesValidation(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"],"relaunch":true}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(f.got) != 1 {
		t.Errorf("LaunchWith got %+v", f.got)
	}
}

// launchAnswer posts a launch of com.example.app on dev1 with the fields in
// extra, wants a 200 and decodes it.
func launchAnswer(t *testing.T, s *Server, extra string) InputResponse {
	t.Helper()
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app"`+extra+`}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var resp InputResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// gotNames is the names of the extensions LaunchWith was handed, per call.
func (f *injectCore) gotNames() [][]string {
	var out [][]string
	for _, exts := range f.got {
		var names []string
		for _, e := range exts {
			names = append(names, e.Name)
		}
		out = append(out, names)
	}
	return out
}

// skipsOnly is with as name -> skipped reason, failing on an entry that was
// not skipped.
func skipsOnly(t *testing.T, with []target.LaunchedExtension) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, e := range with {
		if e.Skipped == "" {
			t.Errorf("%s was not skipped: %+v", e.Name, e)
		}
		out[e.Name] = e.Skipped
	}
	return out
}

func TestDefaultInjectsEveryLaunchExtension(t *testing.T) {
	a := newStubExtension(t, http.StatusOK, agentSpec(t))
	b := newStubExtension(t, http.StatusOK, agentSpec(t))
	c := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"b": b, "a": a}, true)
	if _, err := s.exts.register(ExtensionRequest{Name: "c", URL: c.srv.URL, Launch: false}); err != nil {
		t.Fatal(err)
	}
	resp := launchAnswer(t, s, "")
	if got := f.gotNames(); len(got) != 1 || strings.Join(got[0], ",") != "a,b" {
		t.Fatalf("LaunchWith got %v, want [[a b]]", got)
	}
	if len(c.reqs) != 0 || len(f.launched) != 0 {
		t.Errorf("c asked %d times; plain launch %v", len(c.reqs), f.launched)
	}
	if len(resp.With) != 2 || resp.With[0].Name != "a" || resp.With[1].Name != "b" || resp.With[0].Skipped != "" || resp.With[1].Skipped != "" {
		t.Errorf("with = %+v", resp.With)
	}
}

func TestDefaultNoExtensionsNoCalls(t *testing.T) {
	f := androidInject()
	s := newInjectServer(t, f, nil, true)
	resp := launchAnswer(t, s, "")
	if f.pidCalls != 0 || f.debugCalls != 0 || f.factsCalls != 0 || len(f.got) != 0 {
		t.Errorf("AppPID %d, Debuggable %d, LaunchFacts %d, LaunchWith %v; want none", f.pidCalls, f.debugCalls, f.factsCalls, f.got)
	}
	if len(f.launched) != 1 || resp.With != nil {
		t.Errorf("plain launch %v, with %+v", f.launched, resp.With)
	}
}

func TestDefaultSkipsRunningApp(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.pid = 4242
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["a"] != "app is running; relaunch to load it" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 1 {
		t.Errorf("asked %d times, LaunchWith %v, plain %v", len(x.reqs), f.got, f.launched)
	}
}

func TestDefaultRelaunchInjectsRunningApp(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.pid = 4242
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, `,"relaunch":true`)
	if len(f.got) != 1 || len(f.launched) != 0 || len(f.gotOpts) != 0 {
		t.Fatalf("LaunchWith %v, plain %v, options %v", f.got, f.launched, f.gotOpts)
	}
	if len(resp.With) != 1 || resp.With[0].Skipped != "" {
		t.Errorf("with = %+v", resp.With)
	}
}

func TestDefaultSkipsNotDebuggable(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.notDebuggable = true
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["a"] != "app is not debuggable" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 1 {
		t.Errorf("asked %d times, LaunchWith %v, plain %v", len(x.reqs), f.got, f.launched)
	}
}

// A check that fails for another reason skips the extensions with that
// reason; the launch still goes ahead.
func TestDefaultSkipsOnCheckError(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.pidErr = errors.New("adb: device offline")
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["a"] != "adb: device offline" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || len(f.launched) != 1 {
		t.Errorf("asked %d times, plain %v", len(x.reqs), f.launched)
	}
}

func TestDefaultSkipsArgsEnv(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, `,"args":["-a"]`)
	if got := skipsOnly(t, resp.With); got["a"] != "launch has args or env" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || f.pidCalls != 0 || len(f.gotOpts) != 1 {
		t.Errorf("asked %d times, AppPID %d, options %v", len(x.reqs), f.pidCalls, f.gotOpts)
	}
}

func TestDefaultSkipsTargetWithoutInjector(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := &launchTarget{androidTarget: androidTarget{id: "dev1"}}
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["a"] != "target cannot load extensions" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || len(f.launched) != 1 {
		t.Errorf("asked %d times, plain %v", len(x.reqs), f.launched)
	}
}

func TestDefaultSkipsFailingSpec(t *testing.T) {
	a := newStubExtension(t, http.StatusServiceUnavailable, "warming up")
	b := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": a, "b": b}, true)
	resp := launchAnswer(t, s, "")
	if got := f.gotNames(); len(got) != 1 || strings.Join(got[0], ",") != "b" {
		t.Fatalf("LaunchWith got %v, want [[b]]", got)
	}
	if len(resp.With) != 2 || resp.With[0].Name != "a" || resp.With[0].Skipped != "warming up" ||
		resp.With[1].Name != "b" || resp.With[1].Skipped != "" || resp.With[1].PID != 1234 {
		t.Errorf("with = %+v", resp.With)
	}
}

// Every default extension failing its spec leaves a plain launch.
func TestDefaultAllSpecsFailLaunchesPlain(t *testing.T) {
	a := newStubExtension(t, http.StatusOK, `{}`)
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": a}, true)
	resp := launchAnswer(t, s, "")
	if len(f.got) != 0 || len(f.launched) != 1 {
		t.Fatalf("LaunchWith %v, plain %v", f.got, f.launched)
	}
	if got := skipsOnly(t, resp.With); !strings.Contains(got["a"], "no agent or reverse for Android") {
		t.Errorf("with = %+v", resp.With)
	}
}

func TestDeclinedIsSkipInBothModes(t *testing.T) {
	for _, with := range []string{"", `,"with":["a"]`} {
		x := newStubExtension(t, http.StatusNoContent, "")
		f := androidInject()
		s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
		resp := launchAnswer(t, s, with)
		if got := skipsOnly(t, resp.With); got["a"] != "declined" {
			t.Errorf("with %q: with = %+v", with, resp.With)
		}
		if len(x.reqs) != 1 || len(f.got) != 0 || len(f.launched) != 1 {
			t.Errorf("with %q: asked %d times, LaunchWith %v, plain %v", with, len(x.reqs), f.got, f.launched)
		}
	}
}

func TestStrictNotDebuggableRefusedBeforeLaunch(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.notDebuggable = true
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["a"]}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "com.example.app is not debuggable") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 0 {
		t.Errorf("asked %d times, LaunchWith %v, plain %v", len(x.reqs), f.got, f.launched)
	}
}

// strictLaunch launches com.example.app on dev1 naming extension a.
func strictLaunch(s *Server, extra string) *httptest.ResponseRecorder {
	return serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["a"]`+extra+`}`, nil)
}

// A check that fails, rather than answering, skips every extension in
// default mode and fails a strict launch, before any extension is asked.
func TestCheckErrorsSkipOrFail(t *testing.T) {
	for _, c := range []struct {
		name   string
		set    func(*injectTarget)
		text   string
		status int
	}{
		{"debuggable", func(f *injectTarget) { f.debugErr = errors.New("run-as com.example.app: exit status 1: boom") }, "run-as com.example.app: exit status 1: boom", http.StatusBadGateway},
		{"not installed", func(f *injectTarget) { f.debugErr = fmt.Errorf("%w: com.example.app", target.ErrAppNotInstalled) }, "app is not installed: com.example.app", http.StatusNotFound},
		{"launch facts", func(f *injectTarget) { f.factsErr = errors.New("getprop: device offline") }, "getprop: device offline", http.StatusBadGateway},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newStubExtension(t, http.StatusOK, agentSpec(t))
			f := androidInject()
			c.set(f)
			s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
			resp := launchAnswer(t, s, "")
			if got := skipsOnly(t, resp.With); !strings.Contains(got["a"], c.text) {
				t.Errorf("default: with = %+v, want skipped %q", resp.With, c.text)
			}
			if len(x.reqs) != 0 || len(f.launched) != 1 {
				t.Errorf("default: asked %d times, plain %v", len(x.reqs), f.launched)
			}
			f.launched = nil
			w := strictLaunch(s, "")
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.text) {
				t.Fatalf("strict: status = %d, want %d: %s", w.Code, c.status, w.Body)
			}
			if c.status == http.StatusNotFound && !strings.Contains(w.Body.String(), `"code":"notInstalled"`) {
				t.Errorf("strict: no notInstalled code: %s", w.Body)
			}
			if len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 0 {
				t.Errorf("strict: asked %d times, LaunchWith %v, plain %v", len(x.reqs), f.got, f.launched)
			}
		})
	}
}

// An Android relaunch with extensions that cannot stop the running app
// launches nothing.
func TestRelaunchStopFailureLaunchesNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*injectTarget)
		text string
	}{
		{"app pid", func(f *injectTarget) { f.pidErr = errors.New("adb: device offline") }, "adb: device offline"},
		{"terminate", func(f *injectTarget) { f.pid = 4242; f.termErr = errors.New("am force-stop: boom") }, "stopping it: am force-stop: boom"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newStubExtension(t, http.StatusOK, agentSpec(t))
			f := androidInject()
			c.set(f)
			s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
			w := strictLaunch(s, `,"relaunch":true`)
			if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), c.text) {
				t.Fatalf("status = %d: %s", w.Code, w.Body)
			}
			if len(f.got) != 0 || len(f.launched) != 0 {
				t.Errorf("LaunchWith %v, plain %v", f.got, f.launched)
			}
		})
	}
}

func TestLaunchWithTraceRecordsSkips(t *testing.T) {
	rec := launchWithTrace(map[string]any{}, []target.LaunchedExtension{
		{Name: "a", Skipped: "declined"},
		{Name: "b", PID: 1234, Attached: true},
	})
	if !reflect.DeepEqual(rec["with"], []string{"b"}) || !reflect.DeepEqual(rec["skipped"], map[string]string{"a": "declined"}) {
		t.Errorf("trace = %v", rec)
	}
	if rec := launchWithTrace(map[string]any{}, nil); len(rec) != 0 {
		t.Errorf("no extensions: trace = %v", rec)
	}
}

// Android starts a running app again for a relaunch with extensions by
// stopping it first: am start alone would bring the old process forward.
func TestRelaunchWithWithTerminatesFirstOnAndroid(t *testing.T) {
	for _, with := range []string{"", `,"with":["a"]`} {
		x := newStubExtension(t, http.StatusOK, agentSpec(t))
		f := androidInject()
		f.pid = 4242
		s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
		resp := launchAnswer(t, s, `,"relaunch":true`+with)
		want := []string{"terminate com.example.app", "launchWith com.example.app"}
		if !reflect.DeepEqual(f.log, want) {
			t.Errorf("with %q: ran %q, want %q", with, f.log, want)
		}
		if !resp.Relaunched {
			t.Errorf("with %q: relaunched = false", with)
		}
	}
	// Not running: nothing to stop, and not a relaunch.
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	resp := launchAnswer(t, s, `,"relaunch":true`)
	if len(f.terminated) != 0 || resp.Relaunched {
		t.Errorf("not running: terminated %q, relaunched %v", f.terminated, resp.Relaunched)
	}
}

// installLaunched installs to dev1 with ?launch=1 and answers the launch,
// as JSON and decoded.
func installLaunched(t *testing.T, s *Server) (map[string]any, *LaunchResponse) {
	t.Helper()
	w := serveOn(s, http.MethodPost, "/api/install?target=dev1&launch=1&package=com.example.app", apk, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var raw struct {
		Launch map[string]any `json:"launch"`
	}
	var resp InstallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Launch == nil {
		t.Fatalf("no launch: %s", w.Body)
	}
	return raw.Launch, resp.Launch
}

func TestInstallLaunchCarriesDefaults(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	_, l := installLaunched(t, s)
	if !l.OK || len(f.got) != 1 || len(f.launched) != 0 {
		t.Fatalf("launch %+v; LaunchWith %d, plain %v", l, len(f.got), f.launched)
	}
	if len(l.With) != 1 || l.With[0].Name != "a" || l.With[0].PID != 1234 || l.With[0].Skipped != "" {
		t.Errorf("with = %+v", l.With)
	}
}

func TestInstallLaunchSkipsNotDebuggable(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	f.notDebuggable = true
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	_, l := installLaunched(t, s)
	if !l.OK || len(f.got) != 0 || len(f.launched) != 1 || len(x.reqs) != 0 {
		t.Fatalf("launch %+v; LaunchWith %d, plain %v, spec asked %d", l, len(f.got), f.launched, len(x.reqs))
	}
	want := []target.LaunchedExtension{{Name: "a", Skipped: skipNotDebuggable}}
	if !reflect.DeepEqual(l.With, want) {
		t.Errorf("with = %+v, want %+v", l.With, want)
	}
}

func TestInstallLaunchUnchangedWithoutExtensions(t *testing.T) {
	f := androidInject()
	s := newInjectServer(t, f, nil, true)
	raw, l := installLaunched(t, s)
	if !l.OK || len(f.launched) != 1 {
		t.Fatalf("launch %+v, launched %v", l, f.launched)
	}
	if _, ok := raw["with"]; ok {
		t.Errorf("answer carries with: %v", raw)
	}
	if f.pidCalls+f.debugCalls+f.factsCalls != 0 {
		t.Errorf("device calls: pid %d debuggable %d facts %d", f.pidCalls, f.debugCalls, f.factsCalls)
	}
}

func TestSequenceLaunchCarriesDefaults(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, agentSpec(t))
	f := androidInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": x}, true)
	w := serveOn(s, http.MethodPost, "/api/sequence?target=dev1", `{"steps":[{"action":"launch","package":"com.example.app"}]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var resp SequenceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Steps) != 1 {
		t.Fatalf("answer %s: %v", w.Body, err)
	}
	var step InputResponse
	if err := json.Unmarshal(resp.Steps[0].Body, &step); err != nil {
		t.Fatal(err)
	}
	if len(step.With) != 1 || step.With[0].Name != "a" || step.With[0].PID != 1234 {
		t.Errorf("step with = %+v", step.With)
	}
}

// A phone tells the extension the app's team and hands the launch the
// extension's files and marker as it answered them.
func TestLaunchWithOnAPhone(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "loader.dylib")
	if err := os.WriteFile(lib, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"env":    map[string]string{"DYLD_INSERT_LIBRARIES": "@home/Library/stub/loader.dylib", "STUB_MARKER": "@home/Library/stub/loaded"},
		"files":  []map[string]string{{"src": lib, "dst": "Library/stub/loader.dylib"}},
		"marker": "Library/stub/loaded",
	})
	x := newStubExtension(t, http.StatusOK, string(body))
	f := phoneInject()
	f.budget = 4 * time.Minute
	loaded := true
	f.results = &target.LaunchWithResult{LaunchResult: target.LaunchResult{PID: 1234}, Relaunched: true,
		With: []target.LaunchedExtension{{Name: "ext", PID: 1234, Loaded: &loaded}}}
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var asked map[string]any
	if err := json.Unmarshal([]byte(x.bodies[0]), &asked); err != nil {
		t.Fatal(err)
	}
	if asked["platform"] != "ios-device" || asked["team"] != "2X56L589EV" || asked["package"] != "com.example.app" {
		t.Errorf("asked %v", asked)
	}
	if len(f.factsFor) != 1 || f.factsFor[0] != "com.example.app" {
		t.Errorf("facts asked for %v", f.factsFor)
	}
	// Finding the team can launch the app twice, so the facts get the
	// launch's budget, not an agent call's.
	if f.factsLeft <= agentTimeout {
		t.Errorf("facts had %v", f.factsLeft)
	}
	if len(f.got) != 1 || len(f.got[0]) != 1 {
		t.Fatalf("launched with %+v", f.got)
	}
	e := f.got[0][0]
	if len(e.Files) != 1 || e.Files[0] != (target.LaunchFile{Src: lib, Dst: "Library/stub/loader.dylib"}) || e.Marker != "Library/stub/loaded" {
		t.Errorf("extension = %+v", e)
	}
	if !strings.Contains(w.Body.String(), `"loaded":true`) || !strings.Contains(w.Body.String(), `"relaunched":true`) {
		t.Errorf("body = %s", w.Body)
	}
}

// Two answers that pass alone can still collide on the phone: b's marker is
// a's loader, which loupe would empty before the launch.
func TestLaunchWithOnAPhoneCollidingAnswers(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "loader.dylib")
	if err := os.WriteFile(lib, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	answer := func(dir, marker string) string {
		b, _ := json.Marshal(map[string]any{
			"env":    map[string]string{"DYLD_INSERT_LIBRARIES": "@home/Library/" + dir + "/loader.dylib"},
			"files":  []map[string]string{{"src": lib, "dst": "Library/" + dir + "/loader.dylib"}},
			"marker": marker,
		})
		return string(b)
	}
	a := newStubExtension(t, http.StatusOK, answer("a", "Library/a/loaded"))
	b := newStubExtension(t, http.StatusOK, answer("b", "library/A/loader.dylib"))
	f := phoneInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": a, "b": b}, true)
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["a","b"]}`, nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "extension b: ") || !strings.Contains(w.Body.String(), "collides with extension a") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(f.got) != 0 {
		t.Errorf("launched with %+v", f.got)
	}
}

// An app dyld takes no environment for is the request's to fix, and its
// refusal is not the camera's.
func TestLaunchWithOnAPhoneNotDevSigned(t *testing.T) {
	for _, where := range []string{"facts", "launch"} {
		x := newStubExtension(t, http.StatusOK, `{"env":{"A":"b"}}`)
		f := phoneInject()
		if where == "facts" {
			f.factsErr = fmt.Errorf("com.example.app: %w", ios.ErrNotDevSigned)
		} else {
			f.err = fmt.Errorf("com.example.app: %w", ios.ErrNotDevSigned)
		}
		s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
		w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
		var resp ErrorResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != http.StatusBadRequest || resp.Error != "com.example.app is not development-signed" || resp.Code != "" {
			t.Errorf("%s: status %d %+v", where, w.Code, resp)
		}
		if where == "facts" && len(x.reqs) != 0 {
			t.Errorf("the extension was asked")
		}
	}
}

// No identity to sign an extension's library with is the request's to fix
// on this Mac: a 400 with no camera code, though the plain launch calls the
// same error noCameraShim.
func TestLaunchWithOnAPhoneNoTeam(t *testing.T) {
	for _, where := range []string{"facts", "launch"} {
		x := newStubExtension(t, http.StatusOK, `{"env":{"A":"b"}}`)
		f := phoneInject()
		err := fmt.Errorf("com.example.app (team ABCDE12345): %w", ios.ErrNoTeam)
		if where == "facts" {
			f.factsErr = err
		} else {
			f.err = err
		}
		s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
		w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
		var resp ErrorResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != http.StatusBadRequest || resp.Code != "" || !strings.Contains(resp.Error, "team ABCDE12345") {
			t.Errorf("%s: status %d %+v", where, w.Code, resp)
		}
		if where == "facts" && len(x.reqs) != 0 {
			t.Errorf("the extension was asked")
		}
	}
}

// phoneAnswer is a phone extension's answer: a loader copied into the
// container under dir, and its marker.
func phoneAnswer(t *testing.T, dir, marker string) string {
	t.Helper()
	lib := filepath.Join(t.TempDir(), "loader.dylib")
	if err := os.WriteFile(lib, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"env":    map[string]string{"DYLD_INSERT_LIBRARIES": "@home/Library/" + dir + "/loader.dylib"},
		"files":  []map[string]string{{"src": lib, "dst": "Library/" + dir + "/loader.dylib"}},
		"marker": marker,
	})
	return string(b)
}

func TestDefaultOnAPhoneInjects(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
	f := phoneInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	resp := launchAnswer(t, s, "")
	if f.runCalls != 1 {
		t.Errorf("AppRunning called %d times", f.runCalls)
	}
	// Two devicectl calls can wait out a wake, which agentTimeout would cut.
	if f.runLeft <= agentTimeout {
		t.Errorf("the running check had %v", f.runLeft)
	}
	var asked map[string]any
	if len(x.bodies) != 1 || json.Unmarshal([]byte(x.bodies[0]), &asked) != nil || asked["team"] != "2X56L589EV" {
		t.Fatalf("asked %v", x.bodies)
	}
	if got := f.gotNames(); len(got) != 1 || strings.Join(got[0], ",") != "ext" {
		t.Errorf("LaunchWith got %v", got)
	}
	if len(f.launched) != 0 {
		t.Errorf("plain launches %v", f.launched)
	}
	if len(resp.With) != 1 || resp.With[0].Name != "ext" || resp.With[0].Skipped != "" {
		t.Errorf("with = %+v", resp.With)
	}
}

// Loading an extension into a running app would restart it, which a launch
// naming no extension does not ask for. A phone takes no relaunch, so the
// reason names the launch that does.
func TestDefaultOnAPhoneSkipsRunningApp(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
	f := phoneInject()
	f.running = true
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["ext"] != "app is running; name the extension in with to restart the app with it" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(f.factsFor) != 0 || len(x.reqs) != 0 || len(f.got) != 0 || len(f.launched) != 1 {
		t.Errorf("facts %v, asked %d, launched with %v, plain %v", f.factsFor, len(x.reqs), f.got, f.launched)
	}
	w := serveOn(s, http.MethodPost, "/api/input?target=dev1", `{"action":"launch","package":"com.example.app","relaunch":true}`, nil)
	if w.Code != http.StatusNotImplemented {
		t.Errorf("relaunch on a phone: status = %d: %s", w.Code, w.Body)
	}
}

func TestDefaultOnAPhoneSkipsOnRunningCheckError(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
	f := phoneInject()
	f.runErr = errors.New("devicectl apps: device locked")
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["ext"] != "devicectl apps: device locked" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(f.factsFor) != 0 || len(x.reqs) != 0 || len(f.launched) != 1 {
		t.Errorf("facts %v, asked %d, plain %v", f.factsFor, len(x.reqs), f.launched)
	}
}

// An App Store app is found not development-signed by the running
// check, and skipped in the words a launch naming the extension refuses
// it with.
func TestDefaultOnAPhoneSkipsAnAppTheRunningCheckFindsNotDevSigned(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
	f := phoneInject()
	f.runErr = fmt.Errorf("com.example.app: %w", ios.ErrNotDevSigned)
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
	resp := launchAnswer(t, s, "")
	if got := skipsOnly(t, resp.With); got["ext"] != "com.example.app is not development-signed" {
		t.Errorf("with = %+v", resp.With)
	}
	if len(f.factsFor) != 0 || len(x.reqs) != 0 || len(f.launched) != 1 {
		t.Errorf("facts %v, asked %d, plain %v", f.factsFor, len(x.reqs), f.launched)
	}
}

func TestDefaultOnAPhoneNoLaunchExtensionChecksNothing(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
	f := phoneInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, false)
	resp := launchAnswer(t, s, "")
	if f.runCalls != 0 || len(f.factsFor) != 0 || len(x.reqs) != 0 || len(resp.With) != 0 || len(f.launched) != 1 {
		t.Errorf("running checks %d, facts %v, asked %d, with %+v, plain %v", f.runCalls, f.factsFor, len(x.reqs), resp.With, f.launched)
	}
}

// An app that can take no extension launches without them, whether the
// facts find it or the phone's launch does, in the words a launch naming
// the extension is refused with.
func TestDefaultOnAPhoneAppTakesNone(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
	}{
		{"not dev-signed", "com.example.app is not development-signed", fmt.Errorf("com.example.app: %w", ios.ErrNotDevSigned)},
		{"no team", "team ABCDE12345", fmt.Errorf("com.example.app (team ABCDE12345): %w", ios.ErrNoTeam)},
	} {
		for _, where := range []string{"facts", "launch"} {
			x := newStubExtension(t, http.StatusOK, phoneAnswer(t, "ext", "Library/ext/loaded"))
			f := phoneInject()
			if where == "facts" {
				f.factsErr = tc.err
			} else {
				f.err = tc.err
			}
			s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
			resp := launchAnswer(t, s, "")
			if got := skipsOnly(t, resp.With); !strings.Contains(got["ext"], tc.want) {
				t.Errorf("%s, %s: with = %+v", tc.name, where, resp.With)
			}
			if len(f.launched) != 1 {
				t.Errorf("%s, %s: plain launches %v", tc.name, where, f.launched)
			}
			if where == "facts" && (len(x.reqs) != 0 || len(f.got) != 0) {
				t.Errorf("%s, %s: asked %d, launched with %v", tc.name, where, len(x.reqs), f.got)
			}
		}
	}
}

// Answers that collide on the phone are skipped, not a 502, on a launch
// that named neither.
func TestDefaultOnAPhoneCollidingAnswersLaunchPlain(t *testing.T) {
	a := newStubExtension(t, http.StatusOK, phoneAnswer(t, "a", "Library/a/loaded"))
	b := newStubExtension(t, http.StatusOK, phoneAnswer(t, "b", "library/A/loader.dylib"))
	f := phoneInject()
	s := newInjectServer(t, f, map[string]*stubExtension{"a": a, "b": b}, true)
	resp := launchAnswer(t, s, "")
	got := skipsOnly(t, resp.With)
	if len(got) != 2 || !strings.Contains(got["a"], "collides with extension a") || got["a"] != got["b"] {
		t.Errorf("with = %+v", resp.With)
	}
	if len(f.got) != 0 || len(f.launched) != 1 {
		t.Errorf("launched with %v, plain %v", f.got, f.launched)
	}
}

// On a Firebase device this loupe holds, the reverse goes through
// loupe-relay; on any other device it stays an adb reverse.
func TestLaunchWithRelaysTheReverseOnAHeldFirebaseDevice(t *testing.T) {
	rig := remoteServer(t, &fakeRemoteCLI{})
	rig.reserve(t)
	waitFor(t, func() bool { return rig.only(t).State == remoteActive })

	for _, tc := range []struct {
		id    string
		relay bool
	}{
		{"localhost:53523", true}, // the reservation's adb serial
		{"dev1", false},
	} {
		x := newStubExtension(t, http.StatusOK, agentSpec(t))
		f := androidInject()
		f.id = tc.id
		s := newInjectServer(t, f, map[string]*stubExtension{"ext": x}, true)
		s.SetRemoteDevices(rig.rd)
		w := serveOn(s, http.MethodPost, "/api/input?target="+tc.id, `{"action":"launch","package":"com.example.app","with":["ext"]}`, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", tc.id, w.Code, w.Body)
		}
		if len(f.got) != 1 || len(f.got[0]) != 1 {
			t.Fatalf("%s: LaunchWith got %+v", tc.id, f.got)
		}
		if e := f.got[0][0]; e.Relay != tc.relay || e.Reverse != "ext-sock" {
			t.Errorf("%s: Relay = %v, Reverse = %q; want Relay %v", tc.id, e.Relay, e.Reverse, tc.relay)
		}
	}
}
