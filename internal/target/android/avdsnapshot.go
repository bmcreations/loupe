package android

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// WarmSnapshot is the quickboot snapshot this server saves when someone asks
// for Save & Shut Down (SaveWarm) or enables emulatorKeepState (SaveState),
// and loads on later boots while that saved state is active.
//
// Automatic post-boot snapshot saves are intentionally avoided: saving
// loupe-warm faults every page of guest RAM (adding ~2.8 GB of dirty footprint
// on a 4 GB AVD), and loading it back faults the entire ram.bin because
// OnDemandSnapshotLoad hangs on Apple Silicon HVF. A cold boot takes ~5.9s vs
// ~4.2s warm and cuts footprint in half.
//
// Not default_boot. A name of loupe's own is left alone by Android Studio's
// quickboot.
const WarmSnapshot = "loupe-warm"

// hasSnapshot reports whether the AVD in dir holds a loadable snapshot by
// that name. snapshot.pb alone is not one: default_boot above was exactly
// that. The RAM image is the part a restore cannot do without.
func hasSnapshot(dir, name string) bool {
	if dir == "" {
		return false
	}
	snap := filepath.Join(dir, "snapshots", name)
	for _, f := range []string{"snapshot.pb", "ram.bin"} {
		if fi, err := os.Stat(filepath.Join(snap, f)); err != nil || fi.Size() == 0 {
			return false
		}
	}
	return true
}

// emulatorArgs is the command line for booting avd on port. With a snapshot
// it loads that one; without one it passes -no-snapshot-load so stale
// default_boot snapshots are not faulted in. -no-snapshot-save stays either
// way, so a session's changes never overwrite the state every later boot starts
// from.
//
// Without window the emulator runs headless and with no audio. Standard boots
// use -qt-hide-window; slim boots use -no-window (which saves ~170-200 MB of
// Qt/UI memory and matched -qt-hide-window at 16.9 ms pts p50 on Emulator
// 37.3.6) plus -no-skin, -lowram -memory 2048, and trimmed host subsystems.
func emulatorArgs(avd string, port int, gpu, snapshot string, window, slim bool) []string {
	args := []string{
		"-avd", avd,
		"-port", strconv.Itoa(port),
		"-gpu", gpu,
	}
	if snapshot != "" {
		args = append(args, "-snapshot", snapshot)
	} else {
		args = append(args, "-no-snapshot-load")
	}
	if !window {
		if slim {
			args = append(args, "-no-window", "-no-skin", "-no-audio")
		} else {
			args = append(args, "-qt-hide-window", "-no-audio")
		}
	}
	args = append(args,
		"-no-snapshot-save",
		"-no-boot-anim",
		"-netdelay", "none",
		"-netspeed", "full",
	)
	if slim {
		args = append(args, emuSlimHostArgs...)
	}
	return args
}

// emulatorLog is where an emulator this server starts writes its output, one
// file per AVD, truncated on each boot. Empty when there is no cache dir.
func emulatorLog(avd string) string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(cache, "loupe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	return filepath.Join(dir, "emulator-"+avd+".log")
}

// loadedSnapshot reports whether the emulator's log says it restored name. A
// requested snapshot that no longer fits -- a new system image, another -gpu
// -- is skipped for a cold boot with nothing but a log line to say so, and
// that boot has to save a fresh one.
func loadedSnapshot(log []byte, name string) bool {
	return bytes.Contains(log, []byte("Successfully loaded snapshot '"+name+"'"))
}

// SaveSnapshot saves the running emulator's state under name through the
// emulator console. The console answers in-band: a failure is a KO line and
// adb still exits 0.
func (a ADB) SaveSnapshot(ctx context.Context, serial, name string) error {
	out, err := exec.CommandContext(ctx, a.bin(), "-s", serial, "emu", "avd", "snapshot", "save", name).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("save snapshot %s on %s: %w: %s", name, serial, err, text)
	}
	if strings.Contains(text, "KO") || !strings.Contains(text, "OK") {
		return fmt.Errorf("save snapshot %s on %s: %s", name, serial, text)
	}
	return nil
}

// Emu runs one emulator console command and returns its reply. Like
// SaveSnapshot's, the verdict is in the reply, OK or KO, not adb's exit.
func (a ADB) Emu(ctx context.Context, serial string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, a.bin(), append([]string{"-s", serial, "emu"}, args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("adb emu %s on %s: %w: %s", strings.Join(args, " "), serial, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// scrcpyGone is how long SaveState waits for a scrcpy server in the guest to
// exit after its session ended. A snapshot with one inside restores it with
// its socket gone, which is why keepWarm saves before scrcpy starts.
var scrcpyGone = 3 * time.Second

// SaveState saves the emulator into loupe-warm when KeepState is on, so a
// shutdown that follows keeps what changed since the boot, installs
// included. It reports whether it saved. Off, not running, or with no AVD
// directory, it saves nothing and returns false, nil.
//
// A paused emulator saves as it is: `emu avd snapshot save` goes to the
// console, which answers while the VM is stopped (1.0s on loupe_keep, and a
// file written before the pause was there after the next warm boot). It is
// not resumed first, and nothing is read through adb shell, which would hang.
func (e *Emulator) SaveState(ctx context.Context) (bool, error) {
	if e.cfg.KeepState == nil || !e.cfg.KeepState() || e.cfg.Dir == "" {
		return false, nil
	}
	if e.current() == nil {
		return false, nil
	}
	err := e.saveWarm(ctx, false)
	return err == nil, err
}

// ErrStreamLingering is SaveWarm refusing to save with a scrcpy server still
// in the guest: every later boot would restore it with its socket gone.
var ErrStreamLingering = errors.New("a scrcpy server is still in the guest")

// startMarker in an AVD's directory holds the time, RFC 3339, of the last
// SaveWarm. It describes loupe-warm, so whatever replaces or removes that
// snapshot removes it too: a reset, or a cold boot's fresh save.
const startMarker = "loupe-start"

// SaveWarm saves the running emulator over loupe-warm because someone asked
// for it, so it is stricter than SaveState: it refuses with no AVD
// directory, when the emulator is not running, and while a scrcpy server is
// still in the guest after scrcpyGone, instead of saving anyway. It leaves
// startMarker behind.
func (e *Emulator) SaveWarm(ctx context.Context) error {
	if e.cfg.Dir == "" {
		return fmt.Errorf("save %s: no AVD directory", e.cfg.AVD)
	}
	if e.current() == nil {
		return fmt.Errorf("save %s: not running", e.cfg.AVD)
	}
	if err := e.saveWarm(ctx, true); err != nil {
		return err
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(e.cfg.Dir, startMarker), []byte(stamp), 0o644); err != nil {
		e.traceWith("startMarker", "", time.Now(), err, nil)
	}
	return nil
}

// StartSavedAt is the time startMarker holds, or zero when there is none or
// it does not parse.
func (e *Emulator) StartSavedAt() time.Time {
	if e.cfg.Dir == "" {
		return time.Time{}
	}
	b, err := os.ReadFile(filepath.Join(e.cfg.Dir, startMarker))
	if err != nil {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}
	}
	return at
}

// clearStartMarker removes startMarker, for whatever replaces loupe-warm.
func (e *Emulator) clearStartMarker() error {
	if e.cfg.Dir == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(e.cfg.Dir, startMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// saveWarm saves loupe-warm from the running emulator, waiting for scrcpy to
// leave the guest first unless it is paused. Strict, a server still there
// after the wait refuses the save; otherwise it saves anyway and the trace
// carries lingered.
func (e *Emulator) saveWarm(ctx context.Context, strict bool) error {
	in := e.current()
	if in == nil {
		return fmt.Errorf("save %s: not running", e.cfg.AVD)
	}
	serial := in.Info().Serial
	started := time.Now()
	lingered := false
	if !e.pause.paused.Load() {
		lingered = e.awaitScrcpyExit(ctx, serial)
	}
	waited := time.Since(started)
	extra := map[string]any{
		"snapshot": WarmSnapshot,
		"waitMs":   waited.Milliseconds(),
		"lingered": lingered,
		"explicit": strict,
	}
	if strict && lingered {
		err := fmt.Errorf("save %s: %w", e.cfg.AVD, ErrStreamLingering)
		e.traceWith("save", serial, started, err, extra)
		return err
	}
	err := e.adb.SaveSnapshot(ctx, serial, WarmSnapshot)
	e.traceWith("save", serial, started, err, extra)
	return err
}

// awaitScrcpyExit waits, up to scrcpyGone, for no scrcpy server of loupe's
// pinned version to be left in the guest. Matching on the version leaves out
// another tool's server: a ws-scrcpy on this Mac attached its own
// "Server 1.19-ws8" to a fresh emulator, and the wait ran out on it at every
// save. It gives up quietly, reporting true when one was still there: a
// save with one inside is worse than none only in theory, and the shutdown
// it precedes was asked for regardless. The save's trace carries it as
// lingered.
func (e *Emulator) awaitScrcpyExit(ctx context.Context, serial string) bool {
	deadline := time.Now().Add(scrcpyGone)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		out, err := e.adb.Shell(ctx, serial, "pgrep", "-f", ShellQuote(scrcpyPattern(e.version)))
		if err != nil || strings.TrimSpace(out) == "" {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
	return true
}

// scrcpyPattern is the pgrep -f pattern for loupe's scrcpy server at version.
// adb shell runs pgrep under `sh -c`, whose command line holds the pattern
// itself; "[S]erver" matches the server's "Server" but not the literal text
// in that sh, which a plain pattern found on every call.
func scrcpyPattern(version string) string {
	return "com.genymobile.scrcpy.[S]erver " + regexp.QuoteMeta(version)
}
