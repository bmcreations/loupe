package android

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

const benchDir = "/storage/emulated/0/Android/media/com.example.benchmark"

func TestCheckDevicePath(t *testing.T) {
	d := NewDevice(ADB{Path: "/nonexistent"}, DeviceInfo{Serial: "s", State: "device"}, "", "")
	for _, tc := range []struct {
		name, app, path string
		ok              bool
	}{
		{"media folder", "", benchDir, true},
		{"media folder, trailing slash", "", benchDir + "/", true},
		{"file in it", "", benchDir + "/run_iter000.perfetto-trace", true},
		{"sdcard form", "", "/sdcard/Android/media/com.example.benchmark/additional_test_output", true},
		{"Android/data", "", "/storage/emulated/0/Android/data/com.example.benchmark", true},
		{"DCIM", "", "/storage/emulated/0/DCIM", true},
		{"another user", "", "/storage/emulated/10/Download", true},
		{"local tmp", "", "/data/local/tmp/out.json", true},
		{"root", "", "/", true},
		{"a space", "", benchDir + "/a b", true},
		{"package, relative", "com.example.debug", "files/a b.json", true},
		{"package alone", "com.example.debug", "", true},
		{"package, trailing slash", "com.example.debug", "files/", true},
		{"package, absolute", "com.example.debug", benchDir, false},
		{"package, dot dot", "com.example.debug", "../com.other/files", false},
		{"package, dot dot inside", "com.example.debug", "files/../../x", false},
		{"package, double slash", "com.example.debug", "files//x", false},
		{"package, quote", "com.example.debug", "files/a'b", false},
		{"package, dollar", "com.example.debug", "files/$(reboot)", false},
		{"package, newline", "com.example.debug", "files/a\nb", false},
		{"bad package", "com.x;reboot", "files", false},
		{"package with a quote", "com.x'y", "files", false},
		{"dot dot", "", benchDir + "/../com.whatsapp", false},
		{"dot dot at the end", "", benchDir + "/..", false},
		{"dot", "", benchDir + "/./x", false},
		{"relative", "", "Android/media/com.example.benchmark", false},
		{"empty", "", "", false},
		{"quote", "", benchDir + "/a'b", false},
		{"dollar", "", benchDir + "/$(reboot)", false},
		{"newline", "", benchDir + "/a\nb", false},
		{"double slash", "", benchDir + "//x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.CheckDevicePath(tc.app, tc.path)
			if tc.ok && err != nil {
				t.Fatalf("CheckDevicePath(%q, %q) = %v; want nil", tc.app, tc.path, err)
			}
			if !tc.ok && !errors.Is(err, target.ErrPathOutOfScope) {
				t.Fatalf("CheckDevicePath(%q, %q) = %v; want ErrPathOutOfScope", tc.app, tc.path, err)
			}
		})
	}
}

// pullADB is an adb that answers the probe (adb shell) with probe and the
// read (adb exec-out) with the bytes in stream.
func pullADB(t *testing.T, probe string, stream []byte) (*Device, string) {
	t.Helper()
	dir := t.TempDir()
	probeFile, streamFile := filepath.Join(dir, "probe"), filepath.Join(dir, "stream")
	if err := os.WriteFile(probeFile, []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(streamFile, stream, 0o644); err != nil {
		t.Fatal(err)
	}
	adb, argv := fakeADB(t, `case "$3" in
shell) cat '`+probeFile+`' ;;
exec-out) cat '`+streamFile+`' ;;
esac
`)
	return NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", ""), argv
}

func TestOpenDeviceFileReadsAFile(t *testing.T) {
	p := benchDir + "/data.json"
	d, argv := pullADB(t, "LOUPE_REAL="+p+"\nLOUPE_STAT=regular file|5\n", []byte("hello"))
	f, err := d.OpenDeviceFile(context.Background(), "", p)
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	b, err := io.ReadAll(f.Body)
	f.Body.Close()
	if err != nil || string(b) != "hello" {
		t.Fatalf("body = %q, %v; want hello", b, err)
	}
	if f.Dir || f.Size != 5 || f.Path != p {
		t.Errorf("file = %+v", f)
	}
	calls := readArgv(t, argv)
	if len(calls) != 2 || !strings.Contains(calls[1], "exec-out") || !strings.Contains(calls[1], "cat -- '"+p+"'") {
		t.Errorf("adb calls = %q; want the probe then exec-out cat of the resolved path", calls)
	}
}

// exec-out ends cleanly when cat fails, so a short read is the error.
func TestOpenDeviceFileFailsAShortRead(t *testing.T) {
	p := benchDir + "/data.json"
	d, _ := pullADB(t, "LOUPE_REAL="+p+"\nLOUPE_STAT=regular file|50\n", nil)
	f, err := d.OpenDeviceFile(context.Background(), "", p)
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	defer f.Body.Close()
	if _, err := io.ReadAll(f.Body); err == nil {
		t.Fatal("read 0 of 50 bytes with no error")
	}
}

func TestOpenDeviceFileTarsAFolder(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "./a.perfetto-trace", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	tw.Write([]byte("abc"))
	tw.Close()
	d, argv := pullADB(t, "LOUPE_REAL="+benchDir+"\nLOUPE_STAT=directory|3452\n", buf.Bytes())

	f, err := d.OpenDeviceFile(context.Background(), "", "/sdcard/Android/media/com.example.benchmark/")
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	defer f.Body.Close()
	if !f.Dir || f.Path != benchDir {
		t.Fatalf("file = %+v; want the resolved folder", f)
	}
	var out bytes.Buffer
	st, err := target.CopySafeTar(&out, f.Body, "com.example.benchmark")
	if err != nil {
		t.Fatalf("CopySafeTar: %v", err)
	}
	if st.Files != 1 || st.Bytes != 3 {
		t.Errorf("stats = %+v; want one 3-byte file", st)
	}
	calls := readArgv(t, argv)
	if len(calls) != 2 || !strings.Contains(calls[1], "cd -- '"+benchDir+"'") || !strings.Contains(calls[1], "tar -cf - .") {
		t.Errorf("adb calls = %q; want exec-out of tar in the resolved folder", calls)
	}
}

func TestOpenDeviceFileRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, probe, path string
		want              error
	}{
		{
			"symlink to a name the pattern refuses",
			"LOUPE_REAL=/storage/emulated/0/a$b\nLOUPE_STAT=regular file|10\n",
			benchDir + "/link", target.ErrPathOutOfScope,
		},
		{
			"resolved name with a newline",
			"LOUPE_REAL=" + benchDir + "/a\nLOUPE_REAL=" + benchDir + "/b\nLOUPE_STAT=regular file|1\n",
			benchDir + "/a", target.ErrPathOutOfScope,
		},
		{
			"not there", "LOUPE_REAL=" + benchDir + "/gone\n",
			benchDir + "/gone", fs.ErrNotExist,
		},
		{
			"a fifo", "LOUPE_REAL=" + benchDir + "/p\nLOUPE_STAT=fifo|0\n",
			benchDir + "/p", target.ErrPathOutOfScope,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, argv := pullADB(t, tc.probe, []byte("secret"))
			f, err := d.OpenDeviceFile(context.Background(), "", tc.path)
			if f != nil {
				f.Body.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("OpenDeviceFile = %v; want %v", err, tc.want)
			}
			if calls := readArgv(t, argv); len(calls) != 1 {
				t.Errorf("adb calls = %q; want the probe alone, nothing read", calls)
			}
		})
	}
}

// A symlink is followed wherever it leads, as adb pull follows it, and the
// resolved path is what is read.
func TestOpenDeviceFileFollowsASymlink(t *testing.T) {
	real := "/storage/emulated/0/Download/run.json"
	d, argv := pullADB(t, "LOUPE_REAL="+real+"\nLOUPE_STAT=regular file|2\n", []byte("ok"))
	f, err := d.OpenDeviceFile(context.Background(), "", benchDir+"/link")
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	if b, err := io.ReadAll(f.Body); err != nil || string(b) != "ok" {
		t.Fatalf("body = %q, %v", b, err)
	}
	f.Body.Close()
	if f.Path != real {
		t.Errorf("path = %q; want %q", f.Path, real)
	}
	if calls := readArgv(t, argv); len(calls) != 2 || !strings.Contains(calls[1], "cat -- '"+real+"'") {
		t.Errorf("adb calls = %q", calls)
	}
}

// App-private data is probed and read as the app, through run-as.
func TestOpenDeviceFileReadsAppDataAsTheApp(t *testing.T) {
	p := "/data/data/com.example.debug/databases/app.db"
	real := "/data/user/0/com.example.debug/databases/app.db"
	d, argv := pullADB(t, "LOUPE_ROOT=/data/user/0/com.example.debug\nLOUPE_REAL="+real+"\nLOUPE_STAT=regular file|4\n", []byte("SQLi"))
	f, err := d.OpenDeviceFile(context.Background(), "", p)
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	if b, err := io.ReadAll(f.Body); err != nil || string(b) != "SQLi" {
		t.Fatalf("body = %q, %v", b, err)
	}
	f.Body.Close()
	calls := readArgv(t, argv)
	if len(calls) != 3 {
		t.Fatalf("adb calls = %q; want the run-as check, the probe and the read", calls)
	}
	for _, c := range calls {
		if !strings.Contains(c, "run-as 'com.example.debug' sh -c") {
			t.Errorf("adb call not run as the app: %q", c)
		}
	}
	if !strings.Contains(calls[2], "exec-out") || !strings.Contains(calls[2], "readlink /proc/self/fd/0 <&3") || !strings.Contains(calls[2], "cat <&3") {
		t.Errorf("read = %q", calls[2])
	}
}

// For another user, run-as's refusal in the probe's output is a 403.
func TestOpenDeviceFileRefusesAnotherUsersReleaseBuild(t *testing.T) {
	d, argv := pullADB(t, "run-as: package not debuggable: com.example.release\n", nil)
	_, err := d.OpenDeviceFile(context.Background(), "", "/data/user/10/com.example.release/databases")
	if !errors.Is(err, target.ErrPathOutOfScope) || !errors.Is(err, ErrNotDebuggable) {
		t.Fatalf("OpenDeviceFile = %v; want out of scope, not debuggable", err)
	}
	if calls := readArgv(t, argv); len(calls) != 1 || !strings.Contains(calls[0], "run-as --user '10' 'com.example.release'") {
		t.Errorf("adb calls = %q; want only the probe, as user 10", calls)
	}
}

// A user other than 0 is passed to run-as with --user.
func TestAsAppPassesTheUser(t *testing.T) {
	pkg, user, root := runAsFor("/data/user/10/com.example.debug/files")
	got := asApp(pkg, user, "true")
	if got != "run-as --user '10' 'com.example.debug' sh -c 'true'" {
		t.Errorf("asApp = %q", got)
	}
	if root != "/data/user/10/com.example.debug" {
		t.Errorf("root = %q", root)
	}
	if pkg, _, _ := runAsFor("/data/local/tmp/x"); pkg != "" {
		t.Errorf("runAsFor(/data/local/tmp) = %q; want none", pkg)
	}
}

// run-as refuses a build that isn't debuggable; nothing is read.
func TestOpenDeviceFileRefusesAppDataOfAReleaseBuild(t *testing.T) {
	adb, argv := fakeADB(t, `case "$*" in
*run-as*) echo "run-as: package not debuggable: com.example.release"; exit 1 ;;
esac
`)
	d := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", "")
	_, err := d.OpenDeviceFile(context.Background(), "", "/data/data/com.example.release/databases")
	if !errors.Is(err, target.ErrPathOutOfScope) || !errors.Is(err, ErrNotDebuggable) {
		t.Fatalf("OpenDeviceFile = %v; want out of scope, not debuggable", err)
	}
	for _, c := range readArgv(t, argv) {
		if strings.Contains(c, "exec-out") {
			t.Errorf("read ran: %q", c)
		}
	}
}

func TestPullProbeQuotesThePath(t *testing.T) {
	got := pullProbe(benchDir+"/a b", "")
	if !strings.Contains(got, "readlink -f -- '"+benchDir+"/a b'") {
		t.Errorf("probe = %q", got)
	}
}
