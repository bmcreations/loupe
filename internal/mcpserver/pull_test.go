package mcpserver

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

type entry struct {
	name string
	typ  byte
	body string
}

func tarOf(t *testing.T, es ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if e.typ == tar.TypeSymlink {
			h.Linkname = "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e.body))
	}
	tw.Close()
	return buf.Bytes()
}

func TestExtractTarWritesOnlyFilesAndFoldersInsideDest(t *testing.T) {
	dest := t.TempDir()
	res := &PullResult{}
	err := extractTar(bytes.NewReader(tarOf(t,
		entry{name: "bench/", typ: tar.TypeDir},
		entry{name: "bench/run.json", typ: tar.TypeReg, body: "{}"},
		entry{name: "bench/out/trace", typ: tar.TypeReg, body: "abc"},
		entry{name: "bench/link", typ: tar.TypeSymlink},
		entry{name: "../escape", typ: tar.TypeReg, body: "x"},
		entry{name: "/abs", typ: tar.TypeReg, body: "x"},
	)), dest, res)
	if err != nil {
		t.Fatalf("extractTar: %v", err)
	}
	for name, want := range map[string]string{"bench/run.json": "{}", "bench/out/trace": "abc"} {
		b, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(dest, "bench", "link")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("symlink written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("../escape written outside dest")
	}
	if len(res.Files) != 2 || res.Bytes != 5 || len(res.Skipped) != 3 {
		t.Errorf("result = %+v; want 2 files, 5 bytes, 3 skipped", res)
	}
}

// A symlink already in dest does not carry a pull out of it.
func TestExtractTarRefusesASymlinkedFolderInDest(t *testing.T) {
	dest, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dest, "bench")); err != nil {
		t.Fatal(err)
	}
	err := extractTar(bytes.NewReader(tarOf(t,
		entry{name: "bench/run.json", typ: tar.TypeReg, body: "{}"},
	)), dest, &PullResult{})
	if err == nil {
		t.Fatal("wrote through a symlink out of dest")
	}
	if _, err := os.Stat(filepath.Join(outside, "run.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file landed outside dest")
	}
}

func TestPullSavesAFileAndAFolder(t *testing.T) {
	folder := tarOf(t, entry{name: "bench/", typ: tar.TypeDir}, entry{name: "bench/a.trace", typ: tar.TypeReg, body: "trace"})
	var queries []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		switch r.URL.Query().Get("path") {
		case "/media/pkg/data.json":
			w.Header().Set("X-Loupe-Path", "/media/pkg/data.json")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte(`{"ok":1}`))
		case "/media/pkg":
			w.Header().Set("X-Loupe-Path", "/media/bench")
			w.Header().Set("Content-Type", "application/x-tar")
			w.Write(folder)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"out of scope"}`))
		}
	}))
	defer ts.Close()
	c, err := NewClient(ts.URL, "tok", "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	dest := filepath.Join(t.TempDir(), "made")

	res, err := c.pull(ctx, "ph", "", "/media/pkg/data.json", dest)
	if err != nil {
		t.Fatalf("file pull: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Path != filepath.Join(dest, "data.json") || res.Bytes != 8 {
		t.Errorf("file result = %+v", res)
	}

	res, err = c.pull(ctx, "ph", "", "/media/pkg", dest)
	if err != nil {
		t.Fatalf("folder pull: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "bench", "a.trace")); string(b) != "trace" || len(res.Files) != 1 {
		t.Errorf("folder result = %+v, file %q", res, b)
	}

	_, err = c.pull(ctx, "ph", "", "/data/data/x", dest)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Errorf("refused pull = %v; want an APIError 403", err)
	}
	if len(queries) != 3 || queries[0] != "path=%2Fmedia%2Fpkg%2Fdata.json&target=ph" {
		t.Errorf("queries = %q", queries)
	}
}
