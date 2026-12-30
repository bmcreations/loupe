package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	scrcpyserver "github.com/bmcreations/loupe/internal/scrcpy/server"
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
	if code != 0 || starter.starts.Load() != 1 || versions.Load() != 1 || targets.Load() != 10 || strings.Count(out, `"viewUrl"`) != 10 || strings.Contains(out, "fixture") {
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
	var g cliGlobals
	if in, err := parseCLIArgs(cmd, listTools(t)["view"], []string{"-open"}, &g); err != nil || !g.open || len(in) != 0 {
		t.Fatal("-open should be CLI-only")
	}
}

func TestSetupHosts(t *testing.T) {
	for _, answers := range []string{"", "n\nn\n", "y\ny\n"} {
		r := newSetupRig(t, answers)
		for _, name := range []string{"code", "codex", "cursor", "windsurf", "t3", "antigravity"} {
			r.path[name] = true
		}
		r.s.installed = func(name string) bool { return name == "Claude" }
		r.s.hosts()
		for _, want := range []string{"Hosts", "Codex", "Claude Desktop", "T3 Code", "Windsurf", "Antigravity", "Cursor", "codex mcp add loupe -- loupe mcp", `code --add-mcp '{"name":"loupe","command":"loupe","args":["mcp"]}'`} {
			if !strings.Contains(r.out.String(), want) {
				t.Errorf("missing %s", want)
			}
		}
		var want []string
		if strings.HasPrefix(answers, "y") {
			want = []string{"codex mcp add loupe -- loupe mcp", `code --add-mcp {"name":"loupe","command":"loupe","args":["mcp"]}`}
		}
		if !slices.Equal(r.ran, want) {
			t.Errorf("ran %v, want %v", r.ran, want)
		}
	}
}
