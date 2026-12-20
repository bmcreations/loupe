package android

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
)

// EmulatorClass is what an emulator-* serial turned out to be. adb gives
// every instance of the emulator, every droidsim adbd and anything else on an
// emulator-range port the same kind of serial, so it is asked for.
type EmulatorClass string

const (
	// EmulatorPending is a serial nothing has answered for yet. It is listed
	// as nothing and asked again until it resolves, with no limit on the
	// number of tries, in every adb state. A droidsim instance would
	// otherwise show as a device row for as long as it took to tell.
	EmulatorPending EmulatorClass = ""
	// EmulatorAVD is an Android emulator; DeviceInfo.AVD names it.
	EmulatorAVD EmulatorClass = "avd"
	// EmulatorDroidsim is an apksim (droidsim) adbd. It is never a device
	// row: one loupe started attaches to its simulator, any other is dropped.
	EmulatorDroidsim EmulatorClass = "droidsim"
	// EmulatorOther answered for itself and is neither: a container or a
	// forwarded device on an emulator-range port. It is listed as a device.
	EmulatorOther EmulatorClass = "other"
)

// droidsimName is what droidsim reports as its hardware, device and
// manufacturer, and the prefix of its product.
const droidsimName = "droidsim"

// SerialOwner is a target that started the emulator-* serial it names: one of
// loupe's own apksim simulators, which knows its serial from adbd's listening
// line before adb lists it. SyncDevices hands that serial to its owner in any
// adb state, whatever AVDResolver made of it, and never lists it on its own.
type SerialOwner interface {
	// OwnedSerial is the serial this target started, or "" while it runs none.
	OwnedSerial() string
	// SyncSerial is called on every device sync while OwnedSerial is set:
	// with adb's entry and listed true while adb lists the serial, and with
	// listed false while it does not. It is called with the manager's lock
	// held, so it must return quickly and not call back into the manager.
	SyncSerial(d DeviceInfo, listed bool)
}

// consolePort is the console port in an emulator-<port> serial, or 0.
func consolePort(serial string) int {
	n, ok := strings.CutPrefix(serial, "emulator-")
	if !ok {
		return 0
	}
	p, err := strconv.Atoi(n)
	if err != nil || p <= 0 {
		return 0
	}
	return p
}

// listedAsDroidsim reports whether adb's own listing says droidsim:
// `product:droidsim…` or `device:droidsim`.
func listedAsDroidsim(d DeviceInfo) bool {
	return strings.HasPrefix(d.Product, droidsimName) || d.Device == droidsimName
}

// droidsimAdbdOnPort reports whether a process in ps is an apksim adbd
// serving port, which is the console port of its emulator-<port-1> serial
// plus one. This works while adb still lists the serial offline. Without
// --port, adbd picks its own port and this cannot say which serial it is;
// the listing and getprop still can.
func droidsimAdbdOnPort(ps []process, port int) bool {
	for _, p := range ps {
		if _, n, ok := DroidsimAdbd(p.args, ""); ok && n == port {
			return true
		}
	}
	return false
}

// DroidsimAdbd reads the --instance and --port of an apksim adbd out of one
// process row's argv. port is 0 when argv has none. Two shapes count:
//
//	android apksim -- adbd [flags]   the launcher loupe starts
//	.../bin/apksim adbd [flags]      the pack's front end it runs
//
// with the program first and the subcommand right after it. ps prints argv
// joined by spaces and the row is split on them again, so a shell or a grep
// whose command text holds the whole launch line reads as the same words;
// only the positions tell them apart. The launcher is the android CLI, by
// its file name or as cli, the path this loupe runs it from. A CLI at a path
// with a space in it splits into other words and does not match.
func DroidsimAdbd(args []string, cli string) (instance string, port int, ok bool) {
	var flags []string
	switch {
	case len(args) >= 4 && androidLauncher(args[0], cli) && args[1] == "apksim" && args[2] == "--" && args[3] == "adbd":
		flags = args[4:]
	case len(args) >= 2 && (filepath.Base(args[0]) == "apksim" || filepath.Base(args[0]) == droidsimName) && args[1] == "adbd":
		flags = args[2:]
	default:
		return "", 0, false
	}
	port, _ = strconv.Atoi(flagValue(flags, "--port"))
	return flagValue(flags, "--instance"), max(port, 0), true
}

// androidLauncher reports whether exe is the android CLI: a file named
// android or android-cli, or cli itself.
func androidLauncher(exe, cli string) bool {
	if cli != "" && exe == cli {
		return true
	}
	base := filepath.Base(exe)
	return base == "android" || base == "android-cli"
}

// flagValue returns the value of flag in args, as `flag v` or `flag=v`.
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	return ""
}

// avdOnConsolePort returns the AVD whose emulator process was started on
// console port port, from `-port <port>` or `-ports <port>,<adb>`, or "".
// loupe boots every AVD with -port; Android Studio picks a port and passes
// none, so its emulators are named by the console or getprop instead.
func avdOnConsolePort(ps []process, port int) string {
	want := strconv.Itoa(port)
	for _, p := range ps {
		if len(p.args) == 0 {
			continue
		}
		exe := filepath.Base(p.args[0])
		if !strings.HasPrefix(exe, "qemu-system") && exe != "emulator" {
			continue
		}
		got := flagValue(p.args, "-port")
		if got == "" {
			got, _, _ = strings.Cut(flagValue(p.args, "-ports"), ",")
		}
		if got != want {
			continue
		}
		if name := argvAVD(p.args); name != "" {
			return name
		}
	}
	return ""
}

// argvAVD reads the AVD name out of an emulator or qemu argv.
func argvAVD(args []string) string {
	for i, a := range args[1:] {
		if strings.HasPrefix(a, "@") && len(a) > 1 {
			return a[1:]
		}
		if a == "-avd" && i+2 < len(args) {
			return args[i+2]
		}
	}
	return ""
}

// emulatorProps are the properties one try reads from a ready emulator-*
// serial that its console did not name.
type emulatorProps struct {
	avdName, hardware, device, manufacturer string
}

// propsScript reads the four properties in one shell, one per line, so a try
// costs a single adb call. A real emulator's shell is toybox sh. That
// droidsim's adbd shell runs a `;` list is in neither probe; if it does not,
// the reply fails parseEmulatorProps and the serial stays pending until
// adb's listing names it, which the first probe saw droidsim do.
const propsScript = "getprop ro.boot.qemu.avd_name; getprop ro.hardware; getprop ro.product.device; getprop ro.product.manufacturer"

// readEmulatorProps runs propsScript on serial.
func readEmulatorProps(ctx context.Context, adb ADB, serial string) (emulatorProps, bool) {
	cctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	out, err := adb.Shell(cctx, serial, propsScript)
	if err != nil {
		return emulatorProps{}, false
	}
	return parseEmulatorProps(out)
}

// parseEmulatorProps reads propsScript's reply: exactly four lines, each
// ending in a newline. Anything else, such as an adb error spliced in by
// Shell's combined output, is not an answer.
func parseEmulatorProps(out string) (emulatorProps, bool) {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	lines := strings.Split(out, "\n")
	if len(lines) != 5 || lines[4] != "" {
		return emulatorProps{}, false
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return emulatorProps{avdName: lines[0], hardware: lines[1], device: lines[2], manufacturer: lines[3]}, true
}

// droidsim reports whether any of the three properties droidsim sets says so.
func (p emulatorProps) droidsim() bool {
	return p.hardware == droidsimName || p.device == droidsimName || p.manufacturer == droidsimName
}
