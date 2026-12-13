//go:build !windows

package apksim

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// Tests take console ports from 6100 up, outside the emulator range, and
// never read the real process table or ~/.apksim/run.
const apksimTestPort = 6100

type apksimTestEnv struct {
	f     *apksimFakes
	store Store
	rt    *Runtime

	mu    sync.Mutex
	exits []string
}

func newApksimTestEnv(t *testing.T, cliScenario string) *apksimTestEnv {
	t.Helper()
	f := newApksimFakes(t)
	root := filepath.Dir(f.dir)
	e := &apksimTestEnv{f: f, store: Store{
		ConfigDir: filepath.Join(root, "c"),
		CacheDir:  filepath.Join(root, "k"),
		RunRoot:   filepath.Join(root, "r"),
	}}
	t.Setenv("LOUPE_APKSIM_FAKE_CLI", cliScenario)
	t.Setenv("LOUPE_APKSIM_FAKE_SOCK", e.store.ControlSocket("phone"))

	oldReserve, oldPS, oldSyncWait := apksimReservePort, apksimProcesses, apksimSyncWait
	apksimReservePort = func(context.Context, android.ADB) (int, error) { return apksimTestPort, nil }
	apksimProcesses = func(context.Context) ([]process, error) { return nil, nil }
	// No device sync reaches a test's runtime unless the test plays one, so a
	// boot through the target gives up on a first one quickly.
	apksimSyncWait = 20 * time.Millisecond
	t.Cleanup(func() {
		// A simulator still running reads the process table as it is torn
		// down, so it is stopped before the table goes back.
		_ = e.rt.StopAll(context.Background())
		apksimReservePort, apksimProcesses, apksimSyncWait = oldReserve, oldPS, oldSyncWait
	})

	e.rt = NewRuntime(RuntimeConfig{
		Store:   e.store,
		CLI:     func() string { return f.cli },
		PackDir: func() string { return filepath.Join(root, "pack") },
		OnExit: func(name string, err error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			msg := "<nil>"
			if err != nil {
				msg = err.Error()
			}
			e.exits = append(e.exits, name+": "+msg)
		},
	})
	if _, err := e.store.Create("phone", "phone"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *apksimTestEnv) exitLog() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.exits)
}

func (e *apksimTestEnv) waitExits(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := e.exitLog(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("OnExit calls = %v, want %d", e.exitLog(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func TestApksimBootPublishesSerialBeforeListeningAndStops(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	t.Setenv("DROIDSIM_HEADLESS", "1")
	t.Setenv("SDL_VIDEODRIVER", "cocoa")
	p := e.rt.Process("phone")

	booted := make(chan error, 1)
	go func() { booted <- p.Boot(context.Background()) }()

	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	// The engine has started but not listened: the serial must already be
	// owned, so a device sync that lists it finds its owner.
	if got := p.OwnedSerial(); got != "emulator-6100" {
		t.Fatalf("OwnedSerial before listening = %q, want emulator-6100", got)
	}
	if st := p.Status(); st.State != "booting" {
		t.Errorf("State before listening = %q, want booting", st.State)
	}
	p.SyncSerial(android.DeviceInfo{Serial: "emulator-6100", State: "offline"}, true)
	p.SyncSerial(android.DeviceInfo{Serial: "emulator-5554", State: "device"}, true) // not ours
	if st := p.Status(); !st.Listed || st.ADB.State != "offline" {
		t.Errorf("after SyncSerial: %+v", st)
	}
	if err := os.WriteFile(filepath.Join(e.f.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-booted; err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{"apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6101"}
	if !slices.Equal(rec.Args, wantArgs) {
		t.Errorf("argv = %q, want %q", rec.Args, wantArgs)
	}
	dir, _ := filepath.EvalSymlinks(e.store.InstanceDir("phone"))
	cfg, _ := filepath.Abs(e.store.ConfigPath("phone"))
	for key, want := range map[string]string{
		"ANDROID_CLI_APKSIM": "1",
		"SDL_VIDEODRIVER":    "dummy",
		"SDL_RENDER_VSYNC":   "0",
		"DROIDSIM_SDL2_LIB":  filepath.Join(dir, apksimCaptureName),
		"DROIDSIM_CONFIG":    cfg,
	} {
		if got, _ := envValue(rec.Env, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if v, ok := envValue(rec.Env, "DROIDSIM_HEADLESS"); ok {
		t.Errorf("DROIDSIM_HEADLESS = %q reached the engine", v)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("instance dir %s: %v, %v", dir, fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, apksimCaptureName)); err != nil || string(b) != "not really a dylib" {
		t.Errorf("capture copy = %q, %v", b, err)
	}
	if got := e.f.lines("enc.log"); len(got) == 0 || got[0] != "remove "+dir {
		t.Errorf("enc.log = %q, want the ring removed before boot", got)
	}

	st := p.Status()
	if st.State != "running" || st.Serial != "emulator-6100" || st.Port != apksimTestPort || st.Adopted {
		t.Errorf("Status = %+v", st)
	}
	ctl, err := p.Control()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctl.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if len(e.rt.Running()) != 1 {
		t.Errorf("Running = %d, want 1", len(e.rt.Running()))
	}

	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	apksimWaitGone(t, rec.PID, time.Second)
	if st := p.Status(); st.State != "stopped" || st.Serial != "" || p.OwnedSerial() != "" || st.Listed {
		t.Errorf("after Stop: %+v", st)
	}
	if got := e.waitExits(t, 1); got[0] != "phone: <nil>" {
		t.Errorf("OnExit = %q, want a nil error for Stop", got)
	}
	if got := e.f.lines("enc.log"); got[len(got)-1] != "remove "+dir {
		t.Errorf("enc.log = %q, want the ring removed on exit", got)
	}
	if _, err := p.Control(); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Control after Stop: %v", err)
	}
}

func TestApksimBootFailsOnAnotherPort(t *testing.T) {
	e := newApksimTestEnv(t, "wrongport")
	p := e.rt.Process("phone")
	err := p.Boot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "want port 6101 as emulator-6100") {
		t.Fatalf("Boot = %v, want a port mismatch", err)
	}
	rec := e.f.cliRecord(t)
	apksimWaitGone(t, rec.PID, time.Second)
	if p.OwnedSerial() != "" || p.Status().State != "stopped" {
		t.Errorf("after failure: %+v", p.Status())
	}
	if len(e.exitLog()) != 0 {
		t.Errorf("OnExit = %v for a boot that never listened", e.exitLog())
	}
}

func TestApksimBootEarlyExitDoesNotHang(t *testing.T) {
	e := newApksimTestEnv(t, "exit")
	p := e.rt.Process("phone")
	start := time.Now()
	err := p.Boot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Boot = %v, want the engine's last line", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Boot took %s", d)
	}
	if p.OwnedSerial() != "" {
		t.Errorf("serial %q still owned", p.OwnedSerial())
	}
	if st := p.Status(); !strings.Contains(st.LastError, "boom") {
		t.Errorf("LastError = %q", st.LastError)
	}
}

func TestApksimBootTimesOut(t *testing.T) {
	e := newApksimTestEnv(t, "silent")
	old := apksimBootBound
	apksimBootBound = 300 * time.Millisecond
	t.Cleanup(func() { apksimBootBound = old })
	p := e.rt.Process("phone")
	err := p.Boot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no listening line") {
		t.Fatalf("Boot = %v", err)
	}
	apksimWaitGone(t, e.f.cliRecord(t).PID, time.Second)
	if p.OwnedSerial() != "" {
		t.Error("serial still owned")
	}
}

func TestApksimBootDownloadingPackStage(t *testing.T) {
	e := newApksimTestEnv(t, "gated")
	e.rt.cfg.PackDir = func() string { return "" }
	p := e.rt.Process("phone")
	booted := make(chan error, 1)
	go func() { booted <- p.Boot(context.Background()) }()
	killOnCleanup(t, e.f.cliRecord(t).PID)
	if st := p.Status(); st.Stage != StageDownloadingPack {
		t.Errorf("Stage = %q, want %q", st.Stage, StageDownloadingPack)
	}
	_ = os.WriteFile(filepath.Join(e.f.dir, "go"), nil, 0o600)
	if err := <-booted; err != nil {
		t.Fatal(err)
	}
	if st := p.Status(); st.Stage != "" {
		t.Errorf("Stage after listening = %q", st.Stage)
	}
	_ = p.Stop(context.Background())
}

// Stop, StopAll and Delete end a boot still waiting for its listening line
// instead of waiting behind it; while the pack downloads that wait is 30
// minutes.
func TestApksimStopWhileBooting(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*apksimTestEnv, *Process) error
		want string
	}{
		{"Stop", func(_ *apksimTestEnv, p *Process) error { return p.Stop(context.Background()) }, "stopped while booting"},
		{"StopAll", func(e *apksimTestEnv, _ *Process) error { return e.rt.StopAll(context.Background()) }, "stopped while booting"},
		{"Delete", func(_ *apksimTestEnv, p *Process) error { return p.Delete(context.Background()) }, "deleted while booting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newApksimTestEnv(t, "gated")
			e.rt.cfg.PackDir = func() string { return "" }
			p := e.rt.Process("phone")
			booted := make(chan error, 1)
			go func() { booted <- p.Boot(context.Background()) }()
			rec := e.f.cliRecord(t)
			killOnCleanup(t, rec.PID)
			start := time.Now()
			if err := tc.stop(e, p); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("%s took %s behind a booting simulator", tc.name, d)
			}
			select {
			case err := <-booted:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("Boot = %v, want %q", err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Boot did not return")
			}
			apksimWaitGone(t, rec.PID, 5*time.Second)
			if st := p.Status(); st.State != "stopped" || st.Serial != "" || p.OwnedSerial() != "" {
				t.Errorf("Status = %+v, OwnedSerial = %q", st, p.OwnedSerial())
			}
			held := android.PortReserved(6100)
			if held {
				t.Error("port 6100 still reserved")
			}
			if got := e.exitLog(); len(got) != 0 {
				t.Errorf("OnExit for a simulator that never listened: %q", got)
			}
		})
	}
}

func TestApksimStopEscalatesToKill(t *testing.T) {
	e := newApksimTestEnv(t, "stubborn")
	old := apksimStopGrace
	apksimStopGrace = 300 * time.Millisecond
	t.Cleanup(func() { apksimStopGrace = old })
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	start := time.Now()
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < apksimStopGrace || d > 3*time.Second {
		t.Errorf("Stop took %s; want SIGKILL after the %s grace", d, apksimStopGrace)
	}
	apksimWaitGone(t, rec.PID, time.Second)
}

func TestApksimEngineExitIsReported(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	_ = syscall.Kill(rec.PID, syscall.SIGKILL)
	got := e.waitExits(t, 1)
	if !strings.Contains(got[0], "phone: apksim phone exited") {
		t.Errorf("OnExit = %q", got)
	}
	if p.OwnedSerial() != "" || !strings.Contains(p.Status().LastError, "exited") {
		t.Errorf("after exit: %+v", p.Status())
	}
}

func TestApksimBootWithoutVideoFiles(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	t.Setenv("LOUPE_APKSIM_FAKE_CHECK", "fail")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	if v, ok := envValue(rec.Env, "DROIDSIM_SDL2_LIB"); ok {
		t.Errorf("DROIDSIM_SDL2_LIB = %q after a failed files check", v)
	}
	if e.rt.Video().FilesErr() == nil || !strings.Contains(e.rt.Video().FilesErr().Error(), "no screen capture") {
		t.Errorf("FilesErr = %v", e.rt.Video().FilesErr())
	}
	if _, err := p.OpenVideo(context.Background(), target.Options{}, nil); !errors.Is(err, ErrNoVideo) {
		t.Errorf("OpenVideo = %v, want ErrNoVideo", err)
	}
	_ = p.Stop(context.Background())
}

func TestApksimOpenVideoAndStopEndsIt(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, e.f.cliRecord(t).PID)
	s, err := p.OpenVideo(context.Background(), target.Options{MaxFPS: 30}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if m := s.Meta(); m.Width != 1080 || m.Height != 2400 || m.Codec != "h264" {
		t.Errorf("Meta = %+v", m)
	}
	for i := 0; i < 2; i++ {
		select {
		case fr := <-s.Frames():
			if !fr.Key || len(fr.Data) != 4 {
				t.Errorf("frame %d = %+v", i, fr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no frame")
		}
	}
	// A second open replaces the first: the ring admits one encoder.
	s2, err := p.OpenVideo(context.Background(), target.Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range s2.Frames() {
	}
	if !errors.Is(s2.Err(), ErrNotRunning) {
		t.Errorf("stream Err after Stop = %v", s2.Err())
	}
	var streams int
	for _, l := range e.f.lines("enc.log") {
		if strings.HasPrefix(l, "stream ") {
			streams++
			if !strings.Contains(l, "-keyint 5") {
				t.Errorf("stream args %q lack -keyint 5", l)
			}
		}
	}
	if streams != 2 {
		t.Errorf("%d stream helpers, want 2", streams)
	}
}

func TestApksimAdoptRunningEngine(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	old := apksimAdoptPoll
	apksimAdoptPoll = 20 * time.Millisecond
	t.Cleanup(func() { apksimAdoptPoll = old })

	// An engine a previous loupe started: the fake CLI, run here directly.
	cmd := execFake(t, e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6111")
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	pid := cmd.Process.Pid
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	apksimProcesses = func(context.Context) ([]process, error) {
		return []process{
			{pid: 1, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-other", "--port", "6121"}},
			{pid: 2, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "b", "--port", "5557"}},
			{pid: pid, args: []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6111"}},
		}, nil
	}
	t.Cleanup(func() { android.ReleasePort(6110) })

	names, err := e.rt.AdoptAll(context.Background())
	if err != nil || !slices.Equal(names, []string{"phone"}) {
		t.Fatalf("AdoptAll = %v, %v", names, err)
	}
	p := e.rt.Process("phone")
	st := p.Status()
	if st.State != "running" || !st.Adopted || st.Serial != "emulator-6110" || p.OwnedSerial() != "emulator-6110" {
		t.Errorf("Status = %+v", st)
	}
	claimed := android.PortReserved(6110)
	if !claimed {
		t.Error("adopted port 6110 not reserved")
	}
	if ok, err := p.Adopt(context.Background()); ok || err != nil {
		t.Errorf("second Adopt = %v, %v; want a no-op", ok, err)
	}

	_ = syscall.Kill(pid, syscall.SIGKILL)
	<-reaped
	got := e.waitExits(t, 1)
	if !strings.Contains(got[0], "exited") {
		t.Errorf("OnExit = %q", got)
	}
	claimed = android.PortReserved(6110)
	if claimed || p.OwnedSerial() != "" {
		t.Errorf("after exit: port reserved %v, serial %q", claimed, p.OwnedSerial())
	}
}

func TestApksimAdoptLeavesASilentEngineAlone(t *testing.T) {
	e := newApksimTestEnv(t, "silent") // runs, never serves its socket
	cmd := execFake(t, e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6131")
	go func() { _ = cmd.Wait() }()
	apksimProcesses = func(context.Context) ([]process, error) {
		return []process{{pid: cmd.Process.Pid, args: []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6131"}}}, nil
	}
	p := e.rt.Process("phone")
	ok, err := p.Adopt(context.Background())
	if ok || err == nil || !strings.Contains(err.Error(), "does not answer ping") {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	if syscall.Kill(cmd.Process.Pid, 0) != nil {
		t.Error("Adopt stopped an engine it did not adopt")
	}
	// Boot does not start a second engine for the same instance.
	if err := p.Boot(context.Background()); err == nil {
		t.Error("Boot over a silent engine: want an error")
	}
	// Nor does Delete remove its sandbox.
	if err := e.rt.Delete(context.Background(), "phone"); err == nil {
		t.Error("Delete over a silent engine: want an error")
	}
	if !e.store.Exists("phone") {
		t.Error("Delete removed the file of a simulator whose engine runs")
	}
}

// An engine that accepts the ping and never answers is not adopted, and the
// failed ping does not stop it: nothing of the run it would have been is armed.
func TestApksimAdoptStalledPingLeavesTheEngineAlone(t *testing.T) {
	e := newApksimTestEnv(t, "stalled")
	oldTimeout := apksimRequestTimeout
	apksimRequestTimeout = 200 * time.Millisecond
	t.Cleanup(func() { apksimRequestTimeout = oldTimeout })
	cmd := execFake(t, e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6151")
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	apksimProcesses = func(context.Context) ([]process, error) {
		return []process{{pid: pid, args: []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6151"}}}, nil
	}
	p := e.rt.Process("phone")
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		ok, err := p.Adopt(context.Background())
		done <- result{ok, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Adopt hangs on an engine that does not answer")
	}
	if r.ok || r.err == nil || !strings.Contains(r.err.Error(), "does not answer ping") {
		t.Fatalf("Adopt = %v, %v", r.ok, r.err)
	}
	// A fatal callback armed too early would SIGTERM the engine at once.
	time.Sleep(500 * time.Millisecond)
	if syscall.Kill(pid, 0) != nil {
		t.Error("Adopt stopped an engine it did not adopt")
	}
	if st := p.Status(); st.State != "stopped" || p.OwnedSerial() != "" {
		t.Errorf("Status after a failed adoption = %+v", st)
	}
}

// adbdListener stands in for an engine's adbd: it accepts on a free port and
// returns the port the engine's --port names.
func adbdListener(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// Before the first app launches, an engine runs adbd with no control socket
// and no ring. Adoption takes it over, and the load check waits for the
// engine rather than turning video off for the pack.
func TestApksimAdoptIdleEngineBeforeFirstApp(t *testing.T) {
	e := newApksimTestEnv(t, "gated") // serves its socket once "go" exists
	oldPoll, oldBound, oldWait := apksimAdoptPoll, apksimLoadBound, apksimHealthWait
	apksimAdoptPoll, apksimLoadBound, apksimHealthWait = 20*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { apksimAdoptPoll, apksimLoadBound, apksimHealthWait = oldPoll, oldBound, oldWait })
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "frames:1080x1920")
	if err := e.rt.Video().CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The previous loupe's boot copied the capture library in.
	inst := e.store.InstanceDir("phone")
	if err := os.MkdirAll(inst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst, apksimCaptureName), []byte("lib"), 0o755); err != nil {
		t.Fatal(err)
	}

	port := adbdListener(t)
	args := []string{"apksim", "--", "adbd", "--instance", "loupe-phone", "--port", strconv.Itoa(port)}
	cmd := execFake(t, e.f.cli, args...)
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	apksimProcesses = func(context.Context) ([]process, error) {
		return []process{{pid: pid, args: append([]string{e.f.cli}, args...)}}, nil
	}
	t.Cleanup(func() { android.ReleasePort(port - 1) })

	p := e.rt.Process("phone")
	ok, err := p.Adopt(context.Background())
	if !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	if st := p.Status(); st.State != "running" || !st.Adopted || st.Serial != "emulator-"+strconv.Itoa(port-1) {
		t.Errorf("Status = %+v", st)
	}
	pack := filepath.Join(filepath.Dir(e.f.dir), "pack")
	time.Sleep(400 * time.Millisecond) // four load bounds with no engine
	if n := e.f.count("enc.log", "health"); n != 0 {
		t.Errorf("%d health calls before the engine started", n)
	}
	if why := e.rt.Video().NoVideo(pack); why != "" {
		t.Fatalf("video off before the engine started: %s", why)
	}

	// The first app starts the engine: its socket and ring appear.
	if err := os.WriteFile(filepath.Join(e.f.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return strings.Contains(e.rt.Video().NoVideo(pack), "1080x1920") })
	if syscall.Kill(pid, 0) != nil {
		t.Error("the adopted engine was stopped")
	}
}

func TestApksimAdoptRemovesStaleSocket(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	sock := e.store.ControlSocket("phone")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ok, err := e.rt.Process("phone").Adopt(context.Background())
	if ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale socket not removed")
	}
}

func TestApksimOpenVideoComparesANewPacksPicture(t *testing.T) {
	t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", "100x200:000000")
	t.Setenv("LOUPE_APKSIM_FAKE_SCREENSHOT", "100x200:ff0000")
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, e.f.cliRecord(t).PID)
	_, err := p.OpenVideo(context.Background(), target.Options{}, nil)
	if !errors.Is(err, ErrNoVideo) || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("OpenVideo = %v, want the real frame check's failure", err)
	}
	if n := e.f.count("enc.log", "stream"); n != 0 {
		t.Errorf("%d stream helpers started on a pack whose picture is wrong", n)
	}
	if n := e.f.count("enc.log", "snapshot"); n != 3 {
		t.Errorf("%d snapshots, want 3 tries", n)
	}
}

func TestApksimOpenVideoComparesAPackOnce(t *testing.T) {
	t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", "100x200:000000")
	t.Setenv("LOUPE_APKSIM_FAKE_SCREENSHOT", "100x200:000000")
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, e.f.cliRecord(t).PID)
	for i := 0; i < 2; i++ {
		s, err := p.OpenVideo(context.Background(), target.Options{}, nil)
		if err != nil {
			t.Fatalf("OpenVideo %d = %v", i, err)
		}
		_ = s.Close()
	}
	if n := e.f.count("enc.log", "snapshot"); n != 1 {
		t.Errorf("%d snapshots, want 1 for the pack", n)
	}
}

// Before the first app, OpenVideo opens idle at once, and a second open (a
// viewer reconnecting) replaces the first stream. The engine coming up
// attaches the stream that is left, after the real-frame check, and Stop ends
// it.
func TestApksimOpenVideoIdleBeforeFirstApp(t *testing.T) {
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	// The engine reads its screenshot as it starts, at Boot.
	t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", "100x200:000000")
	t.Setenv("LOUPE_APKSIM_FAKE_SCREENSHOT", "100x200:000000")
	e := newApksimTestEnv(t, "nofirstapp")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, e.f.cliRecord(t).PID)
	open := func() *VideoStream {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s, err := p.OpenVideo(ctx, target.Options{}, nil)
		if err != nil {
			t.Fatalf("OpenVideo before the first app = %v", err)
		}
		return s
	}
	first := open()
	second := open()
	if !first.closing.Load() {
		t.Error("the replaced stream is still open")
	}
	if second.holdsRing() {
		t.Error("the stream holds the ring before the engine is up")
	}

	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "frames:1080x2400")
	if err := os.WriteFile(filepath.Join(e.f.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return e.f.count("enc.log", "attach") == 1 })
	if !second.holdsRing() {
		t.Error("the attached stream does not hold the ring")
	}
	if err := second.Err(); err != nil {
		t.Fatalf("attached stream: %v", err)
	}
	if n := e.f.count("enc.log", "snapshot"); n != 1 {
		t.Errorf("%d snapshots, want 1 real-frame check for the pack", n)
	}

	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	apksimWaitFor(t, func() bool { return errors.Is(second.Err(), ErrNotRunning) })
}

func TestApksimDeleteStopsAndRemoves(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	if err := e.rt.Delete(context.Background(), "phone"); err != nil {
		t.Fatal(err)
	}
	apksimWaitGone(t, rec.PID, time.Second)
	for _, path := range []string{e.store.ConfigPath("phone"), e.store.InstanceDir("phone"), e.store.SandboxDir("phone")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", path)
		}
	}
	if err := e.rt.Process("phone").Boot(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Boot after Delete = %v, want ErrNotFound", err)
	}
}

func TestApksimControlFailureStopsTheEngine(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	oldTimeout, oldGrace := apksimRequestTimeout, apksimStopGrace
	apksimRequestTimeout, apksimStopGrace = 200*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { apksimRequestTimeout, apksimStopGrace = oldTimeout, oldGrace })
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	ctl, err := p.Control()
	if err != nil {
		t.Fatal(err)
	}
	// Stop the engine answering, without it exiting.
	_ = syscall.Kill(rec.PID, syscall.SIGSTOP)
	t.Cleanup(func() { _ = syscall.Kill(rec.PID, syscall.SIGCONT) })
	if _, err := ctl.Do(context.Background(), "ping"); !errors.Is(err, ErrControlDown) {
		t.Fatalf("Do = %v, want ErrControlDown", err)
	}
	got := e.waitExits(t, 1)
	if !strings.Contains(got[0], "control connection is down") {
		t.Errorf("OnExit = %q", got)
	}
	apksimWaitGone(t, rec.PID, 3*time.Second)
	if !strings.Contains(p.Status().LastError, "control connection is down") {
		t.Errorf("LastError = %q", p.Status().LastError)
	}
}
