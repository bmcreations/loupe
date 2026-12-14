package ios

import (
	"context"
	"os"
	"testing"
	"time"
)

// slimBootSim is a Shutdown iOS 26.2 simulator whose boots ask for slim and
// whose read back confirms every label after running onReadback. f is the
// fake simctl.
func slimBootSim(t *testing.T, p *fakeProcs, onReadback func()) (*Simulator, *fakeBoot) {
	t.Helper()
	useSlimRoot(t)
	f := installFakeBoot(t, "Shutdown")
	f.listOut = func(state string) string {
		return `{"devices":{"r":[{"udid":"` + udidA + `","state":"` + state + `"}]}}`
	}
	old := slimReadback
	t.Cleanup(func() { slimReadback = old })
	slimReadback = func(_ context.Context, _ string, wanted []string) (int, error) {
		if onReadback != nil {
			onReadback()
		}
		return len(wanted), nil
	}
	s := NewSimulator(SimInfo{UDID: udidA, Name: "freeze", State: "Shutdown", OSVersion: "26.2"}, "")
	s.SetBootHooks(func() bool { return true }, nil)
	return s, f
}

// replaceRoot stands in for an outside shutdown and boot: udid's tree goes
// and a new launchd_sim, pid 400, takes its place.
func replaceRoot(p *fakeProcs, udid string) {
	p.shutDown(udid)
	p.mu.Lock()
	p.procs = append(p.procs, proc{400, 1, "Ss", rootCmd(udid)}, proc{401, 400, "S", "/Library/.../SpringBoard"})
	p.mu.Unlock()
}

// Only the launchd_sim loupe's own simctl boot started is recorded as a
// confirmed slim boot. A replacement that comes up during the wait, the
// read back or a retried wait is a boot loupe did not confirm.
func TestBootRecordsSlimOnlyForTheRootItStarted(t *testing.T) {
	t.Run("no replacement", func(t *testing.T) {
		p := newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		os.Remove(freezeFile(udidA, ".booted"))
		s, _ := slimBootSim(t, p, nil)
		if err := s.Boot(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r, ok := readBootRecord(udidA); !ok || !r.Slim || r.Root != 100 {
			t.Fatalf("boot record %+v, %v; want a slim boot of root 100", r, ok)
		}
	})
	for name, at := range map[string]string{"during the wait": "bootstatus", "during the read back": "readback"} {
		t.Run(name, func(t *testing.T) {
			p := newFakeProcs(t, twoSims()...)
			readyToFreeze(t, udidA, 100)
			os.Remove(freezeFile(udidA, ".booted"))
			var onReadback func()
			if at == "readback" {
				onReadback = func() { replaceRoot(p, udidA) }
			}
			s, f := slimBootSim(t, p, onReadback)
			if at == "bootstatus" {
				f.hook = func(verb string) {
					if verb == "bootstatus" {
						replaceRoot(p, udidA)
					}
				}
			}
			if err := s.Boot(t.Context()); err != nil {
				t.Fatal(err)
			}
			if r, ok := readBootRecord(udidA); ok && r.Slim {
				t.Fatalf("boot record %+v: the replacement root is recorded as loupe's slim boot", r)
			}
		})
	}
	t.Run("across a retried wait", func(t *testing.T) {
		p := newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		os.Remove(freezeFile(udidA, ".booted"))
		s, f := slimBootSim(t, p, nil)
		f.states = []string{"Shutdown", "Booting"}
		h := holdBootstatus(f)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := s.Boot(ctx); err == nil {
			t.Fatal("Boot with a held bootstatus returned no error")
		}
		replaceRoot(p, udidA)
		f.setStates("Booting")
		h.let()
		if err := s.Boot(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r, ok := readBootRecord(udidA); ok && r.Slim {
			t.Fatalf("boot record %+v: the replacement root is recorded as loupe's slim boot", r)
		}
	})
}

// An idle shutdown that finds a different launchd_sim once its checks are
// done does not shut the replacement down by UDID.
func TestIdleStopSparesARootReplacedDuringTheHubRead(t *testing.T) {
	p := newFakeProcs(t, twoSims()...)
	a := answerSimctl(t, udidA, "0")
	readyToFreeze(t, udidA, 100)
	a.onCall = func(args []string) {
		if args[0] == "spawn" {
			replaceRoot(p, udidA)
		}
	}
	stopped, err := bootedSimulator(udidA).StopIfIdle(context.Background(), time.Minute, nil)
	if stopped || err != nil {
		t.Fatalf("StopIfIdle = %v, %v after the root changed", stopped, err)
	}
	if n := a.called("shutdown"); n != 0 {
		t.Fatalf("shut down the replacement root %d times", n)
	}
}
