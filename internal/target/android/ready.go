package android

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// What a launch's readiness wait reads from an Android device. Each read is
// one adb shell bounded by ctx that sends the app no input, and each fails
// rather than answer from a call that did not finish.
//
// A drawn frame comes from `dumpsys gfxinfo <pkg> framestats`, whose
// FrameCompleted is on the monotonic clock its "Uptime:" header prints in
// ms. A process that is gone has no section there, and a still window adds no
// row, so neither passes for a frame of the launch. An app that draws without
// HWUI adds no row either.

var (
	_ target.DrawnHost = (*Device)(nil)
	_ target.DrawnHost = (*Emulator)(nil)
)

const (
	// pidofStatus precedes pidof's exit status, which tells no process from
	// an adb call that printed nothing.
	pidofStatus = "loupe-pidof:"
	// readyEnd is the last line of a read that ran to its end.
	readyEnd = "loupe-end"

	gfxHeader = "Applications Graphics Acceleration Info:"
	// framestatsSDK is Android 6, the first with `gfxinfo framestats`.
	framestatsSDK = 23
	// gfxSkippedFrame is HWUI's FrameInfoFlags::SkippedFrame: nothing was
	// drawn for that row.
	gfxSkippedFrame = 1 << 3
)

var (
	gfxUptimeRE  = regexp.MustCompile(`(?m)^Uptime: (\d+) Realtime: \d+`)
	gfxProcessRE = regexp.MustCompile(`^\*\* Graphics info for pid (\d+) \[(.*)\] \*\*$`)
)

// CheckReady is nil: a device adb reaches can always be waited on.
func (t *Device) CheckReady(context.Context) error { return nil }

// FrontApp is the package of display 0's top resumed activity, the display
// scrcpy streams, or "" when that display names none.
func (t *Device) FrontApp(ctx context.Context) (string, error) {
	out, err := t.readyShell(ctx, "dumpsys activity activities")
	if err != nil {
		return "", err
	}
	section, ok := displayZeroSection(out)
	if !ok {
		if displayHeaderRE.MatchString(out) {
			return "", nil
		}
		section = out
	}
	pkg, _, _ := findResumedActivity(section)
	return pkg, nil
}

// AppAlive reports whether pid is still one of pkg's processes, or whether
// pkg has any when pid is 0.
func (t *Device) AppAlive(ctx context.Context, pkg string, pid int) (bool, error) {
	script, err := pidofScript(pkg)
	if err != nil {
		return false, err
	}
	out, err := t.readyShell(ctx, script)
	if err != nil {
		return false, err
	}
	pids, _, err := parsePidofStatus(out)
	if err != nil {
		return false, err
	}
	if pid == 0 {
		return len(pids) > 0, nil
	}
	return slices.Contains(pids, pid), nil
}

// WatchDraw records whether pkg has a process and the device's uptime, which
// Fresh then wants a frame to be newer than. A nil Fresh says the device has
// no framestats. A read that failed is an error instead, with Cold still set
// when pidof had answered.
func (t *Device) WatchDraw(ctx context.Context, pkg string) (target.DrawWatch, error) {
	cold, since, err := t.drawBaseline(ctx, pkg)
	if err != nil {
		return target.DrawWatch{Cold: cold}, err
	}
	return drawWatch(cold, since, func(ctx context.Context, pid int) (bool, error) {
		return t.drewSince(ctx, pkg, pid, since)
	}), nil
}

func drawWatch(cold bool, since int64, fresh func(context.Context, int) (bool, error)) target.DrawWatch {
	if since == 0 {
		return target.DrawWatch{Cold: cold}
	}
	return target.DrawWatch{Cold: cold, Fresh: fresh}
}

// drawBaseline reads whether pkg has no process, and the device's uptime in
// ms, 0 on a release with no framestats. gfxinfo prints no header for a
// package with no process, so the clock is read off SystemUI's.
func (t *Device) drawBaseline(ctx context.Context, pkg string) (cold bool, uptimeMs int64, err error) {
	script, err := pidofScript(pkg)
	if err != nil {
		return false, 0, err
	}
	out, err := t.readyShell(ctx, script+"; getprop ro.build.version.sdk; dumpsys gfxinfo com.android.systemui; echo "+readyEnd)
	if err != nil {
		return false, 0, err
	}
	pids, rest, err := parsePidofStatus(out)
	if err != nil {
		return false, 0, err
	}
	cold = len(pids) == 0
	dump, ok := strings.CutSuffix(strings.TrimSpace(rest), readyEnd)
	if !ok {
		return cold, 0, errors.New("gfxinfo: the read was cut off")
	}
	sdk, dump, _ := strings.Cut(dump, "\n")
	if level, err := strconv.Atoi(strings.TrimSpace(sdk)); err == nil && level < framestatsSDK {
		return cold, 0, nil
	}
	if uptimeMs = gfxUptime(dump); uptimeMs == 0 {
		return cold, 0, errors.New("gfxinfo: SystemUI's dump has no uptime to date frames from")
	}
	return cold, uptimeMs, nil
}

// drewSince reports whether pkg's process pid, or any process named pkg when
// pid is 0, completed a frame after the device's uptime passed since ms.
func (t *Device) drewSince(ctx context.Context, pkg string, pid int, since int64) (bool, error) {
	out, err := t.readyShell(ctx, "dumpsys gfxinfo "+ShellQuote(pkg)+" framestats; echo "+readyEnd)
	if err != nil {
		return false, err
	}
	dump, ok := strings.CutSuffix(strings.TrimSpace(out), readyEnd)
	if !ok {
		return false, errors.New("gfxinfo: the read was cut off")
	}
	return frameSince(dump, pkg, pid, since)
}

// readyShell is Shell, counting a call ctx cut short as failed whatever it
// printed.
func (t *Device) readyShell(ctx context.Context, script string) (string, error) {
	out, err := t.adb.Shell(ctx, t.info.Serial, script)
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
		return "", fmt.Errorf("adb shell on %s: %w: %s", t.info.Serial, err, first)
	}
	return out, nil
}

func pidofScript(pkg string) (string, error) {
	if !ValidPackageName(pkg) {
		return "", fmt.Errorf("%w: %q is not a package name", target.ErrBadLaunchName, pkg)
	}
	return "pidof " + ShellQuote(pkg) + "; echo " + pidofStatus + "$?", nil
}

// parsePidofStatus reads pidofScript's output: the processes pidof named,
// none when it exited saying there are none, and what was printed after it.
func parsePidofStatus(out string) (pids []int, rest string, err error) {
	before, after, ok := strings.Cut(out, pidofStatus)
	if !ok {
		return nil, "", errors.New("pidof: no answer")
	}
	status, rest, _ := strings.Cut(after, "\n")
	status = strings.TrimSpace(status)
	fields := strings.Fields(before)
	if status == "1" && len(fields) == 0 {
		return nil, rest, nil
	}
	if status == "0" {
		for _, f := range fields {
			pid, err := strconv.Atoi(f)
			if err != nil || pid <= 0 {
				return nil, "", fmt.Errorf("pidof printed %q", strings.TrimSpace(before))
			}
			pids = append(pids, pid)
		}
		if len(pids) > 0 {
			return pids, rest, nil
		}
	}
	return nil, "", fmt.Errorf("pidof exited %s printing %q", status, strings.TrimSpace(before))
}

// gfxUptime is the uptime in a gfxinfo dump's header, or 0 without one.
func gfxUptime(dump string) int64 {
	_, body, ok := strings.Cut(dump, gfxHeader)
	if !ok {
		return 0
	}
	m := gfxUptimeRE.FindStringSubmatch(body)
	if m == nil {
		return 0
	}
	ms, _ := strconv.ParseInt(m[1], 10, 64)
	return ms
}

// frameSince reads a framestats dump of pkg for a frame completed after the
// millisecond since. A dump that is partly unreadable is refused whole.
func frameSince(dump, pkg string, pid int, since int64) (bool, error) {
	if strings.TrimSpace(dump) == "No process found for: "+pkg {
		return false, nil
	}
	// system_server appends these when a process does not finish its dump.
	if strings.Contains(dump, "DUMP TIMEOUT") || strings.Contains(dump, "while dumping") {
		return false, errors.New("gfxinfo: the dump failed")
	}
	switch now := gfxUptime(dump); {
	case now == 0:
		return false, errors.New("gfxinfo: not a dump")
	case now < since:
		return false, errors.New("gfxinfo: the device restarted since the launch")
	}
	// Uptime is cut to the millisecond, so only a frame past the whole of
	// that millisecond is surely newer.
	after := (since + 1) * 1_000_000

	var mine, inBlock, fresh bool
	var columns, flagsAt, doneAt int
	for line := range strings.SplitSeq(dump, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "---PROFILEDATA---":
			inBlock, columns = !inBlock, 0
		case !inBlock:
			if m := gfxProcessRE.FindStringSubmatch(line); m != nil {
				p, _ := strconv.Atoi(m[1])
				mine = m[2] == pkg && (pid == 0 || p == pid)
			}
		case columns == 0:
			names := strings.Split(strings.TrimSuffix(line, ","), ",")
			flagsAt, doneAt = slices.Index(names, "Flags"), slices.Index(names, "FrameCompleted")
			if flagsAt < 0 || doneAt < 0 {
				return false, errors.New("gfxinfo: framestats has no Flags or FrameCompleted column")
			}
			columns = len(names)
		default:
			row := strings.Split(strings.TrimSuffix(line, ","), ",")
			if len(row) != columns {
				return false, errors.New("gfxinfo: a framestats row is incomplete")
			}
			flags, ferr := strconv.ParseInt(row[flagsAt], 10, 64)
			done, derr := strconv.ParseInt(row[doneAt], 10, 64)
			if err := errors.Join(ferr, derr); err != nil {
				return false, fmt.Errorf("gfxinfo: %w", err)
			}
			if mine && flags&gfxSkippedFrame == 0 && done > after {
				fresh = true
			}
		}
	}
	if inBlock {
		return false, errors.New("gfxinfo: framestats was cut off")
	}
	return fresh, nil
}

// CheckReady neither boots nor wakes the emulator.
func (e *Emulator) CheckReady(context.Context) error { return nil }

func (e *Emulator) FrontApp(ctx context.Context) (string, error) {
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return in.FrontApp(ctx)
}

func (e *Emulator) AppAlive(ctx context.Context, pkg string, pid int) (bool, error) {
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return in.AppAlive(ctx, pkg, pid)
}

// WatchDraw's Fresh takes the running device on each call, since the one
// there now may not be the one that was there before the launch.
func (e *Emulator) WatchDraw(ctx context.Context, pkg string) (target.DrawWatch, error) {
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return target.DrawWatch{}, err
	}
	defer done()
	cold, since, err := in.drawBaseline(ctx, pkg)
	if err != nil {
		return target.DrawWatch{Cold: cold}, err
	}
	return drawWatch(cold, since, func(ctx context.Context, pid int) (bool, error) {
		now, release, err := e.runningWithin(ctx)
		if err != nil {
			return false, err
		}
		defer release()
		return now.drewSince(ctx, pkg, pid, since)
	}), nil
}
