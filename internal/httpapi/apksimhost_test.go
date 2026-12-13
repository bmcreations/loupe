package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// apksimHostEnv is a server with an apksim host on a temporary store. Its
// work runs inline, it adopts nothing, and offered stands for the android
// CLI's apksim support.
type apksimHostEnv struct {
	s       *Server
	store   android.ApksimStore
	offered atomic.Bool
	adopts  atomic.Int32
}

func newAPKSimHostEnv(t *testing.T, names ...string) *apksimHostEnv {
	t.Helper()
	e := &apksimHostEnv{store: android.ApksimStore{ConfigDir: t.TempDir(), CacheDir: t.TempDir(), RunRoot: t.TempDir()}}
	e.offered.Store(true)
	for _, n := range names {
		if _, err := e.store.Create(n, "phone"); err != nil {
			t.Fatal(err)
		}
	}
	rt := android.NewApksimRuntime(android.ApksimRuntimeConfig{Store: e.store})
	h := NewAPKSimHost(t.Context(), rt, e.offered.Load, nil)
	h.spawn = func(f func()) { f() }
	h.adopt = func(context.Context) ([]string, error) { e.adopts.Add(1); return nil, nil }
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	e.s = &Server{mgr: m, token: "secret", claims: newClaimBook(nil)}
	e.s.SetAPKSimHost(h)
	return e
}

// ids lists the apksim rows, sorted: the manager lists them in map order.
func (e *apksimHostEnv) ids() []string {
	ids := e.s.mgr.APKSimIDs()
	slices.Sort(ids)
	return ids
}

func deviceOptions(t *testing.T, s *Server) (int, DeviceOptionsResponse) {
	t.Helper()
	w := serveOn(s, http.MethodGet, "/api/devices/options", "", nil)
	var o DeviceOptionsResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &o); err != nil {
			t.Fatalf("decode %s: %v", w.Body, err)
		}
	}
	return w.Code, o
}

func TestAPKSimOptionsFollowTheSetting(t *testing.T) {
	e := newAPKSimHostEnv(t, "Pixel")
	// Off, and with nothing else that creates devices, there are no options.
	if code, _ := deviceOptions(t, e.s); code != http.StatusNotFound {
		t.Fatalf("off: status = %d, want 404", code)
	}
	e.s.SetAPKSim(true)
	code, o := deviceOptions(t, e.s)
	if code != http.StatusOK || len(o.Platforms) != 1 {
		t.Fatalf("on: status = %d platforms = %+v", code, o.Platforms)
	}
	p := o.Platforms[0]
	if p.ID != "apksim" || p.Label != "Android Simulator (apksim)" || p.NameRule != android.ApksimNameRule {
		t.Errorf("platform = %+v", p)
	}
	if len(p.OS) != 1 || p.OS[0] != (DeviceOS{ID: "37", Label: "Android 17", Detail: "API 37"}) {
		t.Errorf("os = %+v", p.OS)
	}
	var ids []string
	for _, d := range p.Devices {
		ids = append(ids, d.ID+"/"+d.Group+"/"+d.Size)
	}
	want := []string{"phone/phone/1080 × 2400", "phone-small/phone/720 × 1280", "foldable/foldable/2208 × 1840", "tablet/tablet/2560 × 1600", "tv/tv/1920 × 1080", "wear/wear/454 × 454"}
	if !slices.Equal(ids, want) {
		t.Errorf("devices = %q, want %q", ids, want)
	}
	if p.Pairs != nil {
		t.Errorf("pairs = %v, want none", p.Pairs)
	}
	if got := o.ExistingNames["apksim"]; !slices.Equal(got, []string{"Pixel"}) {
		t.Errorf("existingNames.apksim = %q", got)
	}
	// The CLI without apksim support offers nothing again.
	e.offered.Store(false)
	if code, _ := deviceOptions(t, e.s); code != http.StatusNotFound {
		t.Errorf("not offered: status = %d, want 404", code)
	}
}

func TestAPKSimSettingListsAndUnlistsRows(t *testing.T) {
	e := newAPKSimHostEnv(t, "a", "b")
	if len(e.ids()) != 0 {
		t.Fatalf("listed while off: %q", e.ids())
	}
	e.s.SetAPKSim(true)
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a", "apksim:b"}) {
		t.Fatalf("on: rows = %q", got)
	}
	if e.adopts.Load() != 1 {
		t.Errorf("adopted %d times, want 1", e.adopts.Load())
	}
	if _, _, err := e.s.claims.take("apksim:a", "claude", "s1", ""); err != nil {
		t.Fatal(err)
	}
	e.s.SetAPKSim(false)
	if len(e.ids()) != 0 {
		t.Errorf("still listed after off: %q", e.ids())
	}
	if e.s.claims.has("apksim:a") {
		t.Error("the claim survived the setting going off")
	}
	if !e.store.Exists("a") || !e.store.Exists("b") {
		t.Error("turning the setting off removed a simulator file")
	}
	// The runtime refuses boots while off.
	if err := e.s.apksim.rt.Process("a").Boot(t.Context()); err != android.ErrApksimOff {
		t.Errorf("boot while off = %v", err)
	}
	e.s.SetAPKSim(true)
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a", "apksim:b"}) {
		t.Errorf("on again: rows = %q", got)
	}
	if e.adopts.Load() != 2 {
		t.Errorf("adopted %d times after on, off, on; want 2", e.adopts.Load())
	}
}

// Rows list only while the CLI supports apksim; an install that adds it
// lists them through SyncAPKSim.
func TestAPKSimRowsWaitForTheCLI(t *testing.T) {
	e := newAPKSimHostEnv(t, "a")
	e.offered.Store(false)
	e.s.SetAPKSim(true)
	if len(e.ids()) != 0 {
		t.Fatalf("listed without CLI support: %q", e.ids())
	}
	e.offered.Store(true)
	e.s.SyncAPKSim()
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a"}) {
		t.Errorf("after the install: rows = %q", got)
	}
}

func TestAPKSimTargetContextRescans(t *testing.T) {
	e := newAPKSimHostEnv(t)
	e.s.SetAPKSim(true)
	if _, err := e.store.Create("late", "tv"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.s.mgr.TargetContext(t.Context(), "apksim:late"); !ok {
		t.Fatal("a simulator file written after the listing did not resolve")
	}
	e.s.SetAPKSim(false)
	if _, ok := e.s.mgr.TargetContext(t.Context(), "apksim:late"); ok {
		t.Error("resolved with the setting off")
	}
}

func postAPKSim(s *Server, body string) *testResponse {
	w := serveOn(s, http.MethodPost, "/api/devices", body, map[string]string{"Content-Type": "application/json"})
	return &testResponse{code: w.Code, body: w.Body.String()}
}

type testResponse struct {
	code int
	body string
}

func TestAPKSimCreate(t *testing.T) {
	e := newAPKSimHostEnv(t)
	e.s.SetAPKSim(true)
	r := postAPKSim(e.s, `{"platform":"apksim","os":"37","device":"wear","name":"Watch_API_37"}`)
	if r.code != http.StatusAccepted || !strings.Contains(r.body, `"id":"apksim:Watch_API_37"`) {
		t.Fatalf("create = %d %s", r.code, r.body)
	}
	if !e.store.Exists("Watch_API_37") || !slices.Equal(e.ids(), []string{"apksim:Watch_API_37"}) {
		t.Fatalf("file %v rows %q", e.store.Exists("Watch_API_37"), e.ids())
	}
	ti := apksimRow(t, e.s, "apksim:Watch_API_37")
	if !ti.BootsOnOpen || ti.Profile != "wear" {
		t.Errorf("row = %+v", ti)
	}
	// The same name in another case is taken.
	r = postAPKSim(e.s, `{"platform":"apksim","os":"37","device":"phone","name":"watch_api_37"}`)
	if r.code != http.StatusConflict || !strings.Contains(r.body, ErrCodeAVDExists) {
		t.Errorf("duplicate = %d %s", r.code, r.body)
	}
	for _, body := range []string{
		`{"platform":"apksim","os":"36","device":"phone","name":"x"}`,
		`{"platform":"apksim","os":"37","device":"pixel_9","name":"x"}`,
		`{"platform":"apksim","os":"37","device":"phone","name":"no spaces"}`,
		`{"platform":"apksim","os":"37","device":"phone","name":"` + strings.Repeat("x", 59) + `"}`,
	} {
		if r := postAPKSim(e.s, body); r.code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", body, r.code, r.body)
		}
	}
	// Deleting it goes through the usual device route.
	w := serveOn(e.s, http.MethodDelete, "/api/devices?target=apksim:Watch_API_37", "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if e.store.Exists("Watch_API_37") || len(e.ids()) != 0 {
		t.Errorf("after delete: file %v rows %q", e.store.Exists("Watch_API_37"), e.ids())
	}
}

func TestAPKSimCreateWhileNotOffered(t *testing.T) {
	e := newAPKSimHostEnv(t)
	body := `{"platform":"apksim","os":"37","device":"phone","name":"x"}`
	r := postAPKSim(e.s, body)
	if r.code != http.StatusBadRequest || !strings.Contains(r.body, `unknown platform \"apksim\"`) {
		t.Errorf("off: %d %s", r.code, r.body)
	}
	e.s.SetAPKSim(true)
	e.offered.Store(false)
	r = postAPKSim(e.s, body)
	if r.code != http.StatusBadRequest || !strings.Contains(r.body, `unknown platform \"apksim\"`) {
		t.Errorf("not offered: %d %s", r.code, r.body)
	}
	if e.store.Exists("x") {
		t.Error("a refused create wrote a file")
	}
}

// An install or upgrade calls Changed once it has ended, with the step
// already cleared, so a rescan it starts sees the new CLI.
func TestAndroidToolsChangedAfterAnUpgrade(t *testing.T) {
	e := toolsWithVersions(t)
	var mu sync.Mutex
	var steps []string
	e.tools.cfg.Changed = func() {
		mu.Lock()
		steps = append(steps, androidStatusStep(e.tools))
		mu.Unlock()
	}
	if rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(steps) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(steps, []string{""}) {
		t.Errorf("Changed saw steps %q, want one call after the step cleared", steps)
	}
}

// The adoption hook runs after every adoption pass, one that adopted some
// engines and failed on others included, and not while the host's lock is
// held: it replays adb's listing, which takes the device sync's and the
// manager's locks.
func TestAPKSimAdoptionRunsTheHookAfterAdopting(t *testing.T) {
	cases := []struct {
		name  string
		names []string
		err   error
	}{
		{name: "adopted", names: []string{"a"}},
		{name: "some failed", names: []string{"a"}, err: errors.New("b does not answer ping")},
		{name: "none", names: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAPKSimHostEnv(t, "a", "b")
			adopted := false
			e.s.apksim.adopt = func(context.Context) ([]string, error) { adopted = true; return c.names, c.err }
			var calls int
			var rows []string
			e.s.apksim.OnAdopt(func() {
				calls++
				if !adopted {
					t.Error("hook ran before adoption")
				}
				rows = e.ids()
				slices.Sort(rows)
				if !e.s.apksim.mu.TryLock() {
					t.Error("hook ran with the host's lock held")
				} else {
					e.s.apksim.mu.Unlock()
				}
			})
			e.s.SetAPKSim(true)
			if calls != 1 {
				t.Fatalf("hook ran %d times, want 1", calls)
			}
			if !slices.Equal(rows, []string{"apksim:a", "apksim:b"}) {
				t.Errorf("rows when the hook ran = %q, want both", rows)
			}
			// A later sync does not adopt again, so it does not replay.
			e.s.SyncAPKSim()
			if calls != 1 {
				t.Errorf("hook ran %d times after a second sync, want 1", calls)
			}
		})
	}
}

func apksimRowLimits(t *testing.T, e *apksimHostEnv) []string {
	t.Helper()
	ids := e.ids()
	if len(ids) != 1 {
		t.Fatalf("rows = %q, want one", ids)
	}
	tg, ok := e.s.mgr.Target(ids[0])
	if !ok {
		t.Fatalf("row %s does not resolve", ids[0])
	}
	return tg.(*android.APKSim).Limitations()
}

// The helper files are checked when the setting comes on, before the rows
// list, so a missing helper shows as noVideo without a boot, and restoring it
// clears noVideo at the next off and on.
func TestAPKSimSettingChecksTheVideoFiles(t *testing.T) {
	dir := t.TempDir()
	enc := filepath.Join(dir, "loupe-apksim-enc")
	capLib := filepath.Join(dir, "loupe-apksim-capture.dylib")
	t.Setenv("LOUPE_APKSIM_ENC", enc)
	t.Setenv("LOUPE_APKSIM_CAPTURE", capLib)
	if err := os.WriteFile(capLib, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e := newAPKSimHostEnv(t, "Pixel")

	e.s.SetAPKSim(true)
	if got := apksimRowLimits(t, e); !slices.Contains(got, android.LimitNoVideo) {
		t.Fatalf("encoder missing: limitations = %q, want %s", got, android.LimitNoVideo)
	}

	script := "#!/bin/sh\ncase \"$1\" in -caps) printf 'health remove snapshot\\n' ;; esac\nexit 0\n"
	if err := os.WriteFile(enc, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.s.SetAPKSim(false)
	e.s.SetAPKSim(true)
	if got := apksimRowLimits(t, e); slices.Contains(got, android.LimitNoVideo) {
		t.Fatalf("encoder restored: limitations = %q, want no %s", got, android.LimitNoVideo)
	}
}

// A rescan that finds the CLI no longer supports apksim, after a downgrade,
// unlists the rows and refuses boots, as turning the setting off does.
// Support coming back lists them again.
func TestAPKSimDowngradeUnlistsRows(t *testing.T) {
	e := newAPKSimHostEnv(t, "a")
	e.s.SetAPKSim(true)
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a"}) {
		t.Fatalf("on: rows = %q", got)
	}
	if _, _, err := e.s.claims.take("apksim:a", "claude", "s1", ""); err != nil {
		t.Fatal(err)
	}
	e.offered.Store(false)
	e.s.SyncAPKSim()
	if got := e.ids(); len(got) != 0 {
		t.Errorf("after the downgrade: rows = %q", got)
	}
	if e.s.claims.has("apksim:a") {
		t.Error("the claim survived the downgrade")
	}
	if err := e.s.apksim.rt.Process("a").Boot(t.Context()); err != android.ErrApksimOff {
		t.Errorf("boot after the downgrade = %v, want ErrApksimOff", err)
	}
	e.offered.Store(true)
	e.s.SyncAPKSim()
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a"}) {
		t.Errorf("support back: rows = %q", got)
	}
}

// While support is not known yet, a probe running or an install in
// progress, a rescan leaves the rows as they are.
func TestAPKSimUnknownSupportKeepsRows(t *testing.T) {
	e := newAPKSimHostEnv(t, "a")
	e.s.SetAPKSim(true)
	e.s.apksim.support = func() (bool, bool) { return false, false }
	e.s.SyncAPKSim()
	if got := e.ids(); !slices.Equal(got, []string{"apksim:a"}) {
		t.Errorf("support unknown: rows = %q, want them kept", got)
	}
}
