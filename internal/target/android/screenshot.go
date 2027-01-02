package android

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"github.com/bmcreations/loupe/internal/fastpng"
	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// Android HAL pixel format for 32-bit RGBA_8888 returned by raw `screencap`.
const androidPixelFormatRGBA8888 = 1

// maxRawScreencapBytes bounds gzip decompression of a raw framebuffer.
const maxRawScreencapBytes = int64(fastpng.MaxPixels)*4 + 64

// Screenshot captures the device screen as a PNG.
//
// This deliberately does not read the video path. A frame off the canvas is
// whatever the encoder produced -- MaxSize has already downscaled it, the
// codec has already quantised it, and a viewer has to be attached for one to
// exist at all. screencap reads the framebuffer, so it answers colour and
// layout questions at the device's own resolution with no session open, which
// is the gap it exists to fill.
//
// Fast path: `screencap | gzip -1` skips Android's single-threaded level-6
// adaptive Skia PNG encoder while still shrinking the ~10MB RGBA framebuffer
// to ~200KB before crossing USB/Wi-Fi/ADB, then encodes the PNG on the host
// in ~3ms via fastpng. Any device lacking gzip or returning a non-RGBA_8888
// format falls back seamlessly to `screencap -p`.
func (t *Device) Screenshot(ctx context.Context) ([]byte, error) {
	if !t.info.Ready() {
		return nil, fmt.Errorf("device %s is in state %q", t.info.Serial, t.info.State)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if png, err := t.screenshotGzip(ctx); err == nil {
		return png, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return t.screenshotPNG(ctx)
}

func (t *Device) screenshotGzip(ctx context.Context) ([]byte, error) {
	gz, err := t.adb.ExecOut(ctx, t.info.Serial, "screencap | gzip -1")
	if err != nil {
		return nil, fmt.Errorf("screencap gzip: %w", err)
	}
	raw, err := gunzipLimited(gz, maxRawScreencapBytes)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(raw[:min(len(raw), 200)], []byte("Multiple displays")) {
		id, err := t.litDisplayID(ctx)
		if err != nil {
			return nil, err
		}
		if gz, err = t.adb.ExecOut(ctx, t.info.Serial, "screencap -d "+id+" | gzip -1"); err != nil {
			return nil, fmt.Errorf("screencap -d %s gzip: %w", id, err)
		}
		if raw, err = gunzipLimited(gz, maxRawScreencapBytes); err != nil {
			return nil, err
		}
	}
	pix, w, h, ok := parseRawScreencap(raw)
	if !ok {
		return nil, fmt.Errorf("screencap raw: unsupported header or length (%d bytes)", len(raw))
	}
	return fastpng.EncodeRGBA(pix, w, h, w*4)
}

func gunzipLimited(gz []byte, limit int64) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > limit {
		return nil, fmt.Errorf("screencap gzip payload exceeded %d bytes", limit)
	}
	return out, nil
}

// parseRawScreencap parses Android's raw `screencap` output:
//   - Android 9+ (API 28+): 16-byte header [width, height, format, colorspace] + RGBA pixels
//   - Android <=8:          12-byte header [width, height, format] + RGBA pixels
func parseRawScreencap(raw []byte) (pix []byte, width, height int, ok bool) {
	if len(raw) < 16 {
		return nil, 0, 0, false
	}
	w := int(binary.LittleEndian.Uint32(raw[0:4]))
	h := int(binary.LittleEndian.Uint32(raw[4:8]))
	format := binary.LittleEndian.Uint32(raw[8:12])
	if format != androidPixelFormatRGBA8888 || w <= 0 || h <= 0 || w > fastpng.MaxDim || h > fastpng.MaxDim || w*h > fastpng.MaxPixels {
		return nil, 0, 0, false
	}
	need := w * h * 4
	switch len(raw) {
	case 16 + need:
		return raw[16:], w, h, true
	case 12 + need:
		return raw[12:], w, h, true
	default:
		return nil, 0, 0, false
	}
}

func (t *Device) screenshotPNG(ctx context.Context) ([]byte, error) {
	// exec-out, not shell. `adb shell` runs the output through a pty on older
	// transports, which rewrites 0x0a into 0x0d 0x0a and corrupts every PNG
	// that happens to contain one -- which is all of them.
	raw, err := t.adb.ExecOut(ctx, t.info.Serial, "screencap", "-p")
	if err != nil {
		return nil, fmt.Errorf("screencap: %w", err)
	}
	// A foldable has two panels, and screencap without -d prints a warning
	// in place of the PNG (on Hinge_Pixel_Fold, before the PNG on stdout).
	// The warning itself says its fallback display is not guaranteed, so the
	// retry names the lit panel. Single-panel devices never take this path
	// and pay no extra round trip.
	if bytes.Contains(raw[:min(len(raw), 200)], []byte("Multiple displays")) {
		id, err := t.litDisplayID(ctx)
		if err != nil {
			return nil, err
		}
		if raw, err = t.adb.ExecOut(ctx, t.info.Serial, "screencap", "-d", id, "-p"); err != nil {
			return nil, fmt.Errorf("screencap -d %s: %w", id, err)
		}
	}
	if !bytes.HasPrefix(raw, target.PNGMagic) {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg == "" {
			msg = fmt.Sprintf("%d bytes, no PNG signature", len(raw))
		}
		return nil, fmt.Errorf("screencap did not return a PNG: %s", msg)
	}
	return raw, nil
}

func (t *Device) litDisplayID(ctx context.Context) (string, error) {
	out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "display")
	if err != nil {
		return "", fmt.Errorf("dumpsys display: %w", err)
	}
	id, ok := litPhysicalDisplay(out)
	if !ok {
		return "", fmt.Errorf("screencap: %s has several displays and none reads state ON", t.info.Serial)
	}
	return id, nil
}

// displayDeviceRe reads one physical panel from `dumpsys display`: its
// uniqueId carries the SurfaceFlinger id screencap's -d takes, and its
// state says whether it is the one lit.
var displayDeviceRe = lazyregexp.New(`DisplayDeviceInfo\{[^\n]*?uniqueId="local:(\d+)"[^\n]*?, state (\w+),`)

// litPhysicalDisplay names the one internal panel that is on. Folded, the
// Pixel Fold's outer panel reads ON and the inner OFF, and unfolded the
// reverse. Anything but exactly one lit panel is no answer, since guessing
// would return a picture of the wrong screen.
func litPhysicalDisplay(dumpsys string) (string, bool) {
	var lit []string
	for _, m := range displayDeviceRe.FindAllStringSubmatch(dumpsys, -1) {
		if m[2] == "ON" {
			lit = append(lit, m[1])
		}
	}
	if len(lit) != 1 {
		return "", false
	}
	return lit[0], true
}
