package android

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestApksimProfilesAreTheSixOffered(t *testing.T) {
	var ids []string
	for _, p := range ApksimProfiles() {
		ids = append(ids, p.ID)
		if p.Width <= 0 || p.Height <= 0 || p.DPI <= 0 || p.Label == "" || p.Form == "" {
			t.Errorf("profile %+v has an empty field", p)
		}
	}
	want := []string{"phone", "phone-small", "foldable", "tablet", "tv", "wear"}
	if !slices.Equal(ids, want) {
		t.Fatalf("profiles = %v, want %v", ids, want)
	}
	if _, ok := ApksimProfileByID("automotive"); ok {
		t.Error("ApksimProfileByID(automotive) found a profile loupe does not offer")
	}
	if p, ok := ApksimProfileByID("tv"); !ok || p.Width != 1920 || p.Height != 1080 {
		t.Errorf("ApksimProfileByID(tv) = %+v, %v", p, ok)
	}
}

func TestApksimPackDir(t *testing.T) {
	packs := t.TempDir()
	if got := ApksimPackDir(packs, "1.1.17205650"); got != "" {
		t.Errorf("missing pack: got %q, want empty", got)
	}
	dir := filepath.Join(packs, "1.1.17205650", "apksim")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ApksimPackDir(packs, "1.1.17205650"); got != dir {
		t.Errorf("got %q, want %q", got, dir)
	}
	for _, bad := range []string{"", "..", "../x", "a/b"} {
		if got := ApksimPackDir(packs, bad); got != "" {
			t.Errorf("version %q: got %q, want empty", bad, got)
		}
	}
}

func TestApksimOfferedProfilesDropsMissingFiles(t *testing.T) {
	pack := t.TempDir()
	cfg := filepath.Join(pack, "lib", "apksim", "config", "profiles")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"phone", "tablet"} {
		if err := os.WriteFile(filepath.Join(cfg, id+".json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, p := range ApksimOfferedProfiles(pack) {
		got = append(got, p.ID)
	}
	if !slices.Equal(got, []string{"phone", "tablet"}) {
		t.Errorf("offered = %v, want [phone tablet]", got)
	}
	if n := len(ApksimOfferedProfiles("")); n != 6 {
		t.Errorf("with no pack: %d profiles, want all 6", n)
	}
}

func testApksimStore(t *testing.T) ApksimStore {
	t.Helper()
	root := t.TempDir()
	return ApksimStore{
		ConfigDir: filepath.Join(root, "config"),
		CacheDir:  filepath.Join(root, "cache"),
		RunRoot:   filepath.Join(root, "run"),
	}
}

func TestApksimStoreCreateGetList(t *testing.T) {
	s := testApksimStore(t)
	if _, err := s.Create("Pixel", "phone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("tab", "tablet"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("pixel", "phone"); !errors.Is(err, ErrApksimExists) {
		t.Errorf("case-insensitive duplicate: err = %v, want ErrApksimExists", err)
	}
	if _, err := s.Create("x", "automotive"); err == nil {
		t.Error("unknown profile: want an error")
	}
	if !s.Exists("PIXEL") {
		t.Error("Exists(PIXEL) = false")
	}
	sim, err := s.Get("Pixel")
	if err != nil || sim.Profile != "phone" {
		t.Fatalf("Get = %+v, %v", sim, err)
	}
	if _, err := s.Get("nope"); !errors.Is(err, ErrApksimNotFound) {
		t.Errorf("Get(nope) err = %v, want ErrApksimNotFound", err)
	}
	data, err := os.ReadFile(s.ConfigPath("Pixel"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"profile": "phone"`) && !strings.Contains(string(data), `"profile":"phone"`) {
		t.Errorf("file = %s, want a profile field", data)
	}

	// A bad file is skipped, not fatal to the list.
	if err := os.WriteFile(filepath.Join(s.ConfigDir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.ConfigDir, "old.json"), []byte(`{"profile":"automotive"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sims, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, sim := range sims {
		names = append(names, sim.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Pixel", "tab"}) {
		t.Errorf("List = %v, want [Pixel tab]", names)
	}
}

func TestValidApksimName(t *testing.T) {
	for _, ok := range []string{"phone", "Pixel_9", "a-b.c", strings.Repeat("a", ApksimMaxNameLen)} {
		if err := ValidApksimName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", ".hidden", "a/b", "a b", "a\\b", strings.Repeat("a", ApksimMaxNameLen+1)} {
		if err := ValidApksimName(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestApksimStorePaths(t *testing.T) {
	s := ApksimStore{ConfigDir: "/c", CacheDir: "/k", RunRoot: "/r"}
	if got := InstanceName("phone"); got != "loupe-phone" {
		t.Errorf("InstanceName = %q", got)
	}
	if got := s.ControlSocket("phone"); got != "/r/loupe-phone/control.sock" {
		t.Errorf("ControlSocket = %q", got)
	}
	if got := s.ConfigPath("phone"); got != "/c/phone.json" {
		t.Errorf("ConfigPath = %q", got)
	}
}

func TestApksimPrepareInstanceDirIs0700AndResolved(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	s := ApksimStore{CacheDir: link}
	if err := os.MkdirAll(filepath.Join(real, "phone"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := s.PrepareInstanceDir("phone")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(real, "phone"))
	if dir != want {
		t.Errorf("dir = %q, want resolved %q", dir, want)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("mode = %v, want 0700", fi.Mode().Perm())
	}
}

func TestApksimCopyCaptureLibReplacesByRename(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), apksimCaptureName)
	if err := os.WriteFile(src, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst, err := copyCaptureLib(src, dir)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(dst) // an engine with the old copy mapped
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := os.WriteFile(src, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := copyCaptureLib(src, dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "v2" {
		t.Errorf("copy = %q, want v2", got)
	}
	buf := make([]byte, 2)
	if _, err := old.Read(buf); err != nil || string(buf) != "v1" {
		t.Errorf("old open copy reads %q, %v; want the whole v1 file", buf, err)
	}
	fi, _ := os.Stat(dst)
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", fi.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("dir holds %d entries, want only the copy", len(entries))
	}
}

func TestApksimStoreRemoveFiles(t *testing.T) {
	s := testApksimStore(t)
	if _, err := s.Create("phone", "phone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareInstanceDir("phone"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.SandboxDir("phone"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveFiles("phone"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{s.ConfigPath("phone"), s.InstanceDir("phone"), s.SandboxDir("phone")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", p)
		}
	}
	if err := s.RemoveFiles("phone"); err != nil {
		t.Errorf("second RemoveFiles: %v", err)
	}
}

func TestApksimEnv(t *testing.T) {
	base := []string{"PATH=/bin", "DROIDSIM_HEADLESS=1", "DROIDSIM_ROOT=/x", "SDL_VIDEODRIVER=cocoa", "HOME=/h"}
	env := apksimEnv(base, "/k/phone/loupe-apksim-capture.dylib", "/c/phone.json")
	want := []string{
		"PATH=/bin", "HOME=/h",
		"ANDROID_CLI_APKSIM=1", "SDL_VIDEODRIVER=dummy", "SDL_RENDER_VSYNC=0",
		"DROIDSIM_SDL2_LIB=/k/phone/loupe-apksim-capture.dylib", "DROIDSIM_CONFIG=/c/phone.json",
	}
	if !slices.Equal(env, want) {
		t.Errorf("env = %v\nwant  %v", env, want)
	}
	env = apksimEnv(base, "", "/c/phone.json")
	for _, kv := range env {
		if strings.HasPrefix(kv, "DROIDSIM_SDL2_LIB=") {
			t.Errorf("no capture library: env still has %s", kv)
		}
	}
}

func TestApksimListeningLine(t *testing.T) {
	m := apksimListeningRE.FindStringSubmatch("[droidsim] DROIDSIM-ADBD listening port=5557 serial=emulator-5556")
	if m == nil || m[1] != "5557" || m[2] != "emulator-5556" {
		t.Errorf("match = %q", m)
	}
}

func TestApksimSizeMatchesEitherOrientation(t *testing.T) {
	p, _ := ApksimProfileByID("phone")
	if !apksimSizeMatches(p, 1080, 2400) || !apksimSizeMatches(p, 2400, 1080) {
		t.Error("phone size in either orientation should match")
	}
	if apksimSizeMatches(p, 1080, 1920) {
		t.Error("1080x1920 should not match phone")
	}
}

func TestEncErrorLine(t *testing.T) {
	stderr := []byte("noise\nloupe-apksim-enc: error: first\nmore\nloupe-apksim-enc: error: ring has no frames\n")
	if got := encErrorLine(stderr); got != "loupe-apksim-enc: error: ring has no frames" {
		t.Errorf("got %q", got)
	}
	if got := encErrorLine([]byte("nothing")); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestParseOKLine(t *testing.T) {
	for line, want := range map[string]int{"OK 0": 0, "OK 12": 12} {
		if n, ok := parseOKLine(line); !ok || n != want {
			t.Errorf("%q = %d, %v", line, n, ok)
		}
	}
	for _, bad := range []string{"OK", "OK -1", "OK x", "ERR 3", "OK 99999999999"} {
		if _, ok := parseOKLine(bad); ok {
			t.Errorf("%q: want not ok", bad)
		}
	}
}

func TestApksimTailKeepsTheEnd(t *testing.T) {
	tail := &apksimTail{max: 8}
	_, _ = tail.Write([]byte("0123456789"))
	_, _ = tail.Write([]byte("ab"))
	if got := string(tail.bytes()); got != "456789ab" {
		t.Errorf("tail = %q", got)
	}
}
