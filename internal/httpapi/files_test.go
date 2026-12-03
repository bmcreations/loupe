package httpapi

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// pullTarget is a DeviceFiler with fixed answers: files by path, folders
// as the tar the device would send.
type pullTarget struct {
	androidTarget
	files map[string]string
	dirs  map[string][]byte
	open  error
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
	if b, ok := p.files[path]; ok {
		return &target.DeviceFile{Path: path, Size: int64(len(b)), Body: io.NopCloser(strings.NewReader(b))}, nil
	}
	if b, ok := p.dirs[path]; ok {
		return &target.DeviceFile{Path: path, Dir: true, Size: -1, Body: io.NopCloser(bytes.NewReader(b))}, nil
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
