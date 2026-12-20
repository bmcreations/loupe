package android

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// UnreadyNoteAfter is how long an emulator may sit with adb listing it as
// anything but ready before boot status, rows and boot errors say so. Traced
// boots took 31s at most, so a normal boot never reaches it.
const UnreadyNoteAfter = 2 * time.Minute

// unreadyState is when an emulator process that is alive was first seen with
// adb listing its serial as not ready. It has a lock of its own, since a boot
// reads it holding Emulator.mu and the target listing reads it holding the
// manager's.
type unreadyState struct {
	mu    sync.Mutex
	since time.Time
	pid   int
	state string
}

// NoteUnready records that the emulator process pid is alive and adb lists it
// as adbState, a state other than ready. The first call starts the clock; a
// later one keeps it, unless pid is a different process, which restarts it.
func (e *Emulator) NoteUnready(now time.Time, pid int, adbState string) {
	u := &e.unready
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.since.IsZero() || u.pid != pid {
		u.since, u.pid = now, pid
	}
	u.state = adbState
}

// NoteReady clears the mark: the emulator is ready, gone, or not judged.
func (e *Emulator) NoteReady() {
	u := &e.unready
	u.mu.Lock()
	defer u.mu.Unlock()
	u.since, u.pid, u.state = time.Time{}, 0, ""
}

// UnreadyFor is how long the emulator has been marked unready, with the pid
// it was marked under and adb's word for it. Zero when it is not marked.
func (e *Emulator) UnreadyFor(now time.Time) (d time.Duration, pid int, adbState string) {
	u := &e.unready
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.since.IsZero() {
		return 0, 0, ""
	}
	return max(now.Sub(u.since), 0), u.pid, u.state
}

// UnreadyNote says what to do about an AVD that has been unready for
// UnreadyNoteAfter or more, or "" when it has not. It is what a row's reason
// carries.
func (e *Emulator) UnreadyNote(now time.Time) string {
	d, pid, state := e.UnreadyFor(now)
	if d < UnreadyNoteAfter {
		return ""
	}
	return fmt.Sprintf("%s has been running (pid %d) for %s without adb listing it as ready (adb says %s): shut it down and boot it again",
		e.cfg.AVD, pid, d.Round(time.Second), state)
}

// UnreadyADB reports whether adb's state for a serial is one that is not ready
// and not absent: the states a live emulator process can sit in indefinitely.
func UnreadyADB(state string) bool {
	switch state {
	case "offline", "authorizing", "unauthorized":
		return true
	}
	return false
}

// unreadyErr is the advice for an emulator that has been marked unready for
// UnreadyNoteAfter or more, or nil. It is given only once a fresh probe
// confirms what the mark says: the same process, still alive, with adb still
// listing it as not ready, and never for an emulator loupe paused. The pid it
// names is the one just observed.
func (e *Emulator) unreadyErr(ctx context.Context) error {
	d, mpid, _ := e.UnreadyFor(time.Now())
	if d < UnreadyNoteAfter {
		return nil
	}
	// adb can list a VM loupe paused as not ready for as long as it is
	// paused. A mark left from before the pause is not about that, and the
	// open that asked goes on to wake it.
	if e.Paused() {
		return nil
	}
	st := e.BootStatus(ctx)
	if !st.ProcessAlive || st.PID != mpid || st.State == BootStateUp || !UnreadyADB(st.ADBState) {
		return nil
	}
	return fmt.Errorf("%s has been running (pid %d) for %s without adb listing it as ready (adb says %s): shut it down with POST /api/devices/shutdown?target=%s, then boot it again",
		e.cfg.AVD, st.PID, d.Round(time.Second), st.ADBState, e.ID())
}
