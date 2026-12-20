//go:build !windows

package apksim

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// TestApksimFakeEngineProcess is the fake apksim_engine: this test binary,
// started by a test in a process group of its own, as the real engine runs
// outside adbd's group. LOUPE_APKSIM_FAKE_ENGINE is term (SIGTERM ends it) or
// stubborn (only SIGKILL does).
func TestApksimFakeEngineProcess(t *testing.T) {
	mode := os.Getenv("LOUPE_APKSIM_FAKE_ENGINE")
	if mode == "" {
		t.Skip("run by the apksim engine tests only")
	}
	if mode == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	_ = os.WriteFile(os.Getenv("LOUPE_APKSIM_FAKE_ENGINE_READY"), nil, 0o600)
	for {
		time.Sleep(time.Hour)
	}
}

type fakeEngine struct {
	pid    int
	exited chan struct{} // closed once the test has reaped it
}

func (f *fakeEngine) alive() bool {
	select {
	case <-f.exited:
		return false
	default:
		return true
	}
}

// startFakeEngine starts a fake engine and waits until it has set up its
// signals. The test kills it by pid at cleanup if it still runs.
func startFakeEngine(t *testing.T, mode string) *fakeEngine {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(exe, "-test.run=^TestApksimFakeEngineProcess$")
	cmd.Env = append(os.Environ(), "LOUPE_APKSIM_FAKE_ENGINE="+mode, "LOUPE_APKSIM_FAKE_ENGINE_READY="+ready)
	cmd.SysProcAttr = target.ProcGroupAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f := &fakeEngine{pid: cmd.Process.Pid, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(f.exited) }()
	t.Cleanup(func() {
		if f.alive() {
			_ = syscall.Kill(f.pid, syscall.SIGKILL)
			<-f.exited
		}
	})
	apksimWaitFor(t, func() bool { _, err := os.Stat(ready); return err == nil })
	return f
}

func (f *fakeEngine) waitExit(t *testing.T, what string) {
	t.Helper()
	select {
	case <-f.exited:
	case <-time.After(2 * time.Second):
		t.Errorf("%s (pid %d) still runs", what, f.pid)
	}
}

// engineRow is a process-table row for a fake, listed while it runs.
type engineRow struct {
	f    *fakeEngine
	args []string
}

func engineArgs(config string) []string {
	return []string{"/pack/apksim/lib/apksim/host/bin/apksim_engine", "--config", config,
		"--set", "sysprop", "=", "droidsim.renderer=auto", "--", "--run=dev.example.app", "--no-activity"}
}

// engineWorld is one simulator's engine among processes that are not it, with
// the shared-memory files each left.
type engineWorld struct {
	own      *fakeEngine
	others   map[string]*fakeEngine
	rows     []engineRow
	extra    []process // rows with no fake behind them, always listed
	shm      string
	ownShm   string
	otherShm []string
}

// newEngineWorld starts phone's engine and four processes a stop must leave
// alone, and points the process table and the shm directory at them.
func newEngineWorld(t *testing.T, e *apksimTestEnv, ownMode string) *engineWorld {
	t.Helper()
	config := filepath.Join(e.store.SandboxDir("phone"), "launcher.conf")
	w := &engineWorld{own: startFakeEngine(t, ownMode), others: map[string]*fakeEngine{}, shm: t.TempDir()}
	w.rows = append(w.rows, engineRow{w.own, engineArgs(config)})
	for name, args := range map[string][]string{
		// Another store's simulator of the same name.
		"another store's phone": engineArgs("/elsewhere/run/loupe-phone/launcher.conf"),
		// This store's other simulator.
		"phone2's engine": engineArgs(filepath.Join(e.store.SandboxDir("phone2"), "launcher.conf")),
		// Not an engine, though its arguments name phone's config.
		"a tail of the config": {"/usr/bin/tail", "-f", "--config", config},
		// An engine whose app arguments name phone's config.
		"an engine whose app names the config": {"/pack/apksim_engine", "--config", "/elsewhere/launcher.conf", "--", "--config", config},
	} {
		f := startFakeEngine(t, "term")
		w.others[name] = f
		w.rows = append(w.rows, engineRow{f, args})
	}
	oldPS := apksimProcesses
	apksimProcesses = func(context.Context) ([]process, error) {
		ps := append([]process(nil), w.extra...)
		for _, r := range w.rows {
			if r.f.alive() {
				ps = append(ps, process{pid: r.f.pid, args: r.args})
			}
		}
		return ps, nil
	}
	oldShm := apksimShmDir
	apksimShmDir = w.shm
	t.Cleanup(func() {
		_ = e.rt.StopAll(context.Background()) // a teardown reads both
		apksimProcesses, apksimShmDir = oldPS, oldShm
	})

	own := strconv.Itoa(w.own.pid)
	w.ownShm = filepath.Join(w.shm, "droidsim-shm-"+own+"-2")
	w.otherShm = []string{
		filepath.Join(w.shm, "droidsim-shm-"+own+"0-2"), // a longer pid with the same digits first
		filepath.Join(w.shm, "droidsim-shm-"+own+"-x"),
		filepath.Join(w.shm, "droidsim-shm-"+strconv.Itoa(w.others["phone2's engine"].pid)+"-2"),
		filepath.Join(w.shm, "droidsim-shm-2922-2"), // a dead engine nobody identified
		filepath.Join(w.shm, "unrelated-"+own),
	}
	for _, path := range append([]string{w.ownShm}, w.otherShm...) {
		if err := os.WriteFile(path, []byte("shm"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// reaped checks the stop took phone's engine and its shm file, and nothing else.
func (w *engineWorld) reaped(t *testing.T) {
	t.Helper()
	w.own.waitExit(t, "phone's engine")
	if _, err := os.Stat(w.ownShm); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want it removed", filepath.Base(w.ownShm), err)
	}
	w.othersUntouched(t)
}

func (w *engineWorld) othersUntouched(t *testing.T) {
	t.Helper()
	for name, f := range w.others {
		if !f.alive() {
			t.Errorf("%s (pid %d) was stopped", name, f.pid)
		}
	}
	for _, path := range w.otherShm {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was removed: %v", filepath.Base(path), err)
		}
	}
}

func bootedEngineWorld(t *testing.T, ownMode string) (*apksimTestEnv, *Process, *engineWorld, int) {
	t.Helper()
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := e.f.cliRecord(t)
	killOnCleanup(t, rec.PID)
	// The engine comes up after the boot, with the first app.
	return e, p, newEngineWorld(t, e, ownMode), rec.PID
}

// The engine runs outside adbd's process group, so stopping adbd alone left it
// running with its shm file (the l7 run: apksim_engine pid 23200 outlived
// shutdown and delete).
func TestApksimStopReapsTheDetachedEngine(t *testing.T) {
	t.Run("Stop", func(t *testing.T) {
		_, p, w, adbd := bootedEngineWorld(t, "term")
		if err := p.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		apksimWaitGone(t, adbd, time.Second)
		w.reaped(t)
	})
	t.Run("Delete", func(t *testing.T) {
		e, _, w, adbd := bootedEngineWorld(t, "term")
		if err := e.rt.Delete(context.Background(), "phone"); err != nil {
			t.Fatal(err)
		}
		apksimWaitGone(t, adbd, time.Second)
		w.reaped(t)
		if _, err := os.Stat(e.store.SandboxDir("phone")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("sandbox: %v, want it removed", err)
		}
	})
	t.Run("turning the setting off", func(t *testing.T) {
		e, _, w, adbd := bootedEngineWorld(t, "term")
		e.rt.SetEnabled(false)
		if err := e.rt.StopAll(context.Background()); err != nil {
			t.Fatal(err)
		}
		apksimWaitGone(t, adbd, time.Second)
		w.reaped(t)
	})
	t.Run("adbd exits by itself", func(t *testing.T) {
		e, _, w, adbd := bootedEngineWorld(t, "term")
		_ = syscall.Kill(adbd, syscall.SIGKILL)
		e.waitExits(t, 1)
		w.reaped(t)
	})
}

// An engine that ignores SIGTERM is killed when the grace ends, and the grace
// is one for adbd and the engine together.
func TestApksimStopKillsAnEngineThatIgnoresSIGTERM(t *testing.T) {
	old := apksimStopGrace
	apksimStopGrace = 300 * time.Millisecond
	t.Cleanup(func() { apksimStopGrace = old })
	_, p, w, adbd := bootedEngineWorld(t, "stubborn")
	start := time.Now()
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	apksimWaitGone(t, adbd, time.Second)
	w.reaped(t)
	if took < 300*time.Millisecond || took > 2*time.Second {
		t.Errorf("Stop took %s, want the 300ms grace and then SIGKILL", took)
	}
}

// With no engine, before the first app, a stop does not wait for one.
func TestApksimStopBeforeTheFirstAppDoesNotWait(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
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
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Stop with no engine took %s", took)
	}
	apksimWaitGone(t, rec.PID, time.Second)
}

// The l7 leftover: adbd gone, the engine still running. Nothing has a run for
// it and adoption looks for adbd, so Stop, Delete and Boot each have to find it.
func TestApksimReapsAnEngineLeftWithNoAdbd(t *testing.T) {
	t.Run("Stop", func(t *testing.T) {
		e := newApksimTestEnv(t, "listen")
		w := newEngineWorld(t, e, "term")
		if err := e.rt.Process("phone").Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		w.reaped(t)
	})
	t.Run("Delete", func(t *testing.T) {
		e := newApksimTestEnv(t, "listen")
		w := newEngineWorld(t, e, "term")
		if err := e.rt.Delete(context.Background(), "phone"); err != nil {
			t.Fatal(err)
		}
		w.reaped(t)
		if e.store.Exists("phone") {
			t.Error("Delete left the simulator's file")
		}
	})
	t.Run("Boot", func(t *testing.T) {
		e := newApksimTestEnv(t, "listen")
		w := newEngineWorld(t, e, "term")
		p := e.rt.Process("phone")
		if err := p.Boot(context.Background()); err != nil {
			t.Fatal(err)
		}
		killOnCleanup(t, e.f.cliRecord(t).PID)
		w.reaped(t)
		if err := p.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// Delete does not remove a sandbox under an engine it could not stop.
func TestApksimDeleteKeepsTheSandboxUnderAnEngineItCannotStop(t *testing.T) {
	oldGrace, oldWait := apksimStopGrace, apksimEngineKillWait
	apksimStopGrace, apksimEngineKillWait = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { apksimStopGrace, apksimEngineKillWait = oldGrace, oldWait })
	e := newApksimTestEnv(t, "listen")
	config := filepath.Join(e.store.SandboxDir("phone"), "launcher.conf")
	// Pid 1 is listed as phone's engine and cannot be signalled.
	apksimProcesses = func(context.Context) ([]process, error) {
		return []process{{pid: 1, args: engineArgs(config)}}, nil
	}
	err := e.rt.Delete(context.Background(), "phone")
	if err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Fatalf("Delete = %v, want the engine that still runs", err)
	}
	if !e.store.Exists("phone") {
		t.Error("Delete removed the file of a simulator whose engine runs")
	}
}

// An engine behind an adbd that loupe adopted is stopped with it.
func TestApksimStopReapsAnAdoptedEngine(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	old := apksimAdoptPoll
	apksimAdoptPoll = 20 * time.Millisecond
	t.Cleanup(func() { apksimAdoptPoll = old })
	adbdArgs := []string{e.f.cli, "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6171"}
	cmd := execFake(t, e.f.cli, adbdArgs[1:]...)
	adbd := &fakeEngine{pid: cmd.Process.Pid, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(adbd.exited) }()
	sock := e.store.ControlSocket("phone")
	apksimWaitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	t.Cleanup(func() { android.ReleasePort(6170) })

	w := newEngineWorld(t, e, "term")
	w.rows = append(w.rows, engineRow{adbd, adbdArgs})
	p := e.rt.Process("phone")
	if ok, err := p.Adopt(context.Background()); !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	if !w.own.alive() {
		t.Fatal("Adopt stopped the engine of the adbd it adopted")
	}
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	adbd.waitExit(t, "the adopted adbd")
	w.reaped(t)
}

// An engine behind a running adbd that loupe has not adopted is not loupe's to
// stop: Stop on a simulator with no run leaves both.
func TestApksimStopLeavesAnEngineItHasNotAdopted(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	w := newEngineWorld(t, e, "term")
	w.extra = []process{{pid: 1, args: []string{"/usr/bin/android", "apksim", "--", "adbd", "--instance", "loupe-phone", "--port", "6181"}}}
	if err := e.rt.Process("phone").Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if !w.own.alive() {
		t.Error("Stop stopped an engine whose adbd runs and was never adopted")
	}
	if _, err := os.Stat(w.ownShm); err != nil {
		t.Errorf("its shm file: %v", err)
	}
	w.othersUntouched(t)
}

// An engine that exits on its own, as a Back or a crash ends one, left its
// shm file behind until the server restarted (engines 24794, 492 and 46675 in
// the preview verify). The next preview read removes it, and nothing else.
func TestApksimEngineExitRemovesItsShm(t *testing.T) {
	_, p, w, _ := bootedEngineWorld(t, "term")
	pids, err := p.ownEngines()
	if err != nil || len(pids) != 1 || pids[0] != w.own.pid {
		t.Fatalf("ownEngines = %v, %v, want [%d]", pids, err, w.own.pid)
	}
	if _, err := os.Stat(w.ownShm); err != nil {
		t.Fatalf("a running engine's shm file: %v", err)
	}
	_ = syscall.Kill(w.own.pid, syscall.SIGKILL)
	w.own.waitExit(t, "phone's engine")
	if pids, err := p.ownEngines(); err != nil || len(pids) != 0 {
		t.Fatalf("ownEngines = %v, %v after the exit", pids, err)
	}
	if _, err := os.Stat(w.ownShm); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want it removed", filepath.Base(w.ownShm), err)
	}
	w.othersUntouched(t)
}

// An engine that exits on its own and is followed by a stop, with no preview
// read in between, still has its shm file removed by the stop.
func TestApksimStopRemovesAListedEngineShm(t *testing.T) {
	_, p, w, adbd := bootedEngineWorld(t, "term")
	if pids, err := p.ownEngines(); err != nil || len(pids) != 1 {
		t.Fatalf("ownEngines = %v, %v", pids, err)
	}
	_ = syscall.Kill(w.own.pid, syscall.SIGKILL)
	w.own.waitExit(t, "phone's engine")
	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	apksimWaitGone(t, adbd, time.Second)
	if _, err := os.Stat(w.ownShm); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want it removed", filepath.Base(w.ownShm), err)
	}
	w.othersUntouched(t)
}
