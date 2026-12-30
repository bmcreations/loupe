package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func TestExtAddArgs(t *testing.T) {
	t.Setenv("LOUPE_URL", "https://loupe.test:1")
	for _, c := range []struct {
		verb           string
		args           []string
		name, url, ref string
		server, token  string
	}{
		{"add", []string{"liveswap"}, "liveswap", "", "", "https://loupe.test:1", ""},
		{"add", []string{"liveswap", "-ref", "main"}, "liveswap", "", "main", "https://loupe.test:1", ""},
		{"add", []string{"-ref", "main", "liveswap"}, "liveswap", "", "main", "https://loupe.test:1", ""},
		{"add", []string{"-url", "https://github.com/o/stub"}, "", "https://github.com/o/stub", "", "https://loupe.test:1", ""},
		{"add", []string{"foo", "-url", "https://github.com/o/stub", "-ref", "v1"}, "foo", "https://github.com/o/stub", "v1", "https://loupe.test:1", ""},
		{"add", []string{"-url", "https://github.com/o/stub", "foo"}, "foo", "https://github.com/o/stub", "", "https://loupe.test:1", ""},
		{"add", []string{"liveswap", "-server", "http://127.0.0.1:2", "-token", "t"}, "liveswap", "", "", "http://127.0.0.1:2", "t"},
		{"remove", []string{"liveswap"}, "liveswap", "", "", "https://loupe.test:1", ""},
		{"remove", []string{"-server", "http://127.0.0.1:2", "liveswap"}, "liveswap", "", "", "http://127.0.0.1:2", ""},
	} {
		var stderr bytes.Buffer
		got, err := parseExtArgs(c.verb, c.args, &stderr)
		if err != nil {
			t.Errorf("%s %q: %v; stderr %q", c.verb, c.args, err, stderr.String())
			continue
		}
		if got.req.Name != c.name || got.req.URL != c.url || got.req.Ref != c.ref || got.server != c.server || got.token != c.token {
			t.Errorf("%s %q = name %q url %q ref %q server %q token %q", c.verb, c.args,
				got.req.Name, got.req.URL, got.req.Ref, got.server, got.token)
		}
	}

	for _, c := range []struct {
		verb string
		args []string
	}{
		{"add", nil},
		{"add", []string{"-ref", "main"}},
		{"add", []string{"a", "b"}},
		{"add", []string{"-url"}},
		{"remove", nil},
		{"remove", []string{"a", "b"}},
		{"remove", []string{"-url", "https://github.com/o/stub", "a"}},
	} {
		var stdout, stderr bytes.Buffer
		// Refused before any request, so no server and no token is needed.
		if code := runExt(c.verb, c.args, &stdout, &stderr); code != 2 {
			t.Errorf("%s %q: exit %d, want 2", c.verb, c.args, code)
		}
		if !strings.Contains(stderr.String(), "usage: loupe ext add") {
			t.Errorf("%s %q: stderr %q, want the usage", c.verb, c.args, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("%s %q: stdout %q", c.verb, c.args, stdout.String())
		}
	}
}

// managedLoupe answers /api/extensions/managed with status and body, and
// records what it was sent.
type managedLoupe struct {
	mu      sync.Mutex
	status  int
	answer  string
	methods []string
	queries []string
	auths   []string
	bodies  []httpapi.ManagedExtensionRequest
}

func (m *managedLoupe) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/extensions/managed" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var req httpapi.ManagedExtensionRequest
		if len(b) > 0 {
			if err := json.Unmarshal(b, &req); err != nil {
				t.Errorf("body %q: %v", b, err)
			}
		}
		m.mu.Lock()
		m.methods = append(m.methods, r.Method)
		m.queries = append(m.queries, r.URL.RawQuery)
		m.auths = append(m.auths, r.Header.Get("Authorization"))
		m.bodies = append(m.bodies, req)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(m.status)
		io.WriteString(w, m.answer)
	})))
	t.Cleanup(srv.Close)
	return srv.URL
}

// clearExtEnv unsets every variable `ext add` forwards, so a test sees only
// the ones it sets.
func clearExtEnv(t *testing.T) {
	for _, k := range []string{"JAVA_HOME", "ANDROID_HOME", "ANDROID_SDK_ROOT", "ANDROID_NDK_HOME", "PATH"} {
		t.Setenv(k, "")
	}
}

func TestExtAddSendsAllowlistedEnv(t *testing.T) {
	m := &managedLoupe{status: http.StatusOK,
		answer: `{"name":"liveswap","official":true,"state":"running","port":18492,"log":"/cache/liveswap/log"}`}
	server := m.start(t)
	clearExtEnv(t)
	t.Setenv("JAVA_HOME", "/jdk")
	t.Setenv("PATH", "/opt/bin:/usr/bin")
	t.Setenv("HOME", "/Users/someone")

	var stdout, stderr bytes.Buffer
	if code := runExt("add", []string{"liveswap", "-server", server, "-token", "x"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.bodies) != 1 || m.methods[0] != http.MethodPost || m.auths[0] != "Bearer x" {
		t.Fatalf("sent %v %v %v", m.methods, m.auths, m.bodies)
	}
	want := map[string]string{"JAVA_HOME": "/jdk", "PATH": "/opt/bin:/usr/bin"}
	if got := m.bodies[0]; got.Name != "liveswap" || !maps.Equal(got.Env, want) {
		t.Errorf("body %+v, want name liveswap and env %v", got, want)
	}
	if !strings.Contains(stdout.String(), `"state":"running"`) {
		t.Errorf("stdout %q, want the status", stdout.String())
	}
	if e := stderr.String(); e != "log: /cache/liveswap/log\n" {
		t.Errorf("stderr %q, want only the log line", e)
	}
}

func TestExtAddUnofficialWarns(t *testing.T) {
	m := &managedLoupe{status: http.StatusOK,
		answer: `{"name":"stub","official":false,"url":"https://github.com/o/stub","commit":"0123abc","state":"running","log":"/l"}`}
	server := m.start(t)
	clearExtEnv(t)
	var stdout, stderr bytes.Buffer
	if code := runExt("add", []string{"-url", "https://github.com/o/stub", "-server", server, "-token", "x"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	want := "log: /l\nnot an official extension: https://github.com/o/stub at 0123abc. It runs on this Mac with loupe's token.\n"
	if stderr.String() != want {
		t.Errorf("stderr %q, want %q", stderr.String(), want)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bodies[0].Env != nil {
		t.Errorf("env %v sent with nothing set", m.bodies[0].Env)
	}
}

func TestExtAddReportsTheServersError(t *testing.T) {
	unknown := `{"error":"no extension named \"nosuch\" in loupe's index (liveswap)","names":["liveswap"]}`
	for _, c := range []struct {
		status       int
		answer, want string
	}{
		{http.StatusNotFound, unknown, `loupe ext add: 404: no extension named "nosuch" in loupe's index (liveswap)`},
		{http.StatusForbidden, `{"error":"managed extensions take the master token from this machine"}`,
			"loupe ext add: 403: managed extensions take the master token from this machine"},
		// An older loupe has no such route.
		{http.StatusNotFound, "404 page not found\n", "loupe ext add: this server does not manage extensions; update it"},
	} {
		m := &managedLoupe{status: c.status, answer: c.answer}
		server := m.start(t)
		var stdout, stderr bytes.Buffer
		if code := runExt("add", []string{"nosuch", "-server", server, "-token", "x"}, &stdout, &stderr); code != 1 {
			t.Errorf("%d %s: exit %d, want 1", c.status, c.answer, code)
		}
		if got := strings.TrimSpace(stderr.String()); got != c.want {
			t.Errorf("%d: stderr %q, want %q", c.status, got, c.want)
		}
		if stdout.Len() != 0 {
			t.Errorf("%d: stdout %q", c.status, stdout.String())
		}
	}
}

func TestExtRemove(t *testing.T) {
	m := &managedLoupe{status: http.StatusOK, answer: `{"ok":true}`}
	server := m.start(t)
	var stdout, stderr bytes.Buffer
	if code := runExt("remove", []string{"live swap", "-server", server, "-token", "x"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, stderr.String())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.methods[0] != http.MethodDelete || m.queries[0] != "name=live+swap" || m.auths[0] != "Bearer x" {
		t.Errorf("sent %s ?%s %s", m.methods[0], m.queries[0], m.auths[0])
	}
	if stdout.String() != "{\"ok\":true}\n" || stderr.Len() != 0 {
		t.Errorf("stdout %q stderr %q", stdout.String(), stderr.String())
	}
}

// TestExtCallSendsCwd checks that `loupe ext call` tells the extension the
// directory it was run in, and that other commands don't.
func TestExtCallSendsCwd(t *testing.T) {
	var (
		mu   sync.Mutex
		cwds = map[string][]string{}
	)
	srv := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cwds[r.URL.Path] = r.Header.Values(httpapi.HeaderCwd)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"extensions":[]}`)
	})))
	defer srv.Close()
	t.Setenv("LOUPE_URL", srv.URL)
	t.Setenv("LOUPE_TOKEN", "tok")
	t.Setenv("LOUPE_AGENT", "")
	t.Setenv("LOUPE_SESSION", "")
	dir := t.TempDir()
	t.Chdir(dir)

	for _, c := range []struct {
		name string
		args []string
	}{
		{"ext call", []string{"fake", "files"}},
		{"ext list", nil},
	} {
		cmd, _ := findCLICommand(c.name)
		if code, out := captureStdout(t, func() int { return runCLI(cmd, c.args) }); code != 0 {
			t.Fatalf("%s: exit %d %q", c.name, code, out)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	got := cwds["/api/ext/fake/files"]
	if len(got) != 1 {
		t.Fatalf("ext call sent X-Loupe-Cwd %q, want one", got)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if g, _ := filepath.EvalSymlinks(got[0]); g != want {
		t.Errorf("X-Loupe-Cwd %q, want %q", got[0], want)
	}
	if got := cwds["/api/extensions"]; len(got) != 0 {
		t.Errorf("ext list sent X-Loupe-Cwd %q", got)
	}
}
