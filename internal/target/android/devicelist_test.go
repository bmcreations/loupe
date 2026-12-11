package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
			"LOUPE_END=5|0\n")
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
	d, _ := listADB(t, dirProbe(debugRoot+"/cache"), "LOUPE_END=0|0\n")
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
	short := "LOUPE_ENT=regular file|1|1|a\nLOUPE_ENT=regular file|1|1|b\nLOUPE_END=3|0\n"
	full := short[:len(short)-len("LOUPE_END=3|0\n")] + "LOUPE_ENT=regular file|1|1|c\nLOUPE_END=3|0\n"
	for _, tc := range []struct {
		name     string
		listings []string
		ok       bool
	}{
		{"second try adds up", []string{short, full}, true},
		{"short twice", []string{short}, false},
		{"no stat lines twice", []string{"LOUPE_END=3|0\n"}, false},
		{"no count twice", []string{"LOUPE_ENT=regular file|1|1|a\n"}, false},
		{"two counts twice", []string{"LOUPE_END=0|0\nLOUPE_END=0|0\n"}, false},
		{"a stray line twice", []string{"LOUPE_ENT=regular file|1|1|a\nb\nLOUPE_END=1|0\n"}, false},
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
	t.Run("names the shell kept from stat count as skipped", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|c\nLOUPE_END=1|2\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Entries) != 1 || l.Entries[0].Name != "c" || l.Skipped != 2 {
			t.Errorf("listing = %+v", l)
		}
	})
	t.Run("a name the pattern refuses is skipped", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a$b\nLOUPE_ENT=regular file|1|1|x'y\nLOUPE_ENT=directory|1|1|ok\nLOUPE_END=3|0\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Entries) != 1 || l.Skipped != 2 {
			t.Errorf("listing = %+v", l)
		}
	})
	t.Run("a name with a bar parses", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a|b\nLOUPE_END=1|0\n")
		if err != nil {
			t.Fatal(err)
		}
		// "|" fails the pattern, so it is counted, not listed.
		if len(l.Entries) != 0 || l.Skipped != 1 {
			t.Errorf("listing = %+v", l)
		}
	})
	// exec-out is raw, so a carriage return is part of the name, which the
	// pattern refuses; it is not trimmed into a name that is not there.
	t.Run("a carriage return is part of the name", func(t *testing.T) {
		l, err := parseListing("LOUPE_ENT=regular file|1|1|a\r\nLOUPE_END=1|0\n")
		if err != nil || len(l.Entries) != 0 || l.Skipped != 1 {
			t.Errorf("listing = %+v, %v", l, err)
		}
	})
	for _, bad := range []string{
		"LOUPE_ENT=regular file|x|1|a\nLOUPE_END=1|0\n",
		"LOUPE_ENT=regular file|1|x|a\nLOUPE_END=1|0\n",
		"LOUPE_ENT=regular file|1|1\nLOUPE_END=1|0\n",
	} {
		if _, err := parseListing(bad); err == nil || errors.Is(err, errListingIncomplete) {
			t.Errorf("parseListing(%q) = %v; want a parse error", bad, err)
		}
	}
	// Every line is stat's or the shell's own, so anything else fails the
	// listing rather than being read as part of a name.
	for _, bad := range []string{
		"LOUPE_ENT=regular file|1|1|a\nb\nLOUPE_END=1|0\n",
		"LOUPE_ENT=regular file|1|1|a\n\nLOUPE_END=1|0\n",
		"LOUPE_END=x|0\n",
		"LOUPE_END=0\n",
		"LOUPE_END=0|\n",
		"LOUPE_END=-1|0\n",
		"LOUPE_END=0|0\nLOUPE_END=0|0\n",
		"",
	} {
		if _, err := parseListing(bad); !errors.Is(err, errListingIncomplete) {
			t.Errorf("parseListing(%q) = %v; want incomplete", bad, err)
		}
	}
}

// The listing script is the same for every run: nothing in the adb
// command, and so in any process's arguments on the device, is a secret a
// name would need to know to forge a line.
func TestListDeviceDirCommandHoldsNoSecret(t *testing.T) {
	d, argv := listADB(t, dirProbe(debugRoot+"/files"), "LOUPE_END=0|0\n")
	for i := 0; i < 2; i++ {
		if _, err := d.ListDeviceDir(context.Background(), "com.example.debug", "files"); err != nil {
			t.Fatalf("ListDeviceDir: %v", err)
		}
	}
	var lists []string
	for _, c := range readArgv(t, argv) {
		if strings.Contains(c, "LOUPE_END") {
			lists = append(lists, c)
		}
	}
	if len(lists) != 2 || lists[0] != lists[1] {
		t.Fatalf("listing commands = %q; want two identical", lists)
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
			d, argv := listADB(t, tc.probe, "LOUPE_END=0|0\n")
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
	got = listProbe(debugRoot + "/files/a b")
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

// argvLogStub is statStub that first writes each argument it was given to
// log, one per line, and "NEWLINE" for any argument holding a newline.
func argvLogStub(log string) string {
	return "nl=$(echo; echo .); nl=${nl%.}; for a; do case $a in *\"$nl\"*) echo NEWLINE;; *) printf '%s\\n' \"$a\";; esac; done >> " +
		shellQuote(log) + "\n" + statStub
}

// listShells is the shells a listing is tried under: sh, and any of the
// others found here.
func listShells() []string {
	shells := []string{"sh"}
	for _, sh := range []string{"/bin/dash", "/bin/bash", "/bin/mksh", "/system/bin/sh"} {
		if _, err := os.Stat(sh); err == nil {
			shells = append(shells, sh)
		}
	}
	return shells
}

// runListProbe runs listProbe(dir) under shell with bin first on PATH.
func runListProbe(t *testing.T, shell, bin, dir string) string {
	t.Helper()
	cmd := exec.Command(shell, "-c", listProbe(dir))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("listProbe under %s: %v: %s", shell, err, out)
	}
	return string(out)
}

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

	out, err := execRealScript(bin, listProbe(dir))
	if err != nil {
		t.Fatalf("listProbe: %v: %s", err, out)
	}
	l, err := parseListing(out)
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
		out, err := execRealScript(bin, listProbe(empty))
		if err != nil {
			t.Fatalf("listProbe: %v: %s", err, out)
		}
		l, err := parseListing(out)
		if err != nil || len(l.Entries) != 0 || l.Skipped != 0 {
			t.Fatalf("parseListing = %+v, %v\n%s", l, err, out)
		}
	})
	// A name cannot add a line: names holding a newline never reach stat,
	// and every other name sits after stat's own prefix on its own line.
	t.Run("names shaped like markers or shell syntax", func(t *testing.T) {
		odd, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		listed := []string{"ok", "-n", "-rf", "sp ace", ".hidden", "..x", "LOUPE_END=1", "LOUPE_ENT=x"}
		skipped := []string{
			"$(touch pwned)", "`touch pwned2`", "it's", `"q"`, "a|b", "LOUPE_END=0|0",
			"LOUPE_ENT=regular file|1|1|evil",
		}
		newline := []string{
			"bad\nLOUPE_END=1|0", "x\nLOUPE_ENT=regular file|1|1|evil", "trail\n", "\nlead",
		}
		for _, name := range append(append(append([]string{}, listed...), skipped...), newline...) {
			if err := os.WriteFile(filepath.Join(odd, name), nil, 0o644); err != nil {
				t.Skipf("this filesystem refuses %q: %v", name, err)
			}
		}
		for _, shell := range listShells() {
			logBin := t.TempDir()
			log := filepath.Join(t.TempDir(), "argv")
			writeStub(t, logBin, "stat", argvLogStub(log))
			out := runListProbe(t, shell, logBin, odd)
			l, err := parseListing(out)
			if err != nil {
				t.Fatalf("%s: parseListing: %v\n%s", shell, err, out)
			}
			var got []string
			for _, e := range l.Entries {
				got = append(got, e.Name)
			}
			sort.Strings(got)
			wantNames := append([]string{}, listed...)
			sort.Strings(wantNames)
			if fmt.Sprint(got) != fmt.Sprint(wantNames) || l.Skipped != len(skipped)+len(newline) {
				t.Errorf("%s: listed %q, skipped %d; want %q and %d\n%s",
					shell, got, l.Skipped, wantNames, len(skipped)+len(newline), out)
			}
			for _, p := range []string{"pwned", "pwned2"} {
				if _, err := os.Stat(filepath.Join(odd, p)); err == nil {
					t.Fatalf("%s: a name ran as a command and made %s", shell, p)
				}
			}
			argv, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(argv), "NEWLINE") {
				t.Errorf("%s: stat was given a name holding a newline:\n%s", shell, argv)
			}
			if n := strings.Count(string(argv), "\n"); n != 3+len(listed)+len(skipped) {
				t.Errorf("%s: stat got %d arguments; want -c, its format, -- and %d names:\n%s",
					shell, n, len(listed)+len(skipped), argv)
			}
		}
	})
	// The count is taken before stat runs, so an entry gone by then fails
	// the listing rather than leaving a line unaccounted for.
	t.Run("an entry removed mid-listing", func(t *testing.T) {
		gone, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"keep", "drop"} {
			os.WriteFile(filepath.Join(gone, name), nil, 0o644)
		}
		rmBin := t.TempDir()
		writeStub(t, rmBin, "stat", "rm -f "+shellQuote(filepath.Join(gone, "drop"))+"\n"+statStub)
		out, _ := execRealScript(rmBin, listProbe(gone))
		if _, err := parseListing(out); !errors.Is(err, errListingIncomplete) {
			t.Fatalf("parseListing = %v; want incomplete\n%s", err, out)
		}
	})
	// A glob that matches nothing stays a literal argument. It reaches stat
	// only if the shell found a file of that name, so a file called * made
	// after that check cannot stand in for an entry that vanished.
	t.Run("an unmatched glob is not given to stat", func(t *testing.T) {
		for _, shell := range listShells() {
			for _, tc := range []struct {
				name  string
				files []string
				want  []string
			}{
				{"empty", nil, nil},
				{"no dotfiles", []string{"a"}, []string{"a"}},
				{"only dotfiles", []string{".d"}, []string{".d"}},
				{"only ..x", []string{"..x"}, []string{"..x"}},
			} {
				d, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range tc.files {
					os.WriteFile(filepath.Join(d, f), nil, 0o644)
				}
				logBin := t.TempDir()
				log := filepath.Join(t.TempDir(), "argv")
				writeStub(t, logBin, "stat", argvLogStub(log))
				l, err := parseListing(runListProbe(t, shell, logBin, d))
				if err != nil {
					t.Fatalf("%s %s: parseListing: %v", shell, tc.name, err)
				}
				var got []string
				for _, e := range l.Entries {
					got = append(got, e.Name)
				}
				if fmt.Sprint(got) != fmt.Sprint(tc.want) {
					t.Errorf("%s %s: listed %q, want %q", shell, tc.name, got, tc.want)
				}
				argv, _ := os.ReadFile(log)
				if n := strings.Count(string(argv), "\n"); n != 3+len(tc.want) {
					t.Errorf("%s %s: stat got %d arguments, want 3 and %d names:\n%s", shell, tc.name, n, len(tc.want), argv)
				}
			}
		}
	})
	// Go refuses a name with a glob character, so these show up as skipped;
	// the count still has to match what stat printed.
	t.Run("files named like globs reach stat", func(t *testing.T) {
		for _, shell := range listShells() {
			for _, names := range [][]string{
				{"*"}, {".[!.]*"}, {"..?*"}, {"*", "a"}, {"*", ".*", "..?*", ".[!.]*"},
			} {
				d, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range names {
					if err := os.WriteFile(filepath.Join(d, f), nil, 0o644); err != nil {
						t.Skipf("this filesystem refuses %q: %v", f, err)
					}
				}
				bin := t.TempDir()
				writeStub(t, bin, "stat", statStub)
				out := runListProbe(t, shell, bin, d)
				l, err := parseListing(out)
				if err != nil {
					t.Fatalf("%s %q: parseListing: %v\n%s", shell, names, err, out)
				}
				for _, f := range names {
					if !strings.Contains(out, "|2|"+f+"\n") {
						t.Errorf("%s %q: stat printed no line for %q:\n%s", shell, names, f, out)
					}
				}
				if l.Skipped != len(names)-len(l.Entries) {
					t.Errorf("%s %q: %d listed, %d skipped; want every name accounted for", shell, names, len(l.Entries), l.Skipped)
				}
			}
		}
	})
	// A file named * made after the shell saw no such file stays out of the
	// listing, and it cannot take the place of an entry removed in the same
	// moment: the count fails, as it does for any entry removed after it.
	t.Run("a file named * made mid-listing", func(t *testing.T) {
		for _, shell := range listShells() {
			d, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{".d", ".e"} {
				os.WriteFile(filepath.Join(d, f), nil, 0o644)
			}
			bin := t.TempDir()
			writeStub(t, bin, "stat", ": > "+shellQuote(filepath.Join(d, "*"))+"\n"+statStub)
			out := runListProbe(t, shell, bin, d)
			l, err := parseListing(out)
			if err != nil {
				t.Fatalf("%s: parseListing: %v\n%s", shell, err, out)
			}
			if len(l.Entries) != 2 || l.Entries[0].Name != ".d" || l.Entries[1].Name != ".e" {
				t.Errorf("%s: entries = %+v; want .d and .e, not *", shell, l.Entries)
			}
		}
	})
	t.Run("a file named * made as an entry is removed", func(t *testing.T) {
		for _, shell := range listShells() {
			d, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{".d", ".e"} {
				os.WriteFile(filepath.Join(d, f), nil, 0o644)
			}
			bin := t.TempDir()
			writeStub(t, bin, "stat", "rm -f "+shellQuote(filepath.Join(d, ".e"))+"; : > "+
				shellQuote(filepath.Join(d, "*"))+"\n"+statStub)
			out := runListProbe(t, shell, bin, d)
			if _, err := parseListing(out); !errors.Is(err, errListingIncomplete) {
				t.Fatalf("%s: parseListing = %v; want incomplete\n%s", shell, err, out)
			}
		}
	})
	t.Run("stat that cannot run", func(t *testing.T) {
		broken := t.TempDir()
		writeStub(t, broken, "stat", "exit 126")
		out, _ := execRealScript(broken, listProbe(dir))
		if _, err := parseListing(out); !errors.Is(err, errListingIncomplete) {
			t.Fatalf("parseListing = %v; want incomplete\n%s", err, out)
		}
	})
	t.Run("a folder reached through a symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		os.Symlink(dir, link)
		out, _ := execRealScript(bin, listProbe(link))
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
