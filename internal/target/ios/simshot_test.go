package ios

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func fakeShotSimcap(t *testing.T, caps, shotBody string) (bin, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "commands")
	bin = filepath.Join(dir, "simcap")
	script := `#!/bin/sh
if [ "$1" = -caps ]; then
  printf '%s\n' "` + caps + `"
  exit 0
fi
while read -r line; do
  if [ "$line" = route ]; then echo "ok hub"; continue; fi
  echo "$line" >> "` + logPath + `"
  case "$line" in
    "shot "*)
      b64="${line#shot }"
      p=$(printf '%s' "$b64" | base64 -d 2>/dev/null || printf '%s' "$b64" | base64 -D)
      ` + shotBody + `
      ;;
    "display") echo "ok 3" ;;
    *) echo "err unknown" ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func stubSimctlShot(t *testing.T, payload []byte) (calls *int, lastArgs *[]string) {
	t.Helper()
	var n int
	var got []string
	orig := simctlScreenshot
	t.Cleanup(func() { simctlScreenshot = orig })
	simctlScreenshot = func(ctx context.Context, udid string, args ...string) ([]byte, error) {
		n++
		got = append([]string(nil), args...)
		path := args[len(args)-1]
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return &n, &got
}

func TestSimulatorScreenshotUsesLiveSimcapWhenCapPresent(t *testing.T) {
	livePNG := append(append([]byte(nil), target.PNGMagic...), []byte("LIVE")...)
	simctlPNG := append(append([]byte(nil), target.PNGMagic...), []byte("SIMCTL")...)
	bin, logPath := fakeShotSimcap(t, "input\nscreenshot", `printf '\211PNG\r\n\032\nLIVE' > "$p"; echo ok`)
	simctlCalls, _ := stubSimctlShot(t, simctlPNG)

	s := &Simulator{simcap: bin, info: SimInfo{UDID: "U1"}}
	s.booted.Store(true)
	t.Cleanup(func() {
		if s.in != nil {
			s.in.close()
		}
	})

	got, err := s.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, livePNG) {
		t.Fatalf("got %q, want %q", got, livePNG)
	}
	if *simctlCalls != 0 {
		t.Errorf("simctl called %d times, want 0", *simctlCalls)
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "shot ") {
		t.Errorf("expected shot command in log, got %q", string(logged))
	}
}

func TestSimulatorScreenshotFallsBackToSimctlWithoutCap(t *testing.T) {
	simctlPNG := append(append([]byte(nil), target.PNGMagic...), []byte("SIMCTL")...)
	bin, logPath := fakeShotSimcap(t, "input\nhit", `echo "err should not run"`)
	simctlCalls, lastArgs := stubSimctlShot(t, simctlPNG)

	s := &Simulator{simcap: bin, info: SimInfo{UDID: "U2"}}
	s.booted.Store(true)
	t.Cleanup(func() {
		if s.in != nil {
			s.in.close()
		}
	})

	got, err := s.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, simctlPNG) {
		t.Fatalf("got %q, want %q", got, simctlPNG)
	}
	if *simctlCalls != 1 {
		t.Fatalf("simctl called %d times, want 1", *simctlCalls)
	}
	if !strings.Contains(strings.Join(*lastArgs, " "), "--display=3") {
		t.Errorf("simctl args = %v, want --display=3", *lastArgs)
	}
	logged, _ := os.ReadFile(logPath)
	if strings.Contains(string(logged), "shot ") {
		t.Errorf("shot ran despite missing screenshot cap: %q", string(logged))
	}
}

func TestSimulatorScreenshotFallsBackToSimctlOnLiveError(t *testing.T) {
	simctlPNG := append(append([]byte(nil), target.PNGMagic...), []byte("SIMCTL")...)
	// Simulate partial garbage written before returning an error.
	bin, _ := fakeShotSimcap(t, "input\nscreenshot", `printf 'partial' > "$p"; echo "err unsupported pixel format"`)
	simctlCalls, _ := stubSimctlShot(t, simctlPNG)

	s := &Simulator{simcap: bin, info: SimInfo{UDID: "U3"}}
	s.booted.Store(true)
	t.Cleanup(func() {
		if s.in != nil {
			s.in.close()
		}
	})

	got, err := s.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, simctlPNG) {
		t.Fatalf("got %q, want %q", got, simctlPNG)
	}
	if *simctlCalls != 1 {
		t.Fatalf("simctl called %d times, want 1", *simctlCalls)
	}
}

func TestSimulatorScreenshotFallsBackOnBadLiveBytes(t *testing.T) {
	simctlPNG := append(append([]byte(nil), target.PNGMagic...), []byte("SIMCTL")...)
	bin, _ := fakeShotSimcap(t, "input\nscreenshot", `printf 'not a png' > "$p"; echo ok`)
	simctlCalls, _ := stubSimctlShot(t, simctlPNG)

	s := &Simulator{simcap: bin, info: SimInfo{UDID: "U4"}}
	s.booted.Store(true)
	t.Cleanup(func() {
		if s.in != nil {
			s.in.close()
		}
	})

	got, err := s.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, simctlPNG) {
		t.Fatalf("got %q, want %q", got, simctlPNG)
	}
	if *simctlCalls != 1 {
		t.Fatalf("simctl called %d times, want 1", *simctlCalls)
	}
}

func TestSimulatorScreenshotDoesNotFallbackWhenContextCancelled(t *testing.T) {
	bin, _ := fakeShotSimcap(t, "input\nscreenshot", `sleep 2; echo ok`)
	simctlCalls, _ := stubSimctlShot(t, target.PNGMagic)

	s := &Simulator{simcap: bin, info: SimInfo{UDID: "U5"}}
	s.booted.Store(true)
	t.Cleanup(func() {
		if s.in != nil {
			s.in.close()
		}
	})
	// Prime shotCap and the helper before cancelling so we cancel inside shot.
	if !s.canShot(t.Context()) {
		t.Fatal("canShot = false, want true")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Screenshot(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if *simctlCalls != 0 {
		t.Errorf("simctl called %d times after cancellation, want 0", *simctlCalls)
	}
}

func TestIOSDeviceScreenshotUsesPhoneShotWhenCapPresent(t *testing.T) {
	livePNG := append(append([]byte(nil), target.PNGMagic...), []byte("PHONELIVE")...)
	bin, logPath := fakeShotSimcap(t, "phoneinput\nphoneshot", `printf '\211PNG\r\n\032\nPHONELIVE' > "$p"; echo ok`)
	origDevicectl := devicectlScreenshot
	t.Cleanup(func() { devicectlScreenshot = origDevicectl })
	devicectlCalls := 0
	devicectlScreenshot = func(ctx context.Context, device, path string) ([]byte, error) {
		devicectlCalls++
		return nil, errors.New("should not call devicectl")
	}

	d := NewDevice(DeviceInfo{UDID: "UD1", Identifier: "ID-1", Name: "iPhone"})
	d.SetSimcap(bin)
	t.Cleanup(func() {
		d.mu.Lock()
		d.dropInputLocked()
		d.mu.Unlock()
	})

	got, err := d.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, livePNG) {
		t.Fatalf("got %q, want %q", got, livePNG)
	}
	if devicectlCalls != 0 {
		t.Errorf("devicectl called %d times, want 0", devicectlCalls)
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "shot ") {
		t.Errorf("expected shot command in log, got %q", string(logged))
	}
}

func TestIOSDeviceScreenshotFallsBackToDevicectlOnError(t *testing.T) {
	fallbackPNG := append(append([]byte(nil), target.PNGMagic...), []byte("DEVCTL")...)
	bin, _ := fakeShotSimcap(t, "phoneinput\nphoneshot", `echo "err screenshot failed"`)
	origDevicectl := devicectlScreenshot
	t.Cleanup(func() { devicectlScreenshot = origDevicectl })
	devicectlCalls := 0
	devicectlScreenshot = func(ctx context.Context, device, path string) ([]byte, error) {
		devicectlCalls++
		return nil, os.WriteFile(path, fallbackPNG, 0o600)
	}

	d := NewDevice(DeviceInfo{UDID: "UD2", Identifier: "ID-2", Name: "iPhone"})
	d.SetSimcap(bin)
	t.Cleanup(func() {
		d.mu.Lock()
		d.dropInputLocked()
		d.mu.Unlock()
	})

	got, err := d.Screenshot(t.Context())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(got, fallbackPNG) {
		t.Fatalf("got %q, want %q", got, fallbackPNG)
	}
	if devicectlCalls != 1 {
		t.Errorf("devicectl called %d times, want 1", devicectlCalls)
	}
}
