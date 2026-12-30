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

// On iOS 27.2 SpringBoard can take another four seconds after bootstatus.
// Leave four of the API's ten seconds for the dump on runtimes without the flag.
const axStartupWait = 6 * time.Second

// CoreSimulatorBridge caches the system app on the first accessibility
// request. Before SpringBoard registers it caches pid 0 for the whole boot.
func (in *simInput) waitForAX(ctx context.Context) error {
	select {
	case in.axLock <- struct{}{}:
		defer func() { <-in.axLock }()
	case <-ctx.Done():
		return errAXNoFrontmost
	}
	if ctx.Err() != nil {
		return errAXNoFrontmost
	}
	// An outside reboot can fit between listings. Check the old launchd_sim
	// is still alive without listing processes again on every hit test.
	epoch := in.epoch.Load()
	if in.axEpoch == epoch && in.axRoot != 0 && pidAlive(in.axRoot) {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, axStartupWait)
	defer cancel()
	root := liveRoot(wait, in.udid)
	for {
		ready, err := notifyActive(wait, in.udid, "com.apple.springboard.finishedstartup")
		if err != nil || ready || sleepCtx(wait, 100*time.Millisecond) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return errAXNoFrontmost
	}
	if epoch != in.epoch.Load() || root != 0 && !pidAlive(root) {
		return fmt.Errorf("%s shut down while waiting for SpringBoard", in.udid)
	}
	in.axRoot, in.axEpoch = root, epoch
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
