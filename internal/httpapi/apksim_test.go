package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// newAPKSimServer registers one stopped apksim simulator, created in a
// temporary store. Its runtime finds no android CLI, so a boot fails at once
// without starting anything.
func newAPKSimServer(t *testing.T, name, profile string) (*Server, apksim.Store) {
	t.Helper()
	store := apksim.Store{ConfigDir: t.TempDir(), CacheDir: t.TempDir(), RunRoot: t.TempDir()}
	sim, err := store.Create(name, profile)
	if err != nil {
		t.Fatal(err)
	}
	rt := apksim.NewRuntime(apksim.RuntimeConfig{Store: store})
	a := apksim.NewTarget(rt, sim)
	m := NewManager(target.Options{})
	m.Register(a)
	t.Cleanup(m.Shutdown)
	return &Server{mgr: m, token: "secret"}, store
}

func apksimRow(t *testing.T, s *Server, id string) TargetInfo {
	t.Helper()
	for _, ti := range s.mgr.Targets(t.Context()) {
		if ti.ID == id {
			return ti
		}
	}
	t.Fatalf("%s is not listed", id)
	return TargetInfo{}
}

func TestAPKSimRow(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "tablet")
	ti := apksimRow(t, s, "apksim:pixel")
	if ti.Kind != "apksim" || ti.Label != "pixel" || ti.Profile != "tablet" {
		t.Errorf("kind %q label %q profile %q", ti.Kind, ti.Label, ti.Profile)
	}
	if ti.OS != "android" || ti.Form != "tablet" || ti.Transport != "apksim" {
		t.Errorf("os %q form %q transport %q", ti.OS, ti.Form, ti.Transport)
	}
	if !ti.BootsOnOpen || ti.Serial != "" {
		t.Errorf("stopped: bootsOnOpen %v serial %q", ti.BootsOnOpen, ti.Serial)
	}
	for _, code := range []string{"android17Only", "noPlayServices", "noCamera", "noWindowBlur", "noUIAutomator", "singleApp", "fakedServices"} {
		if !slices.Contains(ti.Limitations, code) {
			t.Errorf("limitations %v lack %s", ti.Limitations, code)
		}
	}
	if got := strings.Join(deviceActions(ti), ","); got != "delete" {
		t.Errorf("actions = %q, want delete", got)
	}
	b, err := json.Marshal(ti)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"profile":"tablet"`) || !strings.Contains(string(b), `"limitations":[`) {
		t.Errorf("json lacks profile or limitations: %s", b)
	}
}

// Every other kind leaves both new fields out of its JSON.
func TestTargetRowOmitsProfileAndLimitations(t *testing.T) {
	b, err := json.Marshal(TargetInfo{ID: "emulator-5554", Kind: "emulator"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "profile") || strings.Contains(string(b), "limitations") {
		t.Errorf("json = %s", b)
	}
}

func TestAPKSimRanksWithEmulators(t *testing.T) {
	if kindRank(string(target.KindAPKSim)) != kindRank(string(target.KindEmulator)) {
		t.Errorf("apksim rank %d, emulator rank %d", kindRank(string(target.KindAPKSim)), kindRank(string(target.KindEmulator)))
	}
}

func TestAPKSimDeviceActions(t *testing.T) {
	for _, c := range []struct {
		ti   TargetInfo
		want string
	}{
		{TargetInfo{ID: "apksim:pixel", Available: true, BootsOnOpen: true}, "delete"},
		{TargetInfo{ID: "apksim:pixel", Available: true}, "shutdown,delete"},
		{TargetInfo{ID: "apksim:pixel", Available: false}, ""},
	} {
		if got := strings.Join(deviceActions(c.ti), ","); got != c.want {
			t.Errorf("%+v: got %q want %q", c.ti, got, c.want)
		}
	}
	running := TargetInfo{ID: "apksim:pixel", Available: true}
	for _, action := range []string{"reset", "save"} {
		if lifeAllowed(running, action) {
			t.Errorf("%s allowed on an apksim simulator", action)
		}
	}
}

// A launch with only a package gets past CheckLaunch: Launch reads the
// launcher activity from packages.json. This simulator is stopped, so it
// fails as not running, not as unsupported.
func TestAPKSimLaunchPackageOnly(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodPost, "/api/input?target=apksim:pixel", `{"action":"launch","package":"com.example.app"}`, nil)
	if w.Code == http.StatusNotImplemented || w.Code == http.StatusBadRequest || !strings.Contains(w.Body.String(), "not running") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	w = serveOn(s, http.MethodPost, "/api/input?target=apksim:pixel", `{"action":"launch","package":"not a package","activity":".Main"}`, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad name: status = %d: %s", w.Code, w.Body)
	}
}

// A stopped simulator answers /api/app with 502, as a stopped AVD does.
func TestAPKSimAppStopped(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodGet, "/api/app?target=apksim:pixel", "", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "not running") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

// /api/apps reads the sandbox's packages.json, so it answers with the
// simulator stopped: sorted by package, without the framework package.
func TestAPKSimApps(t *testing.T) {
	s, store := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodGet, "/api/apps?target=apksim:pixel", "", nil)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"apps":[]}` {
		t.Fatalf("no packages.json: status = %d: %s", w.Code, w.Body)
	}

	dir := filepath.Join(store.SandboxDir("pixel"), "data", "system")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkgs := `{"version":1,"packages":[
		{"packageName":"run.handset.porchlight","versionCode":1,"versionName":"1.0","label":"Porchlight",
		 "activities":[{"name":"run.handset.porchlight.MainActivity","main":true,"launcher":true}]},
		{"packageName":"android","activities":[]},
		{"packageName":"com.example.lib","activities":[]}]}`
	if err := os.WriteFile(filepath.Join(dir, "packages.json"), []byte(pkgs), 0o644); err != nil {
		t.Fatal(err)
	}
	w = serveOn(s, http.MethodGet, "/api/apps?target=apksim:pixel", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var got AppsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []target.InstalledApp{
		{Package: "com.example.lib"},
		{Package: "run.handset.porchlight", Label: "Porchlight", VersionName: "1.0", VersionCode: 1, Launchable: true},
	}
	if !slices.Equal(got.Apps, want) {
		t.Errorf("apps = %+v, want %+v", got.Apps, want)
	}
}

// The boot endpoint takes an apksim simulator. With no android CLI the boot
// itself fails, which shows it got past the check that refuses other kinds.
func TestAPKSimBootReachesTheRuntime(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodPost, "/api/devices/boot?target=apksim:pixel&wait=5s", "", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "android CLI was not found") {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	w = serveOn(s, http.MethodGet, "/api/devices/boot?target=apksim:pixel", "", nil)
	var bs target.BootStatus
	if err := json.Unmarshal(w.Body.Bytes(), &bs); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status = %d err %v: %s", w.Code, err, w.Body)
	}
	if bs.State != "stopped" || !strings.Contains(bs.LastError, "android CLI was not found") {
		t.Errorf("boot status = %+v", bs)
	}
	if ti := apksimRow(t, s, "apksim:pixel"); !strings.Contains(ti.LastError, "android CLI was not found") {
		t.Errorf("row lastError = %q", ti.LastError)
	}
}

func TestAPKSimShutdownWhileStoppedIsRefused(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodPost, "/api/devices/shutdown?target=apksim:pixel", "", nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

func TestAPKSimDeleteRemovesItsFileAndRow(t *testing.T) {
	s, store := newAPKSimServer(t, "pixel", "phone")
	w := serveOn(s, http.MethodDelete, "/api/devices?target=apksim:pixel", "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if s.mgr.Registered("apksim:pixel") {
		t.Error("still registered after delete")
	}
	if store.Exists("pixel") {
		t.Error("simulator file still there after delete")
	}
}

// Each call docs/agent-api.md lists as one an apksim simulator cannot make is
// refused before anything boots it: none of these may come back as the
// runtime's "android CLI was not found".
func TestAPKSimUnsupportedCallsAreRefusedBeforeABoot(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"long press", http.MethodPost, "/api/input", `{"action":"longPress","x":10,"y":10}`, http.StatusNotImplemented},
		{"pinch", http.MethodPost, "/api/input", `{"action":"pinch","x":10,"y":10,"scale":2}`, http.StatusNotImplemented},
		{"rotate", http.MethodPost, "/api/input", `{"action":"rotate"}`, http.StatusNotImplemented},
		{"terminate", http.MethodPost, "/api/input", `{"action":"terminate","package":"com.example.app"}`, http.StatusNotImplemented},
		{"open URL", http.MethodPost, "/api/input", `{"action":"openURL","url":"https://example.com"}`, http.StatusNotImplemented},
		{"modifier key", http.MethodPost, "/api/input", `{"action":"key","keycode":29,"modifiers":["ctrl"]}`, http.StatusNotImplemented},
		{"clipboard", http.MethodGet, "/api/clipboard", "", http.StatusNotImplemented},
		{"uninstall", http.MethodDelete, "/api/install", "", http.StatusNotImplemented},
	}
	for _, c := range cases {
		path := c.path + "?target=apksim:pixel"
		if c.name == "uninstall" {
			path += "&package=com.example.app"
		}
		w := serveOn(s, c.method, path, c.body, nil)
		if w.Code != c.want || strings.Contains(w.Body.String(), "CLI was not found") {
			t.Errorf("%s: status = %d %s; want %d without a boot", c.name, w.Code, w.Body, c.want)
			continue
		}
	}
}

// The boot handler sends a second wait=0 to the background only when the
// target it looked up reports an unfinished boot. An apksim simulator that
// runs but still waits for adb is one, so its row must reach the handler as
// a bootUnfinisher.
func TestAPKSimTargetReportsAnUnfinishedBoot(t *testing.T) {
	s, _ := newAPKSimServer(t, "pixel", "phone")
	tg, ok := s.mgr.TargetContext(t.Context(), "apksim:pixel")
	if !ok {
		t.Fatal("apksim:pixel is not registered")
	}
	bu, ok := tg.(bootUnfinisher)
	if !ok {
		t.Fatalf("%T is not a bootUnfinisher", tg)
	}
	if bu.BootUnfinished() {
		t.Error("a stopped simulator reports an unfinished boot")
	}
}
