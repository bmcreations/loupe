package android

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// KeyboardEvent.key accepts W3C key names. Its numeric keyCode field
// accepts physical scan codes, so leave unmapped Android codes to Device.
var emulatorKeys = map[int]string{
	3: "GoHome", 4: "GoBack", 187: "AppSwitch", 26: "Power",
	19: "ArrowUp", 20: "ArrowDown", 21: "ArrowLeft", 22: "ArrowRight",
	61: "Tab", 66: "Enter", 67: "Backspace", 111: "Escape", 112: "Delete",
}

func encodeKey(key string) []byte {
	b := protowire.AppendTag(nil, 2, protowire.VarintType)
	b = protowire.AppendVarint(b, 2) // KeyboardEvent.keypress
	return protowire.AppendString(protowire.AppendTag(b, 4, protowire.BytesType), key)
}

// TouchEvent.touches contains one Touch. The default identifier and display
// are both zero. Pressure distinguishes a down or move from a release.
func encodeTouch(x, y, pressure int) []byte {
	var touch []byte
	field := func(n protowire.Number, value int) {
		touch = protowire.AppendTag(touch, n, protowire.VarintType)
		touch = protowire.AppendVarint(touch, uint64(value))
	}
	field(1, x)
	field(2, y)
	field(4, pressure)
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), touch)
}

func (c emulatorController) sendInput(ctx context.Context, method string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err := c.invoke(ctx, method, data)
	return err
}

// Only these responses rule out delivery. A timeout or lost connection can
// come after the emulator has already applied the input.
func inputNotApplied(err error) bool {
	switch status.Code(err) {
	case codes.Unimplemented, codes.Unauthenticated, codes.PermissionDenied:
		return true
	}
	return false
}

type touchPanel struct{ w, h, rotation int }

type inputDisplayKey struct{}
type inputDisplay struct {
	device *Device
	panel  touchPanel
	read   time.Time
}

// WithInputDisplay lets the permission check pass the geometry it just read
// to one touch in the same action. It never substitutes for a prompt check.
func WithInputDisplay(ctx context.Context) context.Context {
	return context.WithValue(ctx, inputDisplayKey{}, new(atomic.Pointer[inputDisplay]))
}

func inputDisplaySlot(ctx context.Context) *atomic.Pointer[inputDisplay] {
	slot, _ := ctx.Value(inputDisplayKey{}).(*atomic.Pointer[inputDisplay])
	return slot
}

func (in *Device) touchPanel(ctx context.Context) (touchPanel, bool) {
	if slot := inputDisplaySlot(ctx); slot != nil {
		// One frame allows a direct handoff, but not a delayed dispatch.
		if d := slot.Swap(nil); d != nil && d.device == in && time.Since(d.read) < time.Second/60 {
			return d.panel, true
		}
	}
	// An externally paused VM won't answer. Bound the read and let runningWithin wake it.
	probe, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	dump, err := in.adb.Shell(probe, in.Info().Serial, "dumpsys", "window", "displays")
	if err != nil {
		return touchPanel{}, false
	}
	return inputPanel(dump)
}

// A portrait-locked app can disagree with the emulator's tilt. Read the
// guest display, and leave overrides (scaled or letterboxed) to Android.
func inputPanel(dump string) (touchPanel, bool) {
	display, ok := afterDisplayZero(dump)
	if !ok {
		return touchPanel{}, false
	}
	// Bound both existing parsers to this display even if a field is missing.
	block, _, _ := strings.Cut(display, "Display: mDisplayId=")
	dump = "mDisplayId=0" + block
	w, h, ok := naturalSize(dump)
	r, rotOK := displayRotation(dump)
	if !ok || !rotOK {
		return touchPanel{}, false
	}
	ow, oh, _ := orientedSize(w, h, r, nil)
	_, rest, _ := strings.Cut(block, "cur=")
	line, _, _ := strings.Cut(rest, "\n")
	cur, _, _ := strings.Cut(line, " ")
	return touchPanel{w, h, r}, cur == fmt.Sprintf("%dx%d", ow, oh)
}

// Within the natural panel, pixel indices run from 0 through size-1.
func (p touchPanel) natural(x, y int) (int, int) {
	switch p.rotation {
	case 1:
		return p.w - 1 - y, x
	case 2:
		return p.w - 1 - x, p.h - 1 - y
	case 3:
		return y, p.h - 1 - x
	}
	return x, y
}

func (e *Emulator) touch(ctx context.Context, x, y, x2, y2, ms int, fallback func(*Device) error) error {
	gate := e.shot.touchGate()
	select {
	case gate <- struct{}{}:
	default:
		// A competing gesture could change the display while we wait.
		if slot := inputDisplaySlot(ctx); slot != nil {
			slot.Store(nil)
		}
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { <-gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if in := e.current(); in != nil && in.Info().Ready() && !e.Paused() && !e.pause.stopping.Load() {
		release := e.hold()
		handled, err := e.touchGRPC(ctx, in, x, y, x2, y2, ms)
		release()
		if handled {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return err
	}
	defer done()
	return fallback(in)
}

// A false result means the down couldn't have landed and adb can take over.
func (e *Emulator) touchGRPC(ctx context.Context, in *Device, x, y, x2, y2, ms int) (bool, error) {
	serial := in.Info().Serial
	c, err := e.controller(serial)
	if err != nil {
		return false, err
	}
	p, ok := in.touchPanel(ctx)
	if !ok {
		return false, nil
	}
	x, y = p.natural(x, y)
	x2, y2 = p.natural(x2, y2)
	if x < 0 || x >= p.w || y < 0 || y >= p.h || x2 < 0 || x2 >= p.w || y2 < 0 || y2 >= p.h {
		return false, nil
	}
	if err := c.sendInput(ctx, "sendTouch", encodeTouch(x, y, 1)); err != nil {
		if inputNotApplied(err) {
			return false, err
		}
		_ = c.releaseTouch(ctx, x, y)
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		return true, err
	}
	return true, c.finishTouch(ctx, x, y, x2, y2, time.Duration(ms)*time.Millisecond)
}

// Schedule moves against the initial down so RPC latency doesn't add up.
// Send the last position with pressure before lifting: an up alone can
// release the slot without moving it.
func (c emulatorController) finishTouch(ctx context.Context, x, y, x2, y2 int, d time.Duration) error {
	start := time.Now()
	steps := 1
	moving := x != x2 || y != y2
	if moving {
		steps = max(1, int(d/(time.Second/60)))
	}
	px, py := x, y
	var err error
	for i := 1; i <= steps && d > 0; i++ {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(time.Until(start.Add(d * time.Duration(i) / time.Duration(steps)))):
			if moving {
				px, py = swipePoint(x, y, x2, y2, i, steps)
				err = c.sendInput(ctx, "sendTouch", encodeTouch(px, py, 1))
			}
		}
		if err != nil {
			break
		}
	}
	upErr := c.releaseTouch(ctx, px, py)
	if err != nil {
		return err
	}
	return upErr
}

func (c emulatorController) releaseTouch(ctx context.Context, x, y int) error {
	ctx = context.WithoutCancel(ctx)
	up := encodeTouch(x, y, 0)
	// The gesture still owns the contact, so a second up is safe.
	if err := c.sendInput(ctx, "sendTouch", up); err != nil {
		return c.sendInput(ctx, "sendTouch", up)
	}
	return nil
}

func swipePoint(x, y, x2, y2, i, steps int) (int, int) {
	f := float64(i) / float64(steps)
	return x + int(math.Round(float64(x2-x)*f)), y + int(math.Round(float64(y2-y)*f))
}
