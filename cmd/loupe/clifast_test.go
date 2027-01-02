package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// TestCLIRegistersOnlyItsTool: a command's session lists its own tool, the
// same one `loupe mcp` serves, and no other.
func TestCLIRegistersOnlyItsTool(t *testing.T) {
	all := listTools(t)
	for _, cmd := range cliCommands {
		g := cliGlobals{server: "http://127.0.0.1:1", agent: "t", help: true}
		tool, cs, closeFn, err := cliSession(t.Context(), cmd, &g, nil, nil, nil)
		if err != nil {
			t.Errorf("%s: %v", cmd.name, err)
			continue
		}
		res, err := cs.ListTools(t.Context(), nil)
		if err != nil || len(res.Tools) != 1 {
			t.Errorf("%s: registered %d tools, want 1 (%v)", cmd.name, len(res.Tools), err)
		}
		if !reflect.DeepEqual(tool, all[cmd.tool]) {
			t.Errorf("%s: tool differs from the one loupe mcp serves", cmd.name)
		}
		closeFn()
	}
}

// TestCLIImageBytes: an image reaches -o and a pipe as the server sent it,
// over the one connection that probed the server, and the probe has no token.
func TestCLIImageBytes(t *testing.T) {
	img := make([]byte, 300<<10)
	for i := range img {
		img[i] = byte(i * 7)
	}
	var conns atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/healthz":
			if auth != "" {
				t.Error("the probe sent the token")
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/api/screenshot", "/api/record/r1/frames":
			if auth != "Bearer tok" {
				t.Errorf("%s: Authorization = %q", r.URL.Path, auth)
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("X-Loupe-Frames", "0,100")
			_, _ = w.Write(img)
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	})
	t.Setenv("LOUPE_TOKEN", "tok")
	t.Setenv("LOUPE_AUTOSTART", "0")
	for _, tls := range []bool{true, false} {
		srv := httptest.NewUnstartedServer(h)
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		if tls {
			srv.StartTLS()
		} else {
			srv.Start()
		}
		t.Setenv("LOUPE_URL", srv.URL)
		for _, c := range []struct{ cmd, arg string }{{"screenshot", "avd:P"}, {"record frames", "r1"}} {
			cmd, _ := findCLICommand(c.cmd)
			conns.Store(0)
			code, out := captureStdout(t, func() int { return runCLI(cmd, []string{c.arg}) })
			if code != 0 || out != string(img) {
				t.Errorf("%s, tls %v: exit %d, %d bytes on stdout, want %d", c.cmd, tls, code, len(out), len(img))
			}
			// The probe tries https first, so plain HTTP costs one more.
			if n := conns.Load(); tls && n != 1 || n > 2 {
				t.Errorf("%s, tls %v: %d connections", c.cmd, tls, n)
			}
			file := filepath.Join(t.TempDir(), "out")
			code, out = captureStdout(t, func() int { return runCLI(cmd, []string{c.arg, "-o", file}) })
			b, err := os.ReadFile(file)
			if code != 0 || out != "" || err != nil || !bytes.Equal(b, img) {
				t.Errorf("%s -o, tls %v: exit %d, stdout %d bytes, file %d bytes, %v", c.cmd, tls, code, len(out), len(b), err)
			}
		}
		srv.Close()
	}
}

// TestCLIKeepsItsTokenFromAForeignListener: something else on the port is
// refused before any request carries the token.
func TestCLIKeepsItsTokenFromAForeignListener(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" || strings.Contains(r.URL.String(), "tok") {
			t.Errorf("%s carried the token", r.URL.Path)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("LOUPE_URL", srv.URL)
	t.Setenv("LOUPE_TOKEN", "tok")
	cmd, _ := findCLICommand("screenshot")
	if code := runCLI(cmd, []string{"avd:P", "-o", filepath.Join(t.TempDir(), "x")}); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	if hits.Load() == 0 {
		t.Error("the listener was never probed")
	}
}
