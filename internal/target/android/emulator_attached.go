package android

import (
	"context"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// An Emulator can do everything the device it runs as can, once it runs.
// Each capability goes through the inner Device rather than the handlers
// swapping the Emulator for it, because the handlers key sessions and trace
// records on the target's ID, and the inner one's ID is the serial.
//
// While the AVD is not running, every one of these fails with the same
// "open it to boot it" error, rather than the Emulator not implementing them
// and the endpoint answering 501, which would say it never could.

var (
	_ target.Inspector      = (*Emulator)(nil)
	_ target.Screenshotter  = (*Emulator)(nil)
	_ target.Actuator       = (*Emulator)(nil)
	_ target.Rotator        = (*Emulator)(nil)
	_ target.Framer         = (*Emulator)(nil)
	_ target.DeviceSettings = (*Emulator)(nil)
	_ target.AppInfo        = (*Emulator)(nil)
	_ target.ScreenSizer    = (*Emulator)(nil)
	_ target.Installer      = (*Emulator)(nil)
	_ target.Uninstaller    = (*Emulator)(nil)
	_ target.Logcatter      = (*Emulator)(nil)
	_ target.Crasher        = (*Emulator)(nil)
	_ target.Launcher       = (*Emulator)(nil)
	_ target.URLOpener      = (*Emulator)(nil)
)

// wakeBudget bounds the `avd start` a call makes before reaching adbd. The
// console answered in 0.03s on loupe_pause; the budget is for a busy Mac.
const wakeBudget = 10 * time.Second

// running is the device behind every delegated call, resumed first if it
// was paused for being idle, since adbd answers nothing while it is. The
// call holds off a pause until done, because an install can outlast the
// idle window and a pause mid-call would hang its adb shell.
func (e *Emulator) running() (in *Device, done func(), err error) {
	return e.runningWithin(context.Background())
}

// runningWithin is running with the resume also cut short by ctx.
func (e *Emulator) runningWithin(ctx context.Context) (in *Device, done func(), err error) {
	if in := e.current(); in != nil {
		release := e.hold()
		ctx, cancel := context.WithTimeout(ctx, wakeBudget)
		defer cancel()
		if err := e.wake(ctx, in.Info().Serial); err != nil {
			release()
			return nil, nil, err
		}
		return in, release, nil
	}
	_, err = e.Attached()
	return nil, nil, err
}

func (e *Emulator) Inspect(ctx context.Context) (*target.UI, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Inspect(ctx)
}

func (e *Emulator) Screenshot(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Fast host-framebuffer gRPC path: skips adbd and the ~10ms `emu avd status`
	// console round trip while the VM is running. If the emulator is paused,
	// shutting down, or gRPC is unavailable, fall through to e.running().
	if in := e.current(); in != nil && !e.Paused() && !e.pause.stopping.Load() {
		release := e.hold()
		e.MarkUsed()
		png, err := e.screenshotGRPC(ctx, in.Info().Serial)
		release()
		if err == nil {
			return png, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	if png, err := e.screenshotGRPC(ctx, in.Info().Serial); err == nil {
		return png, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return in.Screenshot(ctx)
}

func (e *Emulator) Tap(ctx context.Context, x, y int) error {
	return e.touch(ctx, x, y, x, y, 0, func(in *Device) error {
		return in.Tap(ctx, x, y)
	})
}

func (e *Emulator) Swipe(ctx context.Context, x1, y1, x2, y2 int, ms int) error {
	return e.touch(ctx, x1, y1, x2, y2, ms, func(in *Device) error {
		return in.Swipe(ctx, x1, y1, x2, y2, ms)
	})
}

func (e *Emulator) LongPress(ctx context.Context, x, y, ms int) error {
	return e.touch(ctx, x, y, x, y, ms, func(in *Device) error {
		return in.LongPress(ctx, x, y, ms)
	})
}

func (e *Emulator) Terminate(ctx context.Context, pkg string) error {
	in, done, err := e.running()
	if err != nil {
		return err
	}
	defer done()
	return in.Terminate(ctx, pkg)
}

func (e *Emulator) TypeText(ctx context.Context, s string) error {
	in, done, err := e.running()
	if err != nil {
		return err
	}
	defer done()
	return in.TypeText(ctx, s)
}

func (e *Emulator) PressKey(ctx context.Context, keycode int) error {
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Stay on the stream so the key waits for any preceding TypeText burst.
	if in.liveStream() != nil {
		return in.PressKey(ctx, keycode)
	}
	if key, ok := emulatorKeys[keycode]; ok && in.Info().Ready() {
		if c, err := e.controller(in.Info().Serial); err == nil {
			err := c.sendInput(ctx, "sendKey", encodeKey(key))
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !inputNotApplied(err) {
				return err
			}
		}
	}
	return in.PressKey(ctx, keycode)
}

// PressKeyMods implements target.ModKeyPresser.
func (e *Emulator) PressKeyMods(ctx context.Context, keycode int, mods target.Mods) error {
	in, done, err := e.running()
	if err != nil {
		return err
	}
	defer done()
	return in.PressKeyMods(ctx, keycode, mods)
}

func (e *Emulator) Rotate(ctx context.Context, to int) error {
	in, done, err := e.running()
	if err != nil {
		return err
	}
	defer done()
	return in.Rotate(ctx, to)
}

func (e *Emulator) Rotation(ctx context.Context) (int, error) {
	in, done, err := e.running()
	if err != nil {
		return 0, err
	}
	defer done()
	return in.Rotation(ctx)
}

func (e *Emulator) DeviceFrame(ctx context.Context) (*target.DeviceFrame, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.DeviceFrame(ctx)
}

func (e *Emulator) FrameAsset(ctx context.Context, name string) ([]byte, string, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, "", err
	}
	defer done()
	return in.FrameAsset(ctx, name)
}

func (e *Emulator) Settings(ctx context.Context) ([]target.Setting, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Settings(ctx)
}

func (e *Emulator) ApplySettings(ctx context.Context, changes map[string]any) ([]string, []string, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, nil, err
	}
	defer done()
	return in.ApplySettings(ctx, changes)
}

func (e *Emulator) WriteHingeAngle(ctx context.Context, v any) (int, error) {
	in, done, err := e.running()
	if err != nil {
		return 0, err
	}
	defer done()
	return in.WriteHingeAngle(ctx, v)
}

func (e *Emulator) ForegroundApp(ctx context.Context) (*target.App, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.ForegroundApp(ctx)
}

func (e *Emulator) ScreenSize(ctx context.Context) (int, int, error) {
	in, done, err := e.running()
	if err != nil {
		return 0, 0, err
	}
	defer done()
	return in.ScreenSize(ctx)
}

func (e *Emulator) SetHardwareKeyboard(ctx context.Context, on bool) error {
	in, done, err := e.running()
	if err != nil {
		return err
	}
	defer done()
	return in.SetHardwareKeyboard(ctx, on)
}

func (e *Emulator) Install(ctx context.Context, apks []string, opts target.InstallOptions) (*target.InstallResult, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Install(ctx, apks, opts)
}

func (e *Emulator) BundleAPKs(ctx context.Context, bundletool []string, aab, dir string) ([]string, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.BundleAPKs(ctx, bundletool, aab, dir)
}

func (e *Emulator) Crashes(ctx context.Context, q target.CrashQuery) ([]target.CrashReport, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Crashes(ctx, q)
}

func (e *Emulator) Crash(ctx context.Context, id string) ([]byte, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Crash(ctx, id)
}

func (e *Emulator) Logcat(ctx context.Context, q target.LogcatQuery) (*target.Logcat, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	l, err := in.Logcat(ctx, q)
	if err != nil {
		return nil, err
	}
	return e.holdLogcat(l), nil
}

func (e *Emulator) Launch(ctx context.Context, pkg, activity string) (*target.LaunchResult, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Launch(ctx, pkg, activity)
}

// CheckLaunch needs no running emulator: the names are checked the way
// the Device it would delegate to checks them.
func (e *Emulator) CheckLaunch(pkg, activity string) error {
	return CheckLaunch(pkg, activity)
}

func (e *Emulator) LaunchWithOptions(ctx context.Context, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, false, err
	}
	defer done()
	return in.LaunchWithOptions(ctx, pkg, activity, o)
}

// CheckLaunchOptions, like CheckLaunch, needs no running emulator.
func (e *Emulator) CheckLaunchOptions(o target.LaunchOptions) error {
	return checkAndroidLaunchOptions(o)
}

func (e *Emulator) LaunchFacts(ctx context.Context) (target.LaunchFacts, error) {
	in, done, err := e.running()
	if err != nil {
		return target.LaunchFacts{}, err
	}
	defer done()
	return in.LaunchFacts(ctx)
}

func (e *Emulator) LaunchWith(ctx context.Context, pkg, activity string, exts []target.LaunchExtension) (*target.LaunchWithResult, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.LaunchWith(ctx, pkg, activity, exts)
}

func (e *Emulator) OpenURL(ctx context.Context, u string) (*target.LaunchResult, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.OpenURL(ctx, u)
}

// CheckURL needs no running emulator.
func (e *Emulator) CheckURL(u string) error { return target.CheckURL(u) }

func (e *Emulator) ComposeDump(ctx context.Context) (*target.ComposeDump, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.ComposeDump(ctx)
}

func (e *Emulator) Uninstall(ctx context.Context, pkg string) (*target.InstallResult, error) {
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.Uninstall(ctx, pkg)
}
