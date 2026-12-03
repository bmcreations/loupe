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
		{"package matches", "com.example.benchmark", benchDir, true},
		{"package differs", "com.example.other", benchDir, false},
		{"dot dot", "", benchDir + "/../com.whatsapp", false},
		{"dot dot at the end", "", benchDir + "/..", false},
		{"dot", "", benchDir + "/./x", false},
		{"app data", "", "/data/data/com.example.benchmark/files", false},
		{"Android/data", "", "/storage/emulated/0/Android/data/com.example.benchmark", false},
		{"DCIM", "", "/storage/emulated/0/DCIM", false},
		{"media root", "", "/storage/emulated/0/Android/media", false},
		{"media root slash", "", "/storage/emulated/0/Android/media/", false},
		{"relative", "", "Android/media/com.example.benchmark", false},
		{"another user", "", "/storage/emulated/10/Android/media/com.example.benchmark", false},
		{"not a package", "", "/storage/emulated/0/Android/media/benchmark", false},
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

const instrumented = "instrumentation:com.example.benchmark/androidx.test.runner.AndroidJUnitRunner (target=com.example.benchmark)\n"

func TestOpenDeviceFileReadsAFile(t *testing.T) {
	p := benchDir + "/data.json"
	d, argv := pullADB(t, instrumented+"LOUPE_REAL="+p+"\nLOUPE_STAT=regular file|5\n", []byte("hello"))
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
	d, _ := pullADB(t, instrumented+"LOUPE_REAL="+p+"\nLOUPE_STAT=regular file|50\n", nil)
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
	d, argv := pullADB(t, instrumented+"LOUPE_REAL="+benchDir+"\nLOUPE_STAT=directory|3452\n", buf.Bytes())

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
			"symlink out of the media folder", instrumented +
				"LOUPE_REAL=/storage/emulated/0/DCIM/Camera/IMG_0001.jpg\nLOUPE_STAT=regular file|10\n",
			benchDir + "/photo.jpg", target.ErrPathOutOfScope,
		},
		{
			"symlink into another app's media", instrumented +
				"LOUPE_REAL=/storage/emulated/0/Android/media/com.whatsapp/WhatsApp\nLOUPE_STAT=directory|10\n",
			benchDir + "/wa", target.ErrPathOutOfScope,
		},
		{
			"symlink to app-private data", instrumented +
				"LOUPE_REAL=/data/data/com.example.benchmark/files\nLOUPE_STAT=directory|10\n",
			benchDir + "/private", target.ErrPathOutOfScope,
		},
		{
			"package not instrumented or debuggable",
			"instrumentation:com.other.test/androidx.test.runner.AndroidJUnitRunner (target=com.other)\n" +
				"    pkgFlags=[ HAS_CODE ALLOW_CLEAR_USER_DATA ALLOW_BACKUP ]\n" +
				"LOUPE_REAL=" + benchDir + "\nLOUPE_STAT=directory|10\n",
			benchDir, target.ErrPathOutOfScope,
		},
		{
			"resolved name with a newline",
			instrumented + "LOUPE_REAL=" + benchDir + "/a\nLOUPE_REAL=" + benchDir + "/b\nLOUPE_STAT=regular file|1\n",
			benchDir + "/a", target.ErrPathOutOfScope,
		},
		{
			"not there", instrumented + "LOUPE_REAL=" + benchDir + "/gone\n",
			benchDir + "/gone", fs.ErrNotExist,
		},
		{
			"a fifo", instrumented + "LOUPE_REAL=" + benchDir + "/p\nLOUPE_STAT=fifo|0\n",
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

// A debuggable build with no instrumentation is test output too.
func TestOpenDeviceFileAllowsADebuggableBuild(t *testing.T) {
	p := benchDir + "/x"
	d, _ := pullADB(t, "    pkgFlags=[ DEBUGGABLE HAS_CODE ALLOW_CLEAR_USER_DATA ALLOW_BACKUP ]\n"+
		"LOUPE_REAL="+p+"\nLOUPE_STAT=regular file|2\n", []byte("ok"))
	f, err := d.OpenDeviceFile(context.Background(), "", p)
	if err != nil {
		t.Fatalf("OpenDeviceFile: %v", err)
	}
	f.Body.Close()
}

func TestPullProbeQuotesThePath(t *testing.T) {
	got := pullProbe(benchDir+"/a b", "com.example.benchmark")
	if !strings.Contains(got, "readlink -f -- '"+benchDir+"/a b'") || !strings.Contains(got, "dumpsys package 'com.example.benchmark'") {
		t.Errorf("probe = %q", got)
	}
}
