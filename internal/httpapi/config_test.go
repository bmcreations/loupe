package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/clipshare"
	"github.com/bmcreations/loupe/internal/config"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
)

// newTestStore builds a store over a throwaway file.
func newTestStore(t *testing.T, pinned ...string) (*ConfigStore, *[]config.Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	pin := make(map[string]bool, len(pinned))
	for _, p := range pinned {
		pin[p] = true
	}
	var mu sync.Mutex
	applied := []config.Config{}
	st := NewConfigStore(path, config.Default(), pin, config.Default(), func(c config.Config) {
		mu.Lock()
		defer mu.Unlock()
		applied = append(applied, c)
	})
	return st, &applied
}

// putConfig sends a patch and fails the test if it is rejected.
func putConfig(t *testing.T, st *ConfigStore, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	rec := serveConfig(t, st, http.MethodPut, body)
	if rec.Code != http.StatusOK {
		return rec, fmt.Errorf("status %d: %s", rec.Code, rec.Body.String())
	}
	return rec, nil
}

func serveConfig(t *testing.T, st *ConfigStore, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{cfg: st}
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, "/api/config", nil)
	} else {
		r = httptest.NewRequest(method, "/api/config", strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	s.handleConfig(w, r)
	return w
}

func TestConfigGetReportsSourceAndApplies(t *testing.T) {
	st, _ := newTestStore(t, "maxFps")

	w := serveConfig(t, st, http.MethodGet, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var got ConfigResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}

	byName := map[string]configField{}
	for _, f := range got.Fields {
		byName[f.Name] = f
	}

	// A flag-pinned setting must say so, or the app will write it to the file
	// and report success while the running server keeps ignoring it.
	if f := byName["maxFps"]; f.Source != "flag" || !f.Pinned {
		t.Errorf("maxFps source = %q pinned = %v, want flag/true", f.Source, f.Pinned)
	}
	if f := byName["maxSize"]; f.Source != "default" || f.Pinned {
		t.Errorf("maxSize source = %q pinned = %v, want default/false", f.Source, f.Pinned)
	}
	if f := byName["maxFps"]; f.Applies != config.AppliesNextSession {
		t.Errorf("maxFps applies = %q, want live", f.Applies)
	}
	if f := byName["addr"]; f.Applies != config.AppliesRestart {
		t.Errorf("addr applies = %q, want restart", f.Applies)
	}
	if got.Path == "" {
		t.Error("path is empty; the UI has nothing to show the user")
	}
}

func TestConfigPutPersistsAndAppliesNextSession(t *testing.T) {
	st, applied := newTestStore(t)

	w := serveConfig(t, st, http.MethodPut, `{"maxSize":720}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", w.Code, w.Body.String())
	}

	var got PutResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Changed) != 1 || got.Changed[0] != "maxSize" {
		t.Errorf("changed = %v, want [maxSize]", got.Changed)
	}
	if len(got.RestartRequired) != 0 {
		t.Errorf("restartRequired = %v, want none", got.RestartRequired)
	}
	if len(*applied) != 1 || (*applied)[0].MaxSize != 720 {
		t.Errorf("applied = %+v, want one call with MaxSize 720", *applied)
	}

	// It has to survive a restart, which means it has to be on disk.
	on, _, err := config.Load(st.Path())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if on.MaxSize != 720 {
		t.Errorf("persisted MaxSize = %d, want 720", on.MaxSize)
	}
}

func TestConfigPutReportsRestartRequired(t *testing.T) {
	st, _ := newTestStore(t)

	w := serveConfig(t, st, http.MethodPut, `{"addr":":9999"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", w.Code, w.Body.String())
	}
	var got PutResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.RestartRequired) != 1 || got.RestartRequired[0] != "addr" {
		t.Errorf("restartRequired = %v, want [addr]", got.RestartRequired)
	}
}

func TestConfigPutReportsFlagPinnedSettings(t *testing.T) {
	st, _ := newTestStore(t, "maxFps")

	w := serveConfig(t, st, http.MethodPut, `{"maxFps":30}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", w.Code, w.Body.String())
	}
	var got PutResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)

	// Written to the file, but a command-line flag still wins at runtime. If
	// this is silent the UI shows 30 and the device keeps running at 60.
	if len(got.Pinned) != 1 || got.Pinned[0] != "maxFps" {
		t.Errorf("pinned = %v, want [maxFps]", got.Pinned)
	}
}

func TestConfigPutRejectsUnknownAndInvalid(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"unknown key", `{"maxFsp":30}`},
		{"out of range", `{"maxFps":900}`},
		{"bad codec", `{"videoCodec":"vp9"}`},
		{"malformed", `{`},
		{"ancestors as CSV", `{"embedAncestors":"vscode-webview:"}`},
		{"ancestors null", `{"embedAncestors":null}`},
		{"any https ancestor", `{"embedAncestors":["https:"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, applied := newTestStore(t)
			w := serveConfig(t, st, http.MethodPut, tc.body)
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", w.Code)
			}
			if len(*applied) != 0 {
				t.Errorf("applied %d changes on a rejected request", len(*applied))
			}
			if _, err := os.Stat(st.Path()); err == nil {
				t.Error("wrote the config file on a rejected request")
			}
		})
	}
}

func TestConfigRejectsOtherMethods(t *testing.T) {
	st, _ := newTestStore(t)
	w := serveConfig(t, st, http.MethodPost, `{}`)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", w.Code)
	}
}

func TestManagerOptionsAreReplaceable(t *testing.T) {
	m := NewManager(target.Options{MaxFPS: 60})
	if got := m.Options().MaxFPS; got != 60 {
		t.Fatalf("MaxFPS = %d, want 60", got)
	}
	m.SetOptions(target.Options{MaxFPS: 30})
	if got := m.Options().MaxFPS; got != 30 {
		t.Errorf("MaxFPS = %d, want 30", got)
	}
}

// stubTarget opens instantly. Each stream gets its own frame channel, closed
// on Close, because Acquire's optimistic-open race means most of these streams
// are closed immediately and a pump blocked on a channel that never closes
// would deadlock the teardown.
type stubTarget struct{}

func (s *stubTarget) ID() string        { return "stub" }
func (s *stubTarget) Kind() target.Kind { return target.KindSynthetic }
func (s *stubTarget) Label() string     { return "stub" }
func (s *stubTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	return &stubStream{frames: make(chan target.Frame)}, nil
}

type stubStream struct {
	frames chan target.Frame
	once   sync.Once
}

func (s *stubStream) Meta() target.Meta           { return target.Meta{Width: 100, Height: 100} }
func (s *stubStream) Frames() <-chan target.Frame { return s.frames }
func (s *stubStream) Touch(target.Touch) error    { return target.ErrNoControl }
func (s *stubStream) Scroll(target.Scroll) error  { return target.ErrNoControl }
func (s *stubStream) Key(target.Key) error        { return target.ErrNoControl }
func (s *stubStream) RequestKeyframe() error      { return nil }
func (s *stubStream) Err() error                  { return nil }
func (s *stubStream) Close() error                { s.once.Do(func() { close(s.frames) }); return nil }

// TestSetOptionsRacesWithAcquire is the test that matters for the lock, and it
// only means anything under -race. Acquire deliberately drops the mutex before
// opening a session, because launching scrcpy takes hundreds of milliseconds
// and must not block the targets listing. That makes the options it hands to
// session.Open a read that has to happen before the unlock, and no
// single-goroutine test can tell the difference.
func TestSetOptionsRacesWithAcquire(t *testing.T) {
	m := NewManager(target.Options{MaxFPS: 60})
	m.Register(&stubTarget{})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			m.SetOptions(target.Options{MaxFPS: 30 + i})
		}(i)
		go func() {
			defer wg.Done()
			s, err := m.Acquire(context.Background(), "stub")
			if err == nil {
				_ = s.Close()
			}
		}()
	}
	wg.Wait()
}

func TestPinnedFieldReportsTheValueActuallyInForce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	// The file says 720. The command line said 1080 and wins for the life of
	// the process. A UI that renders the file value shows a number the server
	// is not using, which is the silent failure this whole path exists to stop.
	onDisk := config.Default()
	onDisk.MaxSize = 720
	if err := config.Save(path, onDisk); err != nil {
		t.Fatal(err)
	}
	inForce := config.Default()
	inForce.MaxSize = 1080

	st := NewConfigStore(path, onDisk, map[string]bool{"maxSize": true}, inForce, func(config.Config) {})
	rec := serveConfig(t, st, http.MethodGet, "")

	var got ConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, f := range got.Fields {
		if f.Name != "maxSize" {
			continue
		}
		if f.Value != float64(1080) {
			t.Errorf("value = %v, want 1080 (the flag is in force)", f.Value)
		}
		if f.FileValue != float64(720) {
			t.Errorf("fileValue = %v, want 720 (what is persisted)", f.FileValue)
		}
		return
	}
	t.Fatal("maxSize missing from the response")
}

func TestUnpinnedFieldReportsTheSameValueTwice(t *testing.T) {
	st, _ := newTestStore(t)
	if _, err := putConfig(t, st, `{"maxFps":30}`); err != nil {
		t.Fatal(err)
	}

	rec := serveConfig(t, st, http.MethodGet, "")
	var got ConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, f := range got.Fields {
		if f.Name != "maxFps" {
			continue
		}
		// Nothing pins it, so what is on disk is what is in force.
		if f.Value != float64(30) || f.FileValue != float64(30) {
			t.Errorf("value = %v, fileValue = %v, want both 30", f.Value, f.FileValue)
		}
		return
	}
	t.Fatal("maxFps missing from the response")
}

// newPinnedStore builds a store the way main does: the file's configuration,
// the flags that pin settings, and what the process started with.
func newPinnedStore(t *testing.T, onDisk, inForce config.Config, pinned ...string) (*ConfigStore, *[]config.Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, onDisk); err != nil {
		t.Fatal(err)
	}
	pin := map[string]bool{}
	for _, p := range pinned {
		pin[p] = true
	}
	applied := []config.Config{}
	st := NewConfigStore(path, onDisk, pin, inForce, func(c config.Config) { applied = append(applied, c) })
	return st, &applied
}

// assertGetMatchesApplied fails when GET reports a value other than the one
// the last PUT handed to the running server.
func assertGetMatchesApplied(t *testing.T, st *ConfigStore, applied config.Config) {
	t.Helper()
	var got ConfigResponse
	if err := json.Unmarshal(serveConfig(t, st, http.MethodGet, "").Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := applied.Values()
	for _, f := range got.Fields {
		if f.Name == "feedbackRelay" {
			continue // Value is the resolved relay state, not the setting.
		}
		// A list has to go through JSON too, to be the type GET gave.
		var w any
		if b, err := json.Marshal(want[f.Name]); err != nil || json.Unmarshal(b, &w) != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
		if !reflect.DeepEqual(f.Value, w) {
			t.Errorf("GET %s value = %v, applied %v", f.Name, f.Value, want[f.Name])
		}
	}
}

// A PUT persists the file, but a flag pins its setting for the life of the
// process: the running server must keep the flag's value, either way round.
func TestConfigPutKeepsPinnedSettingInForce(t *testing.T) {
	for _, flagValue := range []bool{true, false} {
		t.Run(fmt.Sprintf("apksim=%v", flagValue), func(t *testing.T) {
			onDisk := config.Default()
			onDisk.APKSim = flagValue
			st, applied := newPinnedStore(t, onDisk, onDisk, "apksim")

			body := fmt.Sprintf(`{"apksim":%v,"maxFps":30}`, !flagValue)
			rec, err := putConfig(t, st, body)
			if err != nil {
				t.Fatal(err)
			}
			var resp PutResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(resp.Pinned) != 1 || resp.Pinned[0] != "apksim" {
				t.Errorf("pinned = %v, want [apksim]", resp.Pinned)
			}
			for _, f := range resp.Fields {
				if f.Name == "apksim" && (f.Value != flagValue || f.FileValue != !flagValue) {
					t.Errorf("PUT apksim value = %v fileValue = %v, want %v/%v", f.Value, f.FileValue, flagValue, !flagValue)
				}
			}
			if len(*applied) != 1 {
				t.Fatalf("applied %d times, want 1", len(*applied))
			}
			got := (*applied)[0]
			if got.APKSim != flagValue {
				t.Errorf("applied APKSim = %v, want %v (the flag)", got.APKSim, flagValue)
			}
			if got.MaxFPS != 30 {
				t.Errorf("applied MaxFPS = %d, want 30 (unpinned)", got.MaxFPS)
			}
			// The file still takes the write, so a later start without the
			// flag uses it.
			saved, _, err := config.Load(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			if saved.APKSim != !flagValue || saved.MaxFPS != 30 {
				t.Errorf("saved apksim = %v maxFps = %d, want %v/30", saved.APKSim, saved.MaxFPS, !flagValue)
			}
			assertGetMatchesApplied(t, st, got)
		})
	}
}

// Saving one setting must not undo a flag on another: -emulator-pause 0 and
// -emulator-shutdown 0 hold while the file keeps its defaults.
func TestConfigPutLeavesOtherFlagOverridesAlone(t *testing.T) {
	onDisk := config.Default()
	inForce := onDisk
	inForce.EmulatorPauseSec = 0
	inForce.EmulatorShutdownSec = 0
	st, applied := newPinnedStore(t, onDisk, inForce, "emulatorPauseSec", "emulatorShutdownSec")

	if _, err := putConfig(t, st, `{"apksim":true}`); err != nil {
		t.Fatal(err)
	}
	if len(*applied) != 1 {
		t.Fatalf("applied %d times, want 1", len(*applied))
	}
	got := (*applied)[0]
	if !got.APKSim {
		t.Error("applied APKSim = false, want true (unpinned, just saved)")
	}
	if got.EmulatorPauseSec != 0 || got.EmulatorShutdownSec != 0 {
		t.Errorf("applied pause = %d shutdown = %d, want 0/0 (the flags)", got.EmulatorPauseSec, got.EmulatorShutdownSec)
	}
	saved, _, err := config.Load(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	def := config.Default()
	if saved.EmulatorPauseSec != def.EmulatorPauseSec || saved.EmulatorShutdownSec != def.EmulatorShutdownSec || !saved.APKSim {
		t.Errorf("saved pause = %d shutdown = %d apksim = %v, want %d/%d/true",
			saved.EmulatorPauseSec, saved.EmulatorShutdownSec, saved.APKSim, def.EmulatorPauseSec, def.EmulatorShutdownSec)
	}
	assertGetMatchesApplied(t, st, got)
}

// Working out what is in force must not write the flag's value into the file's
// copy: feedbackRelay is a pointer, so an overlay that shares it would.
func TestConfigPinnedPointerSettingLeavesTheFileValue(t *testing.T) {
	onDisk := config.Default()
	onDisk.FeedbackRelay = boolPtr(false)
	inForce := onDisk
	inForce.FeedbackRelay = boolPtr(true)
	st, _ := newPinnedStore(t, onDisk, inForce, "feedbackRelay")

	serveConfig(t, st, http.MethodGet, "")
	rec, err := putConfig(t, st, `{"maxFps":30}`)
	if err != nil {
		t.Fatal(err)
	}
	var resp PutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, f := range resp.Fields {
		if f.Name == "feedbackRelay" && f.FileValue != false {
			t.Errorf("feedbackRelay fileValue = %v, want false", f.FileValue)
		}
	}
	saved, _, err := config.Load(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	if saved.FeedbackRelay == nil || *saved.FeedbackRelay {
		t.Errorf("saved feedbackRelay = %v, want false", saved.FeedbackRelay)
	}
}

// The setting is useless unless it reaches the session that will report it to
// the browser. Acquire opens outside the lock, so the value has to be read
// before the unlock and applied before the session is published -- a viewer
// that joins first caches init without it and never learns the ceiling.
func TestManagerAppliesTheClientBufferToNewSessions(t *testing.T) {
	m := NewManager(target.Options{MaxFPS: 60})
	m.Register(&stubTarget{})
	m.SetClientBuffer(275)

	s, err := m.Acquire(context.Background(), "stub")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer s.Close()

	_, out := s.AddViewer()
	select {
	case msg := <-out:
		var got session.InitPayload
		if err := json.Unmarshal(msg.Data[1:], &got); err != nil {
			t.Fatalf("init is not InitPayload JSON: %v", err)
		}
		if got.MaxBufferMs != 275 {
			t.Errorf("init maxBufferMs = %d, want 275", got.MaxBufferMs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no init message")
	}
}

// TestConfigPutWithNoActualChangeReturnsAnEmptyArrayNotNull pins the
// null-array fix from the apischema review: a patch that restates the
// current value changes nothing, config.Merge's changedFields returns nil,
// and PutResponse.Changed carries no omitempty -- docs/api.schema.json
// promises an array. Encoding the real handler output and decoding it back
// is what catches a regression that reintroduces the bare
// `Changed: changed` assignment.
func TestConfigPutWithNoActualChangeReturnsAnEmptyArrayNotNull(t *testing.T) {
	st, _ := newTestStore(t)

	// 1080 is config.Default()'s own MaxSize, so this patch changes nothing.
	w := serveConfig(t, st, http.MethodPut, `{"maxSize":1080}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"changed":[]`) {
		t.Fatalf("body = %s, want a literal \"changed\":[] rather than null", body)
	}
	var resp PutResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Changed == nil {
		t.Fatalf("Changed decoded as nil despite the wire promising a non-null array")
	}
	if len(resp.Changed) != 0 {
		t.Fatalf("Changed = %v, want empty", resp.Changed)
	}
}

func TestConfigGetReportsMirroredHost(t *testing.T) {
	st, _ := newTestStore(t, "maxFps")
	s := &Server{cfg: st, clipShare: clipshare.New()}
	get := func() ConfigResponse {
		w := httptest.NewRecorder()
		s.handleConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		var got ConfigResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return got
	}
	if got := get().HostPasteboard; got != "" {
		t.Fatalf("hostPasteboard = %q with no mirror, want none", got)
	}
}

// A flag-pinned simulator timer still takes part in the pair check: the file
// may hold any value for it, but the server runs with the flag's, so a PUT
// that makes the pair in force invalid is refused, and an accepted one never
// applies the file's value over the flag's.
func TestConfigPutChecksTheSimulatorPairInForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	inForce := config.Default()
	inForce.SimulatorShutdownSec = 120
	inForce.MaxFPS = 45
	var applied []config.Config
	st := NewConfigStore(path, config.Default(),
		map[string]bool{"simulatorShutdownSec": true, "maxFps": true}, inForce,
		func(c config.Config) { applied = append(applied, c) })

	w := serveConfig(t, st, http.MethodPut, `{"simulatorPauseSec":300}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("pause 300 under a pinned shutdown of 120: status %d (%s), want 400", w.Code, w.Body.String())
	}
	if len(applied) != 0 {
		t.Fatalf("a refused PUT applied %+v", applied)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a refused PUT wrote the file")
	}

	if _, err := putConfig(t, st, `{"simulatorPauseSec":60,"simulatorShutdownSec":0,"maxFps":30}`); err != nil {
		t.Fatal(err)
	}
	if len(applied) != 1 {
		t.Fatalf("applied %d times, want 1", len(applied))
	}
	// Both flags stay in force while the file records the requested values.
	got := applied[0]
	if got.SimulatorPauseSec != 60 || got.SimulatorShutdownSec != 120 || got.MaxFPS != 45 {
		t.Errorf("applied pause %d shutdown %d maxFps %d, want 60, 120 (pinned) and 45 (pinned)",
			got.SimulatorPauseSec, got.SimulatorShutdownSec, got.MaxFPS)
	}
	if cur := st.Current(); cur.SimulatorShutdownSec != 0 || cur.MaxFPS != 30 {
		t.Errorf("file holds shutdown %d maxFps %d, want 0 and 30 as written", cur.SimulatorShutdownSec, cur.MaxFPS)
	}
}

// A pinned pause is the other half of the pair: a PUT's shutdown is checked
// against the flag's pause, and the pause applied is the flag's.
func TestConfigPutChecksAShutdownAgainstAPinnedPause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	inForce := config.Default()
	inForce.SimulatorPauseSec = 600
	var applied []config.Config
	st := NewConfigStore(path, config.Default(), map[string]bool{"simulatorPauseSec": true}, inForce,
		func(c config.Config) { applied = append(applied, c) })

	if w := serveConfig(t, st, http.MethodPut, `{"simulatorShutdownSec":300}`); w.Code != http.StatusBadRequest {
		t.Fatalf("shutdown 300 under a pinned pause of 600: status %d (%s), want 400", w.Code, w.Body.String())
	}
	if len(applied) != 0 {
		t.Fatalf("a refused PUT applied %+v", applied)
	}
	if _, err := putConfig(t, st, `{"simulatorPauseSec":60,"simulatorShutdownSec":1200}`); err != nil {
		t.Fatal(err)
	}
	if len(applied) != 1 || applied[0].SimulatorPauseSec != 600 || applied[0].SimulatorShutdownSec != 1200 {
		t.Fatalf("applied %+v, want pause 600 (pinned) and shutdown 1200", applied)
	}
}

// A list cannot be compared with ==, and shares its array when copied.
func TestConfigEmbedAncestorsIsAList(t *testing.T) {
	field := func(st *ConfigStore) string {
		var got struct{ Fields []json.RawMessage }
		if err := json.Unmarshal(serveConfig(t, st, http.MethodGet, "").Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, raw := range got.Fields {
			var f struct {
				Name, Source     string
				Value, FileValue json.RawMessage
			}
			if err := json.Unmarshal(raw, &f); err != nil {
				t.Fatal(err)
			}
			if f.Name == "embedAncestors" {
				return fmt.Sprintf("%s %s %s", f.Source, f.Value, f.FileValue)
			}
		}
		t.Fatal("no embedAncestors in GET /api/config")
		return ""
	}
	const def = `["vscode-webview:","vscode-file:"]`

	st, applied := newTestStore(t)
	if got, want := field(st), "default "+def+" "+def; got != want {
		t.Errorf("before a PUT: %s, want %s", got, want)
	}
	if _, err := putConfig(t, st, `{"embedAncestors":[]}`); err != nil {
		t.Fatal(err)
	}
	if got, want := field(st), "file [] []"; got != want {
		t.Errorf("after an empty list: %s, want %s", got, want)
	}
	if _, err := putConfig(t, st, `{"embedAncestors":["https://a.example"]}`); err != nil {
		t.Fatal(err)
	}
	if len(*applied) != 2 {
		t.Fatalf("applied %d changes, want 2", len(*applied))
	}
	st.EmbedAncestors()[0] = "https:"
	st.Current().EmbedAncestors[0] = "https:"
	(*applied)[1].EmbedAncestors[0] = "https:"
	if got := st.EmbedAncestors(); len(got) != 1 || got[0] != "https://a.example" {
		t.Errorf("a caller changed the store's list to %v", got)
	}

	inForce := config.Default()
	inForce.EmbedAncestors = config.Ancestors{"https://flag.example"}
	st, _ = newPinnedStore(t, config.Default(), inForce, "embedAncestors")
	if _, err := putConfig(t, st, `{"embedAncestors":["https://a.example"]}`); err != nil {
		t.Fatal(err)
	}
	if got, want := field(st), `flag ["https://flag.example"] ["https://a.example"]`; got != want {
		t.Errorf("pinned: %s, want %s", got, want)
	}
	if got := st.EmbedAncestors(); len(got) != 1 || got[0] != "https://flag.example" {
		t.Errorf("pinned list in force = %v", got)
	}
}
