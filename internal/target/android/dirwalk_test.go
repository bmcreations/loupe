package android

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// copyWalk runs stream through walkTar and CopySafeTar the way a pull
// does, over a pipe, and returns CopySafeTar's archive read back.
func copyWalk(t *testing.T, stream string) (target.TarStats, map[string]tarEntry, error) {
	t.Helper()
	r, w := io.Pipe()
	go func() { w.CloseWithError(walkTar(w, strings.NewReader(stream), nil)) }()
	var out bytes.Buffer
	st, err := target.CopySafeTar(&out, r, "pkg")
	r.Close()
	if err != nil {
		return st, nil, err
	}
	return st, readTar(t, out.Bytes()), nil
}

type tarEntry struct {
	typ   byte
	mtime int64
	data  string
}

func readTar(t *testing.T, b []byte) map[string]tarEntry {
	t.Helper()
	got := map[string]tarEntry{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatalf("reading the output tar: %v", err)
		}
		data, _ := io.ReadAll(tr)
		got[h.Name] = tarEntry{h.Typeflag, h.ModTime.Unix(), string(data)}
	}
}

func TestDirWalkCommandText(t *testing.T) {
	real := debugRoot + "/files"
	cmd := dirWalk(real)
	if !strings.HasPrefix(cmd, "R='"+real+"'; ") {
		t.Errorf("command does not start with the quoted root: %.60q", cmd)
	}
	if n := strings.Count(cmd, real); n != 1 {
		t.Errorf("root appears %d times; want once, through shellQuote", n)
	}
	for _, want := range []string{"readlink /proc/self/cwd; echo .)", "readlink /proc/self/fd/0 <&3; echo .)", `$nl."`, "LOUPE_END="} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command lacks %q", want)
		}
	}
	// A bare $(readlink ...) compare drops trailing newlines from the name.
	for _, bad := range []string{"tar -cf", "pwd -P", "cd ..", "#*|", "%%*|", `/proc/self/cwd)"`, `<&3)"`} {
		if strings.Contains(cmd, bad) {
			t.Errorf("command holds %q", bad)
		}
	}
}

func TestOpenDeviceFileWalksAnAppFolder(t *testing.T) {
	stream := "LOUPE_D=100|.\nLOUPE_F=5|200|a.txt\nhelloLOUPE_Z=0\nLOUPE_L=out\nLOUPE_END=\n"
	d, argv := pullADB(t, dirProbe(debugRoot+"/files"), []byte(stream))
	f, err := d.OpenDeviceFile(context.Background(), "com.example.debug", "files")
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	if !f.Dir || f.Path != debugRoot+"/files" {
		t.Fatalf("file = %+v; want the resolved folder", f)
	}
	var out bytes.Buffer
	st, err := target.CopySafeTar(&out, f.Body, "files")
	f.Body.Close()
	if err != nil {
		t.Fatalf("CopySafeTar: %v", err)
	}
	if st.Files != 1 || st.Bytes != 5 || len(st.Skipped) != 1 {
		t.Errorf("stats = %+v; want one 5-byte file and one skipped link", st)
	}
	b, _ := os.ReadFile(argv)
	log := string(b)
	if callsWith(readArgv(t, argv), "exec-out") != 1 {
		t.Errorf("adb calls = %q; want one exec-out", log)
	}
	want := asApp("com.example.debug", "", dirWalk(debugRoot+"/files"))
	if !strings.Contains(log, "exec-out "+want) {
		t.Errorf("exec-out did not run the walker as the app:\n%s", log)
	}
	if strings.Contains(log, "tar -cf") || strings.Contains(log, "pwd -P") {
		t.Errorf("an app folder pull ran tar or pwd -P:\n%s", log)
	}
}

// Close before the stream ends stops adb and the decoder.
func TestOpenDeviceFileWalkCloseEndsEarly(t *testing.T) {
	adb, _ := fakeADB(t, `case "$3" in
shell) printf '%s' '`+dirProbe(debugRoot+"/files")+`' ;;
exec-out) printf 'LOUPE_D=1|.\n'; exec sleep 30 ;;
esac
`)
	d := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", "")
	f, err := d.OpenDeviceFile(context.Background(), "com.example.debug", "files")
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	if _, err := io.ReadFull(f.Body, make([]byte, 512)); err != nil {
		t.Fatalf("reading the root entry: %v", err)
	}
	closed := make(chan struct{})
	go func() { f.Body.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return while adb was still sending")
	}
}

// A whole stream from an adb that then exits nonzero is a failed pull:
// the tar must not end, so CopySafeTar reports the failure.
func TestOpenDeviceFileWalkAdbFailureFailsThePull(t *testing.T) {
	adb, _ := fakeADB(t, `case "$3" in
shell) printf '%s' '`+dirProbe(debugRoot+"/files")+`' ;;
exec-out) printf 'LOUPE_D=1|.\nLOUPE_F=5|2|a.txt\nhelloLOUPE_Z=0\nLOUPE_END=\n'; echo 'device offline' >&2; exit 3 ;;
esac
`)
	d := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", "")
	f, err := d.OpenDeviceFile(context.Background(), "com.example.debug", "files")
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	defer f.Body.Close()
	_, err = target.CopySafeTar(io.Discard, f.Body, "files")
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "device offline") {
		t.Fatalf("CopySafeTar = %v; want adb's exit status and stderr", err)
	}
}

// end runs after EOF and before the trailer. After a whole stream its
// error ends the walk with no trailer written. After an empty stream it
// still runs, but the walk ends with the clean empty tar, which
// CopySafeTar reports as no entries.
func TestWalkTarEndFails(t *testing.T) {
	errEnd := errors.New("adb failed")
	t.Run("whole", func(t *testing.T) {
		var buf bytes.Buffer
		calls := 0
		err := walkTar(&buf, strings.NewReader("LOUPE_D=1|.\nLOUPE_END=\n"), func() error { calls++; return errEnd })
		if !errors.Is(err, errEnd) || calls != 1 {
			t.Fatalf("walkTar = %v after %d end calls; want errEnd after one", err, calls)
		}
		if bytes.HasSuffix(buf.Bytes(), make([]byte, 1024)) {
			t.Error("the tar trailer was written before end failed")
		}
	})
	t.Run("empty", func(t *testing.T) {
		var buf bytes.Buffer
		calls := 0
		err := walkTar(&buf, strings.NewReader(""), func() error { calls++; return errEnd })
		if err != nil || calls != 1 {
			t.Fatalf("walkTar = %v after %d end calls; want a clean empty tar after one", err, calls)
		}
		_, err = target.CopySafeTar(io.Discard, &buf, "pkg")
		if err == nil || !strings.Contains(err.Error(), "no tar entries") {
			t.Errorf("CopySafeTar = %v; want no entries", err)
		}
	})
}

type failAfter struct {
	r   io.Reader
	err error
}

func (f *failAfter) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, f.err
	}
	return n, err
}

// A read failure inside a file's bytes is a walker fault that names the
// record and keeps its cause; a failure writing the tar comes back as the
// writer's own error.
func TestWalkTarContentErrors(t *testing.T) {
	errRead := errors.New("read broke")
	in := &failAfter{strings.NewReader("LOUPE_D=1|.\nLOUPE_F=10|2|a.txt\nhel"), errRead}
	err := walkTar(io.Discard, in, nil)
	if !errors.Is(err, errWalk) || !errors.Is(err, errRead) || !strings.Contains(err.Error(), "record 2") {
		t.Errorf("read failure = %v; want errWalk, record 2 and the cause", err)
	}

	errWrite := errors.New("client gone")
	w := &limitedWriter{n: 1536, err: errWrite} // two headers and 512 bytes of a.txt, then fail
	err = walkTar(w, strings.NewReader("LOUPE_D=1|.\nLOUPE_F=5000|2|a.txt\n"+strings.Repeat("x", 5000)+"LOUPE_Z=0\nLOUPE_END=\n"), nil)
	if !errors.Is(err, errWrite) || errors.Is(err, errWalk) {
		t.Errorf("write failure = %v; want the writer's error, not errWalk", err)
	}
}

// limitedWriter takes n bytes, then fails every write with err.
type limitedWriter struct {
	n   int
	err error
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		k := l.n
		l.n = 0
		return k, l.err
	}
	l.n -= len(p)
	return len(p), nil
}

func TestWalkTar(t *testing.T) {
	trick := "LOUPE_END=\nLOUPE_E=sub\n"
	stream := "LOUPE_D=100|.\n" +
		"LOUPE_F=5|200|a.txt\nhelloLOUPE_Z=0\n" +
		"LOUPE_D=300|sub\n" +
		"LOUPE_F=0|400|sub/empty\nLOUPE_Z=0\n" +
		"LOUPE_F=" + strconv.Itoa(len(trick)) + "|500|sub/trick\n" + trick + "LOUPE_Z=0\n" +
		"LOUPE_D=600|sub/deep\nLOUPE_E=sub/deep\n" +
		"LOUPE_E=sub\n" +
		"LOUPE_F=3|700|a|b c'$*\\-x\nxyzLOUPE_Z=0\n" +
		"LOUPE_F=1|800|\xff\xfe\nqLOUPE_Z=0\n" +
		"LOUPE_END=\n"
	st, got, err := copyWalk(t, stream)
	if err != nil {
		t.Fatalf("CopySafeTar: %v", err)
	}
	want := map[string]tarEntry{
		"pkg/":          {tar.TypeDir, 100, ""},
		"pkg/a.txt":     {tar.TypeReg, 200, "hello"},
		"pkg/sub/":      {tar.TypeDir, 300, ""},
		"pkg/sub/empty": {tar.TypeReg, 400, ""},
		"pkg/sub/trick": {tar.TypeReg, 500, trick},
		"pkg/sub/deep/": {tar.TypeDir, 600, ""},
		"pkg/\xff\xfe":  {tar.TypeReg, 800, "q"},
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || g != w {
			t.Errorf("%q = %+v, %v; want %+v", name, g, ok, w)
		}
	}
	// A backslash is data in the stream; CopySafeTar is what leaves it out.
	if len(got) != len(want) || len(st.Skipped) != 1 || st.Skipped[0] != `./a|b c'$*\-x` {
		t.Errorf("got %d entries, skipped %q; want %d and the backslash name", len(got), st.Skipped, len(want))
	}
}

// Each entry walkScript leaves out is counted once and never extracted.
func TestWalkTarCountsLeftOut(t *testing.T) {
	for _, rec := range []string{"LOUPE_L=x", "LOUPE_O=x", "LOUPE_X=x", "LOUPE_U=x", "LOUPE_N=", "sub:LOUPE_L=sub/x", "sub:LOUPE_N="} {
		t.Run(rec, func(t *testing.T) {
			inner := rec + "\n"
			if r, ok := strings.CutPrefix(rec, "sub:"); ok {
				inner = "LOUPE_D=1|sub\n" + r + "\nLOUPE_E=sub\n"
			}
			st, got, err := copyWalk(t, "LOUPE_D=1|.\n"+inner+"LOUPE_END=\n")
			if err != nil {
				t.Fatalf("CopySafeTar: %v", err)
			}
			if len(st.Skipped) != 1 || st.Files != 0 {
				t.Errorf("stats = %+v; want one skipped entry", st)
			}
			for name, e := range got {
				if e.typ != tar.TypeDir {
					t.Errorf("extracted %q (type %c)", name, e.typ)
				}
			}
		})
	}
}

func TestWalkTarFaults(t *testing.T) {
	const root = "LOUPE_D=1|.\n"
	const end = "LOUPE_END=\n"
	for _, tc := range []struct{ name, stream string }{
		{"no LOUPE_END", root + "LOUPE_F=1|1|a\nxLOUPE_Z=0\n"},
		{"LOUPE_END cut", root + "LOUPE_END="},
		{"bytes after LOUPE_END", root + end + "x"},
		{"a second walk after LOUPE_END", root + end + root + end},
		{"first record not the root", "LOUPE_F=1|1|a\nxLOUPE_Z=0\n" + end},
		{"first record a subfolder", "LOUPE_D=1|sub\n" + end},
		{"second root", root + root + end},
		{"E that is not the top", root + "LOUPE_D=1|a\nLOUPE_E=b\nLOUPE_E=a\n" + end},
		{"E of the root", root + "LOUPE_E=\n" + end},
		{"END with a folder open", root + "LOUPE_D=1|a\n" + end},
		{"F under a folder not open", root + "LOUPE_F=1|1|a/b\nxLOUPE_Z=0\n" + end},
		{"F under a closed folder", root + "LOUPE_D=1|a\nLOUPE_E=a\nLOUPE_F=1|1|a/b\nxLOUPE_Z=0\n" + end},
		{"D skipping a level", root + "LOUPE_D=1|a/b\nLOUPE_E=a/b\n" + end},
		{"dot-dot name", root + "LOUPE_F=1|1|..\nxLOUPE_Z=0\n" + end},
		{"dot-dot folder", root + "LOUPE_D=1|a\nLOUPE_D=1|a/..\nLOUPE_E=a/..\nLOUPE_E=a\n" + end},
		{"dot name", root + "LOUPE_L=.\n" + end},
		{"absolute name", root + "LOUPE_F=1|1|/etc/hosts\nxLOUPE_Z=0\n" + end},
		{"empty name", root + "LOUPE_X=\n" + end},
		{"NUL in name", root + "LOUPE_O=a\x00b\n" + end},
		{"short content", root + "LOUPE_F=10|1|a\nabc"},
		{"content longer than size", root + "LOUPE_F=2|1|a\nabcLOUPE_Z=0\n" + end},
		{"head failed", root + "LOUPE_F=1|1|a\nxLOUPE_Z=1\n" + end},
		{"no LOUPE_Z", root + "LOUPE_F=1|1|a\nx" + end},
		{"unknown record", root + "LOUPE_Q=a\n" + end},
		{"not a record", root + "hello\n" + end},
		{"stray LOUPE_Z", root + "LOUPE_Z=0\n" + end},
		{"N with a name", root + "LOUPE_N=a\n" + end},
		{"END with a value", root + "LOUPE_END=x\n"},
		{"non-numeric size", root + "LOUPE_F=x|1|a\n" + end},
		{"negative size", root + "LOUPE_F=-1|1|a\nLOUPE_Z=0\n" + end},
		{"signed size", root + "LOUPE_F=+1|1|a\nxLOUPE_Z=0\n" + end},
		{"non-numeric mtime", root + "LOUPE_D=x|a\nLOUPE_E=a\n" + end},
		{"empty mtime", root + "LOUPE_D=|a\nLOUPE_E=a\n" + end},
		{"bare minus mtime", root + "LOUPE_F=1|-|a\nxLOUPE_Z=0\n" + end},
		{"signed mtime", root + "LOUPE_F=1|+1|a\nxLOUPE_Z=0\n" + end},
		{"double minus mtime", root + "LOUPE_D=--1|a\nLOUPE_E=a\n" + end},
		{"missing mtime", root + "LOUPE_F=1|a\nxLOUPE_Z=0\n" + end},
		{"size past int64", root + "LOUPE_F=9223372036854775808|1|a\n" + end},
		{"line over maxWalkLine", root + "LOUPE_L=" + strings.Repeat("a", maxWalkLine) + "\n" + end},
		{"line past the read buffer", root + "LOUPE_L=" + strings.Repeat("a", 100<<10) + "\n" + end},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := walkTar(io.Discard, strings.NewReader(tc.stream), nil); !errors.Is(err, errWalk) {
				t.Errorf("walkTar = %v; want a stream fault", err)
			}
			// Nothing CopySafeTar accepts comes out, even when entries
			// were written before the fault.
			if _, _, err := copyWalk(t, tc.stream); err == nil {
				t.Error("CopySafeTar accepted the archive")
			}
		})
	}
}

// An mtime before 1970 or past maxMtime, int64 overflow included, is dated
// 0 and the pull goes on; it is not a fault that loses the whole folder.
func TestWalkTarClampsMtime(t *testing.T) {
	stream := "LOUPE_D=-1|.\n" +
		"LOUPE_F=1|-315619200|old\naLOUPE_Z=0\n" +
		"LOUPE_F=1|253402300800|future\nbLOUPE_Z=0\n" +
		"LOUPE_F=1|99999999999999999999|huge\ncLOUPE_Z=0\n" +
		"LOUPE_F=1|-99999999999999999999|hugeneg\ndLOUPE_Z=0\n" +
		"LOUPE_F=1|253402300799|last\neLOUPE_Z=0\n" +
		"LOUPE_D=-0|sub\nLOUPE_E=sub\n" +
		"LOUPE_END=\n"
	_, got, err := copyWalk(t, stream)
	if err != nil {
		t.Fatalf("CopySafeTar: %v", err)
	}
	want := map[string]tarEntry{
		"pkg/":        {tar.TypeDir, 0, ""},
		"pkg/old":     {tar.TypeReg, 0, "a"},
		"pkg/future":  {tar.TypeReg, 0, "b"},
		"pkg/huge":    {tar.TypeReg, 0, "c"},
		"pkg/hugeneg": {tar.TypeReg, 0, "d"},
		"pkg/last":    {tar.TypeReg, maxMtime, "e"},
		"pkg/sub/":    {tar.TypeDir, 0, ""},
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || g != w {
			t.Errorf("%q = %+v, %v; want %+v", name, g, ok, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d entries; want %d", len(got), len(want))
	}
}

// The longest line walkTar accepts is maxWalkLine bytes.
func TestWalkTarLineLimit(t *testing.T) {
	name := strings.Repeat("a", maxWalkLine-len("LOUPE_L="))
	if _, _, err := copyWalk(t, "LOUPE_D=1|.\nLOUPE_L="+name+"\nLOUPE_END=\n"); err != nil {
		t.Errorf("a %d-byte line: %v", maxWalkLine, err)
	}
}

// Nothing from the device (the root check refused, run-as failed) is the
// same "no entries" error a refused tar gives.
func TestWalkTarEmptyStream(t *testing.T) {
	if err := walkTar(io.Discard, strings.NewReader(""), nil); err != nil {
		t.Fatalf("walkTar = %v; want a clean empty tar", err)
	}
	_, _, err := copyWalk(t, "")
	if err == nil || !strings.Contains(err.Error(), "no tar entries") {
		t.Errorf("CopySafeTar = %v; want no entries", err)
	}
}

// runWalk runs the real walker on root under shell, with bin first on PATH.
func runWalk(t *testing.T, shell, bin, root string) string {
	t.Helper()
	cmd := exec.Command(shell, "-c", dirWalk(root))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: walker: %v", shell, err)
	}
	return string(out)
}

// The walker script itself, under every shell here, on a real tree. Linux
// only: it needs /proc/self/fd and /proc/self/cwd.
func TestDirWalkRealShell(t *testing.T) {
	if _, err := os.Readlink("/proc/self/fd/0"); err != nil {
		t.Skipf("no /proc/self/fd here: %v", err)
	}
	realReadlink, err := exec.LookPath("readlink")
	if err != nil {
		t.Skip("no readlink")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	const secret = "OUTSIDE-SECRET"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(outside, "s"), []byte(secret), 0o644))

	write := func(rel, data string) {
		t.Helper()
		p := filepath.Join(root, rel)
		must(os.MkdirAll(filepath.Dir(p), 0o755))
		must(os.WriteFile(p, []byte(data), 0o644))
	}
	files := map[string]string{
		"a.txt": "hello", "empty": "", "sub/nested/deep.txt": "deep",
		"trick": "LOUPE_END=\n", "sp ace": "1", "quo'te": "2", "dol$lar": "3",
		"st*r": "4", "pi|pe": "5", "-lead": "6", ".hidden": "7", "..dots": "8",
		"\xff\xfe": "9",
	}
	for rel, data := range files {
		write(rel, data)
	}
	must(os.Mkdir(filepath.Join(root, "emptydir"), 0o755))
	write(`back\slash`, "10")
	write("new\nline", secret)
	write("SWAPME-file", secret)
	write("SWAPME-dir/inner", secret)
	write("NLNAME-file", secret)
	write("NLNAME-dir/inner", secret)
	must(os.Symlink(filepath.Join(outside, "s"), filepath.Join(root, "filelink")))
	must(os.Symlink(outside, filepath.Join(root, "dirlink")))
	const lockedData = "LOCKED-BYTES"
	write("locked", lockedData)
	must(os.Chmod(filepath.Join(root, "locked"), 0))
	skipped := 9 // backslash, newline, two links, two swaps, two newline-suffixed names, locked
	asRoot := os.Geteuid() == 0
	if asRoot {
		files["locked"] = lockedData // root opens a mode-000 file
		skipped = 8
	}

	// readlink answers another path for SWAPME names, as if the entry was
	// swapped for a link between the walker's test and its open or cd. For
	// NLNAME names it answers the path with a newline after it, as if the
	// entry was swapped for a link to a sibling named "<name><newline>":
	// $(readlink) alone strips that newline and would pass the check.
	bin := t.TempDir()
	writeStub(t, bin, "readlink", `out=$('`+realReadlink+`' "$@") || exit 1
case $out in *SWAPME*) echo /elsewhere ;; *NLNAME*) printf '%s\n\n' "$out" ;; *) printf '%s\n' "$out" ;; esac`)

	for _, shell := range listShells() {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			out := runWalk(t, shell, bin, root)
			st, got, err := copyWalk(t, out)
			if err != nil {
				t.Fatalf("CopySafeTar: %v\nstream:\n%q", err, out)
			}
			for rel, data := range files {
				if g, ok := got["pkg/"+rel]; !ok || g.typ != tar.TypeReg || g.data != data {
					t.Errorf("%q = %+v, %v; want %q", rel, g, ok, data)
				}
			}
			for _, dir := range []string{"pkg/", "pkg/sub/", "pkg/sub/nested/", "pkg/emptydir/"} {
				if g, ok := got[dir]; !ok || g.typ != tar.TypeDir {
					t.Errorf("folder %q missing", dir)
				}
			}
			if st.Files != len(files) || len(st.Skipped) != skipped {
				t.Errorf("files %d, skipped %q; want %d and %d", st.Files, st.Skipped, len(files), skipped)
			}
			if strings.Contains(out, secret) {
				t.Errorf("the stream holds bytes it must not read:\n%q", out)
			}
			if !asRoot && strings.Contains(out, lockedData) {
				t.Errorf("the stream holds the mode-000 file's bytes:\n%q", out)
			}

			// Each swap is refused by its own check: the file by the
			// readlink of its open fd/0, the folder by the readlink of
			// /proc/self/cwd after the cd. Neither is listed or read.
			lines := map[string]bool{}
			for _, l := range strings.Split(out, "\n") {
				lines[l] = true
			}
			for _, want := range []string{"LOUPE_X=SWAPME-file", "LOUPE_X=SWAPME-dir", "LOUPE_X=NLNAME-file", "LOUPE_X=NLNAME-dir", "LOUPE_L=filelink", "LOUPE_L=dirlink"} {
				if !lines[want] {
					t.Errorf("no %q record in the stream:\n%q", want, out)
				}
			}
			if !asRoot && !lines["LOUPE_U=locked"] {
				t.Errorf("no LOUPE_U=locked record in the stream:\n%q", out)
			}
			if strings.Contains(out, "|SWAPME-") || strings.Contains(out, "SWAPME-dir/") || strings.Contains(out, "|NLNAME-") || strings.Contains(out, "NLNAME-dir/") {
				t.Errorf("a swapped entry was listed or entered:\n%q", out)
			}
		})
	}

	// The root reached through a link fails its own check: no output.
	link := filepath.Join(t.TempDir(), "root")
	must(os.Symlink(root, link))
	// So does a root whose kernel name has a newline after the expected one.
	// Through the real readlink the same root walks, so the empty output is
	// the newline's doing.
	nlParent, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	nlRoot := filepath.Join(nlParent, "NLNAME-root")
	must(os.Mkdir(nlRoot, 0o755))
	must(os.WriteFile(filepath.Join(nlRoot, "s"), []byte(secret), 0o644))
	noStubs := t.TempDir()
	for _, shell := range listShells() {
		if out := runWalk(t, shell, noStubs, nlRoot); !strings.Contains(out, "LOUPE_END=") {
			t.Errorf("%s: NLNAME-root through the real readlink printed %q", shell, out)
		}
		if out := runWalk(t, shell, bin, link); out != "" {
			t.Errorf("%s: root through a link printed %q", shell, out)
		}
		if out := runWalk(t, shell, bin, nlRoot); out != "" {
			t.Errorf("%s: root with a newline-suffixed kernel name printed %q", shell, out)
		}
	}
}
