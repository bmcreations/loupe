package httpapi

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// fakeIdleSim is an idleSim that records MarkUsed and StopIfIdle instead of
// stopping a simulator. idle is how long IdleFor reports.
type fakeIdleSim struct {
	describingTarget
	serial       string
	idle         time.Duration
	inUse        bool
	marks, stops atomic.Int32
	// onStop, if set, runs inside StopIfIdle.
	onStop func()
}

func (f *fakeIdleSim) Serial() string                  { return f.serial }
func (f *fakeIdleSim) MarkUsed()                       { f.marks.Add(1) }
func (f *fakeIdleSim) InUse() bool                     { return f.inUse }
func (f *fakeIdleSim) IdleFor(time.Time) time.Duration { return f.idle }

func (f *fakeIdleSim) StopIfIdle(context.Context, time.Duration) (bool, error) {
	f.stops.Add(1)
	if f.onStop != nil {
		f.onStop()
	}
	return true, nil
}

func idleSimManager(t *testing.T, id string) (*Manager, *fakeIdleSim) {
	t.Helper()
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	f := &fakeIdleSim{describingTarget: describingTarget{id: id}, serial: "emulator-5560", idle: time.Hour}
	m.Register(f)
	return m, f
}

func TestPauseIdleStopsAnIdleAPKSim(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	m.SetEmulatorShutdown(time.Minute)

	m.pauseIdle(t.Context())

	if n := f.stops.Load(); n != 1 {
		t.Fatalf("StopIfIdle called %d times, want 1", n)
	}
	m.mu.Lock()
	_, guarded := m.shutAt["apksim:pixel"]
	busy := m.lifeBusy["apksim:pixel"]
	m.mu.Unlock()
	if guarded || busy {
		t.Errorf("after the idle stop: reopen guard %v, busy %v; want both cleared", guarded, busy)
	}
}

// An apksim simulator's idle stop takes the stop reservation every server on
// the machine reads, as an emulator's does: it is skipped while another
// server holds one, and otherwise holds its own until the stop returns.
func TestPauseIdleReservesAnAPKSimStopInTheSharedBook(t *testing.T) {
	a, b, _, _ := twoServers(t)
	m, f := idleSimManager(t, "apksim:pixel")
	wireBook(m, a)
	m.SetEmulatorShutdown(time.Minute)

	release, err := b.reserveStop(f.ID(), stopOpts)
	if err != nil {
		t.Fatalf("reserving through b: %v", err)
	}
	m.pauseIdle(t.Context())
	if n := f.stops.Load(); n != 0 {
		t.Fatalf("StopIfIdle called %d times under b's reservation, want 0", n)
	}
	release()

	var reserved bool
	f.onStop = func() { reserved = b.isStopping(f.ID()) }
	m.pauseIdle(t.Context())
	if n := f.stops.Load(); n != 1 {
		t.Fatalf("StopIfIdle called %d times once b released, want 1", n)
	}
	if !reserved {
		t.Error("b did not see the stop reserved while it ran")
	}
	if b.isStopping(f.ID()) {
		t.Error("the reservation outlived the stop")
	}
}

func TestPauseIdleLeavesAnAPKSimWithASessionAndRestartsItsClock(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	m.SetEmulatorShutdown(time.Minute)
	m.mu.Lock()
	m.sessions[f.ID()] = nil
	m.mu.Unlock()
	// Shutdown closes every session, and this one is only a placeholder.
	t.Cleanup(func() {
		m.mu.Lock()
		delete(m.sessions, f.ID())
		m.mu.Unlock()
	})

	m.pauseIdle(t.Context())

	if f.stops.Load() != 0 || f.marks.Load() != 1 {
		t.Fatalf("stops %d marks %d, want 0 and 1", f.stops.Load(), f.marks.Load())
	}
}

func TestPauseIdleLeavesAClaimedAPKSimAndRestartsItsClock(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	m.SetEmulatorShutdown(time.Minute)
	m.SetClaimed(func(id string) bool { return id == f.ID() })

	m.pauseIdle(t.Context())

	if f.stops.Load() != 0 || f.marks.Load() != 1 {
		t.Fatalf("stops %d marks %d, want 0 and 1", f.stops.Load(), f.marks.Load())
	}
}

func TestPauseIdleLeavesAnAPKSimBelowTheShutdownSetting(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	f.idle = 30 * time.Second
	m.SetEmulatorShutdown(time.Minute)

	m.pauseIdle(t.Context())

	if n := f.stops.Load(); n != 0 {
		t.Fatalf("StopIfIdle called %d times, want 0", n)
	}
}

// An apksim simulator has no VM to pause, so the pause setting alone never
// touches it, and with the shutdown setting off nothing does.
func TestPauseIdleWithOnlyThePauseSettingLeavesAnAPKSim(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	m.SetEmulatorPause(time.Nanosecond)
	m.SetEmulatorShutdown(0)

	m.pauseIdle(t.Context())

	if n := f.stops.Load(); n != 0 {
		t.Fatalf("StopIfIdle called %d times, want 0", n)
	}
}

func TestPauseIdleLeavesAStoppedAPKSim(t *testing.T) {
	m, f := idleSimManager(t, "apksim:pixel")
	f.serial = ""
	m.SetEmulatorShutdown(time.Minute)

	m.pauseIdle(t.Context())

	if n := f.stops.Load(); n != 0 {
		t.Fatalf("StopIfIdle called %d times, want 0", n)
	}
}

func TestShutdownStopsARunningAPKSim(t *testing.T) {
	s, lt := newLifeServer(t, apksim.Prefix+"pixel", nil)
	w := doRecord(s, http.MethodPost, "/api/devices/shutdown?target=apksim:pixel", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("shutdown = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := lt.stops.Load(); n != 1 {
		t.Errorf("Stop called %d times, want 1", n)
	}
}

// bootingSim is a lifeTarget whose apksim boot is still running: not yet up,
// so it lists as booting on open.
type bootingSim struct{ *lifeTarget }

func (bootingSim) BootStatus(context.Context) target.BootStatus {
	return target.BootStatus{State: android.BootStateBooting}
}

func TestShutdownStopsAnAPKSimThatIsStillBooting(t *testing.T) {
	m := NewManager(target.Options{})
	lt := &lifeTarget{describingTarget: describingTarget{id: "apksim:pixel"}, boots: true}
	m.Register(bootingSim{lt})
	s := &Server{mgr: m}
	t.Cleanup(m.Shutdown)
	w := doRecord(s, http.MethodPost, "/api/devices/shutdown?target=apksim:pixel", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("shutdown = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := lt.stops.Load(); n != 1 {
		t.Errorf("Stop called %d times, want 1", n)
	}
}
