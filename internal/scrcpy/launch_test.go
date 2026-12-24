package scrcpy

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// optionValue pulls one key=value out of the launch options.
func optionValue(t *testing.T, opts []string, key string) string {
	t.Helper()
	for _, o := range opts {
		if k, v, ok := strings.Cut(o, "="); ok && k == key {
			return v
		}
	}
	t.Fatalf("no %q among the launch options: %v", key, opts)
	return ""
}

// TestServerOptionsBoundTheGOP is the regression test for the whole trap
// 15/19/22 family. scrcpy emits no keyframes on a timer -- an idle emulator
// produced exactly one in six seconds, the initial one -- so with an unbounded
// GOP every keyframe latch in loupe is permanent rather than a stall. Asking
// the encoder for one per second turns a freeze into a one-second gap even
// when RequestKeyframe never gets through.
func TestServerOptionsBoundTheGOP(t *testing.T) {
	opts := serverOptions(Config{}.withDefaults(), "deadbeef")
	if got, want := optionValue(t, opts, "video_codec_options"), "i-frame-interval:int=1"; got != want {
		t.Errorf("video_codec_options = %q, want %q", got, want)
	}
}

func TestServerOptionsCarryAnExplicitKeyframeInterval(t *testing.T) {
	opts := serverOptions(Config{KeyframeIntervalSec: 4}.withDefaults(), "deadbeef")
	if got, want := optionValue(t, opts, "video_codec_options"), "i-frame-interval:int=4"; got != want {
		t.Errorf("video_codec_options = %q, want %q", got, want)
	}
}

// TestServerOptionsDefaultToH264 keeps the default on the codec the client is
// known to decode. H265 is selectable but unproven on Safari's WebCodecs here.
func TestServerOptionsDefaultToH264(t *testing.T) {
	if got := optionValue(t, serverOptions(Config{}.withDefaults(), "deadbeef"), "video_codec"); got != "h264" {
		t.Errorf("video_codec = %q, want h264", got)
	}
	opts := serverOptions(Config{VideoCodec: "h265"}.withDefaults(), "deadbeef")
	if got := optionValue(t, opts, "video_codec"); got != "h265" {
		t.Errorf("video_codec = %q, want h265", got)
	}
}

// TestOptionNamesCoversEveryOptionSent guards the indirection itself: the jar
// test asserts OptionNames against the dex, so a name that never reaches
// OptionNames is a name nothing checks.
func TestOptionNamesCoversEveryOptionSent(t *testing.T) {
	names := OptionNames()
	for _, cfg := range []Config{{}, {Secondary: true}} {
		for _, o := range serverOptions(cfg.withDefaults(), "deadbeef") {
			k, _, _ := strings.Cut(o, "=")
			if !slices.Contains(names, k) {
				t.Errorf("option %q is sent (Secondary %v) but missing from OptionNames()", k, cfg.Secondary)
			}
		}
	}
}

// TestSecondaryLeavesPowerAndClipboardAlone: a second session on a device
// must not wake a screen the user turned off each time it starts, and the
// main session already reports the clipboard.
func TestSecondaryLeavesPowerAndClipboardAlone(t *testing.T) {
	main := serverOptions(Config{}.withDefaults(), "deadbeef")
	if got := optionValue(t, main, "clipboard_autosync"); got != "true" {
		t.Errorf("main clipboard_autosync = %q, want true", got)
	}
	for _, o := range main {
		if strings.HasPrefix(o, "power_on=") {
			t.Errorf("main session sends %q; it should keep scrcpy's default", o)
		}
	}
	sec := serverOptions(Config{Secondary: true}.withDefaults(), "deadbeef")
	if got := optionValue(t, sec, "clipboard_autosync"); got != "false" {
		t.Errorf("secondary clipboard_autosync = %q, want false", got)
	}
	if got := optionValue(t, sec, "power_on"); got != "false" {
		t.Errorf("secondary power_on = %q, want false", got)
	}
}

// TestSecondaryJarIsItsOwn: the server deletes the jar it ran from on exit
// (trap 17), so a second session staged at devicePath would delete the main
// session's.
func TestSecondaryJarIsItsOwn(t *testing.T) {
	a, b := secondaryJarPath("0badf00d"), secondaryJarPath("12345678")
	if a == devicePath || b == devicePath || a == b {
		t.Errorf("secondary jars %q and %q must differ from each other and from %q", a, b, devicePath)
	}
}

func TestServerOptionsWithTunnelFalse(t *testing.T) {
	opts := serverOptionsWithTunnel(Config{}.withDefaults(), "deadbeef", false)
	if got := optionValue(t, opts, "tunnel_forward"); got != "false" {
		t.Errorf("tunnel_forward = %q, want false", got)
	}
	if got := optionValue(t, opts, "send_dummy_byte"); got != "false" {
		t.Errorf("send_dummy_byte = %q, want false", got)
	}
	names := OptionNames()
	for _, o := range opts {
		k, _, _ := strings.Cut(o, "=")
		if !slices.Contains(names, k) {
			t.Errorf("option %q missing from OptionNames()", k)
		}
	}
}

func TestIsUnsupportedSocketSpec(t *testing.T) {
	if !isUnsupportedSocketSpec("adb: error: unknown socket specification:localfilesystem:/tmp/a.sock") {
		t.Error("want true for unknown socket specification")
	}
	if !isUnsupportedSocketSpec("adb: error: unsupported socket specification: localabstract:scrcpy_1234") {
		t.Error("want true for unsupported socket specification")
	}
	if isUnsupportedSocketSpec("adb: error: device 'emulator-5554' not found") {
		t.Error("want false for device-not-found error")
	}
}

// TestLaunchRelayFallback exercises the full relay fallback path when an
// external ADB bridge (like AWS devicefarm-connect) rejects both
// localfilesystem: and localabstract: forwards.
func TestLaunchRelayFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake adb")
	}
	dir := t.TempDir()
	jar := filepath.Join(dir, "scrcpy.jar")
	if err := os.WriteFile(jar, []byte("fakejar"), 0o644); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakeADB := filepath.Join(dir, "adb")
	script := "#!/bin/sh\nexec \"" + self + "\" -test.run=^TestFakeADBRelayHelper$ -- \"$@\"\n"
	if err := os.WriteFile(fakeADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_WANT_SCRCPY_RELAY_HELPER", "1")
	t.Setenv("SCRCPY_RELAY_CTRL_LOG", filepath.Join(dir, "ctrl.bin"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := Launch(ctx, Config{
		ADBPath:       fakeADB,
		Serial:        "emulator-5554",
		ServerJar:     jar,
		ServerVersion: "3.3.4",
		MaxSize:       720,
		MaxFPS:        30,
		BitRate:       2_000_000,
	})
	if err != nil {
		t.Fatalf("Launch relay fallback: %v", err)
	}
	defer sess.Close()

	hdr := sess.Header()
	if hdr.DeviceName != "Pixel 10" || hdr.Width != 488 || hdr.Height != 1080 {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	select {
	case f := <-sess.Frames():
		if !f.Key || string(f.Data) != "NALU" {
			t.Fatalf("unexpected frame: %+v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for relayed video frame")
	}

	if err := sess.SendControl([]byte("PING")); err != nil {
		t.Fatalf("SendControl: %v", err)
	}
	// Wait briefly for the fake relay to record the control payload.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(filepath.Join(dir, "ctrl.bin")); err == nil && string(b) == "PING" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("fake relay did not receive control payload")
}

func TestFakeADBRelayHelper(t *testing.T) {
	if os.Getenv("GO_WANT_SCRCPY_RELAY_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	// Strip leading `-s <serial>`.
	if len(args) >= 2 && args[0] == "-s" {
		args = args[2:]
	}
	if len(args) == 0 {
		os.Exit(1)
	}
	switch args[0] {
	case "push":
		os.Exit(0)
	case "forward":
		_, _ = io.WriteString(os.Stderr, "adb: error: unknown socket specification:"+args[1]+"\n")
		os.Exit(1)
	case "shell":
		if len(args) >= 3 && args[1] == "getprop" && args[2] == "ro.product.cpu.abi" {
			_, _ = io.WriteString(os.Stdout, "x86_64\n")
			os.Exit(0)
		}
		if len(args) >= 2 && (args[1] == "chmod" || args[1] == "rm") {
			os.Exit(0)
		}
		if len(args) >= 3 && args[1] == "-T" {
			// Fake loupe-relay: emit READY, OPEN(1), OPEN(2), video header + keyframe,
			// then read control DATA(2) from stdin and save payload.
			writeFrame := func(typ byte, id uint32, p []byte) {
				var h [9]byte
				h[0] = typ
				binary.BigEndian.PutUint32(h[1:], id)
				binary.BigEndian.PutUint32(h[5:], uint32(len(p)))
				_, _ = os.Stdout.Write(h[:])
				if len(p) > 0 {
					_, _ = os.Stdout.Write(p)
				}
			}
			writeFrame(1, 0, []byte("loupe-relay 1")) // READY
			writeFrame(2, 1, nil)                     // OPEN video
			writeFrame(2, 2, nil)                     // OPEN control
			// 76-byte scrcpy stream header: 64B device name + 4B codec + 4B W + 4B H
			var sh [76]byte
			copy(sh[:64], "Pixel 10")
			copy(sh[64:68], "h264")
			binary.BigEndian.PutUint32(sh[68:72], 488)
			binary.BigEndian.PutUint32(sh[72:76], 1080)
			// 12-byte packet header (keyframe bit 62, size 4) + "NALU"
			var pkt [16]byte
			binary.BigEndian.PutUint64(pkt[0:8], 1<<62)
			binary.BigEndian.PutUint32(pkt[8:12], 4)
			copy(pkt[12:16], "NALU")
			writeFrame(3, 1, append(sh[:], pkt[:]...))

			// Read frames from loupe stdin until EOF; record control DATA(2).
			h := make([]byte, 9)
			for {
				if _, err := io.ReadFull(os.Stdin, h); err != nil {
					os.Exit(0)
				}
				id := binary.BigEndian.Uint32(h[1:5])
				n := binary.BigEndian.Uint32(h[5:9])
				p := make([]byte, n)
				if _, err := io.ReadFull(os.Stdin, p); err != nil {
					os.Exit(0)
				}
				if h[0] == 3 && id == 2 {
					_ = os.WriteFile(os.Getenv("SCRCPY_RELAY_CTRL_LOG"), p, 0o644)
				}
			}
		}
		// Fake scrcpy-server shell process: assert tunnel_forward=false and block.
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "tunnel_forward=false") || !strings.Contains(joined, "send_dummy_byte=false") {
			_, _ = io.WriteString(os.Stderr, "expected tunnel_forward=false send_dummy_byte=false\n")
			os.Exit(2)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(0)
}
