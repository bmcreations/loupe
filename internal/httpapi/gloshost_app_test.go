package httpapi

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// glosControlPort is a control port that answers `ui tree` with tree, `stats`
// with this process's id as the app's, and everything else with ok.
func glosControlPort(t *testing.T, tree string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					reply := "ok"
					switch strings.TrimSpace(sc.Text()) {
					case "ui tree":
						reply = tree
					case "stats":
						reply = fmt.Sprintf("frames=3 pid=%d data=/home/u/Application Support/apksim", os.Getpid())
					}
					fmt.Fprintln(c, reply)
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// The three app routes on a glos row, in the shapes an Android target answers.
func TestGlosAppRoutes(t *testing.T) {
	t.Setenv("APKSIM_HOME", t.TempDir())
	port := glosControlPort(t, `{"windows":[{"title":"com.example.app/com.example.app.Main","state":"resumed","focused":true}]}`)
	dir, tools := t.TempDir(), t.TempDir()
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	// The fake aapt2 prints the APK file, and the file is named for a package
	// it does not hold.
	apk := filepath.Join(dir, "com.example.fromfilename.apk")
	write(apk, "package: name='com.example.app' versionCode='7' versionName='1.2'\n", 0o644)
	bin := filepath.Join(tools, "apksim")
	write(bin, fmt.Sprintf("#!/bin/sh\necho '[apksim] control port %d'\nexec sleep 60\n", port), 0o755)
	aapt2 := filepath.Join(tools, "aapt2")
	write(aapt2, "#!/bin/sh\ncat \"$3\"\n", 0o755)

	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	s := &Server{mgr: m, token: "secret"}
	s.SetAAPT2(aapt2)
	h := NewGlosHost(dir)
	h.Bin = bin
	s.SetGlosHost(h)
	s.SetGlos(true)
	t.Cleanup(s.StopGlos)

	const id = "glos:com.example.fromfilename"
	get := func(handler http.HandlerFunc, route, query string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, route+"?target="+id+query, nil))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	want := func(handler http.HandlerFunc, route, query string, code int, body string) {
		t.Helper()
		if c, b := get(handler, route, query); c != code || b != body {
			t.Errorf("GET %s%s = %d %s; want %d %s", route, query, c, b, code, body)
		}
	}

	// Stopped: no route names a package.
	for _, query := range []string{"", "&package=com.example.app"} {
		c, b := get(s.handleApp, "/api/app", query)
		if c != http.StatusBadGateway || !strings.Contains(b, "is not running") {
			t.Errorf("stopped GET /api/app%s = %d %s; want 502 not running", query, c, b)
		}
	}
	want(s.handleApps, "/api/apps", "", http.StatusOK, `{"apps":[]}`)

	tgt, ok := m.TargetContext(t.Context(), id)
	if !ok {
		t.Fatalf("no target %q", id)
	}
	if err := tgt.(target.Starter).Boot(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The control port names the app's process in `stats`.
	pid := os.Getpid()
	want(s.handleApp, "/api/app", "&package=com.example.app", http.StatusOK,
		fmt.Sprintf(`{"package":"com.example.app","pid":%d}`, pid))
	running := func() {
		t.Helper()
		want(s.handleApp, "/api/app", "", http.StatusOK, fmt.Sprintf(
			`{"package":"com.example.app","activity":"com.example.app.Main","versionName":"1.2","versionCode":7,"pid":%d}`, pid))
		want(s.handleApp, "/api/app", "&package=com.example.app", http.StatusOK,
			fmt.Sprintf(`{"package":"com.example.app","pid":%d}`, pid))
		want(s.handleApps, "/api/apps", "", http.StatusOK,
			`{"apps":[{"package":"com.example.app","versionName":"1.2","versionCode":7,"launchable":false}]}`)
	}
	running()

	// A new build in the APK's place is not what this process runs.
	write(apk, "package: name='com.example.app' versionCode='8' versionName='2.0'\n", 0o644)
	running()

	if c, b := get(s.handleApp, "/api/app", "&package=com.example.other"); c != http.StatusConflict || !strings.Contains(b, ErrCodeAppNotRunning) {
		t.Errorf("another package = %d %s; want 409 %s", c, b, ErrCodeAppNotRunning)
	}
}
