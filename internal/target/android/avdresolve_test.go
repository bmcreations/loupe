package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The droidsim argv fixtures follow the usage line in the pack's binary,
// `adbd [--port N] [--instance X] [--headless] [--no-register] [-v]`, and the
// launch line in the apksim spec (`android apksim -- adbd --instance
// loupe-<name> --port <N>`). No droidsim process was running to capture.
const (
	packApksim  = "/Users/someone/.android/cli/packs/1.1.17205650/apksim/bin/apksim"
	qemuAarch64 = "/Users/someone/Library/Android/sdk/emulator/qemu/darwin-aarch64/qemu-system-aarch64"
)

func procs(argvs ...string) []process {
	ps := make([]process, len(argvs))
	for i, a := range argvs {
		ps[i] = process{pid: 100 + i, args: strings.Fields(a)}
	}
	return ps
}

func withProcessTable(t *testing.T, ps []process) *int {
	t.Helper()
	restore := listProcesses
	reads := new(int)
	listProcesses = func(context.Context) ([]process, error) {
		*reads++
		return ps, nil
	}
	t.Cleanup(func() { listProcesses = restore })
	return reads
}

// fakeResolver is an AVDResolver whose console and getprop answer from the
// test, counting the calls each makes.
type fakeResolver struct {
	*AVDResolver
	console      string
	consoleErr   error
	props        emulatorProps
	propsOK      bool
	consoleCalls int
	propsCalls   int
}

func newFakeResolver() *fakeResolver {
	f := &fakeResolver{AVDResolver: NewAVDResolver(ADB{})}
	f.consoleName = func(context.Context, ADB, string) (string, error) {
		f.consoleCalls++
		return f.console, f.consoleErr
	}
	f.readProps = func(context.Context, ADB, string) (emulatorProps, bool) {
		f.propsCalls++
		return f.props, f.propsOK
	}
	return f
}

func emu(serial, state, transport string) DeviceInfo {
	return DeviceInfo{Serial: serial, State: state, Emulator: true, TransportID: transport}
}

func resolveOne(t *testing.T, r *fakeResolver, d DeviceInfo) DeviceInfo {
	t.Helper()
	out := r.Resolve(context.Background(), []DeviceInfo{d})
	if len(out) != 1 {
		t.Fatalf("Resolve returned %d devices, want 1", len(out))
	}
	return out[0]
}

func TestParseDevicesKeepsProductAndDevice(t *testing.T) {
	ds, err := parseDevices("List of devices attached\n" +
		"emulator-5554 offline product:droidsim_arm64 model:droidsim device:droidsim transport_id:4\n")
	if err != nil || len(ds) != 1 {
		t.Fatalf("parseDevices = %v, %v", ds, err)
	}
	if ds[0].Product != "droidsim_arm64" || ds[0].Device != "droidsim" {
		t.Errorf("product, device = %q, %q; want droidsim_arm64, droidsim", ds[0].Product, ds[0].Device)
	}
	if ds[0].Class != EmulatorPending {
		t.Errorf("parseDevices set Class %q; classifying is AVDResolver's job", ds[0].Class)
	}
}

// Each droidsim signal on its own is enough, in any adb state the signal can
// be read in. None of these may fall through to a plain device.
func TestEachDroidsimSignalResolvesDroidsim(t *testing.T) {
	cases := []struct {
		name  string
		ps    []process
		d     DeviceInfo
		props emulatorProps
	}{
		{name: "pack adbd --port N, offline", ps: procs(packApksim + " adbd --instance loupe-pixel --port 5561 --headless"), d: emu("emulator-5560", "offline", "1")},
		{name: "pack adbd --port=N, unauthorized", ps: procs(packApksim + " adbd --port=5561"), d: emu("emulator-5560", "unauthorized", "1")},
		{name: "android apksim -- adbd", ps: procs("android apksim -- adbd --instance loupe-pixel --port 5561"), d: emu("emulator-5560", "offline", "1")},
		{name: "listing product", d: DeviceInfo{Serial: "emulator-5560", State: "offline", Emulator: true, Product: "droidsim_arm64"}},
		{name: "listing device", d: DeviceInfo{Serial: "emulator-5560", State: "authorizing", Emulator: true, Device: "droidsim"}},
		{name: "ro.hardware", d: emu("emulator-5560", "device", "1"), props: emulatorProps{hardware: "droidsim"}},
		{name: "ro.product.device", d: emu("emulator-5560", "device", "1"), props: emulatorProps{hardware: "ranchu", device: "droidsim"}},
		{name: "ro.product.manufacturer", d: emu("emulator-5560", "device", "1"), props: emulatorProps{hardware: "ranchu", manufacturer: "droidsim"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withProcessTable(t, c.ps)
			r := newFakeResolver()
			r.props, r.propsOK = c.props, true
			got := resolveOne(t, r, c.d)
			if got.Class != EmulatorDroidsim || got.AVD != "" {
				t.Errorf("Class, AVD = %q, %q; want droidsim, no AVD", got.Class, got.AVD)
			}
		})
	}
}

// The process signal is tied to the port: an adbd serving another emulator's
// port, or an apksim command that is not adbd, says nothing about this one.
func TestADroidsimProcessOnAnotherPortDoesNotCount(t *testing.T) {
	withProcessTable(t, procs(
		packApksim+" adbd --port 5563",
		packApksim+" install --port 5561 app.apk",
		"adb -P 5037 fork-server server --reply-fd 4",
	))
	r := newFakeResolver()
	got := resolveOne(t, r, emu("emulator-5560", "offline", "1"))
	if got.Class != EmulatorPending {
		t.Errorf("Class = %q, want pending", got.Class)
	}
}

func TestEachAVDSignalNamesTheAVD(t *testing.T) {
	cases := []struct {
		name    string
		ps      []process
		console string
		props   emulatorProps
		state   string
	}{
		{name: "qemu -port, offline", ps: procs(qemuAarch64 + " -netdelay none -avd Pixel_9 -port 5560"), state: "offline"},
		{name: "emulator @avd -ports", ps: procs("emulator @Pixel_9 -ports 5560,5561 -no-window"), state: "offline"},
		{name: "console", console: "Pixel_9", state: "device"},
		{name: "ro.boot.qemu.avd_name", props: emulatorProps{avdName: "Pixel_9", hardware: "ranchu"}, state: "device"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withProcessTable(t, c.ps)
			r := newFakeResolver()
			r.console = c.console
			r.props, r.propsOK = c.props, true
			got := resolveOne(t, r, emu("emulator-5560", c.state, "1"))
			if got.Class != EmulatorAVD || got.AVD != "Pixel_9" {
				t.Errorf("Class, AVD = %q, %q; want avd, Pixel_9", got.Class, got.AVD)
			}
		})
	}
}

// An emulator process on another console port names a different serial.
func TestAnAVDProcessOnAnotherPortDoesNotNameThisSerial(t *testing.T) {
	withProcessTable(t, procs(qemuAarch64+" -avd Pixel_9 -port 5554"))
	r := newFakeResolver()
	got := resolveOne(t, r, emu("emulator-5560", "offline", "1"))
	if got.Class != EmulatorPending || got.AVD != "" {
		t.Errorf("Class, AVD = %q, %q; want pending", got.Class, got.AVD)
	}
}

// "Other" needs a positive answer: ready, a getprop that worked, and a
// hardware that is not droidsim.
func TestAnEmulatorIsOtherOnlyOnAPositiveAnswer(t *testing.T) {
	withProcessTable(t, nil)
	r := newFakeResolver()
	r.props, r.propsOK = emulatorProps{hardware: "ranchu", device: "generic", manufacturer: "Acme"}, true
	got := resolveOne(t, r, emu("emulator-5560", "device", "1"))
	if got.Class != EmulatorOther {
		t.Errorf("Class = %q, want other", got.Class)
	}
}

// Anything short of an answer is pending, never other: a state with no shell,
// a getprop that failed or timed out, and one that came back empty.
func TestNoAnswerIsPending(t *testing.T) {
	cases := []struct {
		name    string
		state   string
		props   emulatorProps
		propsOK bool
	}{
		{name: "offline", state: "offline", propsOK: true, props: emulatorProps{hardware: "ranchu"}},
		{name: "unauthorized", state: "unauthorized", propsOK: true, props: emulatorProps{hardware: "ranchu"}},
		{name: "authorizing", state: "authorizing", propsOK: true, props: emulatorProps{hardware: "ranchu"}},
		{name: "getprop failed", state: "device", propsOK: false},
		{name: "getprop empty", state: "device", propsOK: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withProcessTable(t, nil)
			r := newFakeResolver()
			r.consoleErr = errors.New("console refused")
			r.props, r.propsOK = c.props, c.propsOK
			got := resolveOne(t, r, emu("emulator-5560", c.state, "1"))
			if got.Class != EmulatorPending {
				t.Errorf("Class = %q, want pending", got.Class)
			}
			if c.state != "device" && (r.consoleCalls != 0 || r.propsCalls != 0) {
				t.Errorf("asked a %s serial: %d console, %d getprop calls", c.state, r.consoleCalls, r.propsCalls)
			}
		})
	}
}

// A pending serial is asked again on every call, through offline and into
// device, and resolves on the first call that gets an answer. An answer is
// then kept for that connection.
func TestAPendingSerialIsAskedAgainUntilItAnswers(t *testing.T) {
	reads := withProcessTable(t, nil)
	r := newFakeResolver()
	d := emu("emulator-5560", "offline", "1")
	for i := 0; i < 3; i++ {
		if got := resolveOne(t, r, d); got.Class != EmulatorPending {
			t.Fatalf("call %d: Class = %q, want pending", i, got.Class)
		}
	}
	if *reads != 3 {
		t.Errorf("process table read %d times over 3 pending calls, want 3", *reads)
	}
	d.State = "device"
	if got := resolveOne(t, r, d); got.Class != EmulatorPending {
		t.Fatalf("device with no getprop answer: Class = %q, want pending", got.Class)
	}
	r.props, r.propsOK = emulatorProps{hardware: "droidsim"}, true
	if got := resolveOne(t, r, d); got.Class != EmulatorDroidsim {
		t.Fatalf("Class = %q after getprop answered, want droidsim", got.Class)
	}
	calls := r.propsCalls
	readsBefore := *reads
	for i := 0; i < 3; i++ {
		resolveOne(t, r, d)
	}
	if r.propsCalls != calls || *reads != readsBefore {
		t.Errorf("a resolved serial was asked again: getprop %d -> %d, ps %d -> %d", calls, r.propsCalls, readsBefore, *reads)
	}
}

// A port reused by a different emulator gets a new transport_id and is asked
// again, so an earlier "other" does not stick to what is now droidsim.
func TestAReusedPortIsAskedAgain(t *testing.T) {
	ps := []process{}
	withProcessTable(t, ps)
	r := newFakeResolver()
	r.props, r.propsOK = emulatorProps{hardware: "ranchu"}, true
	if got := resolveOne(t, r, emu("emulator-5560", "device", "1")); got.Class != EmulatorOther {
		t.Fatalf("first emulator: Class = %q, want other", got.Class)
	}
	withProcessTable(t, procs(packApksim+" adbd --port 5561"))
	if got := resolveOne(t, r, emu("emulator-5560", "offline", "2")); got.Class != EmulatorDroidsim {
		t.Errorf("new transport on the same port: Class = %q, want droidsim", got.Class)
	}
}

// The process table is read once per call however many emulators need it,
// and not at all when none do.
func TestTheProcessTableIsReadAtMostOncePerCall(t *testing.T) {
	reads := withProcessTable(t, nil)
	r := newFakeResolver()
	r.Resolve(context.Background(), []DeviceInfo{
		emu("emulator-5560", "offline", "1"),
		emu("emulator-5562", "offline", "2"),
		emu("emulator-5564", "offline", "3"),
	})
	if *reads != 1 {
		t.Errorf("process table read %d times for one call, want 1", *reads)
	}
	r.Resolve(context.Background(), []DeviceInfo{{Serial: "ACME00000000001", State: "device", USB: true}})
	if *reads != 1 {
		t.Errorf("process table read for a listing with no emulator")
	}
}

func TestParseEmulatorProps(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want emulatorProps
		ok   bool
	}{
		{name: "avd", out: "Pixel_9\nranchu\nemu64a16k\nGoogle\n", want: emulatorProps{avdName: "Pixel_9", hardware: "ranchu", device: "emu64a16k", manufacturer: "Google"}, ok: true},
		{name: "droidsim, crlf", out: "\r\ndroidsim\r\ndroidsim\r\ndroidsim\r\n", want: emulatorProps{hardware: "droidsim", device: "droidsim", manufacturer: "droidsim"}, ok: true},
		{name: "all empty", out: "\n\n\n\n", ok: true},
		{name: "adb error alone", out: "error: device offline\n"},
		{name: "adb error spliced in", out: "Pixel_9\nranchu\nerror: closed\nemu64a16k\nGoogle\n"},
		{name: "cut short", out: "Pixel_9\nranchu\n"},
		{name: "no trailing newline", out: "Pixel_9\nranchu\nemu64a16k\nGoogle"},
		{name: "empty", out: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseEmulatorProps(c.out)
			if ok != c.ok || got != c.want {
				t.Errorf("parseEmulatorProps(%q) = %+v, %v; want %+v, %v", c.out, got, ok, c.want, c.ok)
			}
		})
	}
}

// readEmulatorProps runs the four getprops as one shell, and a reply that is
// not exactly four lines is no answer.
func TestReadEmulatorPropsRunsOneShell(t *testing.T) {
	for _, c := range []struct {
		name, reply string
		ok          bool
	}{
		{name: "answer", reply: `printf '\nranchu\ngeneric\nAcme\n'`, ok: true},
		{name: "garbled", reply: `printf 'error: closed\n'`},
		{name: "failed", reply: `echo 'error: device offline' >&2; exit 1`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			bin := filepath.Join(dir, "fake-adb")
			script := "#!/bin/sh\necho \"$*\" >> " + calls + "\n" + c.reply + "\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			p, ok := readEmulatorProps(context.Background(), ADB{Path: bin}, "emulator-5560")
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v (props %+v)", ok, c.ok, p)
			}
			if c.ok && p.hardware != "ranchu" {
				t.Errorf("hardware = %q, want ranchu", p.hardware)
			}
			if n := callCount(t, calls); n != 1 {
				t.Errorf("adb called %d times, want once", n)
			}
			b, _ := os.ReadFile(calls)
			if !strings.Contains(string(b), propsScript) {
				t.Errorf("adb was not given the props script: %q", b)
			}
		})
	}
}

// Reset forgets every answer. After `adb kill-server` the next server numbers
// transports from 1 again, so the same serial and transport_id can be a
// different emulator; without the reset its old answer would stick.
func TestResetForgetsAnswersForAReusedTransport(t *testing.T) {
	for _, transport := range []string{"1", ""} {
		t.Run("transport="+transport, func(t *testing.T) {
			withProcessTable(t, nil)
			r := newFakeResolver()
			r.consoleErr = errors.New("console refused")
			r.props, r.propsOK = emulatorProps{hardware: "ranchu"}, true
			d := emu("emulator-5560", "device", transport)
			if got := resolveOne(t, r, d); got.Class != EmulatorOther {
				t.Fatalf("first emulator: Class = %q, want other", got.Class)
			}
			r.Reset()
			// The new emulator on the same pair answers getprop as droidsim
			// but its listing carries no droidsim fields.
			r.props = emulatorProps{hardware: "droidsim"}
			if got := resolveOne(t, r, d); got.Class != EmulatorDroidsim {
				t.Errorf("after reset: Class = %q, want droidsim", got.Class)
			}
		})
	}
}

// adb's listing naming droidsim wins over a remembered answer for the same
// serial and transport_id, an AVD name included, with or without a
// transport_id and without a reset.
func TestDroidsimListingWinsOverARememberedAnswer(t *testing.T) {
	cases := []struct {
		name      string
		console   string
		props     emulatorProps
		wantFirst EmulatorClass
	}{
		{name: "other", props: emulatorProps{hardware: "ranchu"}, wantFirst: EmulatorOther},
		{name: "avd", console: "Pixel_9", wantFirst: EmulatorAVD},
	}
	for _, c := range cases {
		for _, transport := range []string{"4", ""} {
			t.Run(c.name+"/transport="+transport, func(t *testing.T) {
				withProcessTable(t, nil)
				r := newFakeResolver()
				r.console = c.console
				if c.console == "" {
					r.consoleErr = errors.New("console refused")
				}
				r.props, r.propsOK = c.props, true
				d := emu("emulator-5560", "device", transport)
				if got := resolveOne(t, r, d); got.Class != c.wantFirst {
					t.Fatalf("first: Class = %q, want %q", got.Class, c.wantFirst)
				}
				for _, listedAs := range []DeviceInfo{
					{Product: "droidsim_arm64"},
					{Device: "droidsim"},
				} {
					d2 := d
					d2.Product, d2.Device = listedAs.Product, listedAs.Device
					got := resolveOne(t, r, d2)
					if got.Class != EmulatorDroidsim || got.AVD != "" {
						t.Errorf("listed %+v: Class %q AVD %q, want droidsim and no AVD", listedAs, got.Class, got.AVD)
					}
				}
			})
		}
	}
}

// Without a transport_id the serial alone cannot say whether it is the same
// emulator, so an answer is never kept and each call classifies afresh. The
// emulator at a serial can be replaced between two listings with no reset and
// no listing field naming either one.
func TestWithoutATransportIDEachCallClassifiesAfresh(t *testing.T) {
	t.Run("droidsim, then offline with no signals, then an AVD", func(t *testing.T) {
		withProcessTable(t, procs(packApksim+" adbd --port 5561"))
		r := newFakeResolver()
		r.consoleErr = errors.New("console refused")
		if got := resolveOne(t, r, emu("emulator-5560", "offline", "")); got.Class != EmulatorDroidsim {
			t.Fatalf("first: Class = %q, want droidsim", got.Class)
		}
		// droidsim is gone and its serial is offline with nothing naming it.
		withProcessTable(t, nil)
		if got := resolveOne(t, r, emu("emulator-5560", "offline", "")); got.Class != EmulatorPending {
			t.Fatalf("offline, no signals: Class = %q, want pending", got.Class)
		}
		// An AVD takes the serial, and nothing omitted its listing or reset.
		r.console = "Pixel_9"
		r.consoleErr = nil
		got := resolveOne(t, r, emu("emulator-5560", "device", ""))
		if got.Class != EmulatorAVD || got.AVD != "Pixel_9" {
			t.Errorf("Class, AVD = %q, %q; want avd, Pixel_9", got.Class, got.AVD)
		}
	})
	t.Run("other, then offline pending, then droidsim", func(t *testing.T) {
		withProcessTable(t, nil)
		r := newFakeResolver()
		r.consoleErr = errors.New("console refused")
		r.props, r.propsOK = emulatorProps{hardware: "ranchu"}, true
		if got := resolveOne(t, r, emu("emulator-5560", "device", "")); got.Class != EmulatorOther {
			t.Fatalf("first: Class = %q, want other", got.Class)
		}
		if got := resolveOne(t, r, emu("emulator-5560", "offline", "")); got.Class != EmulatorPending {
			t.Fatalf("offline: Class = %q, want pending, not the earlier other", got.Class)
		}
		withProcessTable(t, procs(packApksim+" adbd --port 5561"))
		if got := resolveOne(t, r, emu("emulator-5560", "offline", "")); got.Class != EmulatorDroidsim {
			t.Errorf("droidsim after pending: Class = %q, want droidsim", got.Class)
		}
	})
}

// A serial that never answers stays pending for as long as it is listed.
// Nothing guesses a class from the time it has been unresolved.
func TestAnUnresolvedSerialStaysPendingWithoutATransportID(t *testing.T) {
	withProcessTable(t, nil)
	r := newFakeResolver()
	d := emu("emulator-5560", "offline", "")
	for i := 0; i < 50; i++ {
		if got := resolveOne(t, r, d); got.Class != EmulatorPending {
			t.Fatalf("call %d: Class = %q, want pending", i, got.Class)
		}
	}
	if len(r.known) != 0 {
		t.Errorf("remembered %d answers for a serial that never answered", len(r.known))
	}
}

// With a transport_id an answer is still kept: the same pair is the same
// emulator, so a later offline reading with no signals does not undo it.
func TestAnAnswerIsKeptForTheSameTransportID(t *testing.T) {
	withProcessTable(t, procs(packApksim+" adbd --port 5561"))
	r := newFakeResolver()
	if got := resolveOne(t, r, emu("emulator-5560", "offline", "4")); got.Class != EmulatorDroidsim {
		t.Fatalf("first: Class = %q, want droidsim", got.Class)
	}
	reads := withProcessTable(t, nil)
	if got := resolveOne(t, r, emu("emulator-5560", "offline", "4")); got.Class != EmulatorDroidsim {
		t.Errorf("same transport: Class = %q, want droidsim kept", got.Class)
	}
	if *reads != 0 || r.propsCalls != 0 || r.consoleCalls != 0 {
		t.Errorf("a kept answer was asked again: ps %d, getprop %d, console %d", *reads, r.propsCalls, r.consoleCalls)
	}
}

// Reset and Resolve run on different goroutines: the tracking loop resets,
// the retry ticker resolves.
func TestResetAndResolveAreSafeTogether(t *testing.T) {
	withProcessTable(t, nil)
	r := NewAVDResolver(ADB{})
	r.consoleName = func(context.Context, ADB, string) (string, error) { return "", errors.New("no console") }
	r.readProps = func(context.Context, ADB, string) (emulatorProps, bool) {
		return emulatorProps{hardware: "ranchu"}, true
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			r.Reset()
		}
	}()
	for i := 0; i < 200; i++ {
		r.Resolve(context.Background(), []DeviceInfo{emu("emulator-5560", "device", "1")})
	}
	<-done
}
