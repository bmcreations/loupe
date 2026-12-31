package android

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const readyPkg = "com.example.app"

// readyDevice is a fake device for the readiness adapter: `adb shell` runs
// the script it is given in a real sh, with pidof, getprop and dumpsys
// stubbed to print the files a test sets.
type readyDevice struct {
	t    *testing.T
	dir  string
	adb  ADB
	argv string
}

func newReadyDevice(t *testing.T) *readyDevice {
	t.Helper()
	dir := t.TempDir()
	path, argv := fakeADB(t, `[ -f '`+dir+`/broken' ] && . '`+dir+`/broken'
case "$3" in
shell) shift 3; PATH='`+dir+`':"$PATH"; export PATH
  exec sh -c "$(printf %s "$*" | sed 's|/proc/uptime|`+dir+`/boot|g')" ;;
emu) printf 'virtual device is running\nOK\n' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac`)
	writeStub(t, dir, "cmd", `[ "$2" = resolve-activity ] || exit 1
[ ! -f '`+dir+`/dispatch' ] || cp '`+dir+`/dispatch' '`+dir+`/boot'
echo '`+readyPkg+`/.Main'`)
	writeStub(t, dir, "am", `[ "$1" = start ] || exit 1
echo 'Status: ok'`)
	writeStub(t, dir, "pidof", `[ "$1" = `+readyPkg+` ] || { echo "unexpected pidof $*"; exit 2; }
[ -s '`+dir+`/pids' ] || exit 1
cat '`+dir+`/pids'`)
	writeStub(t, dir, "getprop", `[ "$1" = ro.build.version.sdk ] && cat '`+dir+`/sdk'`)
	writeStub(t, dir, "dumpsys", `case "$*" in
"gfxinfo com.android.systemui") cat '`+dir+`/clock' ;;
"gfxinfo `+readyPkg+` framestats") cat '`+dir+`/frames' ;;
"activity activities") cat '`+dir+`/activities' ;;
*) echo "unexpected dumpsys $*" >&2; exit 1 ;;
esac`)
	d := &readyDevice{t: t, dir: dir, adb: ADB{Path: path}, argv: argv}
	d.set("sdk", "36\n")
	d.set("boot", "299.00 0.00\n")
	d.set("clock", clockDump(294000))
	d.set("frames", readTestdata(t, "gfxinfo/framestats-cold.txt"))
	return d
}

func (d *readyDevice) set(name, content string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.dir, name), []byte(content), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

func (d *readyDevice) device() *Device {
	return NewDevice(d.adb, DeviceInfo{Serial: "emulator-5554", State: "device"}, "", "")
}

// calls is every adb invocation so far.
func (d *readyDevice) calls() []string {
	d.t.Helper()
	if _, err := os.Stat(d.argv); os.IsNotExist(err) {
		return nil
	}
	return readArgv(d.t, d.argv)
}

func clockDump(uptimeMs int) string {
	return fmt.Sprintf("Applications Graphics Acceleration Info:\nUptime: %d Realtime: %d\n\n"+
		"** Graphics info for pid 900 [com.android.systemui] **\n", uptimeMs, uptimeMs+5000)
}

func watch(t *testing.T, host target.DrawnHost) target.DrawWatch {
	t.Helper()
	dw, err := host.WatchDraw(context.Background(), readyPkg)
	if err != nil {
		t.Fatalf("WatchDraw: %v", err)
	}
	if dw.Fresh == nil || dw.AtLaunch == nil {
		t.Fatal("WatchDraw: missing frame reader or dispatch hook")
	}
	var reported bool
	ctx := dw.AtLaunch(t.Context(), func(e error) {
		reported = true
		err = e
	})
	if _, launchErr := host.(target.Launcher).Launch(ctx, readyPkg, ""); launchErr != nil {
		t.Fatal(launchErr)
	}
	if !reported || err != nil {
		t.Fatalf("dispatch reported %v, err %v", reported, err)
	}
	return dw
}

// The recorded sample is an emulator's cold launch: three frames completed at
// 295086, 295119 and 295153 ms of device uptime by pid 8250, dumped at
// 295175 ms.
func TestFramesCompletedAfterDispatch(t *testing.T) {
	recorded := readTestdata(t, "gfxinfo/framestats-cold.txt")
	edit := func(oldnew ...string) string {
		out := strings.NewReplacer(oldnew...).Replace(recorded)
		if out == recorded {
			t.Fatalf("edit %q changed nothing", oldnew)
		}
		return out
	}
	section := "** Graphics info for pid 8250 [com.example.app] **"

	for _, tc := range []struct {
		name     string
		frames   string
		baseline int
		pid      int
		want     bool
		wantErr  bool
	}{
		{name: "recorded cold launch", frames: recorded, baseline: 294000, pid: 8250, want: true},
		{name: "launcher reported no pid", frames: recorded, baseline: 294000, want: true},
		{name: "every frame older than the baseline", frames: recorded, baseline: 295160, pid: 8250},
		{name: "newest frame inside the baseline's millisecond", frames: recorded, baseline: 295153, pid: 8250},
		{name: "newest frame after the baseline's millisecond", frames: recorded, baseline: 295152, pid: 8250, want: true},
		{name: "another process id", frames: recorded, baseline: 294000, pid: 8251},
		{name: "another package", frames: edit(section, "** Graphics info for pid 8250 [com.example.other] **"), baseline: 294000, pid: 8250},
		{name: "a secondary process", frames: edit(section, "** Graphics info for pid 8250 [com.example.app:remote] **"), baseline: 294000},
		{name: "frames under a second process are not the launch's",
			frames:   edit(section, "** Graphics info for pid 8250 [com.example.app] **\n** Graphics info for pid 8300 [com.example.app:ui] **"),
			baseline: 294000, pid: 8250},
		{name: "no process", frames: "No process found for: com.example.app\n", baseline: 294000, pid: 8250},
		{name: "skipped frames", frames: edit("\n1,22038,", "\n9,22038,", "\n0,22053,", "\n8,22053,", "\n0,22136,", "\n8,22136,"), baseline: 294000, pid: 8250},
		{name: "frames with no completion time",
			frames:   edit(",295086471848,2042,", ",0,2042,", ",295119735723,2333,", ",0,2333,", ",295153349598,1750,", ",0,1750,"),
			baseline: 294000, pid: 8250},
		{name: "cut off inside the frames", frames: recorded[:strings.Index(recorded, "0,22053,")+40], baseline: 294000, pid: 8250, wantErr: true},
		{name: "a short row", frames: edit(",295143059973,0,295141947473,", ""), baseline: 294000, pid: 8250, wantErr: true},
		{name: "no FrameCompleted column", frames: edit(",FrameCompleted,", ",Completed,"), baseline: 294000, pid: 8250, wantErr: true},
		{name: "unreadable completion time", frames: edit(",295153349598,1750,", ",x,1750,"), baseline: 294000, pid: 8250, wantErr: true},
		{name: "dump timeout", frames: recorded + "\n*** SERVICE 'gfxinfo' DUMP TIMEOUT (10000ms) EXPIRED ***\n", baseline: 294000, pid: 8250, wantErr: true},
		{name: "process dump failed", frames: recorded + "\nFailure while dumping the app: ProcessRecord{1 8250:com.example.app/u0a1}\n", baseline: 294000, pid: 8250, wantErr: true},
		{name: "not a gfxinfo dump", frames: "Can't find service: gfxinfo\n", baseline: 294000, pid: 8250, wantErr: true},
		{name: "nothing printed", frames: "", baseline: 294000, pid: 8250, wantErr: true},
		{name: "device clock behind the baseline", frames: recorded, baseline: 295176, pid: 8250, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("frames", tc.frames)
			got, err := d.device().drewSince(t.Context(), readyPkg, tc.pid, int64(tc.baseline))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Fresh: err = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("Fresh = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDrawWatchExcludesFramesDuringActivityResolution(t *testing.T) {
	for _, emulator := range []bool{false, true} {
		t.Run(fmt.Sprintf("emulator=%v", emulator), func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("pids", "8250\n")
			var host target.DrawnHost = d.device()
			if emulator {
				e := NewEmulator(d.adb, EmulatorConfig{AVD: "Pixel_10"}, "", "")
				e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device", Emulator: true})
				host = e
			}
			// While resolving, boot time advances from 299.00 to 300.15.
			// The recorded frame at 295153.35 ms is inside the last
			// centisecond and may predate dispatch. The first two do.
			d.set("dispatch", "300.15 0.00\n")
			dw := watch(t, host)
			if ok, err := dw.Fresh(t.Context(), 8250); err != nil || ok {
				t.Fatalf("frame during resolution = %v, %v", ok, err)
			}
			frames := readTestdata(t, "gfxinfo/framestats-cold.txt")
			d.set("frames", strings.Replace(frames, "295153349598", "295160999999", 1))
			if ok, err := dw.Fresh(t.Context(), 8250); err != nil || ok {
				t.Fatalf("frame in truncated millisecond = %v, %v", ok, err)
			}
			d.set("frames", strings.Replace(frames, "295153349598", "295161000001", 1))
			if ok, err := dw.Fresh(t.Context(), 8250); err != nil || !ok {
				t.Fatalf("frame after dispatch = %v, %v", ok, err)
			}
			var starts int
			for _, call := range d.calls() {
				if strings.Contains(call, "am start") {
					starts++
					if !strings.Contains(call, readBootTime+"; am start -W -n 'com.example.app/.Main'") {
						t.Errorf("launch did not read the clock at dispatch: %s", call)
					}
				}
			}
			if starts != 1 {
				t.Errorf("got %d starts, want one", starts)
			}
		})
	}
}

func TestDrawWatchBelongsToOneLaunch(t *testing.T) {
	d := newReadyDevice(t)
	host := d.device()
	first := watch(t, host)
	d.set("clock", clockDump(295160))
	second := watch(t, host)
	// A third, ordinary launch must neither read the clock nor change
	// what either of the pending waits knows.
	before := len(d.calls())
	if _, err := host.Launch(t.Context(), readyPkg, ".Main"); err != nil {
		t.Fatal(err)
	}
	calls := d.calls()[before:]
	if len(calls) != 2 || calls[0] != "-s emulator-5554 shell am start -W -n 'com.example.app/.Main'" ||
		calls[1] != "-s emulator-5554 shell pidof 'com.example.app'" {
		t.Errorf("ordinary launch ran %q", calls)
	}
	if ok, err := first.Fresh(t.Context(), 8250); err != nil || !ok {
		t.Errorf("first launch = %v, %v, want a fresh frame", ok, err)
	}
	if ok, err := second.Fresh(t.Context(), 8250); err != nil || ok {
		t.Errorf("second launch = %v, %v, want no fresh frame", ok, err)
	}
}

func TestWatchDrawReportsAColdStartOnlyWithNoProcess(t *testing.T) {
	for _, tc := range []struct {
		name string
		pids string
		cold bool
	}{
		{name: "no process", pids: "", cold: true},
		{name: "running", pids: "8250\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("pids", tc.pids)
			if got := watch(t, d.device()).Cold; got != tc.cold {
				t.Errorf("Cold = %v, want %v", got, tc.cold)
			}
		})
	}
}

// An error says this baseline could not be read, not that the device has no
// frame source. pidof did answer, so Cold still stands beside it: a cold start
// is not excused its frame.
func TestWatchDrawFailsWithoutADeviceClock(t *testing.T) {
	for name, clock := range map[string]string{
		"SystemUI has no process": "No process found for: com.android.systemui\n",
		"no gfxinfo service":      "Can't find service: gfxinfo\n",
		"no uptime line":          "Applications Graphics Acceleration Info:\n",
		"empty":                   "",
	} {
		t.Run(name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("clock", clock)
			dw, err := d.device().WatchDraw(context.Background(), readyPkg)
			if err == nil || !dw.Cold || dw.Fresh != nil {
				t.Errorf("WatchDraw = cold %v, has Fresh %v, err %v; want cold, no Fresh and an error", dw.Cold, dw.Fresh != nil, err)
			}
		})
	}
}

// framestats arrived in Android 6 (API 23).
func TestWatchDrawHasNoFrameSourceBeforeAndroid6(t *testing.T) {
	for sdk, source := range map[string]bool{"22\n": false, "23\n": true} {
		d := newReadyDevice(t)
		d.set("sdk", sdk)
		dw, err := d.device().WatchDraw(context.Background(), readyPkg)
		if err != nil {
			t.Fatalf("sdk %q: WatchDraw: %v", sdk, err)
		}
		if got := dw.Fresh != nil; got != source || !dw.Cold {
			t.Errorf("sdk %q: cold %v, has Fresh %v; want cold true, Fresh %v", sdk, dw.Cold, got, source)
		}
	}
}

func TestAppAlive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pids    string
		pidof   string // replaces the pidof stub when set
		pid     int
		want    bool
		wantErr bool
	}{
		{name: "the launched process", pids: "8250\n", pid: 8250, want: true},
		{name: "no pid reported", pids: "8250\n", want: true},
		{name: "one of two processes of that name", pids: "8250 8300\n", pid: 8300, want: true},
		{name: "a different process", pids: "8300\n", pid: 8250},
		{name: "no process", pid: 8250},
		{name: "no process and no pid reported"},
		{name: "pidof is missing", pidof: "exit 127", wantErr: true},
		{name: "pidof prints something else", pidof: "echo usage: pidof", wantErr: true},
		{name: "pidof fails with output", pidof: "echo broken; exit 1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("pids", tc.pids)
			if tc.pidof != "" {
				writeStub(t, d.dir, "pidof", tc.pidof)
			}
			got, err := d.device().AppAlive(context.Background(), readyPkg, tc.pid)
			if (err != nil) != tc.wantErr {
				t.Fatalf("AppAlive: err = %v, want error %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("AppAlive = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFrontApp(t *testing.T) {
	twoDisplays := readTestdata(t, "dumpsys-activities-two-displays.txt")
	for _, tc := range []struct {
		name, dump, want string
	}{
		{name: "display 0, printed second", dump: twoDisplays, want: "com.example.main"},
		{name: "one display", dump: appDumpFixture, want: "com.example.app"},
		{name: "nothing resumed on display 0",
			dump: strings.Replace(twoDisplays, "topResumedActivity=ActivityRecord{ddddddd", "mLastPausedActivity: ActivityRecord{ddddddd", 1)},
		{name: "only another display listed",
			dump: "Display #2 (activities from top to bottom):\n    topResumedActivity=ActivityRecord{1 u0 com.example.other/.A t1}\n"},
		{name: "no display headers", dump: "topResumedActivity=ActivityRecord{1 u0 com.example.app/.A t1}\n", want: "com.example.app"},
		{name: "empty dump"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("activities", tc.dump)
			got, err := d.device().FrontApp(context.Background())
			if err != nil {
				t.Fatalf("FrontApp: %v", err)
			}
			if got != tc.want {
				t.Errorf("FrontApp = %q, want %q", got, tc.want)
			}
		})
	}
}

// readyReads runs every read the adapter makes and returns each one's error.
func readyReads(ctx context.Context, host target.DrawnHost, fresh func(context.Context, int) (bool, error)) map[string]error {
	_, frontErr := host.FrontApp(ctx)
	_, aliveErr := host.AppAlive(ctx, readyPkg, 8250)
	_, watchErr := host.WatchDraw(ctx, readyPkg)
	_, freshErr := fresh(ctx, 8250)
	return map[string]error{"FrontApp": frontErr, "AppAlive": aliveErr, "WatchDraw": watchErr, "Fresh": freshErr}
}

// Every command after the shell starts is what a broken adb replaces: the
// `broken` file is sourced by the fake adb itself.
func TestReadyReadsFailWhenAdbFails(t *testing.T) {
	for _, tc := range []struct {
		name, broken string
		// silent reads answer the zero value instead of an error.
		silent map[string]bool
	}{
		{name: "device offline", broken: `echo "adb: device offline" >&2; exit 1`},
		{name: "exit status alone", broken: `exit 1`},
		// A front app that is not named is not an error.
		{name: "nothing printed", broken: `exit 0`, silent: map[string]bool{"FrontApp": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReadyDevice(t)
			d.set("pids", "8250\n")
			fresh := watch(t, d.device()).Fresh
			d.set("broken", tc.broken)
			for name, err := range readyReads(context.Background(), d.device(), fresh) {
				if (err == nil) != tc.silent[name] {
					t.Errorf("%s: err = %v", name, err)
				}
			}
		})
	}
}

func TestReadyReadsFailOnACanceledContext(t *testing.T) {
	d := newReadyDevice(t)
	d.set("pids", "8250\n")
	d.set("activities", appDumpFixture)
	host := d.device()
	fresh := watch(t, host).Fresh
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, err := range readyReads(ctx, host, fresh) {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestReadyReadsStopAtTheDeadline(t *testing.T) {
	d := newReadyDevice(t)
	host := d.device()
	fresh := watch(t, host).Fresh
	d.set("broken", "exec sleep 20")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	for name, err := range readyReads(ctx, host, fresh) {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("returned after %v", took)
	}
}

func TestReadyRefusesBadPackageNames(t *testing.T) {
	d := newReadyDevice(t)
	for _, pkg := range []string{"", "example", "com.example.app; reboot", "com.example.$(id)", "-com.example.app"} {
		if _, err := d.device().AppAlive(context.Background(), pkg, 0); err == nil {
			t.Errorf("AppAlive(%q): no error", pkg)
		}
		if _, err := d.device().WatchDraw(context.Background(), pkg); err == nil {
			t.Errorf("WatchDraw(%q): no error", pkg)
		}
	}
	if calls := d.calls(); len(calls) != 0 {
		t.Errorf("adb ran: %q", calls)
	}
}

func TestEmulatorReadyNeverBoots(t *testing.T) {
	d := newReadyDevice(t)
	e := NewEmulator(d.adb, EmulatorConfig{AVD: "Pixel_10"}, "", "")

	if err := e.CheckReady(context.Background()); err != nil {
		t.Errorf("CheckReady: %v", err)
	}
	if _, err := e.FrontApp(context.Background()); err == nil {
		t.Error("FrontApp: no error on an emulator that is not running")
	}
	if _, err := e.AppAlive(context.Background(), readyPkg, 0); err == nil {
		t.Error("AppAlive: no error on an emulator that is not running")
	}
	if _, err := e.WatchDraw(context.Background(), readyPkg); err == nil {
		t.Error("WatchDraw: no error on an emulator that is not running")
	}
	if _, err := e.Inspect(context.Background()); err == nil {
		t.Error("Inspect: no error on an emulator that is not running")
	}
	if calls := d.calls(); len(calls) != 0 {
		t.Errorf("adb ran: %q", calls)
	}

	e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device", Emulator: true})
	if err := e.CheckReady(context.Background()); err != nil {
		t.Errorf("CheckReady attached: %v", err)
	}
	if calls := d.calls(); len(calls) != 0 {
		t.Errorf("CheckReady ran adb: %q", calls)
	}
}

func TestEmulatorFreshReadsTheDeviceRunningNow(t *testing.T) {
	d := newReadyDevice(t)
	d.set("pids", "8250\n")
	d.set("activities", appDumpFixture)
	e := NewEmulator(d.adb, EmulatorConfig{AVD: "Pixel_10"}, "", "")
	e.Attach(DeviceInfo{Serial: "emulator-5554", State: "device", Emulator: true})

	if front, err := e.FrontApp(context.Background()); err != nil || front != readyPkg {
		t.Errorf("FrontApp = %q, %v", front, err)
	}
	if alive, err := e.AppAlive(context.Background(), readyPkg, 8250); err != nil || !alive {
		t.Errorf("AppAlive = %v, %v", alive, err)
	}
	dw := watch(t, e)
	if dw.Cold {
		t.Error("Cold with a running process")
	}
	if e.InUse() {
		t.Error("still held after WatchDraw")
	}

	e.Detach()
	before := len(d.calls())
	if ok, err := dw.Fresh(context.Background(), 8250); err == nil || ok {
		t.Errorf("Fresh after Detach = %v, %v; want an error", ok, err)
	}
	if after := len(d.calls()); after != before {
		t.Errorf("Fresh after Detach ran adb: %q", d.calls()[before:])
	}

	e.Attach(DeviceInfo{Serial: "emulator-5556", State: "device", Emulator: true})
	if ok, err := dw.Fresh(context.Background(), 8250); err != nil || !ok {
		t.Errorf("Fresh after reattach = %v, %v; want true", ok, err)
	}
	calls := d.calls()
	if last := calls[len(calls)-1]; !strings.HasPrefix(last, "-s emulator-5556 ") {
		t.Errorf("Fresh ran %q; want it on emulator-5556", last)
	}
	if e.InUse() {
		t.Error("still held after Fresh")
	}
}
