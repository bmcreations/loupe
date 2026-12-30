package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
	"github.com/bmcreations/loupe/internal/trace"
)

// fileTarget is an AppFiler backed by a map, with the real path check.
type fileTarget struct {
	androidTarget
	files  map[string][]byte // app + "/" + rel
	putErr error
}

func (f *fileTarget) CheckAppFile(app, rel string) error {
	if app == "" || strings.ContainsAny(app, " ;/") {
		return fmt.Errorf("%w: %q", target.ErrBadLaunchName, app)
	}
	return target.CheckAppPath(rel)
}

func (f *fileTarget) PutAppFile(_ context.Context, app, rel, src string) error {
	if f.putErr != nil {
		return f.putErr
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f.files[app+"/"+rel] = b
	return nil
}

func (f *fileTarget) GetAppFile(_ context.Context, app, rel, dst string) error {
	if app == "com.example.gone" {
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, app)
	}
	if rel == "Documents" {
		// devicectl copies a folder whole.
		if err := os.Mkdir(dst, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, "inside"), []byte("x"), 0o600)
	}
	b, ok := f.files[app+"/"+rel]
	if !ok {
		return fmt.Errorf("%s: %w", rel, fs.ErrNotExist)
	}
	return os.WriteFile(dst, b, 0o600)
}

func newFileServer(t *testing.T, f target.Target) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(f)
	return &Server{mgr: m, token: "secret"}
}

func TestAppFileRoundTrip(t *testing.T) {
	f := &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}}
	s := newFileServer(t, f)
	body := bytes.Repeat([]byte{0, 1, 2, 0xff}, 50_000)
	w := serveOn(s, http.MethodPut, "/api/app-file?target=ph&package=com.example.app&path=Library/x/f.bin", string(body), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("put = %d: %s", w.Code, w.Body)
	}
	var resp AppFileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Path != "Library/x/f.bin" || resp.Bytes != int64(len(body)) {
		t.Fatalf("put answered %+v", resp)
	}
	w = serveOn(s, http.MethodGet, "/api/app-file?target=ph&package=com.example.app&path=Library/x/f.bin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get = %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cl := w.Header().Get("Content-Length"); cl != fmt.Sprint(len(body)) {
		t.Errorf("Content-Length = %q", cl)
	}
	if !bytes.Equal(w.Body.Bytes(), body) {
		t.Error("get answered different bytes")
	}
}

func TestAppFileRefusals(t *testing.T) {
	f := &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}}
	s := newFileServer(t, f)
	for _, c := range []struct {
		name, method, query string
		status              int
		want                string
	}{
		{"no package", http.MethodGet, "path=a", http.StatusBadRequest, "bad launch name"},
		{"bad package", http.MethodPut, "package=com.x;rm&path=a", http.StatusBadRequest, "bad launch name"},
		{"no path", http.MethodGet, "package=com.x", http.StatusBadRequest, ""},
		{"absolute", http.MethodPut, "package=com.x&path=/etc/passwd", http.StatusBadRequest, ""},
		{"dotdot", http.MethodPut, "package=com.x&path=Library/../../x", http.StatusBadRequest, ""},
		{"dot", http.MethodGet, "package=com.x&path=.", http.StatusBadRequest, ""},
		{"space", http.MethodGet, "package=com.x&path=a%20b", http.StatusBadRequest, ""},
		{"loupe's own", http.MethodPut, "package=com.x&path=Library/loupecam-shim.dylib", http.StatusBadRequest, ""},
		{"holds loupe's own", http.MethodGet, "package=com.x&path=Library/Caches", http.StatusBadRequest, "holds loupe's own"},
		{"missing file", http.MethodGet, "package=com.x&path=Library/none", http.StatusNotFound, "file does not exist"},
		{"missing app", http.MethodGet, "package=com.example.gone&path=Library/none", http.StatusNotFound, "not installed"},
		{"wrong method", http.MethodPost, "package=com.x&path=a", http.StatusMethodNotAllowed, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := serveOn(s, c.method, "/api/app-file?target=ph&"+c.query, "x", nil)
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("%s = %d %s, want %d containing %q", c.query, w.Code, w.Body, c.status, c.want)
			}
		})
	}
	if len(f.files) != 0 {
		t.Errorf("a refused call wrote %v", f.files)
	}
}

func TestAppFileTooBig(t *testing.T) {
	f := &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}}
	s := newFileServer(t, f)
	big := strings.Repeat("a", maxAppFileBytes+1)
	// With a Content-Length, and chunked so only the reader sees the size.
	w := serveOn(s, http.MethodPut, "/api/app-file?target=ph&package=com.x&path=big", big, nil)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	r := httptest.NewRequest(http.MethodPut, "/api/app-file?target=ph&package=com.x&path=big", strings.NewReader(big))
	r.ContentLength = -1
	r.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked status = %d: %s", rec.Code, rec.Body)
	}
	if len(f.files) != 0 {
		t.Errorf("an over-cap body was written: %d files", len(f.files))
	}
}

func TestAppFileCopyFails(t *testing.T) {
	f := &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}, putErr: fmt.Errorf("devicectl copy to com.x: exit status 1: boom")}
	s := newFileServer(t, f)
	w := serveOn(s, http.MethodPut, "/api/app-file?target=ph&package=com.x&path=a", "x", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

func TestAppFileUnsupportedTarget(t *testing.T) {
	s := newFileServer(t, &androidTarget{id: "dev1"})
	w := serveOn(s, http.MethodGet, "/api/app-file?target=dev1&package=com.x&path=a", "", nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "app files are not supported on device") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

func TestAppFileNeedsTheToken(t *testing.T) {
	s := newFileServer(t, &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}})
	r := httptest.NewRequest(http.MethodGet, "/api/app-file?target=ph&package=com.x&path=a", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", w.Code)
	}
}

// A folder is refused before the status goes out, not sent as a 200 with
// no body.
func TestAppFileGetAFolder(t *testing.T) {
	s := newFileServer(t, &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}})
	w := serveOn(s, http.MethodGet, "/api/app-file?target=ph&package=com.x&path=Documents", "", nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Documents in com.x is a folder") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

// Every answer is in the trace, refusals included, and none carries the
// body.
func TestAppFileTracesRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f := &fileTarget{androidTarget: androidTarget{id: "ph"}, files: map[string][]byte{}}
	s := newFileServer(t, f)
	s.trace = tw
	u := newFileServer(t, &androidTarget{id: "dev1"})
	u.trace = tw
	for _, c := range []struct {
		s             *Server
		method, query string
		body          string
	}{
		{u, http.MethodGet, "target=dev1&package=com.x&path=a", ""},                                     // unsupported
		{s, http.MethodPut, "target=ph&package=com.x&path=/etc/passwd", "SECRETBODY"},                   // bad path
		{s, http.MethodPut, "target=ph&package=com.x&path=big", strings.Repeat("a", maxAppFileBytes+1)}, // too big
		{s, http.MethodGet, "target=ph&package=com.x&path=Documents", ""},                               // a folder
		{s, http.MethodGet, "target=ph&package=com.x&path=none", ""},                                    // missing
	} {
		serveOn(c.s, c.method, "/api/app-file?"+c.query, c.body, nil)
	}
	tw.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SECRETBODY") {
		t.Errorf("trace carries a body")
	}
	var refused []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if a, _ := rec["action"].(string); strings.HasPrefix(a, "app-file-") && rec["err"] != nil {
			refused = append(refused, a+" "+rec["path"].(string))
		}
	}
	want := []string{"app-file-get a", "app-file-put /etc/passwd", "app-file-put big", "app-file-get Documents", "app-file-get none"}
	if strings.Join(refused, ",") != strings.Join(want, ",") {
		t.Errorf("traced refusals %q, want %q", refused, want)
	}
}

func TestAppFileCachedTraceAndReturn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte("#!/bin/sh\necho 'ERROR: This device is not currently reachable.'\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(dir, "trace")
		tw, err := trace.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer tw.Close()
		s := &Server{mgr: NewManager(target.Options{}), token: "secret", trace: tw}
		info := ios.DeviceInfo{UDID: "fake"}
		get := func() *httptest.ResponseRecorder {
			return serveOn(s, http.MethodGet, "/api/app-file?target=ios:fake&package=com.x&path=a", "", nil)
		}
		s.mgr.SyncIOSDevices([]ios.DeviceInfo{info})
		first := get()
		if first.Code != 502 || !strings.Contains(first.Body.String(), "not currently reachable") {
			t.Fatal(first.Code, first.Body)
		}
		again := get()
		if again.Code != first.Code || again.Body.String() != first.Body.String() {
			t.Fatal(again.Code, again.Body)
		}
		info.Transport = "localNetwork"
		s.mgr.SyncIOSDevices([]ios.DeviceInfo{info})
		get()
		s.mgr.SyncIOSDevices(nil)
		s.mgr.SyncIOSDevices([]ios.DeviceInfo{info})
		get()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var hits []bool
		for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
			var row struct {
				Action string
				Cached bool
			}
			if err := json.Unmarshal(line, &row); err != nil {
				t.Fatal(err)
			}
			if row.Action == "app-file-get" {
				hits = append(hits, row.Cached)
			}
		}
		if !slices.Equal(hits, []bool{false, true, false, false}) {
			t.Fatalf("cached = %v", hits)
		}
	})
}
