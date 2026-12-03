package target

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

type tarEntry struct {
	name string
	typ  byte
	body string
	link string
}

func makeTar(t *testing.T, es []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.link}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	return buf.Bytes()
}

// readTar lists a tar's entries as name -> body, folders with a "/".
func readTar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	got := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		got[h.Name] = string(body)
		if h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeReg {
			t.Errorf("%s has type %c; want only folders and files", h.Name, h.Typeflag)
		}
	}
}

func TestCopySafeTarKeepsFilesAndFoldersUnderPrefix(t *testing.T) {
	src := makeTar(t, []tarEntry{
		{name: "./", typ: tar.TypeDir},
		{name: "./run.json", typ: tar.TypeReg, body: "{}"},
		{name: "./out/", typ: tar.TypeDir},
		{name: "./out/trace", typ: tar.TypeReg, body: "abc"},
		{name: "./link", typ: tar.TypeSymlink, link: "/data/data/x"},
		{name: "./hard", typ: tar.TypeLink, link: "../../etc/passwd"},
		{name: "../escape", typ: tar.TypeReg, body: "x"},
		{name: "./a/../../escape2", typ: tar.TypeReg, body: "x"},
		{name: "/abs", typ: tar.TypeReg, body: "x"},
	})
	var out bytes.Buffer
	st, err := CopySafeTar(&out, bytes.NewReader(src), "bench")
	if err != nil {
		t.Fatalf("CopySafeTar: %v", err)
	}
	want := map[string]string{"bench/": "", "bench/run.json": "{}", "bench/out/": "", "bench/out/trace": "abc"}
	got := readTar(t, out.Bytes())
	if len(got) != len(want) {
		t.Fatalf("entries = %v; want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q; want %q", k, got[k], v)
		}
	}
	sort.Strings(st.Skipped)
	if st.Files != 2 || st.Bytes != 5 || len(st.Skipped) != 5 {
		t.Errorf("stats = %+v; want 2 files, 5 bytes, 5 skipped", st)
	}
}

func TestCopySafeTarFailsAnEmptyTar(t *testing.T) {
	if _, err := CopySafeTar(io.Discard, bytes.NewReader(nil), "x"); err == nil {
		t.Fatal("no error for a device that sent nothing")
	}
}

func TestCheckContainerPath(t *testing.T) {
	for _, ok := range []string{"", ".", "Documents", "Documents/run.json", "Library/Caches/loupe-camera.png"} {
		if err := CheckContainerPath(ok); err != nil {
			t.Errorf("CheckContainerPath(%q) = %v; want nil", ok, err)
		}
	}
	for _, bad := range []string{"/Documents", "../x", "Documents/../..", "a//b", "a/./b", "a b'"} {
		if err := CheckContainerPath(bad); !errors.Is(err, ErrPathOutOfScope) {
			t.Errorf("CheckContainerPath(%q) = %v; want ErrPathOutOfScope", bad, err)
		}
	}
}

func TestOpenLocalPath(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644)
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "Documents", "out"), 0o755)
	os.WriteFile(filepath.Join(root, "Documents", "run.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(root, "Documents", "out", "trace"), []byte("abc"), 0o644)
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "Documents", "leak"))
	os.Symlink(outside, filepath.Join(root, "escape"))

	t.Run("file", func(t *testing.T) {
		f, err := OpenLocalPath(root, "Documents/run.json", "Documents/run.json")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Body.Close()
		b, _ := io.ReadAll(f.Body)
		if f.Dir || f.Size != 2 || string(b) != "{}" {
			t.Errorf("file = %+v, %q", f, b)
		}
	})
	t.Run("folder leaves its symlinks out", func(t *testing.T) {
		f, err := OpenLocalPath(root, "Documents", "Documents")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Body.Close()
		var out bytes.Buffer
		if _, err := CopySafeTar(&out, f.Body, "Documents"); err != nil {
			t.Fatal(err)
		}
		got := readTar(t, out.Bytes())
		want := map[string]string{"Documents/": "", "Documents/run.json": "{}", "Documents/out/": "", "Documents/out/trace": "abc"}
		if len(got) != len(want) {
			t.Fatalf("entries = %v; want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s = %q; want %q", k, got[k], v)
			}
		}
	})
	for _, rel := range []string{"Documents/leak", "escape", "escape/secret"} {
		t.Run("symlink out: "+rel, func(t *testing.T) {
			f, err := OpenLocalPath(root, rel, rel)
			if f != nil {
				f.Body.Close()
			}
			if !errors.Is(err, ErrPathOutOfScope) {
				t.Fatalf("OpenLocalPath(%q) = %v; want ErrPathOutOfScope", rel, err)
			}
		})
	}
	t.Run("not there", func(t *testing.T) {
		if _, err := OpenLocalPath(root, "Documents/gone", "Documents/gone"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v; want fs.ErrNotExist", err)
		}
	})
}

func TestWithCleanupRunsOnClose(t *testing.T) {
	ran := 0
	f, err := WithCleanup(&DeviceFile{Body: io.NopCloser(bytes.NewReader(nil))}, nil, func() { ran++ })
	if err != nil || ran != 0 {
		t.Fatalf("ran %d before close", ran)
	}
	f.Body.Close()
	if ran != 1 {
		t.Fatalf("ran %d times after close; want 1", ran)
	}
	WithCleanup(nil, errors.New("x"), func() { ran++ })
	if ran != 2 {
		t.Fatalf("an error did not run the cleanup")
	}
}
