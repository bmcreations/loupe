package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// simBootTarget is a lifeTarget that reports a simulator's boot status: state
// is what BootStatus says, and unfinished is what BootUnfinished says.
type simBootTarget struct {
	*lifeTarget
	state      *atomic.Value
	unfinished *atomic.Bool
}

func (s simBootTarget) BootStatus(context.Context) target.BootStatus {
	st, _ := s.state.Load().(string)
	return target.BootStatus{Target: s.ID(), State: st, SimState: "Shutdown"}
}

func (s simBootTarget) BootUnfinished() bool { return s.unfinished.Load() }

func newSimBootServer(t *testing.T, state string, tw *trace.Writer) (*Server, simBootTarget) {
	t.Helper()
	m := NewManager(target.Options{})
	m.SetTrace(tw)
	st := simBootTarget{
		lifeTarget: &lifeTarget{describingTarget: describingTarget{id: "sim:abc"}},
		state:      &atomic.Value{},
		unfinished: &atomic.Bool{},
	}
	st.state.Store(state)
	m.Register(st)
	t.Cleanup(m.Shutdown)
	return &Server{mgr: m, trace: tw}, st
}

func waitForBootCalls(t *testing.T, lt *lifeTarget, n int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for lt.bootCalls.Load() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := lt.bootCalls.Load(); got != n {
		t.Fatalf("Boot called %d times, want %d", got, n)
	}
}

func TestBootStatusOfASimulatorIs200(t *testing.T) {
	s, _ := newSimBootServer(t, "booting", nil)
	w := doRecord(s, http.MethodGet, "/api/devices/boot?target=sim:abc", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET boot = %d %s; want 200", w.Code, w.Body.String())
	}
	var bs target.BootStatus
	if err := json.Unmarshal(w.Body.Bytes(), &bs); err != nil || bs.State != "booting" || bs.Target != "sim:abc" {
		t.Errorf("body %s (%v); want state booting for sim:abc", w.Body.String(), err)
	}
	if strings.Contains(w.Body.String(), `"avd"`) {
		t.Errorf("body %s names an avd for a simulator", w.Body.String())
	}
}

// A simulator listed Booted whose boot a caller's wait ran out on is not yet
// running: wait=0 answers 202 booting, and a positive wait boots again.
func TestBootOfASimulatorWithAnUnfinishedBootIsNotAlreadyRunning(t *testing.T) {
	t.Run("wait=0", func(t *testing.T) {
		s, st := newSimBootServer(t, "booting", nil)
		st.unfinished.Store(true) // boots is false: the listing says Booted
		w := doRecord(s, http.MethodPost, "/api/devices/boot?target=sim:abc&wait=0", nil)
		if w.Code != http.StatusAccepted {
			t.Fatalf("boot wait=0 = %d %s; want 202", w.Code, w.Body.String())
		}
		var bs target.BootStatus
		if err := json.Unmarshal(w.Body.Bytes(), &bs); err != nil || bs.State != "booting" {
			t.Errorf("body %s (%v); want state booting", w.Body.String(), err)
		}
		waitForBootCalls(t, st.lifeTarget, 1)
	})
	t.Run("default wait", func(t *testing.T) {
		s, st := newSimBootServer(t, "booting", nil)
		st.unfinished.Store(true)
		w := doRecord(s, http.MethodPost, "/api/devices/boot?target=sim:abc", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("boot = %d %s; want 200", w.Code, w.Body.String())
		}
		if n := st.bootCalls.Load(); n != 1 {
			t.Errorf("Boot called %d times, want 1", n)
		}
	})
	t.Run("finished", func(t *testing.T) {
		s, _ := newSimBootServer(t, "up", nil)
		w := doRecord(s, http.MethodPost, "/api/devices/boot?target=sim:abc&wait=0", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("boot wait=0 = %d %s; want 200 for a running simulator", w.Code, w.Body.String())
		}
	})
}

// A simulator boot just started in the background answers 202 booting even
// before simctl has moved it off Shutdown, and the trace names ios.
func TestBootInTheBackgroundOfAStoppedSimulatorSaysBooting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tw.Close()
	s, st := newSimBootServer(t, "stopped", tw)
	st.boots = true
	w := doRecord(s, http.MethodPost, "/api/devices/boot?target=sim:abc&wait=0", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("boot wait=0 = %d %s; want 202", w.Code, w.Body.String())
	}
	var bs target.BootStatus
	if err := json.Unmarshal(w.Body.Bytes(), &bs); err != nil || bs.State != "booting" {
		t.Errorf("body %s (%v); want state booting", w.Body.String(), err)
	}
	waitForBootCalls(t, st.lifeTarget, 1)
	var rec map[string]any
	deadline := time.Now().Add(2 * time.Second)
	for rec == nil && time.Now().Before(deadline) {
		if r := lastTraceRecordWithAction(readTraceRecords(t, path), "boot"); r != nil && r["background"] == true {
			rec = r
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec == nil || rec["platform"] != "ios" {
		t.Errorf("background boot trace = %v; want platform ios", rec)
	}
}

// A simulator still booting, not yet booted, refuses a shutdown as a stopped
// one does: a shutdown about a second into a boot left two simulators unable
// to read their accessibility tree on every later boot.
func TestShutdownOfABootingSimulatorIsRefused(t *testing.T) {
	s, st := newSimBootServer(t, "booting", nil)
	st.boots = true
	w := doRecord(s, http.MethodPost, "/api/devices/shutdown?target=sim:abc", nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("shutdown = %d %s; want 422", w.Code, w.Body.String())
	}
	if n := st.stops.Load(); n != 0 {
		t.Errorf("Stop called %d times, want 0", n)
	}
}

// A stopped simulator still refuses a shutdown.
func TestShutdownOfAStoppedSimulatorIsRefused(t *testing.T) {
	s, st := newSimBootServer(t, "stopped", nil)
	st.boots = true
	w := doRecord(s, http.MethodPost, "/api/devices/shutdown?target=sim:abc", nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("shutdown = %d %s; want 422", w.Code, w.Body.String())
	}
	if n := st.stops.Load(); n != 0 {
		t.Errorf("Stop called %d times, want 0", n)
	}
}
