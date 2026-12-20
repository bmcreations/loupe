package android

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Boot states reported by BootStatus.State.
const (
	BootStateUp      = "up"      // attached and adb says it is ready
	BootStateBooting = "booting" // an emulator process for this AVD is alive but not ready
	BootStateStopped = "stopped" // no emulator process for this AVD
)

const statusProbe = 3 * time.Second

// BootStatus reports on the emulator process and adb's view of it.
func (e *Emulator) BootStatus(ctx context.Context) target.BootStatus {
	ctx, cancel := context.WithTimeout(ctx, statusProbe)
	defer cancel()
	st := target.BootStatus{Target: e.ID(), AVD: e.cfg.AVD, State: BootStateStopped, LogPath: e.bootLogPath()}
	if started := e.boot.started.Load(); started != 0 && e.boot.alive.Load() {
		st.ElapsedMs = time.Since(time.Unix(0, started)).Milliseconds()
	}
	st.PID = int(e.boot.pid.Load())
	st.ProcessAlive = e.boot.alive.Load()
	argvPort := 0
	if !st.ProcessAlive {
		// Started by someone else, or by a previous server process.
		if pid, port := runningAVDProc(ctx, e.cfg.AVD); pid != 0 {
			st.PID, st.ProcessAlive, argvPort = pid, true, port
		} else {
			st.PID = 0
		}
	}
	st.Serial = e.Serial()
	if st.Serial == "" {
		st.Serial = e.BootingAs()
	}
	if st.Serial == "" && argvPort != 0 {
		// A process this server did not start, or one a previous server
		// process did, that adb lists as not ready: no attach ever named it,
		// but its argv says which serial it is.
		st.Serial = "emulator-" + strconv.Itoa(argvPort)
	}
	if st.Serial == "" && st.ProcessAlive && e.cfg.Port != 0 {
		// Its argv names no port (the @avd spelling), but the AVD is
		// configured with one, as the watchdog assumes.
		st.Serial = "emulator-" + strconv.Itoa(e.cfg.Port)
	}
	// answered is whether adb gave a listing. One that failed says nothing
	// about the serial, so ADBState stays empty: "absent" is adb's own word
	// that the serial is not there.
	answered := false
	if st.Serial != "" {
		if devices, err := e.adb.Devices(ctx); err == nil {
			answered = true
			st.ADBState = "absent"
			for _, d := range devices {
				if d.Serial == st.Serial {
					st.ADBState = d.State
				}
			}
		}
	}
	if st.ADBState == "device" && !e.Paused() {
		out, err := e.adb.Shell(ctx, st.Serial, "getprop", "sys.boot_completed")
		st.BootCompleted = err == nil && strings.TrimSpace(out) == "1"
	}
	in := e.current()
	switch {
	// Up needs adb to list the serial as ready now: an attached device keeps
	// the DeviceInfo it was last synced with, which says ready after adb has
	// moved the same serial to offline or dropped it. Two things stand in for
	// adb's word. A listing that failed says nothing either way, so the
	// attachment is believed, as it is when adb is down. And a VM loupe
	// paused is up whatever adb lists it as: it answers adb with nothing
	// until it is resumed.
	case in != nil && in.Info().Ready() && st.ProcessAlive && (st.ADBState == "device" || !answered || e.Paused()):
		st.State = BootStateUp
	case st.ProcessAlive:
		st.State = BootStateBooting
		// The mark must be about this process in this state: a replacement
		// under the same name, or one adb no longer lists as not ready, does
		// not inherit how long the last one was stuck.
		if d, pid, _ := e.UnreadyFor(time.Now()); d >= UnreadyNoteAfter && pid == st.PID && UnreadyADB(st.ADBState) {
			st.UnreadyForSec = int(d.Seconds())
		}
	}
	return st
}

// bootState is what a boot records without a lock, so BootStatus can read it
// while ensureBooted holds mu for the whole boot.
type bootState struct {
	started atomic.Int64
	pid     atomic.Int64
	alive   atomic.Bool
	logPath atomic.Value // string
}

// bootBudget is how long WaitForBoot may poll: what is left of ctx's deadline
// when it has one (POST /api/devices/boot?wait= sets it), else the
// configured budget.
func (e *Emulator) bootBudget(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d > 0 {
			return d
		}
	}
	return e.cfg.BootBudget
}

func (e *Emulator) bootLogPath() string {
	p, _ := e.boot.logPath.Load().(string)
	return p
}

// bootFailure adds to a boot error what a caller needs to act on it: whether
// the emulator process is still running and being tracked, adb's view of it,
// and the log with its last lines.
func (e *Emulator) bootFailure(err error, serial string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%v", err)
	if e.boot.alive.Load() {
		fmt.Fprintf(&b, "; the emulator (pid %d) is still running and loupe still tracks it: poll GET /api/devices/boot?target=%s, or POST /api/devices/shutdown to stop it", e.boot.pid.Load(), e.ID())
	} else {
		b.WriteString("; the emulator process has exited")
	}
	if p := e.bootLogPath(); p != "" {
		fmt.Fprintf(&b, "; emulator log: %s", p)
		if tail := logTail(p, 5, 800); tail != "" {
			fmt.Fprintf(&b, " (last lines: %s)", tail)
		}
	}
	return fmt.Errorf("%s", b.String())
}

// logTail is the last n non-empty lines of the file at path, joined with
// " | " and cut to at most max bytes from the end.
func logTail(path string, n, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	size := int64(16 << 10)
	if fi.Size() < size {
		size = fi.Size()
	}
	buf := make([]byte, size)
	if _, err := f.ReadAt(buf, fi.Size()-size); err != nil && size > 0 {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(string(buf), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, " | ")
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}
