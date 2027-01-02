package android

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/scrcpy"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEmulatorInputWire(t *testing.T) {
	// emulator_controller.proto: TouchEvent.touches = 1, Touch.{x,y,pressure} = 1,2,4.
	for _, pressure := range []int{1, 0} {
		if got, want := encodeTouch(300, 7, pressure), []byte{0x0a, 7, 8, 0xac, 2, 0x10, 7, 0x20, byte(pressure)}; !bytes.Equal(got, want) {
			t.Errorf("touch = %x, want %x", got, want)
		}
	}
	if got, want := encodeKey("GoBack"), []byte("\x10\x02\x22\x06GoBack"); !bytes.Equal(got, want) {
		t.Errorf("key = %x, want %x", got, want)
	}
}

const panelDump = `Display: mDisplayId=1084
 init=20x30 cur=20x30 mDisplayRotation=ROTATION_0
Display: mDisplayId=0 (organized)
 init=1080x2400 420dpi cur=%s app=123x456
 mLandscapeRotation=ROTATION_90 mDisplayRotation=ROTATION_%d`

func TestEmulatorTouchUsesDisplayZero(t *testing.T) {
	for _, tc := range []struct {
		degrees int
		cur     string
		x, y    int
	}{
		{0, "1080x2400", 17, 23},
		{90, "2400x1080", 1056, 17},
		{180, "1080x2400", 1062, 2376},
		{270, "2400x1080", 23, 2382},
	} {
		panel, ok := inputPanel(fmt.Sprintf(panelDump, tc.cur, tc.degrees))
		if x, y := panel.natural(17, 23); !ok || x != tc.x || y != tc.y {
			t.Errorf("rotation %d: (%d,%d) ok=%v, want (%d,%d)", tc.degrees, x, y, ok, tc.x, tc.y)
		}
	}
	for _, dump := range []string{"", fmt.Sprintf(panelDump, "540x1200", 0), "mDisplayId=0 init=1080x2400 cur=1080x2400 mLandscapeRotation=ROTATION_90"} {
		if _, ok := inputPanel(dump); ok {
			t.Errorf("accepted unknown geometry or override: %s", dump)
		}
	}
}

type inputRPC struct {
	method string
	data   []byte
}

func inputEmulator(t *testing.T, handler func(string, []byte) ([]byte, error)) (*Emulator, string) {
	t.Helper()
	var port string
	if handler != nil {
		port = startFakeEmuGRPC(t, "test-token", handler)
	}
	orig := emuEndpointLookup
	t.Cleanup(func() { emuEndpointLookup = orig })
	emuEndpointLookup = func(serial, avd string) (audioAddress, bool) {
		return audioAddress{port: port, token: "test-token"}, port != "" && serial == "emulator-5554" && avd == "TestAVD"
	}
	t.Setenv("PANEL", fmt.Sprintf(panelDump, "2400x1080", 90))
	adb, argv := fakeADB(t, `case "$*" in
 *"emu avd status"*) echo running ;;
 *"dumpsys window displays"*)
   [ "$FAIL_READ" != true ] || exit 1
   [ "$SLOW_DISPLAY_READ" != true ] || sleep 0.03
   printf '%s\n' "$PANEL" ;;
 *"input "*) printf '%s\n' "$RESULT" ;;
 *) exit 1 ;;
 esac`)
	e := NewEmulator(ADB{Path: adb}, EmulatorConfig{AVD: "TestAVD"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device"})
	t.Cleanup(e.Detach)
	return e, argv
}

func TestEmulatorInputGRPC(t *testing.T) {
	calls := make(chan inputRPC, 32)
	e, argv := inputEmulator(t, func(method string, data []byte) ([]byte, error) {
		calls <- inputRPC{method, bytes.Clone(data)}
		return nil, nil
	})
	ctx := t.Context()
	check := func(method string, data []byte) {
		t.Helper()
		select {
		case got := <-calls:
			if got.method != "/android.emulation.control.EmulatorController/"+method || !bytes.Equal(got.data, data) {
				t.Fatalf("got %s %x, want %s %x", got.method, got.data, method, data)
			}
		default:
			t.Fatalf("missing %s %x", method, data)
		}
	}
	if err := e.Tap(ctx, 2399, 1079); err != nil {
		t.Fatal(err)
	}
	check("sendTouch", encodeTouch(0, 2399, 1))
	check("sendTouch", encodeTouch(0, 2399, 0))
	if err := e.PressKey(ctx, 4); err != nil {
		t.Fatal(err)
	}
	check("sendKey", encodeKey("GoBack"))
	start := time.Now()
	if err := e.LongPress(ctx, 42, 79, 40); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Error("released long press early")
	}
	check("sendTouch", encodeTouch(1000, 42, 1))
	check("sendTouch", encodeTouch(1000, 42, 0))
	start = time.Now()
	if err := e.Swipe(ctx, 42, 79, 102, 199, 100); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Error("released swipe early")
	}
	for i := 0; i <= 6; i++ {
		check("sendTouch", encodeTouch(1000-20*i, 42+10*i, 1))
	}
	check("sendTouch", encodeTouch(880, 102, 0))
	if len(calls) != 0 || strings.Contains(strings.Join(readArgv(t, argv), " "), "input ") {
		t.Error("unexpected extra input")
	}
}

func TestEmulatorInputFallback(t *testing.T) {
	for _, mode := range []string{"missing", "unimplemented", "unauthenticated", "permission denied", "override"} {
		t.Run(mode, func(t *testing.T) {
			var handler func(string, []byte) ([]byte, error)
			if mode != "missing" {
				handler = func(method string, _ []byte) ([]byte, error) {
					if mode == "override" && strings.HasSuffix(method, "sendTouch") {
						t.Errorf("touch sent for a scaled display")
					}
					switch mode {
					case "unauthenticated":
						return nil, status.Error(codes.Unauthenticated, "bad token")
					case "permission denied":
						return nil, status.Error(codes.PermissionDenied, "not allowed")
					}
					return nil, status.Error(codes.Unimplemented, "unsupported")
				}
			}
			e, argv := inputEmulator(t, handler)
			if mode == "override" {
				t.Setenv("PANEL", fmt.Sprintf(panelDump, "540x1200", 0))
			}
			t.Setenv("RESULT", touchLogMarker+"\n"+rejectedDown)
			ctx := t.Context()
			for _, err := range []error{e.Tap(ctx, 20, 30), e.LongPress(ctx, 20, 30, 800), e.Swipe(ctx, 20, 30, 40, 50, 100)} {
				if !errors.Is(err, ErrTouchRejected) {
					t.Errorf("fallback error = %v", err)
				}
			}
			for _, code := range []int{4, 999} {
				if err := e.PressKey(ctx, code); err != nil {
					t.Fatal(err)
				}
			}
			log := strings.Join(readArgv(t, argv), "\n")
			for _, want := range []string{"tap 20 30", "swipe 20 30 20 30 800", "swipe 20 30 40 50 100", "keyevent 4", "keyevent 999"} {
				if strings.Count(log, "input "+want) != 1 {
					t.Errorf("want one %q in %s", want, log)
				}
			}
		})
	}
}

func TestEmulatorAmbiguousInputDoesNotReplay(t *testing.T) {
	for _, code := range []codes.Code{codes.DeadlineExceeded, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			down, up := encodeTouch(1000, 42, 1), encodeTouch(1000, 42, 0)
			calls := make(chan []byte, 8)
			e, argv := inputEmulator(t, func(_ string, data []byte) ([]byte, error) {
				calls <- bytes.Clone(data)
				if bytes.Equal(data, up) {
					return nil, nil
				}
				if code == codes.DeadlineExceeded {
					// The controller applied the input before the 500ms RPC deadline.
					time.Sleep(600 * time.Millisecond)
					return nil, nil
				}
				return nil, status.Error(code, "lost response")
			})
			if err := e.Tap(t.Context(), 42, 79); status.Code(err) != code {
				t.Errorf("tap: got %v, want %v", err, code)
			}
			if err := e.PressKey(t.Context(), 4); status.Code(err) != code {
				t.Errorf("key: got %v, want %v", err, code)
			}
			if log := strings.Join(readArgv(t, argv), "\n"); strings.Contains(log, "input ") {
				t.Errorf("replayed via adb: %s", log)
			}
			if len(calls) != 3 || !bytes.Equal(<-calls, down) || !bytes.Equal(<-calls, up) || !bytes.Equal(<-calls, encodeKey("GoBack")) {
				t.Error("want one down, one release and one key")
			}
		})
	}
}

func TestEmulatorRetriesOnlyRelease(t *testing.T) {
	for _, failTwice := range []bool{false, true} {
		t.Run(fmt.Sprintf("failTwice=%v", failTwice), func(t *testing.T) {
			var downs, ups atomic.Int32
			e, argv := inputEmulator(t, func(_ string, data []byte) ([]byte, error) {
				if bytes.Equal(data, encodeTouch(1000, 42, 1)) {
					downs.Add(1)
				} else if !bytes.Equal(data, encodeTouch(1000, 42, 0)) {
					t.Errorf("unexpected input: %x", data)
				} else if ups.Add(1) == 1 || failTwice {
					return nil, status.Error(codes.Unavailable, "release failed")
				}
				return nil, nil
			})
			want := codes.OK
			if failTwice {
				want = codes.Unavailable
			}
			if err := e.Tap(t.Context(), 42, 79); status.Code(err) != want {
				t.Errorf("tap: got %v, want %v", err, want)
			}
			if downs.Load() != 1 || ups.Load() != 2 || strings.Contains(strings.Join(readArgv(t, argv), " "), "input ") {
				t.Errorf("want only one down and two releases, got %d downs and %d releases", downs.Load(), ups.Load())
			}
		})
	}
}

func TestEmulatorKeyFollowsStreamText(t *testing.T) {
	e, argv := inputEmulator(t, func(string, []byte) ([]byte, error) {
		t.Error("key bypassed the live stream")
		return nil, nil
	})
	// A closed control socket makes the stream route observable without a device.
	st := &adbStream{sess: &scrcpy.Session{}}
	if err := e.current().track(st); err != nil {
		t.Fatal(err)
	}
	defer st.untrack()
	if err := e.TypeText(t.Context(), "hi"); err == nil || !strings.Contains(err.Error(), "control socket") {
		t.Fatalf("text: %v", err)
	}
	if err := e.PressKey(t.Context(), 66); err == nil || !strings.Contains(err.Error(), "control socket") {
		t.Errorf("key: %v", err)
	}
	if time.Now().Before(st.settleUntil) || strings.Contains(strings.Join(readArgv(t, argv), " "), "input ") {
		t.Error("key skipped the stream's text wait or fell back to adb")
	}
}

func TestEmulatorInterruptedTouchLiftsWithoutReplay(t *testing.T) {
	for _, mode := range []string{"cancel", "failed move"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := make(chan []byte, 16)
			e, argv := inputEmulator(t, func(_ string, data []byte) ([]byte, error) {
				calls <- bytes.Clone(data)
				if mode == "failed move" && bytes.Equal(data, encodeTouch(999, 101, 1)) {
					return nil, status.Error(codes.Unavailable, "move failed")
				}
				return nil, nil
			})
			if mode == "cancel" {
				result := make(chan error, 1)
				go func() { result <- e.LongPress(ctx, 100, 79, 5000) }()
				select {
				case <-calls:
					cancel()
				case <-time.After(2 * time.Second):
					t.Fatal("no down received")
				}
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled long press: %v", err)
				}
			} else if err := e.Swipe(ctx, 100, 79, 106, 85, 100); status.Code(err) != codes.Unavailable {
				t.Fatalf("failed move: %v", err)
			}
			var last []byte
			for len(calls) > 0 {
				last = <-calls
			}
			if len(last) == 0 || last[len(last)-1] != 0 {
				t.Errorf("last touch = %x, want release", last)
			}
			if strings.Contains(strings.Join(readArgv(t, argv), " "), "input ") {
				t.Error("partial gesture replayed via ADB")
			}
		})
	}
}

func TestEmulatorScreenshotFailureDuringHold(t *testing.T) {
	down := make(chan struct{}, 1)
	up := make(chan struct{}, 1)
	e, _ := inputEmulator(t, func(method string, data []byte) ([]byte, error) {
		if strings.HasSuffix(method, "getScreenshot") {
			return nil, status.Error(codes.FailedPrecondition, "no frame")
		}
		if data[len(data)-1] == 0 {
			up <- struct{}{}
		} else {
			down <- struct{}{}
		}
		return nil, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- e.LongPress(ctx, 12, 34, 5000) }()
	select {
	case <-down:
	case <-time.After(2 * time.Second):
		t.Fatal("no down received")
	}
	if _, err := e.screenshotGRPC(t.Context(), "emulator-5554"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("screenshot error: %v", err)
	}
	waiter, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	if err := e.Tap(waiter, 1, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting tap: %v", err)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("long press: %v", err)
	}
	if len(up) != 1 || len(down) != 0 {
		t.Fatalf("extra downs = %d, releases = %d", len(down), len(up))
	}
}

func TestEmulatorPromptDisplayIsLocalToOneTouch(t *testing.T) {
	for _, mode := range []string{"same action", "another action", "replacement device", "delayed", "failed check", "bad geometry"} {
		t.Run(mode, func(t *testing.T) {
			calls := make(chan []byte, 4)
			e, argv := inputEmulator(t, func(_ string, data []byte) ([]byte, error) {
				calls <- bytes.Clone(data)
				return nil, nil
			})
			ctx := WithInputDisplay(t.Context())
			if mode == "same action" {
				// Even a dump that took more than a frame is fresh on return.
				t.Setenv("SLOW_DISPLAY_READ", "true")
			}
			if p, err := e.FindPrompt(ctx); err != nil || p != nil {
				t.Fatalf("FindPrompt = %v, %v", p, err)
			}
			wantDumps := 2
			wantDown := encodeTouch(17, 23, 1)
			switch mode {
			case "same action":
				wantDumps = 1
				wantDown = encodeTouch(1056, 17, 1)
			case "another action":
				ctx = WithInputDisplay(t.Context())
			case "replacement device":
				e.Detach()
				e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device"})
			case "delayed":
				time.Sleep(25 * time.Millisecond)
			case "failed check", "bad geometry":
				t.Setenv("PANEL", "missing rotation")
				t.Setenv("FAIL_READ", fmt.Sprint(mode == "failed check"))
				_, err := e.FindPrompt(ctx)
				if (err != nil) != (mode == "failed check") {
					t.Fatalf("check error = %v", err)
				}
				t.Setenv("FAIL_READ", "false")
				wantDumps++
			}
			t.Setenv("PANEL", fmt.Sprintf(panelDump, "1080x2400", 0))
			if err := e.Tap(ctx, 17, 23); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || !bytes.Equal(<-calls, wantDown) {
				t.Fatalf("wrong down, want %x", wantDown)
			}
			<-calls
			if err := e.Tap(ctx, 17, 23); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || !bytes.Equal(<-calls, encodeTouch(17, 23, 1)) {
				t.Fatal("second touch reused geometry")
			}
			log := strings.Join(readArgv(t, argv), "\n")
			if n := strings.Count(log, "dumpsys window displays"); n != wantDumps+1 {
				t.Errorf("%d reads, want %d: %s", n, wantDumps+1, log)
			}
		})
	}
}
