package ios

import (
	"context"
	"fmt"
	"strings"
)

// Stop shuts the simulator down. One already shut down is done.
func (s *Simulator) Stop(ctx context.Context) error {
	udid := s.UDID()
	if out, err := simctlOn(ctx, udid, "shutdown", udid); err != nil &&
		!strings.Contains(string(out), "current state: Shutdown") {
		return fmt.Errorf("simctl shutdown: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// Through input(), not s.in: a first /api/input sets s.in inside
	// inputOnce, and reading it bare races that write. An unstarted input
	// process closes as a no-op.
	s.input().close()
	Forget(ctx, udid)
	s.setBooted(false)
	info := s.Info()
	info.State = "Shutdown"
	s.Update(info)
	return nil
}

// Drop stops the input helper of a simulator the manager no longer lists.
// While freezes are on, the idle close keeps a helper open, so one left on a
// dropped object would run for as long as the boot does.
func (s *Simulator) Drop() { s.input().close() }

// Delete shuts the simulator down and deletes it.
func (s *Simulator) Delete(ctx context.Context) error {
	if err := s.Stop(ctx); err != nil {
		return err
	}
	if out, err := simctlOn(ctx, s.UDID(), "delete", s.UDID()); err != nil {
		return fmt.Errorf("simctl delete: %v: %s", err, strings.TrimSpace(string(out)))
	}
	s.deleteAllSnapshots()
	forgetDeleted(s.UDID())
	return nil
}
