package android

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// EmulatorConfig describes an AVD this server can boot on demand.
type EmulatorConfig struct {
	// AVD is the name as `emulator -list-avds` reports it.
	AVD string
	// DisplayName is what the picker shows. Empty means AVD.
	DisplayName string
	// Desc is what the AVD's config.ini says about it, reported until the
	// emulator is running and getprop can say more.
	Desc target.Description
	// EmulatorPath is the emulator binary. Empty means "emulator" on PATH,
	// which launchd's PATH does not reach; EmulatorBinary finds it in the SDK.
	EmulatorPath string
	// GPU is the -gpu mode. "host" renders on the host GPU. On an M3 Max,
	// "swiftshader_indirect" matched it under scrolling at the same three to
	// four cores; a cloud vCPU is unmeasured.
	GPU string
	// Port fixes the console port. Zero picks a free one when the AVD boots,
	// which is the only safe choice: a port assigned up front belongs to
	// whatever is already running on it.
	Port int
	// BootBudget bounds how long Open waits for sys.boot_completed.
	BootBudget time.Duration
	// Dir is the AVD's .avd directory, where WarmSnapshot lives. Empty means
	// every boot is cold and nothing is saved.
	Dir string
	// Home is the AVD home directory, where <name>.ini lives. Delete needs it.
	Home string
	// Trace receives one record per boot this target starts. Nil drops them.
	Trace func(map[string]any)
	// Window reports whether a boot should open the emulator's window. It is
	// read at each boot, so a config change reaches the next one without
	// re-registering the target. Nil means headless.
	Window func() bool
	// KeepState reports whether a shutdown should first save the emulator's
	// state into loupe-warm. Read at each boot and shutdown. Nil means never.
	KeepState func() bool
	// Slim reports whether a boot should use slim mode (2048 MB RAM cap,
	// headless binary, trimmed host subsystems, and disabled guest bloat).
	// Read at each boot. Nil means off.
	Slim func() bool
}

func (c EmulatorConfig) withDefaults() EmulatorConfig {
	if c.EmulatorPath == "" {
		c.EmulatorPath = "emulator"
	}
	if c.GPU == "" {
		c.GPU = "host"
	}
	if c.BootBudget == 0 {
		c.BootBudget = 3 * time.Minute
	}
	return c
}

// Emulator is one AVD, running or not. It is listed whether or not it is
// running, boots on Open if it is not, and while it runs it is the adb device
// it booted as: every capability goes through an inner Device built on
// that serial.
//
// Which serial is decided by the AVD's name, never by its port. The manager
// maps each running emulator to an AVD through its console name and calls
// Attach, so an AVD started by Android Studio on any port is the same target
// as one this server booted, and a port reused by a different AVD is not
// mistaken for this one.
type Emulator struct {
	checkout target.CheckoutSession
	audio    emulatorAudio
	shot     emulatorShot
	adb      ADB
	cfg      EmulatorConfig
	jar      string
	version  string

	// mu is the boot lifecycle. ensureBooted holds it for as long as a boot
	// takes, which can be minutes, so nothing on the listing path takes it.
	mu   sync.Mutex
	proc *exec.Cmd
	// exited is closed when proc exits. A process still running after a boot
	// that ran out of budget is still booting, and a second `emulator -avd`
	// for the same AVD would be refused, so the next Open waits on it instead.
	exited chan struct{}
	port   int

	// attMu guards inner alone, and is only held for an assignment or a read,
	// so Targets and the agent endpoints never wait on a boot.
	attMu sync.Mutex
	inner *Device
	// attached mirrors inner != nil for BootsOnOpen, which is on the listing
	// path and reads it without a lock.
	attached atomic.Bool
	// bootingAs is "emulator-<port>" from starting an emulator until it exits
	// or attaches. See BootingAs.
	bootingAs atomic.Value

	// boot is what the last boot this server started recorded, readable
	// while that boot holds mu. See bootstatus.go.
	boot bootState

	// pause is whether the VM is stopped for being idle. See emulatorpause.go.
	pause pauseState
	// unready is when adb first listed this AVD's live process as not ready.
	// See unready.go.
	unready unreadyState
	// desc is the running device's last description, which Describe answers
	// with while the emulator is paused and getprop would hang.
	desc describeCache
}

// NewEmulator builds a target for one AVD. It boots nothing until Open.
func NewEmulator(adb ADB, cfg EmulatorConfig, jar, version string) *Emulator {
	e := &Emulator{adb: adb, cfg: cfg.withDefaults(), jar: jar, version: version}
	e.bootingAs.Store("")
	return e
}

func (e *Emulator) ID() string        { return "avd:" + e.cfg.AVD }
func (e *Emulator) Kind() target.Kind { return target.KindEmulator }
func (e *Emulator) Label() string {
	name := e.cfg.DisplayName
	if name == "" {
		name = e.cfg.AVD
	}
	return name + " (emulator)"
}

// AVD is the name the emulator console reports while this AVD runs.
func (e *Emulator) AVD() string { return e.cfg.AVD }

// Serial is the adb serial this AVD is running as, or "" while it is not.
func (e *Emulator) Serial() string {
	if in := e.current(); in != nil {
		return in.Info().Serial
	}
	return ""
}

// BootingAs is the serial an emulator this target started will appear as,
// while it is booting and not yet attached, or "" otherwise. The manager
// needs it because adb lists a booting emulator before it can answer which
// AVD it is.
//
// It takes no lock: ensureBooted holds mu for the whole boot, and the device
// sync that asks cannot wait that long, so the fields it reads are atomic.
func (e *Emulator) BootingAs() string {
	if e.attached.Load() {
		return ""
	}
	return e.bootingAs.Load().(string)
}

// Attach records that this AVD is running as d. A serial or transport that
// changed gets a fresh inner target, since a Device keeps the DeviceInfo
// it was built with. It returns the inner target now in place.
func (e *Emulator) Attach(d DeviceInfo) *Device {
	e.attMu.Lock()
	defer e.attMu.Unlock()
	if e.inner != nil && e.inner.Info() == d {
		return e.inner
	}
	e.inner = NewDevice(e.adb, d, e.jar, e.version)
	e.attached.Store(true)
	e.resetPause()
	return e.inner
}

// Detach records that this AVD is no longer running, so the next Open boots
// it again.
func (e *Emulator) Detach() {
	e.attMu.Lock()
	e.inner = nil
	e.attached.Store(false)
	e.attMu.Unlock()
	e.shot.close()
}

func (e *Emulator) current() *Device {
	e.attMu.Lock()
	defer e.attMu.Unlock()
	return e.inner
}

// Attached returns the running device behind this AVD, for the endpoints that
// read or drive it. An AVD that is not running can do all of it once booted,
// so the error says to boot it rather than implying it never could.
func (e *Emulator) Attached() (target.Target, error) {
	if in := e.current(); in != nil {
		return in, nil
	}
	return nil, fmt.Errorf("%s is not running; open it in the viewer to boot it", e.cfg.AVD)
}

// Open boots the AVD if it is not already running, waits for the boot to
// complete, then streams it.
func (e *Emulator) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	// The device ensureBooted attached, not e.current(): a device sync can
	// land between the boot finishing and this line, from a listing taken
	// before the emulator appeared in it, and detach what just booted.
	in, err := e.ensureBooted(ctx)
	if err != nil {
		return nil, err
	}
	return in.Open(ctx, opts)
}

// Boot starts the AVD if it is not running and waits for it, without opening
// a stream. It is what -avd does at startup.
func (e *Emulator) Boot(ctx context.Context) error {
	_, err := e.ensureBooted(ctx)
	// Nothing else reaches it until someone does, so the idle clock starts
	// from the boot rather than from the attach.
	e.MarkUsed()
	return err
}

func (e *Emulator) ensureBooted(ctx context.Context) (*Device, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	// An emulator that has sat unready past the limit is not waited on,
	// whether it is attached from a cached listing, still ours, or neither.
	if err := e.unreadyErr(ctx); err != nil {
		return nil, err
	}

	if in := e.current(); in != nil && in.Info().Ready() {
		// A paused emulator answers no getprop, so WaitForBoot and the scrcpy
		// push after it would hang until something resumed it.
		if err := e.wake(ctx, in.Info().Serial); err != nil {
			return nil, err
		}
		return in, e.adb.WaitForBoot(ctx, in.Info().Serial, e.bootBudget(ctx))
	}

	// Running, but not mapped yet: the manager maps on its own schedule, and
	// Open can arrive between an emulator appearing and that happening.
	if d, ok := e.findRunning(ctx); ok {
		if err := e.wake(ctx, d.Serial); err != nil {
			return nil, err
		}
		if err := e.adb.WaitForBoot(ctx, d.Serial, e.bootBudget(ctx)); err != nil {
			return nil, err
		}
		return e.Attach(d), nil
	}

	// Everything past here waits on a boot or starts one. A caller that asked
	// for a running target only is refused under e.mu, so a stop between its
	// own check and this lock cannot become a boot.
	if target.RunningOnly(ctx) {
		return nil, fmt.Errorf("%s: %w", e.cfg.AVD, target.ErrNotRunning)
	}

	// Still booting from an earlier Open that ran out of budget. Starting a
	// second emulator for the same AVD would be refused, so wait on this one.
	if e.proc != nil && !closed(e.exited) {
		return e.awaitBootWithAuth(ctx, authTiming{})
	}

	// Running, and adb does not have it. A second emulator for the same AVD
	// would be refused, and the error that surfaces then is about -gpu.
	if pid := runningAVDPid(ctx, e.cfg.AVD); pid != 0 {
		if _, err := e.adb.Devices(ctx); err != nil {
			return nil, fmt.Errorf("%s is already running (pid %d) but adb cannot reach it: %w", e.cfg.AVD, pid, err)
		}
		return nil, fmt.Errorf("%s is already running (pid %d) but adb does not list it as ready; wait for it to finish booting", e.cfg.AVD, pid)
	}

	port := e.cfg.Port
	if port == 0 {
		p, err := ReservePort(ctx, e.adb)
		if err != nil {
			return nil, err
		}
		defer ReleasePort(p)
		port = p
	}

	// Some AVD creators write `target=android-0` for a minor-API image
	// ("android-37.0"); the emulator then turns off hvf and the boot never
	// finishes. Repair the line from the image path before launching.
	if fixed, err := RepairAVDTarget(e.cfg.Dir); err != nil {
		log.Printf("emulator %s: repair target: %v", e.cfg.AVD, err)
	} else if fixed != "" {
		log.Printf("emulator %s: set target=%s (was API 0)", e.cfg.AVD, fixed)
	}

	keepState := e.cfg.KeepState != nil && e.cfg.KeepState()
	slim := e.cfg.Slim != nil && e.cfg.Slim()
	snapshot, wipe := bootFrom(e.cfg.Dir, keepState)
	window := e.cfg.Window != nil && e.cfg.Window()
	args := emulatorArgs(e.cfg.AVD, port, e.cfg.GPU, snapshot, window, slim)
	if os.Getenv("LOUPE_EMULATOR_AUDIO") == "1" {
		args = audioBootArgs(args, port)
	} else {
		// Bind the local SDK gRPC controller with a per-boot bearer token so
		// screenshots read the host GPU framebuffer directly (~10ms vs ~300ms
		// over adb screencap -p) while keeping -no-audio intact.
		args = append(args, "-grpc", strconv.Itoa(port+3000), "-grpc-use-token")
	}
	if wipe {
		args = append(args, "-wipe-data")
	}
	camArgs := emulatorCameraArgs(e.cfg.AVD, e.cfg.EmulatorPath)
	if len(camArgs) > 0 {
		args = append(args, camArgs...)
	} else if slim {
		args = append(args, "-camera-back", "none", "-camera-front", "none")
	}
	cmd := exec.Command(e.cfg.EmulatorPath, args...)
	// The emulator's output is the only place it says whether the snapshot
	// loaded. A file, not a pipe: the emulator outlives this process, and a
	// pipe with no reader would kill it on its next write.
	logPath := emulatorLog(e.cfg.AVD)
	if logPath != "" {
		// Keep the previous boot's log: a retry would otherwise erase the
		// only record of why the last boot failed.
		_ = os.Rename(logPath, logPath+".1")
		if f, err := os.Create(logPath); err == nil {
			cmd.Stdout, cmd.Stderr = f, f
			defer f.Close()
		} else {
			logPath = ""
		}
	}
	// Its own session, so the supervisor restarting this process on every
	// build does not take the emulator down with it. The next process finds
	// it running and attaches by name.
	cmd.SysProcAttr = target.SessionAttr()
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start emulator %s with %s: %w", e.cfg.AVD, e.cfg.EmulatorPath, err)
	}
	exited := make(chan struct{})
	e.bootingAs.Store("emulator-" + strconv.Itoa(port))
	e.boot.started.Store(started.UnixNano())
	e.boot.pid.Store(int64(cmd.Process.Pid))
	e.boot.logPath.Store(logPath)
	e.boot.alive.Store(true)
	go func() {
		_ = cmd.Wait()
		e.boot.alive.Store(false)
		e.bootingAs.Store("")
		close(exited)
	}()
	e.proc, e.exited, e.port = cmd, exited, port
	in, err := e.awaitBootWithAuth(ctx, authTiming{})
	if err != nil {
		return nil, err
	}
	if wipe {
		// Only once the wiped device is up: a boot that failed has not wiped
		// it for certain, and the next one tries again.
		_ = os.Remove(filepath.Join(e.cfg.Dir, wipeMarker))
	}
	e.keepWarm(ctx, in.Info().Serial, snapshot, logPath, started, slim)
	return in, nil
}

// keepWarm applies or reverts guest package slimming after a boot and traces
// how the boot went. It no longer saves loupe-warm automatically: SaveWarm
// (Save & Shut Down) and SaveState (emulatorKeepState) handle snapshots when
// explicitly requested.
func (e *Emulator) keepWarm(ctx context.Context, serial, snapshot, logPath string, started time.Time, slim bool) {
	rec := map[string]any{
		"kind":   "emulator",
		"action": "boot",
		"avd":    e.cfg.AVD,
		"serial": serial,
		"tookMs": time.Since(started).Milliseconds(),
		"slim":   slim,
	}
	loaded := false
	if snapshot != "" {
		loaded = true
		if logPath != "" {
			if b, err := os.ReadFile(logPath); err == nil {
				loaded = loadedSnapshot(b, snapshot)
			}
		}
	}
	if loaded {
		rec["snapshot"] = "loaded"
	} else {
		rec["snapshot"] = "cold"
	}
	if e.cfg.Dir != "" {
		slimCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		changed, err := applySlimPackages(slimCtx, e.adb, serial, e.cfg.Dir, slim)
		cancel()
		if changed > 0 {
			rec["slimPackagesChanged"] = changed
		}
		if err != nil {
			rec["slimError"] = err.Error()
		}
	}
	if e.cfg.Trace != nil {
		e.cfg.Trace(rec)
	}
}

// awaitBoot waits for the emulator this target started, then checks that the
// serial on its port is this AVD before attaching. Something else can take
// the port between choosing it and the emulator binding it, and streaming that
// under this AVD's name is the bug choosing ports at boot exists to prevent.
func (e *Emulator) awaitBoot(ctx context.Context) (*Device, error) {
	serial := "emulator-" + strconv.Itoa(e.port)
	budget := e.bootBudget(ctx)

	// The SDK launcher execs qemu in place. A launcher that spawns it
	// instead can exit while qemu is still booting on our port.
	exited := e.exited
	gone := func() bool {
		probe, cancel := context.WithTimeout(ctx, statusProbe)
		defer cancel()
		p := readAVDProc(probe, e.cfg.AVD)
		return p.read && (p.qemu.PID == 0 || p.qemu.Port != 0 && p.qemu.Port != e.port)
	}
	failure := func() error {
		return e.bootFailure(fmt.Errorf("emulator %s exited while booting (check that -gpu %s is supported on this host)", e.cfg.AVD, e.cfg.GPU), serial)
	}
	if closed(exited) {
		if gone() {
			return nil, failure()
		}
		exited = nil
	}

	// Cancel both a stuck adb command and the sleep between polls. Keep
	// watching through the name check so a final getprop cannot win an exit.
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var name string
	var bootErr, nameErr error
	go func() {
		defer close(done)
		bootErr = e.adb.waitForBoot(wait, serial, budget, wait.Done())
		if bootErr == nil {
			name, nameErr = nameEmulator(wait, e.adb, serial)
		}
	}()
	select {
	case <-exited:
	case <-done:
	}
	if exited != nil && closed(exited) && gone() {
		cancel()
		<-done
		return nil, failure()
	}
	<-done
	if bootErr != nil {
		return nil, e.bootFailure(bootErr, serial)
	}
	if nameErr != nil {
		return nil, nameErr
	}
	if name != e.cfg.AVD {
		return nil, fmt.Errorf("%s is running %s, not %s", serial, name, e.cfg.AVD)
	}
	return e.Attach(DeviceInfo{Serial: serial, State: "device", Model: e.cfg.AVD, Emulator: true, AVD: name}), nil
}

// findRunning looks for a ready emulator already running this AVD.
func (e *Emulator) findRunning(ctx context.Context) (DeviceInfo, bool) {
	devices, err := e.adb.Devices(ctx)
	if err != nil {
		return DeviceInfo{}, false
	}
	for _, d := range devices {
		if !d.Emulator || !d.Ready() {
			continue
		}
		// nameEmulator falls back to the console, which answers for an
		// emulator a previous server process left paused.
		if name, err := nameEmulator(ctx, e.adb, d.Serial); err == nil && name == e.cfg.AVD {
			return d, true
		}
	}
	return DeviceInfo{}, false
}

// Describe reports the running device's own getprop answer, or what the AVD's
// config says while it is not running. It never boots anything and, while
// the AVD is not running, never runs adb.
func (e *Emulator) Describe(ctx context.Context) (target.Description, error) {
	if in := e.current(); in != nil {
		// The listing never wakes a paused emulator, and getprop would hang
		// on one, so it answers with what the device said before it paused.
		if e.pausedNow(ctx, in.Info().Serial) {
			if d, ok := e.desc.get(); ok {
				return d, nil
			}
			if e.cfg.Desc != (target.Description{}) {
				return e.cfg.Desc, nil
			}
			return target.Description{}, fmt.Errorf("emulator %s is paused", e.cfg.AVD)
		}
		d, err := in.Describe(ctx)
		// getprop never says foldable, so the config does, or the AVD would
		// turn from a foldable into a phone as it boots.
		if err == nil && e.cfg.Desc.Form == "foldable" {
			d.Form = "foldable"
		}
		if err == nil {
			e.desc.set(d)
		}
		return d, err
	}
	if e.cfg.Desc == (target.Description{}) {
		return target.Description{}, fmt.Errorf("emulator %s is not running and its config says nothing about it", e.cfg.AVD)
	}
	return e.cfg.Desc, nil
}

// Shutdown stops an emulator this target started. One it attached to after
// someone else started it is left alone. Nothing calls this yet: an emulator
// keeps running across server restarts until someone asks for it to stop.
func (e *Emulator) Shutdown() {
	e.shot.close()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.proc != nil && e.proc.Process != nil {
		_ = e.proc.Process.Kill()
	}
}

func closed(ch chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Console ports adb discovers emulators on by itself: 16 instances from 5554.
const (
	firstConsolePort = 5554
	lastConsolePort  = 5584
)

// ports holds the console ports this loupe has taken: by boots still in
// progress, by emulators it runs, and by engines it adopted. Between choosing
// a port and the emulator binding it, nothing on the machine shows it as
// taken, so two AVDs opened at once would otherwise both choose the first free
// one. Each taken pair also holds a lock file, so another loupe on the host
// skips it too; the kernel drops the lock when this process dies.
var ports = struct {
	sync.Mutex
	reserved map[int]bool
	locks    map[int]*os.File
	// first and last bound the ports handed out, and lockDir holds their
	// lock files ("" for the default). Tests move all three.
	first, last int
	lockDir     string
}{reserved: map[int]bool{}, locks: map[int]*os.File{}, first: firstConsolePort, last: lastConsolePort}

// FakePorts makes ReservePort hand out console ports first..last and keep
// its lock files in dir, until the returned func is called. Tests use it to
// stay off adb's range and the lock files of a running loupe; outside a test
// binary it panics.
func FakePorts(first, last int, dir string) (restore func()) {
	if !testing.Testing() {
		panic("android: FakePorts called outside a test")
	}
	ports.Lock()
	defer ports.Unlock()
	oldFirst, oldLast, oldDir := ports.first, ports.last, ports.lockDir
	ports.first, ports.last, ports.lockDir = first, last, dir
	return func() {
		ports.Lock()
		defer ports.Unlock()
		ports.first, ports.last, ports.lockDir = oldFirst, oldLast, oldDir
	}
}

// adbHoldsSerial reports whether adb listing a serial in state keeps its
// pair taken. An offline row is what adb keeps for a while after the emulator
// or adbd behind it is gone, so it holds the pair only through the listening
// check: offline with nothing listening is free.
func adbHoldsSerial(state string) bool {
	return state != "offline"
}

// ReservePort chooses a free console port: even, in adb's discovery range,
// not taken by this loupe or locked by another, not a serial adb lists ready
// or unauthorized, and with both it and the adb port after it refusing a
// connection. A pair whose lock file cannot be taken is skipped: without the
// lock, another loupe could choose it before the emulator binds it. A dial
// that times out or fails another way shows nothing, so its pair is skipped
// too, and once such dials have taken portProbeBudget the pairs left are not
// probed. When none is free the error counts why each pair is taken. A ctx
// that ends first ends the search with its cause, and nothing stays reserved.
func ReservePort(ctx context.Context, adb ADB) (int, error) {
	listed := map[string]bool{}
	devices, listErr := adb.Devices(ctx)
	if ctx.Err() != nil {
		return 0, context.Cause(ctx)
	}
	if listErr == nil {
		for _, d := range devices {
			if adbHoldsSerial(d.State) {
				listed[d.Serial] = true
			}
		}
	}
	ports.Lock()
	defer ports.Unlock()
	var mine, host, byAdb, unlocked, unsure int
	var lockErr error
	var unsureFor time.Duration
	for p := ports.first; p <= ports.last; p += 2 {
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		if ports.reserved[p] {
			mine++
			continue
		}
		if listed["emulator-"+strconv.Itoa(p)] {
			byAdb++
			continue
		}
		lock, held, err := lockPort(ports.lockDir, p)
		if err != nil {
			unlocked++
			lockErr = err
			continue
		}
		if held {
			host++
			continue
		}
		st := portUnsure
		if unsureFor < portProbeBudget {
			start := time.Now()
			if st = probePort(ctx, p); st == portFree {
				st = probePort(ctx, p+1)
			}
			if st == portUnsure {
				unsureFor += time.Since(start)
			}
		}
		if st != portFree || ctx.Err() != nil {
			if lock != nil {
				lock.Close()
			}
			if ctx.Err() != nil {
				return 0, context.Cause(ctx)
			}
			if st == portBusy {
				host++
			} else {
				unsure++
			}
			continue
		}
		ports.reserved[p] = true
		if lock != nil {
			ports.locks[p] = lock
		}
		return p, nil
	}
	msg := fmt.Sprintf("no free emulator console port between %d and %d: %d reserved by this loupe, %d in use on the host, %d listed by adb",
		ports.first, ports.last, mine, host, byAdb)
	if listErr != nil {
		msg += "; adb listing failed: " + listErr.Error()
	}
	if lockErr != nil {
		msg += fmt.Sprintf("; %d without a lock file: %v", unlocked, lockErr)
	}
	if unsure > 0 {
		msg += fmt.Sprintf("; %d did not answer the listening check", unsure)
	}
	return 0, errors.New(msg)
}

// ReleasePort frees a port ReservePort or ClaimPort took, and drops its lock.
func ReleasePort(p int) {
	ports.Lock()
	defer ports.Unlock()
	delete(ports.reserved, p)
	if lock := ports.locks[p]; lock != nil {
		lock.Close()
		delete(ports.locks, p)
	}
}

// ClaimPort marks console port p taken, so ReservePort does not hand it out
// while an engine adopted from an earlier run holds it, and takes its lock.
// It fails, and takes nothing, when another loupe holds the lock or the lock
// file cannot be taken.
func ClaimPort(p int) error {
	ports.Lock()
	defer ports.Unlock()
	if ports.locks[p] == nil {
		lock, held, err := lockPort(ports.lockDir, p)
		switch {
		case held:
			return errors.New("another loupe holds its lock")
		case err != nil:
			return fmt.Errorf("lock: %w", err)
		case lock != nil:
			ports.locks[p] = lock
		}
	}
	ports.reserved[p] = true
	return nil
}

// PortReserved reports whether console port p is taken by ReservePort or
// ClaimPort.
func PortReserved(p int) bool {
	ports.Lock()
	defer ports.Unlock()
	return ports.reserved[p]
}

// portProbeBudget bounds the time ReservePort spends on dials that neither
// connect nor are refused; past it the pairs left count as not answering.
var portProbeBudget = time.Second

// dialPort connects to port on the loopback. Tests replace it.
var dialPort = func(ctx context.Context, port int) (net.Conn, error) {
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	return d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
}

type portState int

const (
	portFree   portState = iota // the connection was refused
	portBusy                    // something accepted it
	portUnsure                  // the dial timed out or failed another way
)

func probePort(ctx context.Context, port int) portState {
	c, err := dialPort(ctx, port)
	switch {
	case err == nil:
		c.Close()
		return portBusy
	case connRefused(err):
		return portFree
	default:
		return portUnsure
	}
}
