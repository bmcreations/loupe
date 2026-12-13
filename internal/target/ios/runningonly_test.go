package ios

import (
	"errors"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// A caller that asked for a running simulator only is refused, under
// bootMu, by a simulator that turns out shut down or shutting down: no simctl
// boot, no wait. One that is booted opens as before.
func TestARunningOnlyOpenNeverBootsASimulator(t *testing.T) {
	for _, state := range []string{"Shutdown", "Shutting Down"} {
		t.Run(state, func(t *testing.T) {
			// The flag still says booted: the listing that would correct it
			// has not landed, which is the race the caller's own check loses.
			s, _, _ := bootedWithHelper(t)
			f := installFakeBoot(t, state)
			_, err := s.Open(target.WithRunningOnly(t.Context()), target.Options{})
			if !errors.Is(err, target.ErrNotRunning) {
				t.Fatalf("err = %v, want ErrNotRunning", err)
			}
			if got := strings.Join(f.verbs(), ","); got != "list" {
				t.Errorf("calls = %q, want only the state probe", got)
			}
		})
	}

	t.Run("Booted", func(t *testing.T) {
		s, _, _ := bootedWithHelper(t)
		f := installFakeBoot(t, "Booted")
		if err := s.ensureBooted(target.WithRunningOnly(t.Context())); err != nil {
			t.Fatal(err)
		}
		if n := f.count("boot"); n != 0 {
			t.Errorf("boot ran %d times on a booted simulator", n)
		}
	})

	t.Run("unmarked still boots", func(t *testing.T) {
		s, _, _ := bootedWithHelper(t)
		f := installFakeBoot(t, "Shutdown")
		if err := s.ensureBooted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := f.count("boot"); n != 1 {
			t.Errorf("boot ran %d times, want 1", n)
		}
	})
}
