package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/autostart"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/mcpserver"
	scrcpyserver "github.com/bmcreations/loupe/internal/scrcpy/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func withHealth(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			io.WriteString(w, `{"ok":true}`)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

type fakeStarter struct {
	starts atomic.Int32
	start  func() error
}

func (s *fakeStarter) Name() string                          { return "fake" }
func (s *fakeStarter) Log() string                           { return "fake.log" }
func (s *fakeStarter) Applies(context.Context) (bool, error) { return true, nil }
func (s *fakeStarter) Start(context.Context, autostart.Options) error {
	if s.starts.Add(1) != 1 {
		return errors.New("duplicate start")
	}
	return s.start()
}

func TestTenConcurrentTargetsStartOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("LOUPE_TOKEN", "")
	t.Setenv("LOUPE_SESSION", "race")
	t.Setenv("LOUPE_AUTOSTART", "1")
	var versions, targets atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if r.Header.Get("Authorization") != "" {
				t.Error("credential sent on probe")
			}
			io.WriteString(w, `{"ok":true}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing credential")
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/version":
			versions.Add(1)
			io.WriteString(w, `{"version":"dev","protocol":1}`)
		case "/api/targets":
			targets.Add(1)
			io.WriteString(w, `[{"id":"one"}]`)
		default:
			t.Error("unexpected request")
			http.NotFound(w, r)
		}
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	t.Setenv("LOUPE_URL", "https://"+addr)
	server := &http.Server{Handler: h}
	defer server.Close()
	starter := &fakeStarter{start: func() error {
		// The daemon creates the token before it listens on the first run.
		time.Sleep(100 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(scrcpyserver.DefaultDir(), "token"), []byte("fixture"), 0600); err != nil {
			return err
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		go server.Serve(ln)
		return nil
	}}
	cmd, _ := findCLICommand("targets")
	code, out := captureStdout(t, func() int {
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				if rc := runWithStarters(cmd, nil, []autostart.Starter{starter}); rc != 0 {
					t.Errorf("targets exit %d", rc)
				}
			})
		}
		wg.Wait()
		return 0
	})
	if code != 0 || starter.starts.Load() != 1 || versions.Load() != 1 || targets.Load() != 10 || strings.Count(out, `[{"id":"one"}]`) != 10 || strings.Contains(out, "viewUrl") || strings.Contains(out, "fixture") {
		t.Fatalf("starts %d, versions %d, targets %d", starter.starts.Load(), versions.Load(), targets.Load())
	}
}

func TestStartReadyAndDisabled(t *testing.T) {
	if !slices.Contains(httpapi.Capabilities, httpapi.CapAutostart) {
		t.Fatal("missing autostart")
	}
	server := httptest.NewServer(withHealth(http.NotFoundHandler()))
	defer server.Close()
	t.Setenv("LOUPE_AUTOSTART", "0")
	code, out := captureStdout(t, func() int {
		return runStart([]string{"-url", strings.Replace(server.URL, "http:", "https:", 1), "-wait", "1s"})
	})
	if code != 0 || strings.TrimSpace(out) != server.URL {
		t.Fatal("start did not report the existing plain server")
	}
	server.Close()
	_, err := autostart.Ensure(t.Context(), autostart.Options{URL: server.URL})
	if !errors.Is(err, autostart.ErrDisabled) {
		t.Errorf("disabled: %v", err)
	}
}

func TestCLIView(t *testing.T) {
	server := httptest.NewServer(withHealth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			io.WriteString(w, `{"capabilities":["embedOnlyCodes"]}`)
		case "/api/pairings":
			json.NewEncoder(w).Encode(httpapi.PairingResponse{ID: "first", Code: "FIXTURE", ExpiresAt: time.Now().Add(2 * time.Minute)})
		default:
			t.Error("unexpected request")
		}
	})))
	defer server.Close()
	t.Setenv("LOUPE_TOKEN", "dummy")
	t.Setenv("LOUPE_URL", server.URL)
	cmd, _ := findCLICommand("view")
	code, out := captureStdout(t, func() int { return runCLI(cmd, []string{"-target", "sim:A", "-follow", "active"}) })
	if code != 0 || strings.TrimSpace(out) != server.URL+"/pair?embed=1&follow=active&target=sim%3AA#code=FIXTURE" {
		t.Fatal("wrong CLI view link")
	}
	dir := t.TempDir()
	// Keep both names on an isolated PATH so the test cannot open a browser.
	for _, exe := range []string{"open", "xdg-open"} {
		mock := `#!/bin/sh
test -z "$LOUPE_TOKEN" && test "$1" = "$EXPECTED_LINK"
`
		if err := os.WriteFile(filepath.Join(dir, exe), []byte(mock), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("EXPECTED_LINK", strings.TrimSpace(out))
	code, out = captureStdout(t, func() int { return runCLI(cmd, []string{"-target", "sim:A", "-follow", "active", "-open"}) })
	if code != 0 || out != "" {
		t.Error("browser did not get the expected link in isolation")
	}
	t.Setenv("EXPECTED_LINK", "fail")
	errOut := captureStderr(t, func() {
		code, out = captureStdout(t, func() int { return runCLI(cmd, []string{"-open"}) })
	})
	if code != 1 || out != "" || strings.Contains(errOut, "FIXTURE") || !strings.Contains(errOut, "could not open") {
		t.Error("failed browser open must exit 1 without printing the link")
	}
	var g cliGlobals
	if in, err := parseCLIArgs(cmd, listTools(t)["view"], []string{"-open"}, &g); err != nil || !g.open || len(in) != 0 {
		t.Fatal("-open should be CLI-only")
	}
}

func TestSetupHosts(t *testing.T) {
	for _, answers := range []string{"", "n\nn\n", "y\ny\n"} {
		r := newSetupRig(t, answers)
		r.s.loupe = "/Test Bin/loupe"
		for _, name := range []string{"code", "codex", "cursor", "windsurf", "t3", "antigravity"} {
			r.path[name] = true
		}
		r.s.installed = func(name string) bool { return name == "Claude" }
		r.s.hosts()
		for _, want := range []string{
			"Hosts", "Codex", "Claude Desktop", "T3 Code", "Windsurf", "Antigravity", "Cursor",
			"claude_desktop_config.json", "~/.cursor/mcp.json", "mcp_config.json",
			"codex mcp add loupe -- '/Test Bin/loupe' mcp",
			`code --add-mcp '{"name":"loupe","command":"/Test Bin/loupe","args":["mcp"]}'`,
		} {
			if !strings.Contains(r.out.String(), want) {
				t.Errorf("missing %s", want)
			}
		}
		var want []string
		if strings.HasPrefix(answers, "y") {
			want = []string{"codex mcp add loupe -- /Test Bin/loupe mcp", `code --add-mcp {"name":"loupe","command":"/Test Bin/loupe","args":["mcp"]}`}
		}
		if !slices.Equal(r.ran, want) {
			t.Errorf("ran %v, want %v", r.ran, want)
		}
	}
}

func TestClientsRecognizeAPIProxyWithoutHealth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p/healthz", "/p/api/auth":
			if r.Header.Get("Authorization") != "" {
				t.Error("sent credentials before identifying proxy")
			}
			if r.URL.Path == "/p/healthz" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, `{"method":"none","canPair":false,"pairing":true}`)
		case "/p/api/targets":
			if r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("missing token")
			}
			io.WriteString(w, `[{"id":"proxy"}]`)
		default:
			t.Error("lost proxy prefix")
		}
	}))
	defer server.Close()
	addr := server.URL + "/p"
	t.Setenv("LOUPE_AUTOSTART", "1")
	t.Setenv("LOUPE_URL", addr)
	t.Setenv("LOUPE_TOKEN", "fixture")
	if code := runStart([]string{"-url", addr}); code != 1 {
		t.Fatal("explicit start accepted missing health")
	}
	cmd, _ := findCLICommand("targets")
	code, out := captureStdout(t, func() int { return runCLI(cmd, nil) })
	if code != 0 || strings.TrimSpace(out) != `[{"id":"proxy"}]` {
		t.Errorf("targets exit %d, got %q", code, out)
	}
	c, err := newAdminClient(addr, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.do(http.MethodGet, "/api/targets", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestClientsRejectForeignListenerEvenWithAutostartOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credential on unverified listener")
		}
		if r.URL.Path == "/healthz" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"method":"none"}`)
	}))
	defer srv.Close()
	for _, setting := range []string{"0", "1"} {
		t.Setenv("LOUPE_AUTOSTART", setting)
		if _, err := newAdminClient(srv.URL, "fixture"); !errors.Is(err, autostart.ErrPortHeld) {
			t.Errorf("autostart=%s: %v", setting, err)
		}
	}
}

func TestMCPUnavailableStarterRecoversOnlyOnLoupe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("LOUPE_AUTOSTART", "1")
	addr := freePort(t)
	f := mcpFlags{addr: "https://" + addr, token: "fixture"}
	logger := log.New(io.Discard, "", 0)
	// A platform without a starter still serves owner tools offline.
	c, err := f.client(t.Context(), []autostart.Starter{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	f.token = "lsn_fixture"
	if _, err := f.client(t.Context(), []autostart.Starter{}, logger); err == nil {
		t.Fatal("unknown session scope accepted offline")
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewServer(c).Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if tools, err := cs.ListTools(t.Context(), nil); err != nil || len(tools.Tools) == 0 {
		t.Fatalf("offline tools: %v", err)
	}
	var ready atomic.Bool
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() || r.URL.Path == "/healthz" {
			if r.Header.Get("Authorization") != "" {
				t.Error("credential before verification")
			}
			if !ready.Load() {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, `{"ok":true}`)
			return
		}
		if r.URL.Path != "/api/targets" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected request")
		}
		io.WriteString(w, `[]`)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	for _, up := range []bool{false, true} {
		ready.Store(up)
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "targets", Arguments: map[string]any{}})
		if err != nil || res.IsError == up {
			t.Fatalf("ready=%t: %+v %v", up, res, err)
		}
	}
}

func TestSetupSkipsRegisteredCode(t *testing.T) {
	r := newSetupRig(t, "y\n")
	r.path["code"] = true
	r.s.codeConfig = filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(r.s.codeConfig, []byte(`{"servers":{"loupe":{"command":"loupe"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	r.s.hosts()
	if len(r.ran) != 0 || strings.Contains(r.out.String(), "--add-mcp") || !strings.Contains(r.out.String(), "loupe is registered") {
		t.Fatal(r.out.String())
	}
}
