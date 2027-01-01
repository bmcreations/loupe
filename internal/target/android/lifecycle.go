package android

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

var (
	defaultKillPid = func(pid int) error { return target.SignalPID(pid, syscall.SIGTERM) }
	// findAVDProc is the one way Stop looks at the process table: each call
	// is one read, and everything Stop decides from it comes from that read.
	findAVDProc         = readAVDProc
	killPid             = defaultKillPid
	stopPoll            = 200 * time.Millisecond
	defaultForceKillPid = func(pid int) error { return target.SignalPID(pid, syscall.SIGKILL) }
	forceKillPid        = defaultForceKillPid
	// stopADBDropGrace is how long Stop waits for adb to drop the serial of
	// a process that is already gone. adb can keep listing it, and a process
	// that is gone is not "still running".
	stopADBDropGrace = 3 * time.Second
	// stopKillAfter is how long an emulator may outlive the console kill or
	// SIGTERM before Stop sends SIGKILL, for one that does not save on exit.
	stopKillAfter = 10 * time.Second
	// stopConsoleBudget and stopADBCall bound each adb call Stop makes on
	// its own, so an adb that does not answer cannot use up the request's
	// deadline before the hard kill and the confirmation have had theirs.
	stopConsoleBudget = 5 * time.Second
	stopADBCall       = 2 * time.Second
)

var avdNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Stop asks the emulator's console to exit, which works for one this
// server did not start, and falls back to SIGTERM on its pid when adb
// cannot reach it (the wedged-adb case). It returns once the process is
// gone and adb has dropped the serial, so track-devices cannot attach it
// again on the way down.
//
// A process that is gone and an adb that still lists its serial end the wait
// stopADBDropGrace after the process was first seen gone, with no error. When
// the process table already shows nothing running the AVD as Stop begins,
// that clock starts there and the console is not asked at all: there is
// nothing for it to stop, an adb that hangs would hold the answer for
// stopConsoleBudget, and the serial may by then belong to another emulator on
// the same port.
//
// A process still alive stopKillAfter after the first kill gets SIGKILL, but
// only when its argv has -no-snapshot-save: an emulator that saves on exit
// may be writing that snapshot, and cutting it off corrupts it.
//
// A table that cannot be read is not a process that is gone: the console is
// still asked, and nothing is killed hard. The wait does not read it as no
// process either: it goes on until a read shows none, or the request's
// deadline ends it with an error, so Stop never reports a live emulator
// stopped (Delete would then remove its AVD directory under it). A boot that
// holds the lifecycle lock past stopADBDropGrace ends Stop with an error too.
func (e *Emulator) Stop(ctx context.Context) error {
	began := time.Now()
	serial := e.Serial()
	if serial == "" {
		serial = e.BootingAs()
	}
	// The emulator this stop is about, from one read taken before anything
	// is signalled: the pid SIGTERM goes to and the process killHard may
	// later kill are the same read's, never a later one's.
	orig := findAVDProc(ctx, e.cfg.AVD)
	var goneSince time.Time
	if orig.read && orig.pid == 0 {
		goneSince = began
		if p := e.ownProc(); p != nil {
			_ = p.Kill()
		}
	} else {
		// The console is asked with a budget of its own, so one that never
		// answers leaves the kill, the hard kill and the confirmation their
		// time.
		consoleOK := false
		if serial != "" {
			cctx, cancel := context.WithTimeout(ctx, stopConsoleBudget)
			out, err := e.adb.Emu(cctx, serial, "kill")
			cancel()
			consoleOK = err == nil && strings.Contains(out, "OK")
		}
		if !consoleOK {
			if orig.pid != 0 {
				if err := killPid(orig.pid); err != nil && !errors.Is(err, syscall.ESRCH) {
					return fmt.Errorf("stop %s: kill %d: %w", e.cfg.AVD, orig.pid, err)
				}
			} else if p := e.ownProc(); p != nil {
				_ = p.Kill()
			}
		}
	}
	waitStart := time.Now()
	hardKilled := false
	for {
		cur := findAVDProc(ctx, e.cfg.AVD)
		wait := stopPoll
		if !cur.read {
			// A table that cannot be read says nothing about the process:
			// keep waiting, and let the request's deadline end it, rather
			// than report a live emulator as stopped. The grace restarts,
			// and the hard kill stays unspent for a read that can use it.
			goneSince = time.Time{}
		} else if cur.pid == 0 {
			// The grace runs from the first look that found no process, not
			// from the adb call after it, and no call or sleep outlasts it.
			if goneSince.IsZero() {
				goneSince = time.Now()
			}
			if serial == "" {
				break
			}
			left := stopADBDropGrace - time.Since(goneSince)
			if left <= 0 || !e.adbHas(ctx, serial, min(stopADBCall, left)) {
				break
			}
			if left = stopADBDropGrace - time.Since(goneSince); left <= 0 {
				break
			}
			wait = min(wait, left)
		} else {
			goneSince = time.Time{}
			if !hardKilled && time.Since(waitStart) >= stopKillAfter {
				hardKilled = true
				e.killHard(orig, cur)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stop %s: still running: %w", e.cfg.AVD, ctx.Err())
		case <-time.After(wait):
		}
	}
	// A boot holds mu for its whole length, minutes when it waits on adb, so
	// the lock is not waited for forever. The grace is one deadline, started
	// when the process was first seen gone: what the wait on adb used of it is
	// not given again to the lock, or a stale serial and a concurrent boot
	// would stack to twice the grace. A lock free now is taken at any deadline.
	if !e.lockUntil(ctx, goneSince.Add(stopADBDropGrace)) {
		return fmt.Errorf("stop %s: a boot is still running; try again", e.cfg.AVD)
	}
	// A boot that held mu before it started its process was invisible to
	// the kill above. If the emulator is up now, it is that boot's. A table
	// that cannot be read cannot say it is not.
	if last := findAVDProc(ctx, e.cfg.AVD); !last.read {
		e.mu.Unlock()
		return fmt.Errorf("stop %s: cannot read the process table to confirm it stopped; try again", e.cfg.AVD)
	} else if last.pid != 0 {
		e.mu.Unlock()
		return fmt.Errorf("stop %s: booted while shutting down; try again", e.cfg.AVD)
	}
	e.proc, e.exited, e.port = nil, nil, 0
	// Whatever the last boot recorded is about a process that is gone.
	e.boot.alive.Store(false)
	e.boot.pid.Store(0)
	e.boot.started.Store(0)
	e.mu.Unlock()
	e.NoteReady()
	e.Detach()
	return nil
}

// killHard sends SIGKILL, once, to the qemu this stop began with, when its
// argv has -no-snapshot-save. orig is the read Stop took before it signalled
// anything and cur the one its wait just took.
func (e *Emulator) killHard(orig, cur avdProc) {
	pid := hardKillTarget(orig, cur)
	if pid == 0 {
		return
	}
	if err := forceKillPid(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
		log.Printf("emulator %s: SIGKILL pid %d: %v", e.cfg.AVD, pid, err)
	}
}

// hardKillTarget is the pid killHard may SIGKILL, or 0 for none. The qemu in
// cur must be the process orig was about, shown by one of:
//
//   - orig had a qemu and cur's has the same pid;
//   - orig had only the launcher, and cur's qemu has the launcher's pid (the
//     launcher exec'd it in place) or the launcher as its parent.
//
// Anything else is left alone: a qemu under the same AVD name with another
// pid is an emulator started since, which was never asked to stop. So is a
// qemu that appeared when orig found no process at all, and one whose
// launcher is no longer its parent. Either read failing, or either one
// showing a qemu that saves on exit, also kills nothing.
//
// The pid is not proof on its own: the kernel could hand orig's pid to a new
// qemu for the same AVD inside stopKillAfter. That needs the old process to
// exit, an emulator of the same name to start and the pid counter to wrap
// onto the same number within ten seconds, which is accepted as too unlikely
// to guard against.
func hardKillTarget(orig, cur avdProc) int {
	if !orig.read || !cur.read || cur.qemu.PID == 0 || cur.qemu.SavesOnExit {
		return 0
	}
	switch {
	case orig.qemu.PID != 0:
		if cur.qemu.PID == orig.qemu.PID && !orig.qemu.SavesOnExit {
			return cur.qemu.PID
		}
	case orig.launcher != 0:
		if cur.qemu.PID == orig.launcher || cur.qemuParent == orig.launcher {
			return cur.qemu.PID
		}
	}
	return 0
}

// ownProc returns the emulator this server started, if no boot holds e.mu.
// A boot keeps e.mu for its whole length, and Stop must not wait on it.
func (e *Emulator) ownProc() *os.Process {
	if !e.mu.TryLock() {
		return nil // a boot is running; the pid path above is the route
	}
	defer e.mu.Unlock()
	if e.proc == nil {
		return nil
	}
	return e.proc.Process
}

// lockUntil takes e.mu, giving up at deadline or when ctx ends. It reports
// whether the lock is held.
func (e *Emulator) lockUntil(ctx context.Context, deadline time.Time) bool {
	for {
		if e.mu.TryLock() {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(stopPoll, left)):
		}
	}
}

// adbHas says whether adb still lists serial, asking for at most budget. An
// adb that does not answer in time reads as one that dropped it.
func (e *Emulator) adbHas(ctx context.Context, serial string, budget time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return exec.CommandContext(ctx, e.adb.bin(), "-s", serial, "get-state").Run() == nil
}

// Delete stops the emulator and removes its AVD.
func (e *Emulator) Delete(ctx context.Context) error {
	if err := e.Stop(ctx); err != nil {
		return err
	}
	return DeleteAVD(e.cfg.Home, e.cfg.AVD)
}

// ResetState stops the emulator without saving, removes loupe-warm and leaves
// wipeMarker, so the next boot is a cold one with -wipe-data and keepWarm
// saves a fresh snapshot from it. Removing the snapshot alone is not a reset:
// a cold boot reads the AVD's disk as the last session left it, and on
// loupe_keep a file written to /sdcard/Download survived one. Once a kept
// state has been saved over loupe-warm there is no clean snapshot left to go
// back to, so clean means the system image's own data, as Android Studio's
// Wipe Data does.
func (e *Emulator) ResetState(ctx context.Context) error {
	if err := e.Stop(ctx); err != nil {
		return err
	}
	if e.cfg.Dir == "" {
		return fmt.Errorf("reset %s: no AVD directory", e.cfg.AVD)
	}
	if err := os.RemoveAll(filepath.Join(e.cfg.Dir, "snapshots", WarmSnapshot)); err != nil {
		return fmt.Errorf("reset %s: %w", e.cfg.AVD, err)
	}
	if err := e.removeUserSnapshots(); err != nil {
		return fmt.Errorf("reset %s: %w", e.cfg.AVD, err)
	}
	if err := os.WriteFile(filepath.Join(e.cfg.Dir, wipeMarker), nil, 0o644); err != nil {
		return fmt.Errorf("reset %s: %w", e.cfg.AVD, err)
	}
	if err := e.clearStartMarker(); err != nil {
		return fmt.Errorf("reset %s: %w", e.cfg.AVD, err)
	}
	if err := e.clearSlimMarker(); err != nil {
		return fmt.Errorf("reset %s: %w", e.cfg.AVD, err)
	}
	return nil
}

// wipeMarker in an AVD's directory says its next boot wipes its data.
const wipeMarker = "loupe-wipe"

// bootFrom says what a boot of the AVD in dir starts from: a wipe after a
// reset, loupe-warm when someone saved a start state (loupe-start) or
// emulatorKeepState is on, and a cold boot otherwise.
func bootFrom(dir string, keepState bool) (snapshot string, wipe bool) {
	if wipePending(dir) {
		return "", true
	}
	if (keepState || hasStartMarker(dir)) && hasSnapshot(dir, WarmSnapshot) {
		return WarmSnapshot, false
	}
	return "", false
}

func hasStartMarker(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, startMarker))
	return err == nil
}

func wipePending(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, wipeMarker))
	return err == nil
}

// DeleteAVD removes <home>/<name>.ini and the directory its path= names,
// which is not always <home>/<name>.avd.
func DeleteAVD(home, name string) error {
	if !avdNamePattern.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("delete AVD: bad name %q", name)
	}
	if home == "" {
		return errors.New("delete AVD: no AVD home")
	}
	ini := filepath.Join(home, name+".ini")
	dir := filepath.Join(home, name+".avd")
	if kv, err := readINI(ini); err == nil && kv["path"] != "" {
		dir = kv["path"]
	}
	clean := filepath.Clean(dir)
	if clean == filepath.Clean(home) || clean == "/" || clean == "." {
		return fmt.Errorf("delete AVD %s: refusing to remove %s", name, clean)
	}
	if !strings.HasSuffix(filepath.Base(clean), ".avd") {
		return fmt.Errorf("delete AVD %s: %s is not an .avd directory", name, clean)
	}
	if err := os.RemoveAll(clean); err != nil {
		return fmt.Errorf("delete AVD %s: %w", name, err)
	}
	if err := os.Remove(ini); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete AVD %s: %w", name, err)
	}
	return nil
}

// BorrowAVDMatches checks both the current launcher mapping and a marker
// written at creation. A replacement at the same path has no such marker.
func BorrowAVDMatches(home, name, dir, id string) (bool, error) {
	if home == "" || !avdNamePattern.MatchString(name) || strings.Contains(name, "..") || dir != filepath.Join(home, name+".avd") {
		return false, nil
	}
	ini, err := readINI(filepath.Join(home, name+".ini"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if filepath.Clean(ini["path"]) != dir {
		return false, nil
	}
	fi, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	config, err := readINI(filepath.Join(dir, "config.ini"))
	if err != nil {
		return false, err
	}
	if config["avd.ini.displayname"] != name {
		return false, nil
	}
	marker, err := os.ReadFile(filepath.Join(dir, "loupe-borrow.id"))
	if os.IsNotExist(err) {
		return false, nil
	}
	return string(marker) == id, err
}

// DeleteBorrowed removes only the pinned directory, never a destination
// selected by a second read of an editable .ini after Stop.
func (e *Emulator) DeleteBorrowed(ctx context.Context, dir, id string) error {
	if e.cfg.Dir != dir {
		return errors.New("AVD directory changed")
	}
	if err := e.Stop(ctx); err != nil {
		return err
	}
	ok, err := BorrowAVDMatches(e.cfg.Home, e.cfg.AVD, dir, id)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("AVD identity changed")
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Remove(filepath.Join(e.cfg.Home, e.cfg.AVD+".ini"))
}
