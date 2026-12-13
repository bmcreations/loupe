package httpapi

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// fakeIdleSim is an idleSim that records MarkUsed and StopIfIdle instead of
// stopping a simulator. idle is how long IdleFor reports.
type fakeIdleSim struct {
	describingTarget
	serial       string
	idle         time.Duration
	inUse        bool
	marks, stops atomic.Int32
}

func (f *fakeIdleSim) Serial() string                  { return f.serial }
func (f *fakeIdleSim) MarkUsed()                       { f.marks.Add(1) }
func (f *fakeIdleSim) InUse() bool                     { return f.inUse }
func (f *fakeIdleSim) IdleFor(time.Time) time.Duration { return f.idle }

func (f *fakeIdleSim) StopIfIdle(context.Context, time.Duration) (bool, error) {
	f.stops.Add(1)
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
	s, lt := newLifeServer(t, android.APKSimPrefix+"pixel", nil)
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
