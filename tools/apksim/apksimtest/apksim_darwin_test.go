//go:build darwin

package apksimtest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/scrcpy"
)

// built holds the artifacts every test shares, built once.
var built struct {
	once                   sync.Once
	err                    error
	dir                    string
	capture, enc           string
	fakeEngine, realEngine string // realEngine is "" without an apksim pack
	uidEngine              string // fakeEngine linked with test/fake_uid.c
	ownerEngine            string // fakeEngine linked with test/fake_owner.c
	realSDLDir             string
}

func TestMain(m *testing.M) {
	code := m.Run()
	if built.dir != "" {
		os.RemoveAll(built.dir)
	}
	os.Exit(code)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// packSDLDir finds an installed apksim pack's lib64, which holds the libSDL2
// apksim_engine loads. LOUPE_APKSIM_LIB64 overrides the search.
func packSDLDir() string {
	if d := os.Getenv("LOUPE_APKSIM_LIB64"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	m, _ := filepath.Glob(filepath.Join(home, ".android/cli/packs/*/apksim/lib/apksim/host/lib64/libSDL2-2.0.0.dylib"))
	if len(m) == 0 {
		return ""
	}
	sort.Strings(m)
	return filepath.Dir(m[len(m)-1])
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

func build(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("xcrun"); err != nil {
		t.Skip("no xcrun: needs Xcode's command line tools")
	}
	root := repoRoot(t)
	built.once.Do(func() {
		dir, err := os.MkdirTemp("", "apksimtest")
		if err != nil {
			built.err = err
			return
		}
		built.dir = dir
		built.capture = filepath.Join(dir, "loupe-apksim-capture.dylib")
		built.enc = filepath.Join(dir, "loupe-apksim-enc")
		if _, err := run("make", "-C", root, "apksim", "APKSIM_OUT="+dir); err != nil {
			built.err = err
			return
		}
		src := filepath.Join(root, "tools/apksim/test")
		cf := []string{"clang", "-O2", "-Wall", "-Wextra", "-Werror", "-mmacosx-version-min=13.0"}
		fakeLib := filepath.Join(dir, "fakesdl")
		if err := os.Mkdir(fakeLib, 0o700); err != nil {
			built.err = err
			return
		}
		steps := [][]string{
			append(cf, "-dynamiclib", "-fvisibility=hidden", "-install_name", "@rpath/libSDL2-2.0.0.dylib",
				filepath.Join(src, "fake_sdl.c"), "-o", filepath.Join(fakeLib, "libSDL2-2.0.0.dylib")),
			append(cf, filepath.Join(src, "fake_engine.c"), "-Wl,-rpath,"+fakeLib, "-o", filepath.Join(dir, "fake_engine")),
			append(cf, "-dynamiclib", "-install_name", filepath.Join(dir, "libfake_uid.dylib"),
				filepath.Join(src, "fake_uid.c"), "-o", filepath.Join(dir, "libfake_uid.dylib")),
			append(cf, filepath.Join(src, "fake_engine.c"), filepath.Join(dir, "libfake_uid.dylib"), "-Wl,-rpath,"+fakeLib,
				"-o", filepath.Join(dir, "fake_engine_uid")),
			append(cf, "-dynamiclib", "-install_name", filepath.Join(dir, "libfake_owner.dylib"),
				filepath.Join(src, "fake_owner.c"), "-o", filepath.Join(dir, "libfake_owner.dylib")),
			append(cf, filepath.Join(src, "fake_engine.c"), filepath.Join(dir, "libfake_owner.dylib"), "-Wl,-rpath,"+fakeLib,
				"-o", filepath.Join(dir, "fake_engine_owner")),
		}
		built.fakeEngine = filepath.Join(dir, "fake_engine")
		built.uidEngine = filepath.Join(dir, "fake_engine_uid")
		built.ownerEngine = filepath.Join(dir, "fake_engine_owner")
		if d := packSDLDir(); d != "" {
			built.realSDLDir = d
			built.realEngine = filepath.Join(dir, "fake_engine_real")
			steps = append(steps, append(cf, filepath.Join(src, "fake_engine.c"), "-Wl,-rpath,"+d, "-o", built.realEngine))
		}
		for _, s := range steps {
			if _, err := run("xcrun", s...); err != nil {
				built.err = err
				return
			}
		}
	})
	if built.err != nil {
		t.Fatal(built.err)
	}
}

// instance makes the per-instance directory loupe gives each apksim: 0700,
// holding its own copy of the dylib, whose path names the ring. Cleanup
// removes the ring with -remove, as loupe must before deleting the directory.
func instance(t *testing.T) (dir, dylib string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "inst")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dylib = filepath.Join(dir, "loupe-apksim-capture.dylib")
	b, err := os.ReadFile(built.capture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dylib, b, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(dir, 0o700)
		if out, err := exec.Command(built.enc, "-remove", "-ring", dir).CombinedOutput(); err != nil {
			t.Errorf("-remove: %v %s", err, out)
		}
	})
	return dir, dylib
}

type engineResult struct {
	UpdatesFailed   int    `json:"updates_failed"`
	Passthrough     int    `json:"passthrough"`
	Ring            string `json:"ring"`
	Mode            string `json:"mode"`
	PIDMatch        bool   `json:"pid_match"`
	Fresh           bool   `json:"fresh"`
	FramesPublished int    `json:"frames_published"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	Pitch           int    `json:"pitch"`
	Format          uint32 `json:"format"`
	BadPixels       int    `json:"bad_pixels"`
	TexturesCreated int    `json:"textures_created"`
	IgnoredFormat   int    `json:"ignored_format"`
	IgnoredSmall    int    `json:"ignored_small"`
	PartialUpdates  int    `json:"partial_updates"`
	CaptureNSSet    bool   `json:"capture_ns_set"`
}

// engine starts the fake engine, which loads dylib as its SDL2 and updates a
// streaming ARGB8888 texture n times at fps. It returns the command; its
// stdout gets the ring check's JSON once the frames are out.
func engine(t *testing.T, bin, dylib string, w, h, n, fps int, extras bool, holdMs int) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	x := "0"
	if extras {
		x = "1"
	}
	cmd := exec.Command(bin, dylib, "frames", fmt.Sprint(w), fmt.Sprint(h), fmt.Sprint(n), fmt.Sprint(fps), x, fmt.Sprint(holdMs))
	cmd.Env = append(os.Environ(), "SDL_VIDEODRIVER=dummy")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return cmd, &out
}

func engineJSON(t *testing.T, cmd *exec.Cmd, out *bytes.Buffer) engineResult {
	t.Helper()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("fake engine: %v\n%s", err, out)
	}
	var r engineResult
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil {
		t.Fatalf("fake engine output: %v\n%s", err, out)
	}
	return r
}

func TestSigningAndExports(t *testing.T) {
	build(t)
	_, dylib := instance(t)
	for _, f := range []string{built.capture, built.enc, dylib} {
		if _, err := run("codesign", "--verify", "--strict", f); err != nil {
			t.Error(err)
		}
	}
	// Handset's signing and dmg check look for these identifiers.
	for f, id := range map[string]string{
		built.capture: "dev.bmcreations.loupe.apksim-capture",
		dylib:         "dev.bmcreations.loupe.apksim-capture",
		built.enc:     "dev.bmcreations.loupe.apksim-enc",
	} {
		out, err := run("codesign", "-d", "--verbose=2", f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "\nIdentifier="+id+"\n") {
			t.Errorf("%s is not signed as %s:\n%s", f, id, out)
		}
	}
	// arm64 for the packs seen so far; x86_64 so an Intel pack would load it.
	if archs, err := run("xcrun", "lipo", "-archs", built.capture); err != nil || !strings.Contains(archs, "arm64") || !strings.Contains(archs, "x86_64") {
		t.Errorf("dylib architectures %q (%v), want arm64 and x86_64", archs, err)
	}
	out, err := run("xcrun", "otool", "-l", built.capture)
	if err != nil {
		t.Fatal(err)
	}
	// The engine still finds every other SDL function through the re-export.
	if !regexpReexport(out) {
		t.Errorf("no LC_REEXPORT_DYLIB of @rpath/libSDL2-2.0.0.dylib:\n%s", out)
	}
	if !strings.Contains(out, "name @rpath/loupe-apksim-capture.dylib") {
		t.Errorf("install name is not @rpath/loupe-apksim-capture.dylib")
	}
	syms, err := run("xcrun", "nm", "-gU", built.capture)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(syms), "\n") {
		f := strings.Fields(l)
		got = append(got, f[len(f)-1])
	}
	sort.Strings(got)
	want := []string{"_SDL_CreateTexture", "_SDL_DestroyTexture", "_SDL_UpdateTexture"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("exports %v, want %v", got, want)
	}
}

func regexpReexport(otool string) bool {
	i := strings.Index(otool, "cmd LC_REEXPORT_DYLIB")
	if i < 0 {
		return false
	}
	rest := otool[i:]
	if j := strings.Index(rest[1:], "Load command"); j >= 0 {
		rest = rest[:j+1]
	}
	return strings.Contains(rest, "name @rpath/libSDL2-2.0.0.dylib")
}

func TestResolveFakeSDL(t *testing.T) {
	build(t)
	_, dylib := instance(t)
	out, err := run(built.fakeEngine, dylib, "resolve")
	if err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, s := range []string{"SDL_UpdateTexture", "SDL_CreateTexture", "SDL_DestroyTexture"} {
		if r[s] != "loupe-apksim-capture.dylib" {
			t.Errorf("%s resolves to %v, want the capture dylib", s, r[s])
		}
	}
	for _, s := range []string{"SDL_QueryTexture", "SDL_GetError"} {
		if r[s] != "libSDL2-2.0.0.dylib" {
			t.Errorf("%s resolves to %v, want libSDL2 through the re-export", s, r[s])
		}
	}
}

func TestRingFakeSDL(t *testing.T) {
	build(t)
	_, dylib := instance(t)
	cmd, out := engine(t, built.fakeEngine, dylib, 64, 48, 5, 0, true, 0)
	r := engineJSON(t, cmd, out)
	if r.Ring != "ok" || r.Mode != "600" || !r.PIDMatch || !r.Fresh || !r.CaptureNSSet {
		t.Errorf("ring %+v", r)
	}
	if r.BadPixels != 0 {
		t.Errorf("%d pixels differ from the frame the engine sent", r.BadPixels)
	}
	// 5 full frames and one partial update of the big texture; the 16x16
	// ARGB8888 texture and the ABGR8888 one are not followed.
	if r.FramesPublished != 6 || r.TexturesCreated != 3 || r.IgnoredFormat != 1 || r.IgnoredSmall != 1 || r.PartialUpdates != 1 {
		t.Errorf("counters %+v", r)
	}
	// Every SDL call still reaches SDL: 5 + small + other + partial.
	if r.UpdatesFailed != 0 || r.Passthrough != 8 {
		t.Errorf("updates_failed %d passthrough %d, want 0 and 8", r.UpdatesFailed, r.Passthrough)
	}
	if r.Width != 64 || r.Height != 48 || r.Pitch != 64*4 || r.Format != 0x16362004 {
		t.Errorf("slot %dx%d pitch %d format %#x", r.Width, r.Height, r.Pitch, r.Format)
	}
}

// TestRingRefusesOpenDir checks the dylib captures nothing when its directory
// is open to others, and still passes every call through.
func TestRingRefusesOpenDir(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, out := engine(t, built.fakeEngine, dylib, 64, 48, 3, 0, false, 0)
	r := engineJSON(t, cmd, out)
	if r.Ring == "ok" {
		t.Errorf("made a ring for a 0755 directory: %+v", r)
	}
	if r.UpdatesFailed != 0 || r.Passthrough != 3 {
		t.Errorf("updates_failed %d passthrough %d, want 0 and 3", r.UpdatesFailed, r.Passthrough)
	}
}

// diagMarker is the file beside the dylib that turns its diagnostics on.
const diagMarker = "loupe-apksim-capture.diag"

// diagRun runs a fake engine to its end: n frames of a 64x48 texture in
// format (hex, "" for ARGB8888). It returns the engine's JSON, its stderr and
// the lines the capture dylib appended to the marker file, nil without one.
func diagRun(t *testing.T, bin, dir, dylib string, env []string, n int, format string) (engineResult, string, []string) {
	t.Helper()
	args := []string{dylib, "frames", "64", "48", fmt.Sprint(n), "0", "0", "0"}
	if format != "" {
		args = append(args, format)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("fake engine: %v\n%s%s", err, stdout.Bytes(), stderr.Bytes())
	}
	var r engineResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &r); err != nil {
		t.Fatalf("fake engine output: %v\n%s", err, stdout.Bytes())
	}
	var lines []string
	if b, err := os.ReadFile(filepath.Join(dir, diagMarker)); err == nil && len(b) > 0 {
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	return r, stderr.String(), lines
}

// withMarker makes an instance whose directory holds an empty marker file.
func withMarker(t *testing.T) (dir, dylib string) {
	t.Helper()
	dir, dylib = instance(t)
	if err := os.WriteFile(filepath.Join(dir, diagMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, dylib
}

// wantLine fails unless exactly one line holds every part.
func wantLine(t *testing.T, lines []string, parts ...string) {
	t.Helper()
	n := 0
	for _, l := range lines {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(l, p)
		}
		if all {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d lines hold %q, want 1:\n%s", n, parts, strings.Join(lines, "\n"))
	}
}

// TestDiagnostics checks the capture dylib says why it captures nothing, only
// when asked, and in a number of lines that does not grow with the frames.
func TestDiagnostics(t *testing.T) {
	build(t)
	uid := fmt.Sprint(os.Getuid())

	t.Run("off", func(t *testing.T) {
		dir, dylib := instance(t)
		r, stderr, _ := diagRun(t, built.fakeEngine, dir, dylib, []string{"LOUPE_APKSIM_DIAG=0"}, 3, "")
		if r.Ring != "ok" || r.FramesPublished != 3 || stderr != "" {
			t.Errorf("ring %+v stderr %q", r, stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, diagMarker)); !os.IsNotExist(err) {
			t.Errorf("a marker file appeared without being asked for: %v", err)
		}
	})

	t.Run("marker", func(t *testing.T) {
		dir, dylib := withMarker(t)
		r, stderr, lines := diagRun(t, built.fakeEngine, dir, dylib, nil, 3, "")
		if r.Ring != "ok" || r.FramesPublished != 3 || stderr != "" {
			t.Errorf("ring %+v stderr %q", r, stderr)
		}
		real, err := filepath.EvalSymlinks(dir) // the loader names the dylib by its resolved path
		if err != nil {
			t.Fatal(err)
		}
		wantLine(t, lines, "resolve: dylib="+real+"/loupe-apksim-capture.dylib sdl=", "libSDL2-2.0.0.dylib create=1 update=1 destroy=1 query=1")
		wantLine(t, lines, "dir: capture=on reason=none", "dir="+real+" owner="+uid+" mode=700 euid="+uid+" uid="+uid, "ring=/lapk-")
		wantLine(t, lines, "create: format=0x16362004 access=1 size=64x48 result=ok")
		wantLine(t, lines, "ring: made name=/lapk-", "bytes=12288")
		wantLine(t, lines, "update: first rc=0 texture=1 rect=0 pixels=1 pitch=320 capture=on")
		wantLine(t, lines, "frame: first published size=64x48 full=1")
		if len(lines) != 6 {
			t.Errorf("%d lines, want 6:\n%s", len(lines), strings.Join(lines, "\n"))
		}
		// A longer run writes no more: the file gains the same six lines.
		r, _, more := diagRun(t, built.fakeEngine, dir, dylib, nil, 100, "")
		if r.FramesPublished != 100 || len(more) != 12 {
			t.Errorf("after 100 more frames: published %d, %d lines, want 100 and 12:\n%s",
				r.FramesPublished, len(more), strings.Join(more, "\n"))
		}
	})

	t.Run("open directory", func(t *testing.T) {
		dir, dylib := withMarker(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		r, _, lines := diagRun(t, built.fakeEngine, dir, dylib, nil, 100, "")
		if r.Ring == "ok" || r.UpdatesFailed != 0 || r.Passthrough != 100 {
			t.Errorf("ring %+v", r)
		}
		wantLine(t, lines, "dir: capture=off reason=mode", "owner="+uid+" mode=755 euid="+uid, "ring=none")
		wantLine(t, lines, "update: first rc=0", "capture=off")
		if len(lines) != 4 { // resolve, dir, create, update
			t.Errorf("%d lines, want 4:\n%s", len(lines), strings.Join(lines, "\n"))
		}
	})

	t.Run("another format", func(t *testing.T) {
		dir, dylib := withMarker(t)
		r, _, lines := diagRun(t, built.fakeEngine, dir, dylib, nil, 100, "16762004")
		if r.Ring != "absent" || r.UpdatesFailed != 0 || r.Passthrough != 100 {
			t.Errorf("ring %+v", r)
		}
		if h, code := health(t, dir, 0); h.State != "no_ring" || code != 4 {
			t.Errorf("health %+v exit %d, want no_ring 4", h, code)
		}
		wantLine(t, lines, "dir: capture=on")
		wantLine(t, lines, "create: format=0x16762004 access=1 size=64x48 result=ok")
		wantLine(t, lines, "update: not captured, format=0x16762004 size=64x48, want 0x16362004")
		if len(lines) != 5 { // resolve, dir, create, first update, format
			t.Errorf("%d lines, want 5:\n%s", len(lines), strings.Join(lines, "\n"))
		}
	})

	// An engine whose process answers getuid and geteuid itself, as
	// apksim_engine does through the pack's libc_compat.dylib: the dylib
	// checks the owner against the kernel's euid, so it still captures.
	t.Run("another uid", func(t *testing.T) {
		dir, dylib := withMarker(t)
		r, _, lines := diagRun(t, built.uidEngine, dir, dylib, nil, 3, "")
		if r.Ring != "ok" || r.FramesPublished != 3 || r.UpdatesFailed != 0 {
			t.Errorf("ring %+v", r)
		}
		wantLine(t, lines, "dir: capture=on reason=none", "owner="+uid+" mode=700 euid=10000 uid=10000 kuid="+uid, "ring=/lapk-")
		wantLine(t, lines, "frame: first published size=64x48 full=1")
	})

	// A directory whose owner is not the kernel's euid: capture stays off.
	t.Run("another owner", func(t *testing.T) {
		dir, dylib := withMarker(t)
		r, _, lines := diagRun(t, built.ownerEngine, dir, dylib, nil, 3, "")
		if r.Ring != "absent" || r.UpdatesFailed != 0 || r.Passthrough != 3 {
			t.Errorf("ring %+v", r)
		}
		if h, code := health(t, dir, 0); h.State != "no_ring" || code != 4 {
			t.Errorf("health %+v exit %d, want no_ring 4", h, code)
		}
		owner := fmt.Sprint(os.Getuid() + 1)
		wantLine(t, lines, "dir: capture=off reason=owner", "owner="+owner+" mode=700 euid="+uid+" uid="+uid+" kuid="+uid, "ring=none")
	})

	t.Run("environment", func(t *testing.T) {
		dir, dylib := instance(t)
		r, stderr, _ := diagRun(t, built.fakeEngine, dir, dylib, []string{"LOUPE_APKSIM_DIAG=1"}, 3, "")
		if r.Ring != "ok" {
			t.Errorf("ring %+v", r)
		}
		lines := strings.Split(strings.TrimRight(stderr, "\n"), "\n")
		wantLine(t, lines, "dir: capture=on")
		if len(lines) != 6 {
			t.Errorf("%d lines on stderr, want 6:\n%s", len(lines), stderr)
		}
		if _, err := os.Stat(filepath.Join(dir, diagMarker)); !os.IsNotExist(err) {
			t.Errorf("the dylib made a marker file: %v", err)
		}
	})

	// A marker that is a symlink is not written through.
	t.Run("symlink marker", func(t *testing.T) {
		dir, dylib := instance(t)
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, diagMarker)); err != nil {
			t.Fatal(err)
		}
		_, stderr, _ := diagRun(t, built.fakeEngine, dir, dylib, nil, 3, "")
		if b, err := os.ReadFile(target); err != nil || len(b) != 0 {
			t.Errorf("the symlink's target holds %q (%v), want nothing", b, err)
		}
		if !strings.Contains(stderr, "dir: capture=on") {
			t.Errorf("stderr %q, want the lines there", stderr)
		}
	})
}

// TestRealSDL loads the apksim pack's own libSDL2 through the dylib, without
// running apksim: every symbol the engine and libandroid_runtime look up
// resolves, and frames through SDL's dummy video driver reach the ring intact.
func TestRealSDL(t *testing.T) {
	build(t)
	if built.realEngine == "" {
		t.Skip("no apksim pack under ~/.android/cli/packs (or LOUPE_APKSIM_LIB64)")
	}
	_, dylib := instance(t)
	out, err := run(built.realEngine, dylib, "resolve")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Missing []string `json:"missing"`
		Update  string   `json:"SDL_UpdateTexture"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(res.Missing) != 0 || res.Update != "loupe-apksim-capture.dylib" {
		t.Errorf("against %s: %s", built.realSDLDir, out)
	}
	cmd, buf := engine(t, built.realEngine, dylib, 320, 640, 10, 0, true, 0)
	r := engineJSON(t, cmd, buf)
	if r.Ring != "ok" || r.BadPixels != 0 || r.UpdatesFailed != 0 || r.FramesPublished != 11 {
		t.Errorf("real SDL ring %+v", r)
	}
}

func TestCheckAndCaps(t *testing.T) {
	build(t)
	out, err := exec.Command(built.enc, "-caps").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"bitrate", "resize", "check", "health", "remove", "snapshot", "idle"} {
		if !strings.Contains(string(out), c) {
			t.Errorf("-caps %q lacks %s", out, c)
		}
	}
	out, err = exec.Command(built.enc, "-check").Output()
	if err != nil {
		t.Fatalf("-check: %v %s", err, out)
	}
	var c struct {
		OK        bool   `json:"ok"`
		Codec     string `json:"codec"`
		Keyframes int    `json:"keyframes"`
		Configs   int    `json:"configs"`
		Errors    int    `json:"errors"`
	}
	if err := json.Unmarshal(out, &c); err != nil || !c.OK || c.Codec != "h264" || c.Keyframes < 1 || c.Configs < 1 || c.Errors != 0 {
		t.Errorf("-check %s (%v)", out, err)
	}
}

type healthResult struct {
	OK     bool   `json:"ok"`
	State  string `json:"state"`
	Ring   string `json:"ring"`
	Alive  bool   `json:"producer_alive"`
	Frames int    `json:"frames"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	AgeMs  int    `json:"last_frame_age_ms"`
}

func health(t *testing.T, dir string, wait time.Duration) (healthResult, int) {
	t.Helper()
	cmd := exec.Command(built.enc, "-health", "-ring", dir, "-wait", fmt.Sprint(wait.Milliseconds()))
	out, err := cmd.Output()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	var h healthResult
	if err := json.Unmarshal(out, &h); err != nil {
		t.Fatalf("-health %q: %v", out, err)
	}
	return h, code
}

func TestHealthStates(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	if h, code := health(t, dir, 0); h.State != "no_ring" || code != 4 {
		t.Errorf("before the engine: %+v exit %d, want no_ring 4", h, code)
	}
	// The ring appears with the engine's first ARGB8888 texture, before any
	// frame: "loaded, nothing drawn yet".
	cmd, out := engine(t, built.fakeEngine, dylib, 128, 256, 0, 0, false, 1500)
	h, code := waitForRing(t, dir)
	if h.State != "no_frames" || code != 3 || !h.Alive || h.Frames != 0 {
		t.Errorf("texture but no frame: %+v exit %d, want no_frames 3", h, code)
	}
	if h, code := health(t, dir, 300*time.Millisecond); h.State != "no_frames" || code != 3 {
		t.Errorf("texture but no frame, -wait 300: %+v exit %d, want no_frames 3", h, code)
	}
	engineJSON(t, cmd, out)
	exec.Command(built.enc, "-remove", "-ring", dir).Run()

	cmd, out = engine(t, built.fakeEngine, dylib, 128, 256, 4, 60, false, 1500)
	h, code = health(t, dir, 3*time.Second)
	if h.State != "frames" || code != 0 || !h.Alive || h.Frames < 1 || h.Width != 128 || h.Height != 256 {
		t.Errorf("while the engine runs: %+v exit %d", h, code)
	}
	engineJSON(t, cmd, out)
	if h, code := health(t, dir, 0); h.State != "producer_gone" || code != 6 {
		t.Errorf("after the engine: %+v exit %d, want producer_gone 6", h, code)
	}
	if out, err := exec.Command(built.enc, "-remove", "-ring", dir).CombinedOutput(); err != nil {
		t.Fatalf("-remove: %v %s", err, out)
	}
	if h, code := health(t, dir, 0); h.State != "no_ring" || code != 4 {
		t.Errorf("after -remove: %+v exit %d, want no_ring 4", h, code)
	}
	os.Chmod(dir, 0o755)
	if h, code := health(t, dir, 0); h.State != "bad_dir" || code != 4 {
		t.Errorf("0755 directory: %+v exit %d, want bad_dir 4", h, code)
	}
}

// waitForRing asks -health, with no wait, until the ring exists.
func waitForRing(t *testing.T, dir string) (healthResult, int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h, code := health(t, dir, 0)
		if h.State != "no_ring" || time.Now().After(deadline) {
			return h, code
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// packet is one scrcpy video packet as the helper wrote it.
type packet struct {
	scrcpy.PacketHeader
	nals []uint8
	sps  []byte
}

type stream struct {
	header  scrcpy.StreamHeader
	packets []packet
	err     error
}

func readStream(r io.Reader, firstFrame chan<- struct{}) stream {
	var s stream
	br := bufio.NewReader(r)
	s.header, s.err = scrcpy.ReadStreamHeader(br)
	if s.err != nil {
		return s
	}
	for {
		ph, err := scrcpy.ReadPacketHeader(br)
		if err == io.EOF {
			return s
		}
		if err != nil {
			s.err = err
			return s
		}
		payload := make([]byte, ph.Size)
		if _, err := io.ReadFull(br, payload); err != nil {
			s.err = fmt.Errorf("payload: %w", err)
			return s
		}
		p := packet{PacketHeader: ph}
		h264.SplitAnnexB(payload, func(nal []byte) { p.nals = append(p.nals, h264.Type(nal)) })
		p.sps = h264.FindSPS(payload)
		s.packets = append(s.packets, p)
		if firstFrame != nil && !p.Config {
			close(firstFrame)
			firstFrame = nil
		}
	}
}

type encoder struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stderr     bytes.Buffer
	done       chan stream
	firstFrame chan struct{}
}

func startEncoder(t *testing.T, dir string, args ...string) *encoder {
	t.Helper()
	e := &encoder{done: make(chan stream, 1), firstFrame: make(chan struct{})}
	e.cmd = exec.Command(built.enc, append([]string{"-ring", dir}, args...)...)
	e.cmd.Stderr = &e.stderr
	var err error
	if e.stdin, err = e.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := e.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { e.done <- readStream(stdout, e.firstFrame) }()
	t.Cleanup(func() {
		if e.cmd.ProcessState == nil {
			e.cmd.Process.Kill()
			e.cmd.Wait()
		}
	})
	return e
}

// finish waits for the stream to end and the helper to exit, returning its
// exit code.
func (e *encoder) finish(t *testing.T, timeout time.Duration) (stream, int) {
	t.Helper()
	var s stream
	select {
	case s = <-e.done:
	case <-time.After(timeout):
		e.cmd.Process.Kill()
		t.Fatalf("helper still running after %v\n%s", timeout, e.stderr.String())
	}
	err := e.cmd.Wait()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	// A helper that fails before its first frame writes no stream at all.
	noStream := s.header == (scrcpy.StreamHeader{}) && len(s.packets) == 0
	if s.err != nil && !(noStream && code != 0) {
		t.Fatalf("stream: %v\n%s", s.err, e.stderr.String())
	}
	return s, code
}

func spsSize(t *testing.T, p packet) (int, int) {
	t.Helper()
	if p.sps == nil {
		t.Fatalf("config packet without an SPS: NALs %v", p.nals)
	}
	w, h, err := h264.SPSDimensions(p.sps)
	if err != nil {
		t.Fatal(err)
	}
	return w, h
}

func contains(nals []uint8, typ uint8) bool {
	for _, n := range nals {
		if n == typ {
			return true
		}
	}
	return false
}

// checkWire checks what every stream must hold: a config packet with SPS and
// PPS first, then an IDR keyframe, and rising timestamps.
func checkWire(t *testing.T, s stream) {
	t.Helper()
	if len(s.packets) < 2 {
		t.Fatalf("%d packets", len(s.packets))
	}
	first, second := s.packets[0], s.packets[1]
	if !first.Config || !contains(first.nals, h264.NALSPS) || !contains(first.nals, 8) {
		t.Errorf("first packet %+v NALs %v, want a config packet with SPS and PPS", first.PacketHeader, first.nals)
	}
	if second.Config || !second.Key || !contains(second.nals, 5) {
		t.Errorf("second packet %+v NALs %v, want an IDR keyframe", second.PacketHeader, second.nals)
	}
	last := time.Duration(-1)
	for i, p := range s.packets {
		if p.Config {
			continue
		}
		if p.PTS <= last {
			t.Errorf("packet %d PTS %v after %v", i, p.PTS, last)
		}
		last = p.PTS
	}
}

func count(s stream) (frames, keys, configs int) {
	for _, p := range s.packets {
		switch {
		case p.Config:
			configs++
		case p.Key:
			keys++
			frames++
		default:
			frames++
		}
	}
	return
}

func TestStreamWire(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	e := startEncoder(t, dir, "-name", "Pixel apksim")
	cmd, out := engine(t, built.fakeEngine, dylib, 640, 1280, 90, 60, false, 800)
	time.Sleep(700 * time.Millisecond)
	if _, err := e.stdin.Write([]byte{17}); err != nil { // a keyframe, as the viewer asks after shedding
		t.Fatal(err)
	}
	engineJSON(t, cmd, out)
	e.stdin.Close()
	s, code := e.finish(t, 10*time.Second)
	if code != 0 {
		t.Errorf("exit %d after stdin closed\n%s", code, e.stderr.String())
	}
	if s.header.DeviceName != "Pixel apksim" || s.header.Codec != "h264" || s.header.Width != 640 || s.header.Height != 1280 {
		t.Errorf("header %+v", s.header)
	}
	checkWire(t, s)
	if w, h := spsSize(t, s.packets[0]); w != 640 || h != 1280 {
		t.Errorf("SPS says %dx%d", w, h)
	}
	frames, keys, _ := count(s)
	// The first encode builds the VideoToolbox session, which takes a few
	// hundred ms of the 1.5 s the engine sends for; after it every frame goes out.
	if frames < 60 || keys < 2 {
		t.Errorf("%d frames %d keyframes of 90 sent, want at least 60 and 2\n%s", frames, keys, e.stderr.String())
	}
	t.Logf("%d frames, %d keyframes; %s", frames, keys, strings.TrimSpace(e.stderr.String()))
}

// TestStreamFollowsRestart starts a second engine in the same directory, as
// a restarted instance does: the helper follows its new ring, sends a config
// packet with the new size, and exits 6 once that engine is gone.
func TestStreamFollowsRestart(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	e := startEncoder(t, dir)
	cmd, out := engine(t, built.fakeEngine, dylib, 320, 640, 40, 60, false, 0)
	engineJSON(t, cmd, out)
	time.Sleep(300 * time.Millisecond)
	cmd, out = engine(t, built.fakeEngine, dylib, 360, 720, 40, 60, false, 0)
	engineJSON(t, cmd, out)
	s, code := e.finish(t, 10*time.Second)
	if code != 6 {
		t.Errorf("exit %d, want 6 (engine gone)\n%s", code, e.stderr.String())
	}
	checkWire(t, s)
	var sizes [][2]int
	for _, p := range s.packets {
		if p.Config {
			w, h := spsSize(t, p)
			sizes = append(sizes, [2]int{w, h})
		}
	}
	if len(sizes) != 2 || sizes[0] != [2]int{320, 640} || sizes[1] != [2]int{360, 720} {
		t.Errorf("config sizes %v, want [320 640] then [360 720]", sizes)
	}
}

// TestStreamControl sends the stdin commands loupe's session sends: a new
// bitrate and a smaller longest edge, then the flag's size back.
func TestStreamControl(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	e := startEncoder(t, dir)
	cmd, out := engine(t, built.fakeEngine, dylib, 640, 1280, 120, 60, false, 0)
	time.Sleep(600 * time.Millisecond)
	e.stdin.Write([]byte{0x80, 0x00, 0x3d, 0x09, 0x00}) // 4000000 bps
	e.stdin.Write([]byte{0x81, 0x01, 0x40})             // longest edge 320
	time.Sleep(500 * time.Millisecond)
	e.stdin.Write([]byte{0x81, 0x00, 0x00}) // back to -maxsize's (none)
	engineJSON(t, cmd, out)
	e.stdin.Close()
	s, code := e.finish(t, 10*time.Second)
	if code != 0 {
		t.Errorf("exit %d\n%s", code, e.stderr.String())
	}
	checkWire(t, s)
	var sizes [][2]int
	for _, p := range s.packets {
		if p.Config {
			w, h := spsSize(t, p)
			sizes = append(sizes, [2]int{w, h})
		}
	}
	want := [][2]int{{640, 1280}, {160, 320}, {640, 1280}}
	if fmt.Sprint(sizes) != fmt.Sprint(want) {
		t.Errorf("config sizes %v, want %v", sizes, want)
	}
	if !strings.Contains(e.stderr.String(), "bitrate 4000000bps") {
		t.Errorf("no bitrate change logged:\n%s", e.stderr.String())
	}
}

// TestStreamIdle starts the helper before there is a ring, as Open does for a
// simulator with no app yet: the header and black frames go out at once,
// -snapshot can take the ring while the helper is idle, and 0x82 moves the
// stream to the engine's frames in the same session.
func TestStreamIdle(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	e := startEncoder(t, dir, "-idle", "640x1280")
	time.Sleep(700 * time.Millisecond)
	cmd, out := engine(t, built.fakeEngine, dylib, 640, 1280, 240, 60, false, 500)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h, _ := health(t, dir, 0)
		if h.State == "frames" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no frame in the ring: %+v", h)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if png, stderr, code := snapshot(t, dir, "-wait", "1000"); code != 0 || len(png) == 0 {
		t.Errorf("-snapshot while idle: exit %d, %d bytes\n%s", code, len(png), stderr)
	}
	if _, err := e.stdin.Write([]byte{0x82}); err != nil {
		t.Fatal(err)
	}
	engineJSON(t, cmd, out)
	e.stdin.Close()
	s, code := e.finish(t, 10*time.Second)
	if code != 0 {
		t.Errorf("exit %d\n%s", code, e.stderr.String())
	}
	if s.header.Codec != "h264" || s.header.Width != 640 || s.header.Height != 1280 {
		t.Errorf("header %+v", s.header)
	}
	checkWire(t, s)
	var configs int
	var idle, live int
	const idleFor = 700 * time.Millisecond // the sleep before the engine starts
	for _, p := range s.packets {
		switch {
		case p.Config:
			configs++
		case p.PTS < idleFor-100*time.Millisecond:
			idle++
		default:
			live++
		}
	}
	// Black goes out before the engine starts (every 250 ms once the session
	// is built); the engine's 240 frames at 60 fps come after 0x82 in the same
	// session, with one config.
	if idle < 1 || live < 60 || configs != 1 {
		t.Errorf("%d idle frames, %d after, %d configs; want at least 1 and 60, and 1\n%s", idle, live, configs, e.stderr.String())
	}
	if !strings.Contains(e.stderr.String(), "0x82: opening the ring") {
		t.Errorf("no attach logged:\n%s", e.stderr.String())
	}
	t.Logf("%d idle, %d live; %s", idle, live, strings.TrimSpace(e.stderr.String()))
}

// TestStreamIdleWithoutEngine: an idle helper with no ring sends black until
// stdin closes and exits 0, and a bad -idle is a usage error.
func TestStreamIdleWithoutEngine(t *testing.T) {
	build(t)
	dir, _ := instance(t)
	e := startEncoder(t, dir, "-idle", "1080x2400", "-maxsize", "1280")
	// Measure repeats once the encoder is producing pictures. Starting the
	// process and opening a VideoToolbox session can take most of a second.
	select {
	case <-e.firstFrame:
	case <-time.After(5 * time.Second):
		t.Fatal("no idle frame within 5 seconds")
	}
	time.Sleep(time.Second)
	e.stdin.Close()
	s, code := e.finish(t, 5*time.Second)
	if code != 0 {
		t.Errorf("exit %d\n%s", code, e.stderr.String())
	}
	if s.header.Width != 576 || s.header.Height != 1280 {
		t.Errorf("header %dx%d, want 1080x2400 scaled to 576x1280", s.header.Width, s.header.Height)
	}
	checkWire(t, s)
	if w, h := spsSize(t, s.packets[0]); w != 576 || h != 1280 {
		t.Errorf("SPS says %dx%d", w, h)
	}
	if frames, _, _ := count(s); frames < 3 {
		t.Errorf("%d frames in a second idle, want the still-screen repeats", frames)
	}
	if out, err := exec.Command(built.enc, "-ring", dir, "-idle", "big").CombinedOutput(); err == nil || !strings.Contains(string(out), "-idle big") {
		t.Errorf("-idle big: %v %s", err, out)
	}
}

func TestStreamFailures(t *testing.T) {
	build(t)
	dir, dylib := instance(t)

	// No engine: exit 4 once -wait passes.
	e := startEncoder(t, dir, "-wait", "300")
	if _, code := e.finish(t, 5*time.Second); code != 4 {
		t.Errorf("no ring: exit %d, want 4\n%s", code, e.stderr.String())
	}

	// A second encoder on a ring that has one: exit 4.
	first := startEncoder(t, dir)
	cmd, out := engine(t, built.fakeEngine, dylib, 64, 128, 30, 60, false, 0)
	time.Sleep(200 * time.Millisecond)
	second := startEncoder(t, dir)
	if _, code := second.finish(t, 5*time.Second); code != 4 || !strings.Contains(second.stderr.String(), "another encoder") {
		t.Errorf("second encoder: exit %d, want 4\n%s", code, second.stderr.String())
	}
	engineJSON(t, cmd, out)
	first.stdin.Close()
	first.finish(t, 10*time.Second)

	// A ring whose engine exited before the helper started: skipped, and exit
	// 6 once -wait passes with no live engine.
	stale := startEncoder(t, dir, "-wait", "300")
	if _, code := stale.finish(t, 5*time.Second); code != 6 {
		t.Errorf("stale ring: exit %d, want 6\n%s", code, stale.stderr.String())
	}

	// A directory open to others: exit 4 at once.
	os.Chmod(dir, 0o755)
	open := startEncoder(t, dir)
	if _, code := open.finish(t, 5*time.Second); code != 4 {
		t.Errorf("0755 directory: exit %d, want 4\n%s", code, open.stderr.String())
	}

	if out, err := exec.Command(built.enc, "-bogus").CombinedOutput(); err == nil || !strings.Contains(string(out), "loupe-apksim-enc: error:") {
		t.Errorf("-bogus: %v %s", err, out)
	} else if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() != 2 {
		t.Errorf("-bogus exit %d, want 2", ee.ExitCode())
	}
}

// TestStreamStillScreen starts the helper after the engine has drawn and gone
// still, as when a viewer opens a stream on an idle simulator: the viewer
// still gets a configuration and a keyframe, and the last frame again every
// 250 ms. It passes -keyint 5, as loupe does. A second helper started after
// the first has left, with no frame drawn in between, gets the same picture:
// the first took the engine's newest frame, and the second must find it.
func TestStreamStillScreen(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	cmd, out := engine(t, built.fakeEngine, dylib, 320, 640, 3, 60, false, 5000)
	if h, code := health(t, dir, 2*time.Second); h.State != "frames" || code != 0 {
		t.Fatalf("health %+v exit %d", h, code)
	}
	time.Sleep(200 * time.Millisecond) // the engine has stopped drawing
	for _, run := range []string{"first", "second"} {
		e := startEncoder(t, dir, "-keyint", "5", "-wait", "1000")
		time.Sleep(1300 * time.Millisecond)
		e.stdin.Close()
		s, code := e.finish(t, 10*time.Second)
		if code != 0 {
			t.Fatalf("%s helper: exit %d\n%s", run, code, e.stderr.String())
		}
		if s.header.Width != 320 || s.header.Height != 640 {
			t.Errorf("%s helper: header %+v", run, s.header)
		}
		checkWire(t, s)
		// One for the newest frame, then about one every 250 ms.
		if frames, _, _ := count(s); frames < 3 {
			t.Errorf("%s helper: %d frames in 1.3 s of a still screen, want at least 3\n%s", run, frames, e.stderr.String())
		}
	}
	engineJSON(t, cmd, out)
}

// TestStreamTimingFromOldFrame starts the helper on a ring whose newest frame
// was captured seconds before the stream, then sends a keyframe request and,
// in the second case, lets fresh frames arrive between the repeats. The
// timeline starts at the stream: the first frame is at 0, timestamps rise, and
// none is later than the time the helper ran. Before the fix the first frame
// kept its capture time and the 250 ms repeat used the clock, so a 5.6 s
// recording of a still screen spanned 115 s.
func TestStreamTimingFromOldFrame(t *testing.T) {
	build(t)
	for _, c := range []struct {
		name   string
		n, fps int
		holdMs int
		age    time.Duration
		run    time.Duration
	}{
		{name: "still", n: 3, fps: 60, holdMs: 6000, age: 2 * time.Second, run: 1300 * time.Millisecond},
		// Frames 2 and 3 come 1 s apart, after the stream has repeated frame 1.
		{name: "fresh after repeats", n: 3, fps: 1, holdMs: 500, age: 700 * time.Millisecond, run: 2500 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, dylib := instance(t)
			cmd, out := engine(t, built.fakeEngine, dylib, 320, 640, c.n, c.fps, false, c.holdMs)
			if h, code := health(t, dir, 2*time.Second); h.State != "frames" || code != 0 {
				t.Fatalf("health %+v exit %d", h, code)
			}
			time.Sleep(c.age)
			began := time.Now()
			e := startEncoder(t, dir, "-keyint", "5", "-wait", "1000")
			time.Sleep(c.run / 3)
			e.stdin.Write([]byte{17})
			time.Sleep(c.run - c.run/3)
			e.stdin.Close()
			s, code := e.finish(t, 10*time.Second)
			wall := time.Since(began)
			if code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			checkWire(t, s)
			var first, last time.Duration = -1, -1
			for _, p := range s.packets {
				if p.Config {
					continue
				}
				if first < 0 {
					first = p.PTS
				}
				last = p.PTS
			}
			if first != 0 {
				t.Errorf("first frame at %v, want 0", first)
			}
			if last > wall {
				t.Errorf("last frame at %v, after the %v the helper ran (newest frame %v old at start)\n%s", last, wall.Round(time.Millisecond), c.age, e.stderr.String())
			}
			frames, _, _ := count(s)
			if frames < 3 {
				t.Errorf("%d frames, want at least 3", frames)
			}
			r := engineJSON(t, cmd, out)
			if r.FramesPublished != c.n {
				t.Errorf("engine published %d frames, want %d", r.FramesPublished, c.n)
			}
			t.Logf("%d frames, first %v last %v over %v", frames, first, last, wall.Round(time.Millisecond))
		})
	}
}

// TestStreamReaderLeaves closes the helper's stdout, as when loupe drops the
// stream without closing stdin: the helper exits 0.
func TestStreamReaderLeaves(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	cmd, out := engine(t, built.fakeEngine, dylib, 320, 640, 120, 60, false, 0)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	enc := exec.Command(built.enc, "-ring", dir)
	enc.Stdout = pw
	var stderr bytes.Buffer
	enc.Stderr = &stderr
	stdin, err := enc.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.Start(); err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	pw.Close()
	br := bufio.NewReader(pr)
	if _, err := scrcpy.ReadStreamHeader(br); err != nil {
		t.Fatalf("header: %v\n%s", err, stderr.String())
	}
	if _, err := scrcpy.ReadPacketHeader(br); err != nil {
		t.Fatalf("packet: %v", err)
	}
	pr.Close()
	done := make(chan error, 1)
	go func() { done <- enc.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("exit after its reader left: %v\n%s", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		enc.Process.Kill()
		<-done
		t.Fatalf("still running 5 s after its reader left\n%s", stderr.String())
	}
	engineJSON(t, cmd, out)
}

// snapshot runs -snapshot and returns its stdout, stderr and exit code.
func snapshot(t *testing.T, dir string, args ...string) ([]byte, string, int) {
	t.Helper()
	cmd := exec.Command(built.enc, append([]string{"-snapshot", "-ring", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return stdout.Bytes(), stderr.String(), code
}

// patternFrame decodes a -snapshot PNG and returns the frame number of the
// fake engine's pattern it matches exactly, or -1 with what went wrong.
func patternFrame(t *testing.T, data []byte, w, h, n int) int {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Errorf("snapshot is not a PNG: %v", err)
		return -1
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Errorf("snapshot is %dx%d, want %dx%d", b.Dx(), b.Dy(), w, h)
		return -1
	}
	for i := 1; i <= n; i++ {
		if matchesPattern(img, i, w, h) {
			return i
		}
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	t.Errorf("snapshot matches no frame 1..%d: pixel (0,0) is %02x%02x%02x", n, r>>8, g>>8, b>>8)
	return -1
}

// matchesPattern says whether every pixel equals lapk_pattern(i) in
// test/pattern.h.
func matchesPattern(img image.Image, i, w, h int) bool {
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			if r>>8 != uint32(i*7)&0xff || g>>8 != uint32(y)&0xff || b>>8 != uint32(x+i)&0xff || a>>8 != 0xff {
				return false
			}
		}
	}
	return true
}

// TestSnapshot checks -snapshot's exit codes, that its PNG holds the newest
// frame pixel for pixel, and that it hands the ring on: a second snapshot and
// then a stream on a still screen both get that frame.
func TestSnapshot(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	var stdout bytes.Buffer
	usage := exec.Command(built.enc, "-snapshot")
	usage.Stdout = &stdout
	if err := usage.Run(); usage.ProcessState.ExitCode() != 2 || stdout.Len() != 0 {
		t.Errorf("-snapshot without -ring: %v, %d bytes, want exit 2 and none", err, stdout.Len())
	}
	if out, stderr, code := snapshot(t, dir); code != 4 || len(out) != 0 {
		t.Errorf("no ring: exit %d, %d bytes, want 4 and none\n%s", code, len(out), stderr)
	}

	// A texture with no frame drawn: exit 3 once -wait passes.
	cmd, eout := engine(t, built.fakeEngine, dylib, 64, 48, 0, 0, false, 1500)
	waitForRing(t, dir)
	if out, stderr, code := snapshot(t, dir, "-wait", "300"); code != 3 || len(out) != 0 {
		t.Errorf("no frame: exit %d, %d bytes, want 3 and none\n%s", code, len(out), stderr)
	}
	engineJSON(t, cmd, eout)
	exec.Command(built.enc, "-remove", "-ring", dir).Run()

	cmd, eout = engine(t, built.fakeEngine, dylib, 64, 48, 3, 60, false, 3000)
	if h, code := health(t, dir, 2*time.Second); h.State != "frames" || code != 0 {
		t.Fatalf("health %+v exit %d", h, code)
	}
	time.Sleep(200 * time.Millisecond) // the engine has stopped drawing
	for _, run := range []string{"first", "second"} {
		out, stderr, code := snapshot(t, dir)
		if code != 0 {
			t.Fatalf("%s snapshot: exit %d\n%s", run, code, stderr)
		}
		if i := patternFrame(t, out, 64, 48, 3); i != 3 {
			t.Errorf("%s snapshot: frame %d, want 3", run, i)
		}
	}
	e := startEncoder(t, dir, "-keyint", "5", "-wait", "1000")
	time.Sleep(500 * time.Millisecond)
	if out, stderr, code := snapshot(t, dir); code != 4 || len(out) != 0 {
		t.Errorf("while a stream reads: exit %d, %d bytes, want 4 and none\n%s", code, len(out), stderr)
	}
	e.stdin.Close()
	s, code := e.finish(t, 10*time.Second)
	if code != 0 {
		t.Fatalf("stream after the snapshots: exit %d\n%s", code, e.stderr.String())
	}
	if frames, _, _ := count(s); frames < 1 {
		t.Errorf("stream after the snapshots: no frame\n%s", e.stderr.String())
	}
	engineJSON(t, cmd, eout)
	if out, stderr, code := snapshot(t, dir); code != 6 || len(out) != 0 {
		t.Errorf("after the engine: exit %d, %d bytes, want 6 and none\n%s", code, len(out), stderr)
	}
}

// TestSnapshotAfterInterruptedReader kills a reader between its swap of the
// ring's middle and anything after it, using fake_engine's interrupt-reader
// mode. The next reader must get the frame the dead one took, not the one
// before it.
func TestSnapshotAfterInterruptedReader(t *testing.T) {
	build(t)
	dir, dylib := instance(t)
	// Frame 1 now, frame 2 a second later, then still.
	cmd, eout := engine(t, built.fakeEngine, dylib, 64, 48, 2, 1, false, 4000)
	waitForRing(t, dir)
	out, stderr, code := snapshot(t, dir, "-wait", "500")
	if code != 0 {
		t.Fatalf("first snapshot: exit %d\n%s", code, stderr)
	}
	if i := patternFrame(t, out, 64, 48, 2); i != 1 {
		t.Fatalf("first snapshot: frame %d, want 1", i)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if h, _ := health(t, dir, 0); h.Frames >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the engine never published frame 2")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ir, err := exec.Command(built.fakeEngine, dir, "interrupt-reader").CombinedOutput()
	if err != nil || !strings.Contains(string(ir), `"swapped":true`) {
		t.Fatalf("interrupt-reader: %v %s", err, ir)
	}
	out, stderr, code = snapshot(t, dir)
	if code != 0 {
		t.Fatalf("snapshot after the interrupted reader (%s): exit %d\n%s", strings.TrimSpace(string(ir)), code, stderr)
	}
	if i := patternFrame(t, out, 64, 48, 2); i != 2 {
		t.Errorf("snapshot after the interrupted reader (%s): frame %d, want 2", strings.TrimSpace(string(ir)), i)
	}
	engineJSON(t, cmd, eout)
}
