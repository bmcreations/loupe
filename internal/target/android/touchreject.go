package android

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrTouchRejected is a touch `input` sent and Android's input dispatcher
// threw away. `input` exits 0 regardless, so without reading the log a tap
// that did nothing reads as one that landed (docs/internals/traps.md, trap 50).
var ErrTouchRejected = errors.New("the device rejected the touch")

// touchLogMarker separates `input`'s own output from the log read after it.
const touchLogMarker = "__loupe_log__"

// touchInput runs `input <args>` and reports a touch the dispatcher logged as
// refused. The rejection is logged before `input` returns: on emulator-5554
// the read straight after found it every time. Args are digits and a verb,
// never caller text, so they go into the script as they are.
//
// The log comes from the follower in touchlog.go when there is one, and from
// a read after the touch when there is not. That read makes logd go through
// its whole buffer to find the start time, which on the Seeker (Android 16,
// 16 MiB ring full) took 0.77s of every tap.
func (t *Device) touchInput(ctx context.Context, args ...string) error {
	if !t.info.Ready() {
		return fmt.Errorf("device %s is in state %q", t.info.Serial, t.info.State)
	}
	if w := t.touches.watch(ctx, t.adb, t.info.Serial); w != nil {
		return t.watchedTouch(ctx, w, args)
	}
	script := touchStart + `; input ` + strings.Join(args, " ") +
		`; r=$?; echo ` + touchLogMarker + `; ` + touchLogRead(`"$s"`) + `; exit $r`
	out, err := t.adb.Shell(ctx, t.info.Serial, script)
	head, log, _ := strings.Cut(out, touchLogMarker)
	if err := inputFailed(args[0], head, err); err != nil {
		return err
	}
	return rejected(args[0], log)
}

// watchedTouch sends the touch and then a log line of its own, and takes the
// follower's word once it has read that line. The touch goes out once: when
// the line does not come back, only the log is read again.
func (t *Device) watchedTouch(ctx context.Context, w *touchWatch, args []string) error {
	defer w.close()
	script := touchStart + `; echo "$s"; input ` + strings.Join(args, " ") +
		`; r=$?; log -t ` + touchLogTag + ` ` + w.nonce + `; exit $r`
	out, err := t.adb.Shell(ctx, t.info.Serial, script)
	since, head, _ := strings.Cut(out, "\n")
	if err := inputFailed(args[0], head, err); err != nil {
		return err
	}
	line, ok := w.wait(ctx)
	if ok {
		return rejected(args[0], line)
	}
	since = strings.TrimSpace(since)
	if since == "" || strings.Trim(since, "0123456789.") != "" {
		return fmt.Errorf("input %s: the device's clock reads %q, so its log could not be checked for a rejected touch", args[0], since)
	}
	log, err := t.adb.Shell(ctx, t.info.Serial, touchLogRead(ShellQuote(since))+"; exit 0")
	if err != nil {
		return fmt.Errorf("input %s: read the log: %w", args[0], err)
	}
	return rejected(args[0], log)
}

// touchStart sets s to device time in milliseconds, the form
// `logcat -v epoch -T` takes.
const touchStart = `s=$(date +%s.%N); s=${s%??????}`

// touchLogRead prints the dispatcher's errors from since on. Only the main
// buffer: InputDispatcher is native and logs there, and logcat's default
// reads main and system, which took the Seeker 1.47s against 0.77s.
func touchLogRead(since string) string {
	return `logcat -b main -d -v epoch -T ` + since + ` -s InputDispatcher:E`
}

func inputFailed(verb, out string, err error) error {
	msg := strings.TrimSpace(out)
	if err != nil {
		return fmt.Errorf("input %s: %w: %s", verb, err, msg)
	}
	if strings.Contains(msg, "Exception") {
		return fmt.Errorf("input %s: %s", verb, msg)
	}
	return nil
}

func rejected(verb, log string) error {
	if reason, ok := touchRejection(log); ok {
		return fmt.Errorf("input %s: %w: %s", verb, ErrTouchRejected, reason)
	}
	return nil
}

// touchRejection finds an injected event the dispatcher refused in a
// logcat excerpt and returns its reason.
func touchRejection(log string) (string, bool) {
	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, "InputDispatcher") || !strings.Contains(line, "Inconsistent event") {
			continue
		}
		_, reason, ok := strings.Cut(line, "reason: ")
		if !ok {
			continue
		}
		// "Injection on 0: <why>" names the display; the why is what helps.
		if _, why, ok := strings.Cut(reason, ": "); ok && strings.HasPrefix(reason, "Injection") {
			reason = why
		}
		return strings.TrimSpace(reason), true
	}
	return "", false
}
