package android

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// Trimmed from Hinge_Pixel_Fold half opened: the inner panel lit, the outer off.
const foldDumpsysDisplay = `  DisplayDeviceInfo{"Built-in Screen": uniqueId="local:4619827259835644672", 2208 x 1840, modeId 1, touch INTERNAL, rotation 0, type INTERNAL, state ON, committedState ON, frameRateOverride }
    mPhysicalDisplayId=4619827259835644672
  DisplayDeviceInfo{"Built-in Screen": uniqueId="local:4619827551948147201", 1080 x 2092, modeId 2, touch INTERNAL, rotation 0, type INTERNAL, state OFF, committedState OFF, frameRateOverride }
    mPhysicalDisplayId=4619827551948147201
`

func makeRawScreencap(w, h int, hdrLen int) []byte {
	buf := make([]byte, hdrLen+w*h*4)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(w))
	binary.LittleEndian.PutUint32(buf[4:8], uint32(h))
	binary.LittleEndian.PutUint32(buf[8:12], androidPixelFormatRGBA8888)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := hdrLen + (y*w+x)*4
			buf[off+0] = byte((x*7 + y*3) & 0xff)
			buf[off+1] = byte((x*5 + y*11) & 0xff)
			buf[off+2] = byte((x*13 + y*17) & 0xff)
			buf[off+3] = 255
		}
	}
	return buf
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLitPhysicalDisplayPicksThePanelThatIsOn(t *testing.T) {
	id, ok := litPhysicalDisplay(foldDumpsysDisplay)
	if !ok || id != "4619827259835644672" {
		t.Fatalf("got %q, %v; want the inner panel", id, ok)
	}
	folded := strings.NewReplacer("state ON, committedState ON", "state X", "state OFF, committedState OFF", "state ON, committedState ON").
		Replace(foldDumpsysDisplay)
	if id, ok := litPhysicalDisplay(folded); !ok || id != "4619827551948147201" {
		t.Fatalf("folded: got %q, %v; want the outer panel", id, ok)
	}
	both := strings.ReplaceAll(foldDumpsysDisplay, "state OFF", "state ON")
	if _, ok := litPhysicalDisplay(both); ok {
		t.Error("two lit panels gave an answer; want none")
	}
}

func TestParseRawScreencapSupports12And16ByteHeaders(t *testing.T) {
	for _, hdr := range []int{12, 16} {
		raw := makeRawScreencap(11, 13, hdr)
		pix, w, h, ok := parseRawScreencap(raw)
		if !ok || w != 11 || h != 13 || len(pix) != 11*13*4 {
			t.Fatalf("hdr=%d: ok=%v %dx%d len=%d", hdr, ok, w, h, len(pix))
		}
	}
	badFmt := makeRawScreencap(4, 4, 16)
	binary.LittleEndian.PutUint32(badFmt[8:12], 4) // RGB_565
	if _, _, _, ok := parseRawScreencap(badFmt); ok {
		t.Error("non-RGBA8888 format accepted")
	}
}

func TestDeviceScreenshotUsesGzipScreencapAndFastPNG(t *testing.T) {
	gzFile := filepath.Join(t.TempDir(), "raw.gz")
	if err := os.WriteFile(gzFile, gzipBytes(t, makeRawScreencap(19, 23, 16)), 0o600); err != nil {
		t.Fatal(err)
	}
	adb, argv := fakeADB(t, `case "$*" in
*"screencap -p"*) echo "should not run -p" >&2; exit 1 ;;
*"screencap | gzip -1"*) cat "`+gzFile+`" ;;
esac`)
	tgt := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "R5CT1234567", State: "device"}, "", "")
	out, err := tgt.Screenshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if img.Bounds().Dx() != 19 || img.Bounds().Dy() != 23 {
		t.Fatalf("dims = %v, want 19x23", img.Bounds())
	}
	if calls := readArgv(t, argv); len(calls) != 1 {
		t.Errorf("adb calls = %q; want 1 gzip screencap", calls)
	}
}

func TestDeviceScreenshotFallsBackToScreencapPNGWhenGzipUnavailable(t *testing.T) {
	adb, argv := fakeADB(t, `case "$*" in
*"screencap -p"*) printf '\211PNG\r\n\032\nbody' ;;
*"screencap | gzip -1"*) echo "gzip: not found" >&2; exit 127 ;;
esac`)
	tgt := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "R5CT1234567", State: "device"}, "", "")
	out, err := tgt.Screenshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(out, target.PNGMagic) {
		t.Fatalf("got %q; want PNG", out)
	}
	if calls := readArgv(t, argv); len(calls) != 2 {
		t.Errorf("adb calls = %q; want gzip attempt then -p fallback", calls)
	}
}

func TestScreenshotOnAFoldableNamesTheLitDisplay(t *testing.T) {
	warnFile := filepath.Join(t.TempDir(), "warn.gz")
	if err := os.WriteFile(warnFile, gzipBytes(t, []byte("[Warning] Multiple displays were found, but no display id was specified!\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	rawFile := filepath.Join(t.TempDir(), "raw.gz")
	if err := os.WriteFile(rawFile, gzipBytes(t, makeRawScreencap(16, 12, 16)), 0o600); err != nil {
		t.Fatal(err)
	}
	adb, argv := fakeADB(t, `case "$*" in
*"screencap -d 4619827259835644672 | gzip -1"*) cat "`+rawFile+`" ;;
*"screencap | gzip -1"*) cat "`+warnFile+`" ;;
*"dumpsys display"*) cat <<'X'
`+foldDumpsysDisplay+`X
;;
esac`)
	tgt := NewDevice(ADB{Path: adb}, DeviceInfo{Serial: "emulator-5556", State: "device"}, "", "")
	out, err := tgt.Screenshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil || img.Bounds().Dx() != 16 || img.Bounds().Dy() != 12 {
		t.Fatalf("decode: err=%v bounds=%v", err, img)
	}
	if calls := readArgv(t, argv); len(calls) != 3 {
		t.Errorf("adb calls = %q; want screencap, dumpsys, screencap -d", calls)
	}
}
