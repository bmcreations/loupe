package ios

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// errAXNoFrame is a tree whose root came back with no frame: an app with no
// accessibility loaded, or one still coming up.
var errAXNoFrame = errors.New("accessibility root has no frame")

// errAXNoFrontmost is simcap's `ui` finding no app in front (simcap's
// ax.swift throws "no frontmost application"): just after `simctl launch`
// returns, or while SpringBoard restarts. The reply parse maps simcap's exact
// text to it, so a change to that text in simcap turns the wait in Inspect
// off without a test here failing.
var errAXNoFrontmost = target.ErrNoFrontmostApp

// errAXStarting is a read refused because SpringBoard is not known to be up.
// The wait for it is over, so Inspect does not wait again for an app.
var errAXStarting = fmt.Errorf("%w: SpringBoard is still starting; retry in a few seconds", errAXNoFrontmost)

// axStartupWait is how long one call waits for SpringBoard: iOS 27.2 can take
// another four seconds after bootstatus, and four of the API's ten seconds
// are left for the dump. axStartupLimit is how long after a boot's first call
// one still refuses while SpringBoard is not known to be up, so a runtime that
// never sets the flag gets its tree. Variables so tests shorten them.
var (
	axStartupWait  = 6 * time.Second
	axStartupLimit = 30 * time.Second
)

// CoreSimulatorBridge caches the system app on the first accessibility
// request. Before SpringBoard registers it caches pid 0 for the whole boot.
func (in *simInput) waitForAX(ctx context.Context) error {
	select {
	case in.axLock <- struct{}{}:
		defer func() { <-in.axLock }()
	case <-ctx.Done():
		return errAXStarting
	}
	if ctx.Err() != nil {
		return errAXStarting
	}
	wait, cancel := context.WithTimeout(ctx, axStartupWait)
	defer cancel()
	// An outside reboot can fit between listings. Check the old launchd_sim
	// is still alive without listing processes again on every hit test.
	epoch := in.epoch.Load()
	fresh := in.axSince.IsZero() || in.axEpoch != epoch
	if fresh || in.axRoot == 0 || !pidAlive(in.axRoot) {
		// When ps gave no root last time, this is taken as the same boot, or
		// the limit would start over on every call.
		if fresh || in.axRoot != 0 {
			in.axSince = time.Now()
		}
		in.axRoot, in.axEpoch, in.axReady = liveRoot(wait, in.udid), epoch, false
	}
	// Past the limit nothing is checked, so a caller with a deadline shorter
	// than axStartupWait gets its read too.
	left := axStartupLimit - time.Since(in.axSince)
	if in.axReady || left <= 0 {
		return nil
	}
	wait, cancelLeft := context.WithTimeout(wait, left)
	defer cancelLeft()
	starting := true
	for {
		ready, err := notifyActive(wait, in.udid, "com.apple.springboard.finishedstartup")
		// A check that ran out of time leaves the last answer standing. One
		// that failed says nothing, and the read goes ahead.
		if err == nil || wait.Err() == nil {
			starting = err == nil && !ready
		}
		if err != nil || ready || sleepCtx(wait, 100*time.Millisecond) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return errAXStarting
	}
	if epoch != in.epoch.Load() || in.axRoot != 0 && !pidAlive(in.axRoot) {
		return fmt.Errorf("%s shut down while waiting for SpringBoard", in.udid)
	}
	if starting && time.Since(in.axSince) < axStartupLimit {
		return errAXStarting
	}
	in.axReady = true
	return nil
}

// axFrontWait is how long Inspect waits for an app to come to the front,
// asking every axFrontRetryEvery. axFrontDumpBudget is how long one retry
// dump may run: a dump slower than the time left in the wait still finishes,
// so a plain give-up does not cut the helper, and a hung dump ends here
// rather than at the helper's own timeout. Variables so tests shorten them.
var (
	axFrontWait       = 3 * time.Second
	axFrontRetryEvery = 200 * time.Millisecond
	axFrontDumpBudget = 2 * time.Second
)

// axPrefs are the com.apple.Accessibility keys that make apps on a simulator
// load accessibility. An XCUITest run sets them and turns them off again
// when it ends, after which every app answers with an empty root and its
// axserver port is unknown ("AX Lookup problem - errorCode:1102 ... Unknown
// service name portName:'com.apple.iphone.axserver'"). See traps.md, 60.
var axPrefs = []string{"AccessibilityEnabled", "ApplicationAccessibilityEnabled"}

// axNotifications tell running processes to reread those keys.
var axNotifications = []string{"com.apple.accessibility.cache.ax", "com.apple.accessibility.cache.app.ax"}

// axSettle is how long apps get to load accessibility once it is turned on.
const axSettle = time.Second

// enableAppAccessibility turns axPrefs on where any is off, and reports
// whether it changed anything. A simulator whose keys are already on is
// left alone: its empty root is an app still launching.
func (s *Simulator) enableAppAccessibility(ctx context.Context) (bool, error) {
	spawn := func(args ...string) ([]byte, error) {
		return simctlCmd(ctx, s.UDID(), append([]string{"spawn", s.UDID()}, args...)...).Output()
	}
	changed := false
	for _, k := range axPrefs {
		out, _ := spawn("defaults", "read", "com.apple.Accessibility", k)
		if axPrefOn(string(out)) {
			continue
		}
		if _, err := spawn("defaults", "write", "com.apple.Accessibility", k, "-bool", "true"); err != nil {
			return changed, fmt.Errorf("turn on %s: %w", k, err)
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	for _, n := range axNotifications {
		_, _ = spawn("notifyutil", "-p", n)
	}
	return true, sleepCtx(ctx, axSettle)
}

// axPrefOn reads `defaults read`'s answer for a boolean key.
func axPrefOn(out string) bool {
	v := strings.TrimSpace(out)
	return v == "1" || strings.EqualFold(v, "true")
}
