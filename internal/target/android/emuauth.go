package android

import (
	"cmp"
	"context"
	"log"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

type authTiming struct {
	poll, retry, dialog time.Duration
}

// A saved guest can accept the host key again but leave adb on the
// transport it refused. Watch only boots we started. awaitBoot still
// decides whether the boot succeeded and how long to wait.
func (e *Emulator) awaitBootWithAuth(ctx context.Context, timing authTiming) (*Device, error) {
	serial := "emulator-" + strconv.Itoa(e.port)
	watch, cancel := context.WithCancel(ctx)
	done := make(chan int)
	go func() {
		done <- e.watchBootAuth(watch, serial, timing)
	}()
	in, err := e.awaitBoot(ctx)
	cancel()
	reconnects := <-done
	if reconnects == 0 {
		return in, err
	}

	dialogClosed := err == nil && in.dismissUSBDebugging(ctx, reconnects, cmp.Or(timing.dialog, time.Second))
	log.Printf("emulator %s: %s reconnects=%d booted=%t dialogClosed=%t", e.cfg.AVD, serial, reconnects, err == nil, dialogClosed)
	if e.cfg.Trace != nil {
		e.cfg.Trace(map[string]any{
			"kind":         "emulator",
			"action":       "reauthorize",
			"avd":          e.cfg.AVD,
			"serial":       serial,
			"reconnects":   reconnects,
			"dialogClosed": dialogClosed,
			"booted":       err == nil,
		})
	}
	return in, err
}

func (e *Emulator) watchBootAuth(ctx context.Context, serial string, timing authTiming) int {
	poll := cmp.Or(timing.poll, 250*time.Millisecond)
	delay := poll
	sent := 0
	for sent < 3 {
		select {
		case <-ctx.Done():
			return sent
		case <-e.exited:
			return sent
		case <-time.After(delay):
		}
		delay = poll
		devices, err := e.adb.Devices(ctx)
		if err != nil {
			continue
		}
		if !slices.ContainsFunc(devices, func(d DeviceInfo) bool {
			return d.Serial == serial && d.State == "unauthorized" && !d.USB
		}) {
			continue
		}

		// Another AVD can take the port. The console knows its name
		// even when the guest won't answer getprop.
		probe, cancel := context.WithTimeout(ctx, resolveTimeout)
		name, err := e.adb.ConsoleAVDName(probe, serial)
		cancel()
		if err != nil || name != e.cfg.AVD || closed(e.exited) {
			continue
		}
		cmd := exec.CommandContext(ctx, e.adb.bin(), "-s", serial, "reconnect")
		if cmd.Start() == nil {
			_ = cmd.Wait()
			// The guest can need a second refusal before it takes the key,
			// so retry soon, then leave a loaded host more time.
			delay = cmp.Or(timing.retry, 500*time.Millisecond) << (2 * sent)
			sent++
		}
	}
	return sent
}

// Each refused connection can put up its own dialog, and the last can arrive
// after the boot. Press Back once per dialog window, never twice for one that
// is still closing, and stop when every refusal is accounted for or nothing
// new has appeared for quiet.
func (t *Device) dismissUSBDebugging(ctx context.Context, refusals int, quiet time.Duration) bool {
	const dialog = "com.android.systemui/com.android.systemui.usb.UsbDebuggingActivity"
	seen := map[string]bool{}
	gone := false
	for until := time.Now().Add(quiet); ; {
		probe, cancel := context.WithDeadline(ctx, until)
		out, err := t.adb.Shell(probe, t.info.Serial, "dumpsys", "window", "displays")
		cancel()
		if err != nil {
			return gone
		}
		id, name := focusedBootWindow(out)
		switch {
		case name == dialog:
			gone = false
			if seen[id] || len(seen) == refusals {
				break
			}
			press, cancel := context.WithTimeout(ctx, quiet)
			err := t.PressKey(press, 4)
			cancel()
			if err != nil {
				return false
			}
			seen[id] = true
			until = time.Now().Add(quiet)
		case name != "":
			gone = len(seen) > 0
			if len(seen) == refusals {
				return gone
			}
		}
		select {
		case <-ctx.Done():
			return gone
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// focusedBootWindow returns the id and name of display 0's current window.
// The same activity can appear elsewhere in the dump, including on a
// different display.
func focusedBootWindow(dump string) (id, name string) {
	display, ok := afterDisplayZero(dump)
	if !ok {
		return "", ""
	}
	display, _, _ = strings.Cut(display, "mDisplayId=")
	for line := range strings.Lines(display) {
		if focus, ok := strings.CutPrefix(strings.TrimSpace(line), "mCurrentFocus=Window{"); ok {
			fields := strings.Fields(focus)
			if len(fields) == 3 {
				return fields[0], strings.TrimSuffix(fields[2], "}")
			}
			return "", ""
		}
	}
	return "", ""
}
