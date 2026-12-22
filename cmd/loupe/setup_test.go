package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// setupRig is a fake Mac: a server, the programs on PATH, what they print,
// and a record of what setup ran.
type setupRig struct {
	t       *testing.T
	s       *setup
	out     bytes.Buffer
	ran     []string
	android string // GET /api/android/cli
	posted  int
	options string           // GET /api/devices/options
	auth    string           // the last Authorization header
	noPair  bool             // a server from before /pair
	noStore bool             // its session store did not load
	probe   http.HandlerFunc // answers a tokenless GET /api/auth instead
	pair    http.HandlerFunc // answers GET /pair instead
	mint    http.HandlerFunc // answers POST /api/pairings instead
	minted  int
	path    map[string]bool
	prints  map[string]string // a missing command fails
	onRun   func(cmd string) error
}

const (
	androidOK   = `{"installed":true,"adbInstalled":true,"canInstall":true}`
	androidNone = `{"canInstall":true,"error":"the last install failed"}`
	optionsIOS  = `{"platforms":[{"id":"android"},{"id":"ios"}]}`
	optionsNone = `{"platforms":[{"id":"android"}]}`
	brewStarted = `[{"name":"php","status":"none"},{"name":"loupe","status":"started"}]`
	brewStopped = `[{"name":"loupe","status":"none"}]`
	pluginOn    = `[{"id":"loupe@loupe","scope":"user","enabled":true}]`
)

const (
	brewList   = "brew services list --json"
	pluginList = "claude plugin list --json"
	mcpGet     = "claude mcp get loupe"
	xcode      = "xcodebuild -version"
)

// newSetupRig is a Mac where everything works; answers is what is typed, and
// "" means no terminal.
func newSetupRig(t *testing.T, answers string) *setupRig {
	t.Helper()
	r := &setupRig{
		t:       t,
		android: androidOK, options: optionsIOS,
		path:   map[string]bool{"brew": true, "claude": true, "simcap": true},
		prints: map[string]string{brewList: brewStarted, pluginList: pluginOn, xcode: "Xcode 27"},
	}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	c, err := newSetupClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.s = &setup{
		c: c, in: bufio.NewReader(strings.NewReader(answers)), out: &r.out, ask: answers != "", goos: "darwin",
		token: func() (string, error) { return "tok", nil },
		look: func(name string) (string, error) {
			if r.path[name] {
				return "/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		run: func(argv ...string) error {
			cmd := strings.Join(argv, " ")
			r.ran = append(r.ran, cmd)
			if r.onRun != nil {
				return r.onRun(cmd)
			}
			return nil
		},
		output: func(argv ...string) ([]byte, error) {
			cmd := strings.Join(argv, " ")
			if argv[0] == "open" {
				r.ran = append(r.ran, cmd)
				return nil, nil
			}
			if p, ok := r.prints[cmd]; ok {
				return []byte(p), nil
			}
			return nil, errors.New("exit status 1")
		},
		poll: time.Millisecond, startWait: 50 * time.Millisecond, installWait: time.Second,
	}
	return r
}

func (r *setupRig) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.auth = req.Header.Get("Authorization")
	switch req.URL.Path {
	case "/api/auth":
		if r.probe != nil {
			r.probe(w, req)
			return
		}
		fmt.Fprintf(w, `{"method":"none","pairing":%t,"canPair":false}`, !r.noStore)
	case "/pair":
		if r.auth != "" {
			r.t.Error("asked for /pair with the token")
		}
		if r.pair != nil {
			r.pair(w, req)
		} else if r.noPair {
			w.WriteHeader(http.StatusUnauthorized)
		}
	case "/api/pairings":
		r.minted++
		var body httpapi.PairingRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || req.Method != http.MethodPost ||
			r.auth != "Bearer tok" || !body.CanPair || body.Label != "loupe setup" || len(body.Target) != 0 {
			r.t.Errorf("minted with %s %+v, authorized %t: %v", req.Method, body, r.auth == "Bearer tok", err)
		}
		if r.mint != nil {
			r.mint(w, req)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"code":"K7QM-4XHT"}`)
	case "/api/targets":
		if r.auth != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `[]`)
	case "/api/android/cli":
		if req.Method == http.MethodPost {
			r.posted++
			io.WriteString(w, `{"installing":true,"step":"cli"}`)
			r.android = androidOK
			return
		}
		io.WriteString(w, r.android)
	case "/api/devices/options":
		io.WriteString(w, r.options)
	default:
		http.NotFound(w, req)
	}
}

func (r *setupRig) want(t *testing.T, code, wantCode int, ran []string, lines ...string) {
	t.Helper()
	if code != wantCode {
		t.Errorf("exit %d, want %d", code, wantCode)
	}
	if got, want := strings.Join(r.ran, "\n"), strings.Join(ran, "\n"); got != want {
		t.Errorf("ran:\n%s\nwant:\n%s", got, want)
	}
	for _, l := range lines {
		if !strings.Contains(r.out.String(), l) {
			t.Errorf("output lacks %q", l)
		}
	}
	if strings.Contains(r.out.String(), "tok\n") || strings.Contains(r.out.String(), "token=") || strings.Contains(r.out.String(), "code=") {
		t.Error("output holds the token")
	}
	if t.Failed() {
		t.Logf("output:\n%s", r.out.String())
	}
}

func TestSetupAllThereOnlyOpensTheBrowser(t *testing.T) {
	r := newSetupRig(t, "\n")
	r.want(t, r.s.all(), 0, []string{"open " + r.s.c.base.String() + "/pair#code=K7QM-4XHT"},
		"✓ Service", "✓ Android", "✓ iOS", "✓ Claude Code")
}

// Only a server that cannot take a code gets the token in the URL.
func TestSetupOpensAnOlderServerWithTheToken(t *testing.T) {
	for name, old := range map[string]func(*setupRig){
		"no page":          func(r *setupRig) { r.noPair = true },
		"no session store": func(r *setupRig) { r.noStore = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t, "\n")
			old(r)
			r.s.c.token = "tok"
			r.s.browser()
			r.want(t, 0, 0, []string{"open " + r.s.c.base.String() + "/?token=tok"})
			if r.minted != 0 {
				t.Error("minted a code it could not use")
			}
			if r.s.c.token != "tok" {
				t.Error("the token was not put back")
			}
		})
	}
}

func TestSetupOpensNothingWhenSigningInFails(t *testing.T) {
	status := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code); io.WriteString(w, body) }
	}
	for name, breaks := range map[string]func(*setupRig){
		"probe cut off": func(r *setupRig) {
			r.probe = func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Length", "50") }
		},
		"probe empty":  func(r *setupRig) { r.probe = status(200, "") },
		"probe 204":    func(r *setupRig) { r.probe = status(204, "") },
		"probe null":   func(r *setupRig) { r.probe = status(200, "null") },
		"probe silent": func(r *setupRig) { r.probe = status(200, `{"method":"none"}`) },
		"page 503":     func(r *setupRig) { r.pair = status(503, "") },
		"mint 500":     func(r *setupRig) { r.mint = status(500, `{"error":"saving the code"}`) },
		"mint garbage": func(r *setupRig) { r.mint = status(201, `{"co`) },
		"mint empty":   func(r *setupRig) { r.mint = status(201, `{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t, "\n")
			breaks(r)
			r.s.c.token = "tok"
			r.s.browser()
			r.want(t, 0, 0, nil, "Could not sign your browser in")
		})
	}
}

// Go sends Authorization on to another port of the same host.
func TestSetupFollowsNoRedirect(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	r := newSetupRig(t, "\n")
	r.mint = func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.URL+req.URL.Path, http.StatusTemporaryRedirect)
	}
	r.s.c.token = "tok"
	r.s.browser()
	r.want(t, 0, 0, nil, "Could not sign your browser in")
	if reached {
		t.Error("followed a redirect to another port")
	}
}

// An https URL with no port means 443, and stays there when plain HTTP answers.
func TestPlainHTTPKeepsThePort(t *testing.T) {
	c, err := newSetupClient("https://localhost")
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" {
			return nil, errors.New("http: server gave HTTP response to HTTPS client")
		}
		if req.URL.Host != "localhost:443" {
			t.Errorf("went on to %s", req.URL.Host)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if _, _, err := c.exchange(t.Context(), http.MethodGet, "/api/auth", nil); err != nil {
		t.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Without a terminal nothing is installed, posted, connected or opened.
func TestSetupCheckChangesNothing(t *testing.T) {
	r := newSetupRig(t, "")
	r.android, r.options = androidNone, optionsNone
	r.path["simcap"] = false
	r.prints[pluginList] = `[]`
	r.want(t, r.s.all(), 1, nil,
		"✗ Android", "✗ iOS", "✗ Claude Code",
		"Fix:  brew install --HEAD bmcreations/tap/simcap", "claude plugin install loupe@loupe")
	if r.posted != 0 {
		t.Error("check started an Android install")
	}
}

func TestSetupCheckPassesWithOnePlatform(t *testing.T) {
	r := newSetupRig(t, "")
	r.options = optionsNone
	r.path["simcap"] = false
	r.want(t, r.s.all(), 0, nil, "✓ Android", "✗ iOS")
}

func TestSetupInstallsWhatIsMissing(t *testing.T) {
	r := newSetupRig(t, "y\ny\ny\n")
	r.android, r.options = androidNone, optionsNone
	r.path["simcap"] = false
	r.prints[pluginList] = `[]`
	r.onRun = func(cmd string) error {
		if cmd == "brew services restart loupe" {
			r.options = optionsIOS
		}
		return nil
	}
	code := r.s.all()
	if r.posted != 1 {
		t.Errorf("POST /api/android/cli %d times, want 1", r.posted)
	}
	r.want(t, code, 0, []string{
		"brew install --HEAD bmcreations/tap/simcap", "brew services restart loupe",
		"claude plugin marketplace add bmcreations/loupe", "claude plugin install loupe@loupe",
		"open " + r.s.c.base.String() + "/pair#code=K7QM-4XHT",
	}, "adb and the android CLI installed", "✓ iOS", "connected. Start a new session")
}

// Enter declines the installs and connects Claude Code.
func TestSetupDefaultAnswers(t *testing.T) {
	r := newSetupRig(t, "\n\n\n")
	r.android, r.options = androidNone, optionsNone
	r.path["simcap"] = false
	r.prints[pluginList] = `[]`
	code := r.s.all()
	if r.posted != 0 {
		t.Error("Enter started an Android install")
	}
	r.want(t, code, 1, []string{
		"claude plugin marketplace add bmcreations/loupe", "claude plugin install loupe@loupe",
		"open " + r.s.c.base.String() + "/pair#code=K7QM-4XHT",
	})
}

// Input that ends, such as /dev/null, must not take a default of yes.
func TestSetupEndOfInputIsNo(t *testing.T) {
	r := newSetupRig(t, "y")
	r.s.in = bufio.NewReader(strings.NewReader(""))
	r.prints[pluginList] = `[]`
	r.s.claude()
	r.want(t, 0, 0, nil, "Connect it now?")
}

func TestSetupStopsAtAFailedCommand(t *testing.T) {
	r := newSetupRig(t, "y\n")
	r.options = optionsNone
	r.path["simcap"] = false
	r.onRun = func(string) error { return errors.New("exit status 1") }
	if r.s.ios() {
		t.Error("iOS works after a failed install")
	}
	r.want(t, 0, 0, []string{"brew install --HEAD bmcreations/tap/simcap"}, "exit status 1")
}

func TestSetupIOS(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*setupRig)
		want string
	}{
		{"not a Mac", func(r *setupRig) { r.s.goos = "linux" }, "needs a Mac"},
		{"no Xcode", func(r *setupRig) { r.path["simcap"] = false; delete(r.prints, xcode) }, "Install Xcode"},
		{"no Homebrew", func(r *setupRig) { r.path["simcap"] = false; r.path["brew"] = false }, "make simcap"},
		{"installed, own server", func(r *setupRig) { r.prints[brewList] = brewStopped }, "Restart loupe."},
		{"installed, brew service", func(r *setupRig) {}, "Restart loupe now?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSetupRig(t, "n\n")
			r.options = optionsNone
			tc.edit(r)
			if r.s.ios() {
				t.Error("iOS works")
			}
			r.want(t, 0, 0, nil, tc.want)
		})
	}
}

func TestSetupClaude(t *testing.T) {
	for _, tc := range []struct {
		name, plugins string
		mcp           bool
		ran           []string
		want          string
	}{
		{"mcp entry", `[]`, true, nil, "connected through `claude mcp add`"},
		{"another project's plugin", `[{"id":"loupe@loupe","scope":"project","enabled":true}]`, false,
			[]string{"claude plugin marketplace add bmcreations/loupe", "claude plugin install loupe@loupe"}, "✓ Claude Code"},
		{"this project's plugin", `[{"id":"loupe@loupe","scope":"project","enabled":true,"projectEnabled":true}]`, false, nil, "through the loupe plugin"},
		{"disabled plugin", `[{"id":"loupe@loupe","scope":"user","enabled":false}]`, false, nil, "Enable it now? [y/N]"},
		{"unreadable list", `nope`, false, nil, "update Claude Code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSetupRig(t, "\n")
			r.prints[pluginList] = tc.plugins
			if tc.mcp {
				r.prints[mcpGet] = "loupe:"
			}
			r.s.claude()
			r.want(t, 0, 0, tc.ran, tc.want)
		})
	}
}

// deadAddr is a loopback address nothing listens on.
func deadAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestSetupServiceDown(t *testing.T) {
	r := newSetupRig(t, "\n")
	r.s.c.base.Host = deadAddr(t)
	// The brew service listens on 18456, so starting it would not help here.
	r.want(t, r.s.all(), 1, nil, "nothing is running", "loupe -addr "+r.s.c.base.Host)
}

func TestSetupStartsTheBrewService(t *testing.T) {
	r := newSetupRig(t, "\n")
	r.prints[brewList] = brewStopped
	live := r.s.c.base.Host
	r.s.c.base.Host = deadAddr(t)
	r.s.port = r.s.c.base.Port()
	r.onRun = func(string) error { r.s.c.base.Host = live; return nil }
	if !r.s.service() {
		t.Error("the service did not come up")
	}
	r.want(t, 0, 0, []string{"brew services start loupe"}, "✓ Service")
}

func TestSetupServiceRefusesTheToken(t *testing.T) {
	r := newSetupRig(t, "\n")
	r.s.token = func() (string, error) { return "old", nil }
	r.want(t, r.s.all(), 1, nil, "refused the token")

	r = newSetupRig(t, "\n")
	r.s.token = func() (string, error) { return "", errors.New("no token: run the server once") }
	r.want(t, r.s.all(), 1, nil, "there is no token")
	if r.auth != "" {
		t.Errorf("sent Authorization %q with no token", r.auth)
	}
}

func TestSetupServiceIsSomethingElse(t *testing.T) {
	r := newSetupRig(t, "\n")
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	r.s.c.base.Host = strings.TrimPrefix(other.URL, "http://")
	r.want(t, r.s.all(), 1, nil, "not as a loupe")
}

func TestSetupRefusesARemoteServer(t *testing.T) {
	if code := runSetup([]string{"-check", "-url", "https://192.0.2.1:18456"}); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
}

func TestSetupDevNullCannotAnswer(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if canAnswer(f) {
		t.Error("/dev/null counts as a person at a terminal")
	}
}
