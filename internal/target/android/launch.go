package android

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

var (
	// ErrNoLaunchActivity is an installed package with no activity in the
	// launcher category, such as a library or a service-only app, so there
	// is nothing to open without naming an activity.
	ErrNoLaunchActivity = errors.New("app has no launcher activity")
	// ErrNoSuchActivity is a named activity the package does not declare.
	ErrNoSuchActivity = errors.New("no such activity")
)

// activityNameRE is a Java class name, qualified or relative to the
// package with a leading dot. $ is allowed for a nested class.
var activityNameRE = lazyregexp.New(`^\.?[A-Za-z_][A-Za-z0-9_$]*(\.[A-Za-z_][A-Za-z0-9_$]*)*$`)

// ValidActivityName reports whether s is shaped like an activity class name.
func ValidActivityName(s string) bool { return activityNameRE.MatchString(s) }

// Launch starts pkg's launcher activity, or the named one.
//
// It resolves the launcher activity with `cmd package resolve-activity` and
// starts it with `am start -W -n`, rather than `monkey -p <pkg> -c LAUNCHER
// 1`, because the two-step route says what happened. On emulator-5554 monkey
// printed "No activities found to run" and exited 252 alike for a package
// that was not installed and one with no launcher activity, and names no
// activity when it works. resolve-activity names the component, `pm path`
// tells the two failures apart, and -W makes am wait for the activity and
// print the one that actually came up.
func (t *Device) Launch(ctx context.Context, pkg, activity string) (*target.LaunchResult, error) {
	if !t.info.Ready() {
		return nil, fmt.Errorf("%w: device %s is in state %q", target.ErrDeviceUnreachable, t.info.Serial, t.info.State)
	}
	return launchAndroid(ctx, func(ctx context.Context, args ...string) (string, error) {
		return t.adb.Shell(ctx, t.info.Serial, args...)
	}, pkg, activity)
}

// CheckLaunch implements Launcher.
func (t *Device) CheckLaunch(pkg, activity string) error {
	return CheckLaunch(pkg, activity)
}

// Terminate implements target.Terminator.
func (t *Device) Terminate(ctx context.Context, pkg string) error {
	if !t.info.Ready() {
		return fmt.Errorf("%w: device %s is in state %q", target.ErrDeviceUnreachable, t.info.Serial, t.info.State)
	}
	return terminateAndroid(ctx, func(ctx context.Context, args ...string) (string, error) {
		return t.adb.Shell(ctx, t.info.Serial, args...)
	}, pkg)
}

// terminateAndroid is Terminate over a shellFunc. `am force-stop` exits 0
// and prints nothing for a package that is not installed, so `pm path`
// asks first, the way noActivityReason does.
func terminateAndroid(ctx context.Context, sh shellFunc, pkg string) error {
	if err := CheckLaunch(pkg, ""); err != nil {
		return err
	}
	out, err := sh(ctx, "pm", "path", ShellQuote(pkg))
	if err == nil && !strings.Contains(out, "package:") {
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, pkg)
	}
	if out, err := sh(ctx, "am", "force-stop", ShellQuote(pkg)); err != nil {
		return fmt.Errorf("am force-stop %s: %w: %s", pkg, err, strings.TrimSpace(out))
	}
	return nil
}

// CheckLaunch is the pattern check that keeps pkg and activity safe
// to hand to the device's shell.
func CheckLaunch(pkg, activity string) error {
	if !ValidPackageName(pkg) {
		return fmt.Errorf("%w: %q is not a package name", target.ErrBadLaunchName, pkg)
	}
	if activity != "" && !ValidActivityName(activity) {
		return fmt.Errorf("%w: %q is not an activity name", target.ErrBadLaunchName, activity)
	}
	return nil
}

// CheckLaunchOptions implements target.OptionLauncher: Android takes
// relaunch alone. An Android app's process gets no arguments or
// environment from its launcher; what an intent carries is extras, which
// loupe does not send.
func (t *Device) CheckLaunchOptions(o target.LaunchOptions) error {
	return checkAndroidLaunchOptions(o)
}

func checkAndroidLaunchOptions(o target.LaunchOptions) error {
	if len(o.Args) > 0 || len(o.Env) > 0 {
		return fmt.Errorf("%w: an Android launch takes relaunch alone; args and env are for an iOS simulator", target.ErrBadLaunchOptions)
	}
	return o.Check()
}

// LaunchWithOptions implements target.OptionLauncher. relaunch is `am
// start -S`, which force-stops the package before it starts the activity.
func (t *Device) LaunchWithOptions(ctx context.Context, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	if !t.info.Ready() {
		return nil, false, fmt.Errorf("%w: device %s is in state %q", target.ErrDeviceUnreachable, t.info.Serial, t.info.State)
	}
	return launchAndroidOptions(ctx, func(ctx context.Context, args ...string) (string, error) {
		return t.adb.Shell(ctx, t.info.Serial, args...)
	}, pkg, activity, o)
}

var _ target.OptionLauncher = (*Device)(nil)

// launchAndroidOptions is LaunchWithOptions over a shellFunc. relaunched
// is whether pidof found the package running before `am start -S`.
func launchAndroidOptions(ctx context.Context, sh shellFunc, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	if err := checkAndroidLaunchOptions(o); err != nil {
		return nil, false, err
	}
	if !o.Relaunch {
		res, err := launchAndroid(ctx, sh, pkg, activity)
		return res, false, err
	}
	if err := CheckLaunch(pkg, activity); err != nil {
		return nil, false, err
	}
	running := parsePidof(sh(ctx, "pidof", ShellQuote(pkg))) > 0
	res, err := startAndroid(ctx, sh, pkg, activity, true)
	if err != nil {
		return nil, false, err
	}
	return res, running, nil
}

// launchAndroid is Launch over a shellFunc, so it can be tested without a
// device. pkg and activity reach the device's shell only after their
// pattern check and through ShellQuote.
func launchAndroid(ctx context.Context, sh shellFunc, pkg, activity string) (*target.LaunchResult, error) {
	if err := CheckLaunch(pkg, activity); err != nil {
		return nil, err
	}
	return startAndroid(ctx, sh, pkg, activity, false)
}

// startAndroid resolves and starts the activity for a checked pkg and
// activity, force-stopping the package first when stop is set.
func startAndroid(ctx context.Context, sh shellFunc, pkg, activity string, stop bool) (*target.LaunchResult, error) {
	var component string
	if activity != "" {
		component = pkg + "/" + activity
	} else {
		out, err := sh(ctx, "cmd", "package", "resolve-activity", "--brief",
			"-c", "android.intent.category.LAUNCHER", ShellQuote(pkg))
		if err != nil {
			return nil, fmt.Errorf("resolve-activity %s: %w: %s", pkg, err, strings.TrimSpace(out))
		}
		var ok bool
		if component, ok = parseResolveActivity(out); !ok {
			return nil, noActivityReason(ctx, sh, pkg)
		}
	}
	am := []string{"am", "start", "-W"}
	if stop {
		am = append(am, "-S")
	}
	am = append(am, "-n", ShellQuote(component))
	mark, _ := ctx.Value(dispatchKey{}).(func(string))
	if mark != nil {
		// No adb round trip between the clock read and am. Even a failed
		// clock read must still dispatch the launch exactly once.
		am = append([]string{readBootTime + ";"}, am...)
	}
	out, err := sh(ctx, am...)
	if mark != nil {
		line, rest, _ := strings.Cut(out, "\n")
		mark(line)
		if strings.HasPrefix(line, "loupe-boot:") {
			out = rest
		}
	}
	res, err := parseAmStart(component, out, err)
	if err != nil {
		return nil, err
	}
	// The launch stands whatever pidof says; a pid it cannot give is 0.
	res.PID = parsePidof(sh(ctx, "pidof", ShellQuote(pkg)))
	return res, nil
}

// parsePidof is the first pid `pidof` printed, or 0 when it printed none.
// A package's main process is named exactly the package, so its other
// processes (pkg:remote) do not match.
func parsePidof(out string, _ error) int {
	f := strings.Fields(out)
	if len(f) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil {
		return 0
	}
	return pid
}

// parseResolveActivity reads the component from `resolve-activity --brief`,
// which prints the match details and then pkg/class on the last line. For a
// package it cannot resolve it prints "No activity found" and still exits 0.
func parseResolveActivity(out string) (string, bool) {
	line := target.LastLine(strings.TrimSpace(out))
	pkg, cls, ok := strings.Cut(line, "/")
	if !ok || !ValidPackageName(pkg) || !ValidActivityName(cls) {
		return "", false
	}
	return line, true
}

// noActivityReason tells a package that is not installed from one with no
// launcher activity, which resolve-activity answers identically.
func noActivityReason(ctx context.Context, sh shellFunc, pkg string) error {
	out, _ := sh(ctx, "pm", "path", ShellQuote(pkg))
	if strings.Contains(out, "package:") {
		return fmt.Errorf("%w: %s", ErrNoLaunchActivity, pkg)
	}
	return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, pkg)
}

// parseAmStart decides whether `am start -W` started anything. A component
// that does not exist prints "Error type 3" and an "Error:" line, and exits
// 1 on emulator-5554; older devices exit 0 after printing it, so an Error
// line fails the launch whatever the status says. An app already in front
// prints "Warning: Activity not started, intent has been delivered to
// currently running top-most instance" with "Status: ok", which is success:
// the app is in front, as asked.
//
// "Status: timeout" with an Activity line is success too: the intent
// reached that activity and only its first draw was slow. Through a spare
// server on api34_emoji_check, Chrome answered that way to two of three
// VIEW intents for https://example.com after 12-24s, and was in front.
func parseAmStart(component, out string, runErr error) (*target.LaunchResult, error) {
	res, err := ParseAm(component, out, runErr)
	if err != nil {
		return nil, err
	}
	if res.Activity == "" {
		res.Activity = component
	}
	return res, nil
}

// ParseAm is parseAmStart without the fallback to the component asked for,
// which a VIEW intent does not have. label names what was started in an
// error, and is all of the request an error carries.
func ParseAm(label, out string, runErr error) (*target.LaunchResult, error) {
	out = strings.TrimSpace(out)
	var res target.LaunchResult
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Error:"):
			msg := strings.TrimSpace(strings.TrimPrefix(line, "Error:"))
			if strings.HasSuffix(msg, "does not exist.") {
				return nil, fmt.Errorf("%w: am start %s: %s", ErrNoSuchActivity, label, msg)
			}
			if strings.Contains(msg, "unable to resolve Intent") {
				// The line goes on to print the intent, data URI and all,
				// so it is not kept.
				return nil, fmt.Errorf("%w: am start %s", target.ErrNoURLHandler, label)
			}
			return nil, fmt.Errorf("am start %s: %s", label, msg)
		case strings.HasPrefix(line, "Activity:"):
			res.Activity = strings.TrimSpace(strings.TrimPrefix(line, "Activity:"))
		}
	}
	if runErr != nil {
		return nil, fmt.Errorf("am start %s: %w: %s", label, runErr, target.LastLine(out))
	}
	if strings.Contains(out, "Status: ok") {
		return &res, nil
	}
	if strings.Contains(out, "Status: timeout") && res.Activity != "" {
		res.TimedOut = true
		return &res, nil
	}
	return nil, fmt.Errorf("am start %s: %q", label, out)
}

// AAPT2Binary is aapt2 from the newest build-tools in the SDK, or "" when
// there is none. launchd's PATH does not reach the SDK, for the reason
// SDKRoot gives, so PATH is not consulted. Versions are compared as
// numbers, so 37.0.0 beats 4.0.0 and 36.1.0 beats 36.0.0.
func AAPT2Binary(sdk string) string {
	if sdk == "" {
		return ""
	}
	dirs, err := os.ReadDir(filepath.Join(sdk, "build-tools"))
	if err != nil {
		return ""
	}
	best, bestVer := "", []int(nil)
	for _, d := range dirs {
		ver, ok := buildToolsVersion(d.Name())
		if !ok {
			continue
		}
		p := filepath.Join(sdk, "build-tools", d.Name(), "aapt2")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if bestVer == nil || versionLess(bestVer, ver) {
			best, bestVer = p, ver
		}
	}
	return best
}

// buildToolsVersion reads a build-tools directory name such as 36.1.0. A
// preview such as 37.0.0-rc1 is skipped rather than ranked.
func buildToolsVersion(name string) ([]int, bool) {
	parts := strings.Split(name, ".")
	ver := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		ver[i] = n
	}
	return ver, true
}

func versionLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// APKPackage reads the package name out of an APK with `aapt2 dump
// packagename`. A config split carries its base's package name, so any one
// APK of an install-multiple answers for the whole set.
func APKPackage(ctx context.Context, aapt2, apk string) (string, error) {
	if aapt2 == "" {
		return "", errors.New("aapt2 not found: no Android SDK build-tools")
	}
	out, err := exec.CommandContext(ctx, aapt2, "dump", "packagename", apk).CombinedOutput()
	name := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("aapt2 dump packagename: %w: %s", err, target.LastLine(name))
	}
	if !ValidPackageName(name) {
		return "", fmt.Errorf("aapt2 dump packagename printed %q", name)
	}
	return name, nil
}

// badgingRE reads the first line of `aapt2 dump badging`.
var badgingRE = lazyregexp.New(`(?m)^package: name='([^']*)' versionCode='(\d*)' versionName='([^']*)'`)

// APKVersion reads the package name and versions an APK declares, with `aapt2
// dump badging`. aapt2 can exit non-zero after printing the package line, so
// the line decides.
func APKVersion(ctx context.Context, aapt2, apk string) (target.InstalledApp, error) {
	if aapt2 == "" {
		return target.InstalledApp{}, errors.New("aapt2 not found: no Android SDK build-tools")
	}
	out, err := exec.CommandContext(ctx, aapt2, "dump", "badging", apk).Output()
	m := badgingRE.FindSubmatch(out)
	if m == nil || !ValidPackageName(string(m[1])) {
		// Only stdout is read as output. Stderr is for the message.
		msg := "aapt2 dump badging: no package line"
		if err != nil {
			msg += ": " + err.Error()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(bytes.TrimSpace(ee.Stderr)) > 0 {
			msg += ": " + target.LastLine(string(ee.Stderr))
		}
		return target.InstalledApp{}, errors.New(msg)
	}
	code, _ := strconv.Atoi(string(m[2]))
	return target.InstalledApp{Package: string(m[1]), VersionCode: code, VersionName: string(m[3])}, nil
}

// ParseAmStarting decides whether `am start` without -W started component.
// Without -W am prints "Starting: Intent { cmp=<component> }" and no
// Status line, so the Starting line has to name component, in either the
// short form (pkg/.Main) or the full one (pkg/pkg.Main). am prints that
// line before it fails, so it proves nothing alone: any Error or Exception
// line, or a non-zero exit, fails the launch. An "Error:" line maps the way
// ParseAm maps it, so a missing activity is still ErrNoSuchActivity.
//
// On a wear apksim, `am start -n` for a full class name printed the short
// form and exited 0.
func ParseAmStarting(component, out string, runErr error) (*target.LaunchResult, error) {
	out = strings.TrimSpace(out)
	started, bad := false, ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Error:"):
			_, err := ParseAm(component, line, nil)
			return nil, err
		case strings.HasPrefix(line, "Starting: Intent {"):
			// Before the Exception case: the component itself may have
			// Exception in its name.
			started = started || sameComponent(intentComponent(line), component)
		case strings.HasPrefix(line, "Error"), strings.Contains(line, "Exception"):
			// "Error type 3" comes before the "Error:" line that says
			// what went wrong, so keep reading.
			if bad == "" {
				bad = line
			}
		}
	}
	if bad != "" {
		return nil, fmt.Errorf("am start %s: %s", component, bad)
	}
	if runErr != nil {
		return nil, fmt.Errorf("am start %s: %w: %s", component, runErr, target.LastLine(out))
	}
	if !started {
		return nil, fmt.Errorf("am start %s: %q", component, out)
	}
	return &target.LaunchResult{Activity: component}, nil
}

// intentComponent is the cmp= field of an intent as am prints it, or "".
func intentComponent(line string) string {
	_, rest, ok := strings.Cut(line, " cmp=")
	if !ok {
		return ""
	}
	if i := strings.IndexAny(rest, " }"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// sameComponent reports whether a and b name one activity, either written
// relative to its package with a leading dot or in full.
func sameComponent(a, b string) bool {
	full := func(c string) string {
		pkg, cls, ok := strings.Cut(c, "/")
		if ok && strings.HasPrefix(cls, ".") {
			return pkg + "/" + pkg + cls
		}
		return c
	}
	return a != "" && full(a) == full(b)
}
