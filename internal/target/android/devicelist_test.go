package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

const debugRoot = "/data/user/0/com.example.debug"

// listADB is an adb that answers the probe with probe, each listing (the
// command holding LOUPE_END) with the next of listings, the last one
// repeated, and anything else (run-as's check, pm path) with nothing.
func listADB(t *testing.T, probe string, listings ...string) (*Device, string) {
	t.Helper()
	fixedMarkers(t)
	dir := t.TempDir()
	probeFile := filepath.Join(dir, "probe")
	if err := os.WriteFile(probeFile, []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	for i, l := range listings {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("list%d", i)), []byte(l), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	last := len(listings) - 1
	adb, argv := fakeADB(t, `case "$*" in
*LOUPE_END*)
	n=$(cat '`+dir+`/count' 2>/dev/null || echo 0)
	echo $((n+1)) > '`+dir+`/count'
	[ "$n" -gt `+fmt.Sprint(last)+` ] && n=`+fmt.Sprint(last)+`
	cat "`+dir+`/list$n" ;;
*LOUPE_REAL*) cat '`+probeFile+`' ;;
esac
`)
	return NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", ""), argv
}

// fixedMarkers makes every listing use the plain LOUPE_ENT= and LOUPE_END=
// markers for the rest of the test.
func fixedMarkers(t *testing.T) {
	old := listNonce
	listNonce = func() string { return "" }
	t.Cleanup(func() { listNonce = old })
}

func callsWith(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func dirProbe(real string) string {
	return "LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + real + "\nLOUPE_STAT=directory|4096\n"
}

func TestListDeviceDirListsAnAppFolder(t *testing.T) {
	d, argv := listADB(t, dirProbe(debugRoot+"/files"),
		"LOUPE_ENT=regular file|12|1765000000|notes.txt\n"+
			"LOUPE_ENT=regular empty file|0|1765000001|empty\n"+
			"LOUPE_ENT=directory|4096|1765000002|sub dir\n"+
			"LOUPE_ENT=symbolic link|20|1765000003|out\n"+
			"LOUPE_ENT=fifo|0|1765000004|.pipe\n"+
			"LOUPE_END=5\n")
	l, err := d.ListDeviceDir(context.Background(), "com.example.debug", "files")
	if err != nil {
		t.Fatalf("ListDeviceDir: %v", err)
	}
	if l.Path != debugRoot+"/files" || l.Skipped != 0 {
		t.Errorf("listing = %+v", l)
	}
	want := []target.DeviceEntry{
		{Name: "notes.txt", Type: "file", Size: 12, Modified: 1765000000},
		{Name: "empty", Type: "file", Size: 0, Modified: 1765000001},
		{Name: "sub dir", Type: "dir", Size: 4096, Modified: 1765000002},
		{Name: "out", Type: "symlink", Size: 20, Modified: 1765000003},
		{Name: ".pipe", Type: "other", Size: 0, Modified: 1765000004},
	}
	if fmt.Sprint(l.Entries) != fmt.Sprint(want) {
		t.Errorf("entries = %+v\nwant %+v", l.Entries, want)
	}
	calls := readArgv(t, argv)
	for _, c := range calls {
		if strings.Contains(c, "LOUPE_") && !strings.Contains(c, "run-as 'com.example.debug' sh -c") {
			t.Errorf("adb call not run as the app: %q", c)
		}
	}
	if n := callsWith(calls, "LOUPE_END"); n != 1 {
		t.Errorf("listing ran %d times; want 1", n)
	}
	// The relative path names /data/data/<pkg>/files on the device.
	if !strings.Contains(calls[1], "readlink -f -- '\\''/data/data/com.example.debug/files'\\''") {
		t.Errorf("probe = %q", calls[1])
	}
}

func TestListDeviceDirEmptyFolder(t *testing.T) {
	d, _ := listADB(t, dirProbe(debugRoot+"/cache"), "LOUPE_END=0\n")
	l, err := d.ListDeviceDir(context.Background(), "com.example.debug", "cache")
	if err != nil {
		t.Fatalf("ListDeviceDir: %v", err)
	}
	if l.Entries == nil || len(l.Entries) != 0 {
		t.Errorf("entries = %#v; want empty, not nil", l.Entries)
	}
}

// A listing that does not add up runs once more, and is refused if it
// still does not, so a stat that never ran is never an empty folder.
func TestListDeviceDirRetriesAnIncompleteListing(t *testing.T) {
	short := "LOUPE_ENT=regular file|1|1|a\nLOUPE_ENT=regular file|1|1|b\nLOUPE_END=3\n"
	full := short[:len(short)-len("LOUPE_END=3\n")] + "LOUPE_ENT=regular file|1|1|c\nLOUPE_END=3\n"
	for _, tc := range []struct {
		name     string
		listings []string
		ok       bool
	}{
		{"second try adds up", []string{short, full}, true},
		{"short twice", []string{short}, false},
		{"no stat lines twice", []string{"LOUPE_END=3\n"}, false},
		{"no count twice", []string{"LOUPE_ENT=regular file|1|1|a\n"}, false},
		{"two counts twice", []string{"LOUPE_END=0\nLOUPE_END=0\n"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, argv := listADB(t, dirProbe(debugRoot+"/files"), tc.listings...)
			l, err := d.ListDeviceDir(context.Background(), "com.example.debug", "files")
			if tc.ok {
				if err != nil || len(l.Entries) != 3 {
					t.Fatalf("ListDeviceDir = %+v, %v; want 3 entries", l, err)
				}
			} else if !errors.Is(err, errListingIncomplete) {
				t.Fatalf("ListDeviceDir = %+v, %v; want incomplete", l, err)
			}
			if n := callsWith(readArgv(t, argv), "LOUPE_END"); n != 2 {
				t.Errorf("listing ran %d times; want 2", n)
			}
		})
	}
}

func TestParseListing(t *testing.T) {
	t.Run("a name with a newline is skipped", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a\nb\nLOUPE_ENT=regular file|1|1|c\nLOUPE_END=2\n", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Entries) != 1 || l.Entries[0].Name != "c" || l.Skipped != 1 {
			t.Errorf("listing = %+v", l)
		}
	})
	t.Run("a name the pattern refuses is skipped", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a$b\nLOUPE_ENT=regular file|1|1|x'y\nLOUPE_ENT=directory|1|1|ok\nLOUPE_END=3\n", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Entries) != 1 || l.Skipped != 2 {
			t.Errorf("listing = %+v", l)
		}
	})
	t.Run("a name with a bar parses", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a|b\nLOUPE_END=1\n", "")
		if err != nil {
			t.Fatal(err)
		}
		// "|" fails the pattern, so it is counted, not listed.
		if len(l.Entries) != 0 || l.Skipped != 1 {
			t.Errorf("listing = %+v", l)
		}
	})
	t.Run("carriage returns", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a\r\nLOUPE_END=1\r\n", "")
		if err != nil || len(l.Entries) != 1 || l.Entries[0].Name != "a" {
			t.Errorf("listing = %+v, %v", l, err)
		}
	})
	for _, bad := range []string{
		"LOUPE_ENT=regular file|x|1|a\nLOUPE_END=1\n",
		"LOUPE_ENT=regular file|1|x|a\nLOUPE_END=1\n",
		"LOUPE_ENT=regular file|1|1\nLOUPE_END=1\n",
	} {
		if _, err := parseListing(bad, ""); err == nil || errors.Is(err, errListingIncomplete) {
			t.Errorf("parseListing(%q) = %v; want a parse error", bad, err)
		}
	}
	t.Run("marker lines without the run's nonce", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT_ab=regular file|1|1|bad\nLOUPE_END=1\nLOUPE_ENT_ab=regular file|1|1|x\nLOUPE_ENT=regular file|1|1|evil\nLOUPE_END_ab=2\n", "_ab")
		if err != nil || len(l.Entries) != 0 || l.Skipped != 2 {
			t.Errorf("parseListing = %+v, %v; want both names skipped", l, err)
		}
	})
	if _, err := parseListing("LOUPE_END=x\n", ""); !errors.Is(err, errListingIncomplete) {
		t.Errorf("count not a number = %v", err)
	}
}

func TestListDeviceDirRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, probe string
		want        error
	}{
		{"a file", "LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + debugRoot + "/files/a\nLOUPE_STAT=regular file|3\n", target.ErrNotAFolder},
		{"not there", "LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + debugRoot + "/files/gone\n", fs.ErrNotExist},
		{"a link out", "LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=/sdcard/Download\nLOUPE_STAT=directory|4096\n", target.ErrPathOutOfScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, argv := listADB(t, tc.probe, "LOUPE_END=0\n")
			_, err := d.ListDeviceDir(context.Background(), "com.example.debug", "files/x")
			if !errors.Is(err, tc.want) {
				t.Fatalf("ListDeviceDir = %v; want %v", err, tc.want)
			}
			if n := callsWith(readArgv(t, argv), "LOUPE_END"); n != 0 {
				t.Errorf("listing ran %d times; want none", n)
			}
		})
	}
}

func TestListDeviceDirReleaseBuildAndMissingApp(t *testing.T) {
	t.Run("not debuggable", func(t *testing.T) {
		adb, _ := fakeADB(t, `case "$*" in
*run-as*) echo "run-as: package not debuggable: com.example.release"; exit 1 ;;
esac
`)
		d := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", "")
		_, err := d.ListDeviceDir(context.Background(), "com.example.release", "")
		if !errors.Is(err, target.ErrPathOutOfScope) || !errors.Is(err, ErrNotDebuggable) {
			t.Fatalf("ListDeviceDir = %v; want out of scope, not debuggable", err)
		}
	})
	t.Run("not installed", func(t *testing.T) {
		adb, _ := fakeADB(t, `case "$*" in
*run-as*) echo "run-as: unknown package: com.example.gone"; exit 1 ;;
esac
`)
		d := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "s", State: "device"}, "", "")
		_, err := d.ListDeviceDir(context.Background(), "com.example.gone", "")
		if !errors.Is(err, target.ErrAppNotInstalled) {
			t.Fatalf("ListDeviceDir = %v; want not installed", err)
		}
	})
}

// A run-as read must resolve inside the app's data folder.
func TestOpenDeviceFileKeepsRunAsInTheAppFolder(t *testing.T) {
	for _, tc := range []struct {
		name, app, path, probe string
		want                   error // nil: the read runs
	}{
		{
			"link out to shared storage", "com.example.debug", "files/out",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=/storage/emulated/0/Download/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			// The app cannot stat where the link points, so no STAT line;
			// it is still a link out, not a missing file.
			"link out the app cannot stat", "com.example.debug", "files/out",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=/data/data/com.android.settings/x\n",
			target.ErrPathOutOfScope,
		},
		{
			"link to a sibling app with the same prefix", "com.example.debug", "files/out",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + debugRoot + "ger/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"no root line", "com.example.debug", "files/a",
			"LOUPE_REAL=" + debugRoot + "/files/a\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"two root lines", "com.example.debug", "files/a",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_ROOT=/\nLOUPE_REAL=" + debugRoot + "/files/a\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"root of /", "com.example.debug", "files/a",
			"LOUPE_ROOT=/\nLOUPE_REAL=/files/a\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"absolute /data/data path, link out", "", "/data/data/com.example.debug/files/out",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=/sdcard/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"inside, through /data/data", "", "/data/data/com.example.debug/files/a",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + debugRoot + "/files/a\nLOUPE_STAT=regular file|3\n",
			nil,
		},
		{
			"the root itself", "com.example.debug", "",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_REAL=" + debugRoot + "\nLOUPE_STAT=directory|4096\n",
			nil,
		},
		{
			// API 37: /data/user/0 is a bind mount, so a link the app made
			// from getFilesDir() keeps that name while the root keeps
			// /data/data.
			"link made from getFilesDir, root under /data/data", "com.example.debug", "files/cur",
			"LOUPE_ROOT=/data/data/com.example.debug\nLOUPE_REAL=/data/user/0/com.example.debug/files/logs\nLOUPE_STAT=directory|4096\n",
			nil,
		},
		{
			"asked under /data/user/0, resolved under /data/data", "", "/data/user/0/com.example.debug/files/cur",
			"LOUPE_ROOT=/data/user/0/com.example.debug\nLOUPE_REAL=/data/data/com.example.debug/files/logs\nLOUPE_STAT=directory|4096\n",
			nil,
		},
		{
			"the other name of a sibling app with the same prefix", "com.example.debug", "files/out",
			"LOUPE_ROOT=/data/data/com.example.debug\nLOUPE_REAL=/data/user/0/com.example.debugger/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"the same app as another user", "com.example.debug", "files/out",
			"LOUPE_ROOT=/data/data/com.example.debug\nLOUPE_REAL=/data/user/10/com.example.debug/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			"the app's device-encrypted folder", "com.example.debug", "files/out",
			"LOUPE_ROOT=/data/data/com.example.debug\nLOUPE_REAL=/data/user_de/0/com.example.debug/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
		{
			// readlink -f could not follow the link (a folder on the way
			// the app cannot search), so it is not shown to stay inside.
			"link the app cannot follow", "com.example.debug", "files/out",
			"LOUPE_ROOT=" + debugRoot + "\nLOUPE_LINK=\n",
			target.ErrPathOutOfScope,
		},
		{
			// The alias is user 0's only: a user_de request does not gain
			// /data/data.
			"user_de request resolving under /data/data", "", "/data/user_de/0/com.example.debug/files/out",
			"LOUPE_ROOT=/data/user_de/0/com.example.debug\nLOUPE_REAL=/data/data/com.example.debug/x\nLOUPE_STAT=regular file|3\n",
			target.ErrPathOutOfScope,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, argv := pullADB(t, tc.probe, []byte("abc"))
			f, err := d.OpenDeviceFile(context.Background(), tc.app, tc.path)
			if f != nil {
				io.Copy(io.Discard, f.Body) // the fake logs its argv before it answers
				f.Body.Close()
			}
			calls := readArgv(t, argv)
			reads := callsWith(calls, "exec-out")
			if tc.want == nil {
				if err != nil || reads != 1 {
					t.Fatalf("OpenDeviceFile = %v, %d reads; want the read", err, reads)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("OpenDeviceFile = %v; want %v", err, tc.want)
			}
			if reads != 0 {
				t.Errorf("adb calls = %q; want nothing read", calls)
			}
		})
	}
}

func TestProbesQuoteThePath(t *testing.T) {
	got := pullProbe(debugRoot+"/files/a b", debugRoot)
	if !strings.Contains(got, "readlink -f -- '"+debugRoot+"' ") || !strings.Contains(got, "readlink -f -- '"+debugRoot+"/files/a b'") {
		t.Errorf("pullProbe = %q", got)
	}
	got = listProbe(debugRoot+"/files/a b", "")
	if !strings.HasPrefix(got, "cd -- '"+debugRoot+"/files/a b' ") || !strings.Contains(got, "= '"+debugRoot+"/files/a b' ]") {
		t.Errorf("listProbe = %q", got)
	}
}

// statStub stands in for toybox stat -c: it prints the format for each
// name after "--" that exists (lstat, so a dangling link counts), and
// nothing for one that does not. Like toybox, it prints a name as it is,
// newlines included. It knows only listProbe's format.
const statStub = `fmt=$2; shift 3
for f in "$@"; do
	if [ -L "$f" ]; then k="symbolic link"
	elif [ -d "$f" ]; then k=directory
	elif [ -f "$f" ]; then k="regular file"
	else continue; fi
	printf '%s%s|1|2|%s\n' "${fmt%%%F*}" "$k" "$f"
done`

// listProbe and pullProbe run through a real sh, with stat stubbed.
func TestListProbeRealShell(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "stat", statStub)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b c", ".hidden", "..dots"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.Symlink("/nonexistent/target", filepath.Join(dir, "dangling"))

	out, err := execRealScript(bin, listProbe(dir, ""))
	if err != nil {
		t.Fatalf("listProbe: %v: %s", err, out)
	}
	l, err := parseListing(out, "")
	if err != nil {
		t.Fatalf("parseListing: %v\n%s", err, out)
	}
	names := map[string]string{}
	for _, e := range l.Entries {
		names[e.Name] = e.Type
	}
	want := map[string]string{"a": "file", "b c": "file", ".hidden": "file", "..dots": "file", "sub": "dir", "dangling": "symlink"}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("entries = %v\nwant %v\n%s", names, want, out)
	}

	t.Run("empty folder", func(t *testing.T) {
		empty := filepath.Join(dir, "sub")
		out, err := execRealScript(bin, listProbe(empty, ""))
		if err != nil {
			t.Fatalf("listProbe: %v: %s", err, out)
		}
		l, err := parseListing(out, "")
		if err != nil || len(l.Entries) != 0 {
			t.Fatalf("parseListing = %+v, %v\n%s", l, err, out)
		}
	})
	t.Run("names shaped like markers", func(t *testing.T) {
		odd := t.TempDir()
		names := []string{"ok", "bad\nLOUPE_END=1", "x\nLOUPE_ENT=regular file|1|1|evil"}
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(odd, name), nil, 0o644); err != nil {
				t.Skipf("this filesystem refuses a newline in a name: %v", err)
			}
		}
		odd, _ = filepath.EvalSymlinks(odd)
		nonce := listNonce()
		out, err := execRealScript(bin, listProbe(odd, nonce))
		if err != nil {
			t.Fatalf("listProbe: %v: %s", err, out)
		}
		l, err := parseListing(out, nonce)
		if err != nil || len(l.Entries) != 1 || l.Entries[0].Name != "ok" || l.Skipped != 2 {
			t.Fatalf("parseListing = %+v, %v; want ok listed and 2 skipped\n%s", l, err, out)
		}
	})
	t.Run("stat that cannot run", func(t *testing.T) {
		broken := t.TempDir()
		writeStub(t, broken, "stat", "exit 126")
		out, _ := execRealScript(broken, listProbe(dir, ""))
		if _, err := parseListing(out, ""); !errors.Is(err, errListingIncomplete) {
			t.Fatalf("parseListing = %v; want incomplete\n%s", err, out)
		}
	})
	t.Run("a folder reached through a symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		os.Symlink(dir, link)
		out, _ := execRealScript(bin, listProbe(link, ""))
		if strings.Contains(out, "LOUPE_END") {
			t.Fatalf("listed through a symlink:\n%s", out)
		}
	})
}

// fileRead as the app reads a file opened by its resolved name, and
// nothing when the name it opened leads elsewhere, as a symlink swapped in
// before the open would. It needs /proc/self/fd, so it runs on Linux.
func TestFileReadRealShell(t *testing.T) {
	if _, err := os.Readlink("/proc/self/fd/0"); err != nil {
		t.Skipf("no /proc/self/fd here: %v", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(dir, "a")
	os.WriteFile(a, []byte("inside"), 0o644)
	other := filepath.Join(t.TempDir(), "other")
	os.WriteFile(other, []byte("outside"), 0o644)
	os.Symlink(other, filepath.Join(dir, "swapped"))
	for _, asApp := range []bool{true, false} {
		if out, _ := execRealScript(t.TempDir(), fileRead(a, asApp)); out != "inside" {
			t.Errorf("asApp %v: read = %q, want inside", asApp, out)
		}
		if out, _ := execRealScript(t.TempDir(), fileRead(filepath.Join(dir, "swapped"), asApp)); out != "" {
			t.Errorf("asApp %v: read through a link = %q, want nothing", asApp, out)
		}
	}
}

func TestPullProbeRealShell(t *testing.T) {
	bin := t.TempDir()
	// readlink -f is in macOS 12.3+ and every toybox; stat is stubbed.
	writeStub(t, bin, "stat", `fmt=$2; f=$4
[ -e "$f" ] || exit 1
k="regular file"; [ -d "$f" ] && k=directory
printf '%s\n' "$fmt" | sed "s/%F/$k/; s/%s/7/"`)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(root, "files"), 0o755)
	os.WriteFile(filepath.Join(root, "files", "a"), []byte("1234567"), 0o644)
	outside := t.TempDir()
	os.Symlink(outside, filepath.Join(root, "files", "out"))

	run := func(p string) probeResult {
		t.Helper()
		out, _ := execRealScript(bin, pullProbe(p, root))
		r, err := parseProbe(out)
		if err != nil {
			t.Fatalf("parseProbe: %v\n%s", err, out)
		}
		return r
	}
	if r := run(root + "/files/a"); r.root != root || r.real != root+"/files/a" || r.kind != "regular file" || !insideRoot(r.real, r.root) {
		t.Errorf("file = %+v", r)
	}
	if r := run(root + "/files/gone"); r.root != root || r.kind != "" {
		t.Errorf("missing = %+v; want the root and no kind", r)
	}
	if r := run(root + "/files/out"); r.root != root || insideRoot(r.real, r.root) {
		t.Errorf("link out = %+v; want outside the root", r)
	}

	// Under run-as readlink -f fails on a link through a folder the app
	// cannot search (files/out -> /sdcard/Download/x on API 37). The stub
	// fails as it does there, except for the root.
	tb := t.TempDir()
	writeStub(t, tb, "stat", "exit 1")
	writeStub(t, tb, "readlink", `[ "$3" = '`+root+`' ] && printf '%s\n' "$3" && exit 0
exit 1`)
	for _, tc := range []struct {
		path       string
		unresolved bool
	}{
		{root + "/files/out", true},     // a symlink
		{root + "/files/a", false},      // a file
		{root + "/files/gone/x", false}, // not there
	} {
		out, _ := execRealScript(tb, pullProbe(tc.path, root))
		r, err := parseProbe(out)
		if err != nil || r.root != root || r.real != "" || r.unresolved != tc.unresolved {
			t.Errorf("%s with readlink -f failing = %+v, %v; want unresolved %v\n%s", tc.path, r, err, tc.unresolved, out)
		}
	}
}
