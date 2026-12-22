package httpapi

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// pullTarget is a DeviceFiler with fixed answers: files by path, folders
// as the tar the device would send.
type pullTarget struct {
	androidTarget
	files map[string]string
	dirs  map[string][]byte
	open  error
	// wrap, when set, replaces every body, so a test can fail its Close or
	// cancel the request mid-stream.
	wrap func(io.Reader) io.ReadCloser
}

func (p *pullTarget) CheckDevicePath(app, path string) error {
	if !strings.HasPrefix(path, "/media/") || strings.Contains(path, "..") {
		return fmt.Errorf("%w: %q", target.ErrPathOutOfScope, path)
	}
	return nil
}

func (p *pullTarget) OpenDeviceFile(_ context.Context, app, path string) (*target.DeviceFile, error) {
	if p.open != nil {
		return nil, p.open
	}
	body := func(r io.Reader) io.ReadCloser {
		if p.wrap != nil {
			return p.wrap(r)
		}
		return io.NopCloser(r)
	}
	if b, ok := p.files[path]; ok {
		return &target.DeviceFile{Path: path, Size: int64(len(b)), Body: body(strings.NewReader(b))}, nil
	}
	if b, ok := p.dirs[path]; ok {
		return &target.DeviceFile{Path: path, Dir: true, Size: -1, Body: body(bytes.NewReader(b))}, nil
	}
	return nil, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
}

func newPullServer(t *testing.T, p *pullTarget) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(p)
	return &Server{mgr: m, token: "secret", claims: newClaimBook(nil)}
}

func deviceTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "./run.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	tw.Write([]byte("{}"))
	tw.WriteHeader(&tar.Header{Name: "./link", Typeflag: tar.TypeSymlink, Linkname: "/data/data/x"})
	tw.Close()
	return buf.Bytes()
}

func TestFilesPullsAFile(t *testing.T) {
	s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, files: map[string]string{"/media/pkg/a.trace": "abcdef"}})
	w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg/a.trace", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cl := w.Header().Get("Content-Length"); cl != "6" {
		t.Errorf("Content-Length = %q", cl)
	}
	if got := w.Header().Get("X-Loupe-Path"); got != "/media/pkg/a.trace" {
		t.Errorf("X-Loupe-Path = %q", got)
	}
	if w.Body.String() != "abcdef" {
		t.Errorf("body = %q", w.Body)
	}
}

func TestFilesPullsAFolderAsASafeTar(t *testing.T) {
	s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, dirs: map[string][]byte{"/media/pkg": deviceTar(t)}})
	w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-tar" {
		t.Errorf("Content-Type = %q", ct)
	}
	var names []string
	tr := tar.NewReader(w.Body)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if got := strings.Join(names, ","); got != "pkg/,pkg/run.json" {
		t.Errorf("entries = %s; want the folder and its file, no link", got)
	}
}

func TestFilesRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		open        error
		status      int
	}{
		{"out of scope", "path=/data/data/pkg", nil, http.StatusBadRequest},
		{"dot dot", "path=/media/pkg/../other", nil, http.StatusBadRequest},
		{"symlink out", "path=/media/pkg/link", fmt.Errorf("%w: resolves outside", target.ErrPathOutOfScope), http.StatusForbidden},
		{"not there", "path=/media/pkg/gone", nil, http.StatusNotFound},
		{"device fails", "path=/media/pkg/x", errors.New("adb: device offline"), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, open: tc.open})
			w := serveOn(s, http.MethodGet, "/api/files?target=ph&"+tc.query, "", nil)
			if w.Code != tc.status || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("status = %d (%s): %s; want %d JSON", w.Code, w.Header().Get("Content-Type"), w.Body, tc.status)
			}
		})
	}
}

// A device that sends no tar at all fails before the first byte, so the
// answer is still a JSON error, not a 200 with nothing in it.
func TestFilesEmptyTarIsAnError(t *testing.T) {
	s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, dirs: map[string][]byte{"/media/pkg": nil}})
	w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg", "", nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

func TestFilesUnsupportedTarget(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&androidTarget{id: "dev1"})
	s := &Server{mgr: m, token: "secret", claims: newClaimBook(nil)}
	w := serveOn(s, http.MethodGet, "/api/files?target=dev1&path=/media/pkg", "", nil)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

// Another agent's claim and hands-off refuse a pull; the claim's holder
// pulls.
func TestFilesFollowsClaims(t *testing.T) {
	s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, files: map[string]string{"/media/pkg/a": "x"}})
	holder := map[string]string{HeaderAgent: "a", HeaderSession: "1"}
	other := map[string]string{HeaderAgent: "b", HeaderSession: "2"}
	if rec := claimReq(s, http.MethodPost, "target=ph", "", holder); rec.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", rec.Code, rec.Body)
	}
	const url = "/api/files?target=ph&path=/media/pkg/a"
	if w := serveOn(s, http.MethodGet, url, "", other); w.Code != http.StatusConflict || decodeErr(t, w).Code != ErrCodeClaimed {
		t.Fatalf("other agent = %d %s; want 409 claimedBy", w.Code, w.Body)
	}
	if w := serveOn(s, http.MethodGet, url, "", holder); w.Code != http.StatusOK {
		t.Fatalf("holder = %d %s", w.Code, w.Body)
	}
	if err := s.claims.setHandsOff("ph", true); err != nil {
		t.Fatal(err)
	}
	if w := serveOn(s, http.MethodGet, url, "", holder); w.Code != http.StatusConflict || decodeErr(t, w).Code != ErrCodeHandsOff {
		t.Fatalf("holder on hands-off = %d %s; want 409 handsOff", w.Code, w.Body)
	}
}

// exitBody is a device stream like execStream: Close reports how the
// command ended only once the stream was read to its EOF, and a stream
// closed early reports nothing. onEOF runs when a Read reaches the end.
type exitBody struct {
	r     io.Reader
	exit  error
	onEOF func()
	eof   bool
}

func (b *exitBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF && !b.eof {
		b.eof = true
		if b.onEOF != nil {
			b.onEOF()
		}
	}
	return n, err
}

func (b *exitBody) Close() error {
	if b.eof {
		return b.exit
	}
	return nil
}

// pullPanics runs one pull and reports whether the handler aborted the
// connection, which is how it ends a response that already sent its status.
func pullPanics(t *testing.T, s *Server, r *http.Request) (w *httptest.ResponseRecorder, aborted bool) {
	t.Helper()
	w = httptest.NewRecorder()
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			aborted = true
		}
	}()
	s.Handler().ServeHTTP(w, r)
	return w, false
}

func pullRequest(ctx context.Context, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/files?target=ph&path="+path, nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer secret")
	return r
}

// lastPullRecord reads the newest pull record from the trace file.
func lastPullRecord(t *testing.T, tw *trace.Writer, path string) map[string]any {
	t.Helper()
	tw.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var last map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec["action"] == "pull" {
			last = rec
		}
	}
	if last == nil {
		t.Fatalf("no pull record in:\n%s", raw)
	}
	return last
}

func traceServer(t *testing.T, p *pullTarget) (*Server, *trace.Writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newPullServer(t, p)
	s.trace = tw
	return s, tw, path
}

// adb can send a whole, valid tar and still exit nonzero. CopySafeTar stops
// at the tar's end marker, so the handler reads on to the stream's EOF and
// takes the exit status from Close.
func TestFilesFolderPullFailsWhenAdbExitsNonzero(t *testing.T) {
	exit := errors.New("adb: exit status 1: tar: permission denied")
	s, tw, path := traceServer(t, &pullTarget{
		androidTarget: androidTarget{id: "ph"},
		dirs:          map[string][]byte{"/media/pkg": append(deviceTar(t), make([]byte, 4096)...)},
		wrap:          func(r io.Reader) io.ReadCloser { return &exitBody{r: r, exit: exit} },
	})
	_, aborted := pullPanics(t, s, pullRequest(context.Background(), "/media/pkg"))
	if !aborted {
		t.Fatal("a folder pull whose adb exited nonzero finished cleanly")
	}
	rec := lastPullRecord(t, tw, path)
	if msg, _ := rec["err"].(string); !strings.Contains(msg, "permission denied") {
		t.Errorf("trace err = %v; want adb's exit", rec["err"])
	}
}

// A file with nothing to send has not started its response, so a failed
// exit is still a JSON error.
func TestFilesEmptyFilePullReportsExit(t *testing.T) {
	exit := errors.New("adb: exit status 1")
	s := newPullServer(t, &pullTarget{
		androidTarget: androidTarget{id: "ph"},
		files:         map[string]string{"/media/pkg/empty": ""},
		wrap:          func(r io.Reader) io.ReadCloser { return &exitBody{r: r, exit: exit} },
	})
	w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg/empty", "", nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d: %s; want 502", w.Code, w.Body)
	}
}

// A client that cancels mid-folder leaves a tar cut at a block boundary,
// which reads as a normal end. The record still carries the cancellation.
func TestFilesCancelledFolderPullIsTracedAsAnError(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "./run.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	tw.Write([]byte("{}"))
	tw.Flush() // no end marker: the stream stops after the last block
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, trw, path := traceServer(t, &pullTarget{
		androidTarget: androidTarget{id: "ph"},
		dirs:          map[string][]byte{"/media/pkg": buf.Bytes()},
		wrap:          func(r io.Reader) io.ReadCloser { return &exitBody{r: r, onEOF: cancel} },
	})
	_, aborted := pullPanics(t, s, pullRequest(ctx, "/media/pkg"))
	if !aborted {
		t.Fatal("a cancelled folder pull finished cleanly")
	}
	rec := lastPullRecord(t, trw, path)
	if msg, _ := rec["err"].(string); !strings.Contains(msg, "context canceled") {
		t.Errorf("trace err = %v; want the cancellation", rec["err"])
	}
}
