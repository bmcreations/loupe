package android

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/lazyregexp"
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
	// frameSince converts the next whole millisecond to nanoseconds.
	maxFrameMillis = math.MaxInt64/1_000_000 - 1
	bootTickMillis = 10 // /proc/uptime truncates to centiseconds
)

var (
	gfxUptimeRE  = lazyregexp.New(`(?m)^Uptime: (\d+) Realtime: \d+`)
	gfxProcessRE = lazyregexp.New(`^\*\* Graphics info for pid (\d+) \[(.*)\] \*\*$`)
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

// WatchDraw checks for a cold start and calibrates the dispatch clock.
// Only the launch itself can take the final reading, after resolution.
func (t *Device) WatchDraw(ctx context.Context, pkg string) (target.DrawWatch, error) {
	return t.drawWatch(ctx, pkg, t.drewSince)
}

// /proc/uptime includes suspend, FrameCompleted and gfxinfo Uptime do not.
// Read boot time before gfxinfo. Adding the subsequent boot-time delta to
// gfxinfo's uptime gives an upper bound on monotonic time at dispatch, even
// if the device slept in between. This can discard a very early fresh frame.
const readBootTime = `read -r boot idle < /proc/uptime && echo "loupe-boot:$boot"`

var bootTimeRE = lazyregexp.New(`^loupe-boot:([0-9]+)\.([0-9]{2})$`)

// bootMillis reads the centiseconds printed by /proc/uptime without
// rounding them through floating point.
func bootMillis(line string) (int64, error) {
	m := bootTimeRE.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return 0, errors.New("missing device boot time")
	}
	return strconv.ParseInt(m[1]+m[2]+"0", 10, 64)
}

type dispatchKey struct{}

func (t *Device) drawWatch(ctx context.Context, pkg string, read func(context.Context, string, int, int64) (bool, error)) (target.DrawWatch, error) {
	var watch target.DrawWatch
	script, err := pidofScript(pkg)
	if err != nil {
		return watch, err
	}
	// A package with no process has no gfxinfo header. Use SystemUI's.
	out, err := t.readyShell(ctx, script+"; getprop ro.build.version.sdk; "+readBootTime+"; dumpsys gfxinfo com.android.systemui; echo "+readyEnd)
	if err != nil {
		return watch, err
	}
	pids, rest, err := parsePidofStatus(out)
	if err != nil {
		return watch, err
	}
	watch.Cold = len(pids) == 0
	dump, ok := strings.CutSuffix(strings.TrimSpace(rest), readyEnd)
	if !ok {
		return watch, errors.New("gfxinfo: the read was cut off")
	}
	sdk, dump, _ := strings.Cut(dump, "\n")
	if level, err := strconv.Atoi(strings.TrimSpace(sdk)); err == nil && level < framestatsSDK {
		return watch, nil
	}
	line, dump, _ := strings.Cut(dump, "\n")
	boot, err := bootMillis(line)
	if err != nil {
		return watch, err
	}
	uptime := gfxUptime(dump)
	if uptime == 0 {
		return watch, errors.New("gfxinfo: SystemUI's dump has no uptime to date frames from")
	}

	var since int64
	watch.AtLaunch = func(ctx context.Context, report func(error)) context.Context {
		mark := func(line string) {
			now, err := bootMillis(line)
			if err != nil || now < boot || now-boot > maxFrameMillis-uptime-bootTickMillis {
				report(errors.New("invalid boot time at launch dispatch"))
				return
			}
			// /proc/uptime truncates to 10 ms. frameSince also excludes
			// the entire millisecond truncated by gfxinfo.
			since = uptime + (now - boot) + bootTickMillis
			report(nil)
		}
		return context.WithValue(ctx, dispatchKey{}, mark)
	}
	watch.Fresh = func(ctx context.Context, pid int) (bool, error) {
		if since == 0 {
			return false, errors.New("missing frame baseline at dispatch")
		}
		return read(ctx, pkg, pid, since)
	}
	return watch, nil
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
	ms, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || ms > maxFrameMillis {
		return 0
	}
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
	return in.drawWatch(ctx, pkg, func(ctx context.Context, pkg string, pid int, since int64) (bool, error) {
		now, release, err := e.runningWithin(ctx)
		if err != nil {
			return false, err
		}
		defer release()
		return now.drewSince(ctx, pkg, pid, since)
	})
}
