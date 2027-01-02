package apksim

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// Boot bounds: the listening line within apksimBootBound when the pack is on
// disk, and within apksimFirstBootBound when the CLI downloads it first, the
// bound AVD creation has.
var (
	apksimBootBound      = 45 * time.Second
	apksimFirstBootBound = 30 * time.Minute
	// apksimStopGrace is how long Stop waits after SIGTERM before SIGKILL.
	apksimStopGrace = 5 * time.Second
	// apksimCleanStopFresh is how long after a clean stop the next boot
	// skips the process table. Past it, another loupe may have booted this
	// simulator meanwhile, so the boot looks.
	apksimCleanStopFresh = time.Minute
	// apksimAdoptPoll is how often an adopted engine, which is not loupe's
	// child, is checked for exit.
	apksimAdoptPoll = 500 * time.Millisecond
	// apksimAdoptVerify is how often a watch of an adopted engine also reads
	// the process table, to tell its pids from processes that took them over.
	apksimAdoptVerify = 5 * time.Second
	// apksimEnginePoll is how often a run looks for its engine's control
	// socket. adbd runs from the listening line, but the engine behind it,
	// with its socket and ring, starts only when the first app launches.
	apksimEnginePoll = 250 * time.Millisecond
)

// Seams for tests, which must not read the real process table or take a port
// in the real emulator range.
var (
	apksimReservePort = android.ReservePort
	apksimProcesses   = listProcesses
)

// process is one row of the process table: its pid and its argv.
type process struct {
	pid  int
	args []string
}

func listProcesses(ctx context.Context) ([]process, error) {
	rows, err := android.ListProcessTable(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]process, len(rows))
	for i, r := range rows {
		out[i] = process{pid: r.PID, args: r.Args}
	}
	return out, nil
}

// apksimEngineListens reports whether an engine accepts on its control
// socket. A socket file a dead engine left refuses the connection.
func apksimEngineListens(sock string) bool {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// apksimAdbdAnswers reports whether something accepts on adb port port, as an
// engine's adbd does from its listening line on.
func apksimAdbdAnswers(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// StageDownloadingPack is Status.Stage while a first boot waits on the
// CLI's pack download.
const StageDownloadingPack = "downloadingPack"

var apksimListeningRE = lazyregexp.New(`DROIDSIM-ADBD listening port=(\d+) serial=(\S+)`)

// RuntimeConfig is what the runtime needs from the rest of loupe.
type RuntimeConfig struct {
	Store Store
	Video *Video
	// CLI is the android CLI's path, "" when it is not found.
	CLI func() string
	// PackDir is the installed engine pack (PackDir), "" while it is not
	// on disk.
	PackDir func() string
	// ADB lists serials so a new port is not one adb already knows.
	ADB android.ADB
	// OnExit is called after a simulator that reached its listening line has
	// stopped and been cleaned up, from the runtime's own goroutine with no
	// lock held. err is nil for Stop and Delete, and says why otherwise.
	OnExit func(name string, err error)
}

// Runtime runs loupe's apksim simulators: one Process per name.
type Runtime struct {
	cfg   RuntimeConfig
	mu    sync.Mutex
	procs map[string]*Process
	// off refuses new boots while the setting is off, so a boot that
	// resolved its target before the rows were unlisted cannot start after
	// StopAll.
	off atomic.Bool

	// synced is closed by the first device sync to reach any simulator, and
	// noSync is set by a boot that waited for one in vain: see sawSync.
	synced   chan struct{}
	syncOnce sync.Once
	noSync   atomic.Bool

	// onAdopt runs after a Boot adopts an engine. Under mu.
	onAdopt func()
}

// OnAdopt sets f to run after a Boot adopts an engine a previous loupe
// started, before the Boot returns and with no lock of the simulator held.
// adb dropped the engine's serial while nothing owned it and sends no new
// listing for it, so f passes adb's last listing through the device sync
// again. Nil means nothing runs.
func (r *Runtime) OnAdopt(f func()) {
	r.mu.Lock()
	r.onAdopt = f
	r.mu.Unlock()
}

// ErrOff is returned by Boot while the apksim setting is off.
var ErrOff = errors.New("apksim simulators are turned off in loupe's settings")

// SetEnabled turns new boots on or off. A runtime starts enabled. Turning it
// off stops nothing by itself; call StopAll after.
func (r *Runtime) SetEnabled(on bool) { r.off.Store(!on) }

// NewRuntime returns a runtime with nothing running. Call AdoptAll to
// pick up engines a previous loupe started.
func NewRuntime(cfg RuntimeConfig) *Runtime {
	if cfg.Video == nil {
		cfg.Video = NewVideo()
	}
	if cfg.CLI == nil {
		cfg.CLI = func() string { return "" }
	}
	if cfg.PackDir == nil {
		cfg.PackDir = func() string { return "" }
	}
	return &Runtime{cfg: cfg, procs: map[string]*Process{}, synced: make(chan struct{})}
}

// Store is the runtime's simulator files.
func (r *Runtime) Store() Store { return r.cfg.Store }

// Video is the video state the runtime's simulators share.
func (r *Runtime) Video() *Video { return r.cfg.Video }

// Process returns simulator name's runtime, making it on first use. It does
// not check that the simulator's file exists; Boot does.
func (r *Runtime) Process(name string) *Process {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.procs[name]
	if p == nil {
		p = &Process{rt: r, name: name}
		p.launch.turn = make(chan struct{}, 1)
		r.procs[name] = p
	}
	return p
}

// Running lists the simulators with a process, booting or running.
func (r *Runtime) Running() []*Process {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*Process
	for _, p := range r.procs {
		if p.current() != nil {
			out = append(out, p)
		}
	}
	return out
}

// AdoptAll looks for an engine of every simulator file in the process table
// and adopts each one that answers ping. It returns the names adopted.
func (r *Runtime) AdoptAll(ctx context.Context) ([]string, error) {
	sims, err := r.cfg.Store.List()
	if err != nil {
		return nil, err
	}
	var adopted []string
	var errs []error
	for _, sim := range sims {
		ok, err := r.Process(sim.Name).Adopt(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		if ok {
			adopted = append(adopted, sim.Name)
		}
	}
	return adopted, errors.Join(errs...)
}

// StopAll stops every simulator loupe runs, as turning the setting off does.
// Files and sandboxes stay.
func (r *Runtime) StopAll(ctx context.Context) error {
	// Every process, not only Running: a Boot still setting up has no run
	// yet and would otherwise start after StopAll returns.
	r.mu.Lock()
	procs := make([]*Process, 0, len(r.procs))
	for _, p := range r.procs {
		procs = append(procs, p)
	}
	r.mu.Unlock()
	var errs []error
	for _, p := range procs {
		if err := p.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Delete stops simulator name if it runs, then removes its ring, file,
// instance directory and sandbox.
func (r *Runtime) Delete(ctx context.Context, name string) error {
	p := r.Process(name)
	if err := p.Delete(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	if r.procs[name] == p {
		delete(r.procs, name)
	}
	r.mu.Unlock()
	return nil
}

// Process is one simulator's engine process. It is the SerialOwner for
// the serial it runs: the serial is published from the moment its port is
// reserved, before adb can list it, and cleared when the run ends.
type Process struct {
	rt   *Runtime
	name string

	launch  apksimLaunchState // shared by every Target for this process
	opMu    sync.Mutex        // Boot, Stop, Adopt and Delete, one at a time
	videoMu sync.Mutex        // OpenVideo, one at a time: the ring admits one encoder

	mu         sync.Mutex
	bootCancel context.CancelCauseFunc // set while Boot runs
	bootFlight *apksimBootFlight       // the detached first boot, while it runs
	run        *apksimRun
	serial     string
	adb        android.DeviceInfo
	listed     bool
	stage      string
	lastErr    string
	// cleanStop is when a Stop of a run this loupe launched saw its adbd
	// and engine gone and its adb port closed, or zero. The next boot within
	// apksimCleanStopFresh takes it and skips the process table, unless a
	// control socket has appeared since: there is nothing left to adopt.
	cleanStop time.Time
	// withheld holds the console ports of runs whose adbd could not be shown
	// gone. Each stays reserved until a later read of the process table finds
	// no adbd of this simulator on it, or an adoption takes it over.
	withheld map[int]bool
}

var _ android.SerialOwner = (*Process)(nil)

// apksimRun is one boot or adoption, from port reservation to cleanup.
type apksimRun struct {
	seq     uint64 // the run's boot sequence number, see BootSeq
	port    int    // console port; adbd listens on port+1
	adopted bool
	cmd     *exec.Cmd // nil when adopted
	pids    []int
	dir     string // resolved instance directory, the ring's -ring
	profile Profile
	tail    *apksimTail

	done     chan struct{} // closed when the process is gone
	tornDown chan struct{} // closed when cleanup has finished
	once     sync.Once
	cancel   context.CancelFunc // ends the load check

	grace time.Duration // apksimStopGrace when the run began

	// stopMu guards stopping, stopCause, reapBy, engines and listed:
	// exitCause must see the first two or neither.
	stopMu    sync.Mutex
	stopping  bool
	stopCause error
	reapBy    time.Time    // when a stop's grace ends, for adbd and the engine alike
	engines   []int        // the engine pids the stop sent SIGTERM
	listed    map[int]bool // the engine pids ownEngines last found running

	// reapErr is why the detached engine could not be stopped. teardown writes
	// it before it closes tornDown.
	reapErr error

	// Under Process.mu.
	listening bool
	packDir   string
	ctl       *Control
	stream    *VideoStream
	tearing   bool      // teardown has taken stream; OpenVideo publishes none after
	videoErr  error     // set when this boot has no capture library
	engineAt  time.Time // when the engine first accepted on its socket
	adbReady  bool      // adb lists the serial as a device; final once readyWait is set
	readyWait *apksimReadyWait
}

// Name is the simulator's name.
func (p *Process) Name() string { return p.name }

func (p *Process) current() *apksimRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.run
}

// OwnedSerial is the serial this simulator runs, or "".
func (p *Process) OwnedSerial() string {
	p.rt.sawSync()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.serial
}

// SyncSerial records adb's view of the serial, and releases a boot that waits
// for adb to list it as a device. It is called with the manager's lock held
// and only takes p.mu.
func (p *Process) SyncSerial(d android.DeviceInfo, listed bool) {
	p.rt.sawSync()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.serial == "" || d.Serial != p.serial {
		return
	}
	p.adb, p.listed = d, listed
	run := p.run
	if run == nil {
		return
	}
	ready := listed && d.Ready()
	if w := run.readyWait; w == nil {
		// No boot waits yet, so the latest listing stands: one adb has
		// since taken back says nothing about the adbd that just started.
		run.adbReady = ready
	} else if ready && !run.adbReady {
		run.adbReady = true
		close(w.ready)
	}
}

// Status is a simulator's state for its row.
type Status struct {
	// State is "stopped", "booting" (before the listening line) or "running".
	State string
	// Stage is StageDownloadingPack during a first boot's download.
	Stage  string
	Serial string
	// Port is the console port; adbd listens on Port+1.
	Port    int
	Adopted bool
	// Ready is whether a running simulator takes adb calls: it was adopted,
	// adb lists its serial as a device, or its boot's wait for adb settled
	// without an error. A boot whose caller stopped waiting is running but
	// not ready until then.
	Ready bool
	// ADB is adb's entry for Serial and Listed whether adb lists it, from the
	// last device sync.
	ADB       android.DeviceInfo
	Listed    bool
	LastError string
}

// Status reads the simulator's state.
func (p *Process) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := Status{State: "stopped", Stage: p.stage, Serial: p.serial, ADB: p.adb, Listed: p.listed, LastError: p.lastErr}
	if r := p.run; r != nil {
		st.State, st.Port, st.Adopted = "booting", r.port, r.adopted
		if r.listening {
			st.State = "running"
		}
		st.Ready = r.adopted || r.adbReady || r.readyWait.settledOK()
	}
	return st
}

func (p *Process) setLastError(s string) {
	p.mu.Lock()
	p.lastErr = s
	p.mu.Unlock()
}

// Control is the running simulator's control connection, or
// ErrNotRunning.
func (p *Process) Control() (*Control, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run == nil || !p.run.listening || p.run.ctl == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, p.name)
	}
	return p.run.ctl, nil
}

// apksimEnv is the engine's environment: loupe's own less DROIDSIM_HEADLESS,
// DROIDSIM_ROOT and any value loupe sets, plus the approved launch variables.
// capLib "" leaves DROIDSIM_SDL2_LIB out, so the engine loads its own SDL2.
func apksimEnv(base []string, capLib, config string) []string {
	drop := map[string]bool{
		"DROIDSIM_HEADLESS": true, "DROIDSIM_ROOT": true,
		"ANDROID_CLI_APKSIM": true, "SDL_VIDEODRIVER": true, "SDL_RENDER_VSYNC": true,
		"DROIDSIM_SDL2_LIB": true, "DROIDSIM_CONFIG": true,
	}
	var out []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	out = append(out, "ANDROID_CLI_APKSIM=1", "SDL_VIDEODRIVER=dummy", "SDL_RENDER_VSYNC=0")
	if capLib != "" {
		out = append(out, "DROIDSIM_SDL2_LIB="+capLib)
	}
	return append(out, "DROIDSIM_CONFIG="+config)
}

// Boot starts the simulator and returns once adbd prints its listening line
// with the serial loupe reserved. An engine for this instance that loupe lost
// track of is adopted instead of started twice, and the runtime's OnAdopt
// runs before Boot returns. Boot returns nil at once when
// the simulator already runs. A boot that fails on its own, not because ctx
// ended or Stop cancelled it, leaves its error as Status's LastError.
func (p *Process) Boot(ctx context.Context) error {
	var adopted bool
	err := p.boot(ctx, &adopted)
	if adopted && err == nil {
		p.rt.mu.Lock()
		f := p.rt.onAdopt
		p.rt.mu.Unlock()
		if f != nil {
			f()
		}
	}
	return err
}

// boot is Boot under opMu. It sets *adopted when it adopted an engine rather
// than starting one.
func (p *Process) boot(ctx context.Context, adopted *bool) (err error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if p.current() != nil {
		return nil
	}
	if p.rt.off.Load() {
		return ErrOff
	}
	// Stop and Delete cancel this context rather than wait behind opMu for
	// the boot bound, which is 30 minutes while the pack downloads.
	ctx, cancelBoot := context.WithCancelCause(ctx)
	p.mu.Lock()
	p.bootCancel = cancelBoot
	p.lastErr = ""
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.bootCancel = nil
		p.mu.Unlock()
		cancelBoot(nil)
	}()
	// Runs before the cancel above. A process that started and exited has
	// already recorded its own cause.
	defer func() {
		if err == nil || context.Cause(ctx) != nil {
			return
		}
		p.mu.Lock()
		if p.lastErr == "" {
			p.lastErr = err.Error()
		}
		p.mu.Unlock()
	}()
	cfg := p.rt.cfg
	sim, err := cfg.Store.Get(p.name)
	if err != nil {
		return err
	}
	profile, _ := ProfileByID(sim.Profile)
	cli := cfg.CLI()
	if cli == "" {
		return errors.New("apksim: the android CLI was not found")
	}
	p.mu.Lock()
	stoppedAt := p.cleanStop
	p.cleanStop = time.Time{}
	fast := !stoppedAt.IsZero() && time.Since(stoppedAt) < apksimCleanStopFresh && len(p.withheld) == 0
	p.mu.Unlock()
	// A socket the clean stop removed and that is back means something runs
	// this simulator again, so the boot looks for it in the table.
	if fast {
		_, err := os.Lstat(cfg.Store.ControlSocket(p.name))
		fast = errors.Is(err, os.ErrNotExist)
	}
	if !fast {
		if ok, err := p.adoptLocked(ctx); ok || err != nil {
			*adopted = ok
			return err
		}
	}
	dir, err := cfg.Store.PrepareInstanceDir(p.name)
	if err != nil {
		return fmt.Errorf("apksim %s: instance directory: %w", p.name, err)
	}
	config, err := filepath.Abs(cfg.Store.ConfigPath(p.name))
	if err != nil {
		return err
	}

	// Video setup. None of it stops a boot: without video the row still
	// takes screenshots and input.
	video := cfg.Video
	video.ensureChecked(ctx)
	_, capLib, _ := video.paths()
	if err := video.RemoveRing(ctx, dir); err != nil {
		log.Printf("apksim %s: %v", p.name, err)
	}
	var capCopy string
	var videoErr error
	if capLib != "" {
		if capCopy, err = copyCaptureLib(capLib, dir); err != nil {
			videoErr = fmt.Errorf("%w: copy %s: %v", ErrNoVideo, apksimCaptureName, err)
			log.Printf("apksim %s: %v", p.name, videoErr)
		}
	}

	bound, stage := apksimBootBound, ""
	if cfg.PackDir() == "" {
		bound, stage = apksimFirstBootBound, StageDownloadingPack
	}
	port, err := apksimReservePort(ctx, cfg.ADB)
	if err != nil {
		return err
	}
	serial := "emulator-" + strconv.Itoa(port)
	runCtx, cancel := context.WithCancel(context.Background())
	run := &apksimRun{
		port: port, dir: dir, profile: profile, tail: &apksimTail{max: 4096},
		done: make(chan struct{}), tornDown: make(chan struct{}), cancel: cancel,
		grace:    apksimStopGrace,
		videoErr: videoErr,
		seq:      nextBootSeq(),
	}
	// Published before the process starts, so the first device sync that
	// lists the serial already finds its owner.
	p.mu.Lock()
	p.run, p.serial, p.stage, p.adb, p.listed, p.lastErr = run, serial, stage, android.DeviceInfo{}, false, ""
	p.mu.Unlock()

	cmd := exec.Command(cli, "apksim", "--", "adbd", "--instance", InstanceName(p.name), "--port", strconv.Itoa(port+1))
	cmd.Env = apksimEnv(os.Environ(), capCopy, config)
	cmd.SysProcAttr = target.ProcGroupAttr()
	// One pipe for both streams, read here, so Wait does not wait on readers
	// a child holding the pipe would keep open.
	pr, pw, err := os.Pipe()
	if err != nil {
		p.teardown(run, err)
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		err = fmt.Errorf("apksim %s: start %s: %w", p.name, cli, err)
		p.teardown(run, err)
		return err
	}
	pw.Close()
	run.cmd, run.pids = cmd, []int{cmd.Process.Pid}

	listen := make(chan []string, 1)
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		defer pr.Close()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			_, _ = run.tail.Write([]byte(line + "\n"))
			if m := apksimListeningRE.FindStringSubmatch(line); m != nil {
				select {
				case listen <- m:
				default:
				}
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		// The last lines say why it exited; a child still holding the pipe
		// does not hold up cleanup past a second.
		select {
		case <-scanned:
		case <-time.After(time.Second):
		}
		close(run.done)
		p.teardown(run, p.exitCause(run, err))
	}()

	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case m := <-listen:
		if m[1] != strconv.Itoa(port+1) || m[2] != serial {
			err := fmt.Errorf("apksim %s: adbd listens on port %s as %s, want port %d as %s", p.name, m[1], m[2], port+1, serial)
			return withStopErr(err, p.stopRun(run, err))
		}
	case <-run.done:
		<-run.tornDown
		return fmt.Errorf("apksim %s: exited before listening: %s", p.name, p.Status().LastError)
	case <-ctx.Done():
		err := context.Cause(ctx)
		return withStopErr(err, p.stopRun(run, err))
	case <-timer.C:
		err := fmt.Errorf("apksim %s: no listening line in %s%s", p.name, bound, tailSuffix(run.tail))
		return withStopErr(err, p.stopRun(run, err))
	}

	ctl := NewControl(cfg.Store.ControlSocket(p.name), func(err error) { p.fatal(run, err) })
	p.mu.Lock()
	if p.run != run { // it exited between the line and here
		p.mu.Unlock()
		_ = ctl.Close()
		return fmt.Errorf("%w: %s exited", ErrNotRunning, p.name)
	}
	run.listening, run.ctl, run.packDir = true, ctl, cfg.PackDir()
	p.stage = ""
	p.mu.Unlock()
	go p.watchEngine(runCtx, run)
	return nil
}

// watchEngine waits for the engine behind adbd, which starts with the first
// app, records when it came up, and then runs the load and real-frame checks.
// Until then there is no ring to check, which is not a failure.
func (p *Process) watchEngine(ctx context.Context, run *apksimRun) {
	sock := p.rt.cfg.Store.ControlSocket(p.name)
	for !apksimEngineListens(sock) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(apksimEnginePoll):
		}
	}
	p.mu.Lock()
	if run.engineAt.IsZero() {
		run.engineAt = time.Now()
	}
	engineAt, dir, packDir, profile, videoErr := run.engineAt, run.dir, run.packDir, run.profile, run.videoErr
	p.mu.Unlock()
	if videoErr != nil {
		return
	}
	if !p.rt.cfg.Video.loadCheck(ctx, dir, packDir, profile, engineAt, func() bool { return apksimEngineListens(sock) }) {
		return
	}
	// The boot's first frame came at the profile's size. A new pack also takes
	// the full real-frame check now, unless a stream open holds videoMu: that
	// open runs the check before it starts its helper.
	if !p.videoMu.TryLock() {
		return
	}
	defer p.videoMu.Unlock()
	p.checkRealFrame(ctx, run)
}

// checkRealFrame runs the full real-frame check for run's pack while no
// stream holds the ring, which -snapshot needs to itself. An idle stream does
// not hold it until it attaches, which waits for videoMu. The screenshot
// comes from the engine over run's control connection. Called with videoMu
// held.
func (p *Process) checkRealFrame(ctx context.Context, run *apksimRun) {
	p.mu.Lock()
	if p.run != run || (run.stream != nil && run.stream.holdsRing()) || run.ctl == nil {
		p.mu.Unlock()
		return
	}
	dir, packDir, ctl := run.dir, run.packDir, run.ctl
	p.mu.Unlock()
	p.rt.cfg.Video.realFrameCheck(ctx, dir, packDir, func(ctx context.Context) ([]byte, error) {
		return ctl.Do(ctx, "screenshot")
	})
}

// engineUp is when run's engine first accepted on its socket, zero before.
func (p *Process) engineUp(run *apksimRun) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return run.engineAt
}

func tailSuffix(t *apksimTail) string {
	b := strings.TrimSpace(string(t.bytes()))
	if b == "" {
		return ""
	}
	if i := strings.LastIndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return ": " + b
}

// exitCause is the error a run ends with: Stop's cause while stopping, and
// otherwise the exit and the engine's last line.
func (p *Process) exitCause(run *apksimRun, waitErr error) error {
	run.stopMu.Lock()
	stopping, cause := run.stopping, run.stopCause
	run.stopMu.Unlock()
	if stopping {
		return cause
	}
	if waitErr == nil {
		return fmt.Errorf("apksim %s exited%s", p.name, tailSuffix(run.tail))
	}
	return fmt.Errorf("apksim %s exited: %v%s", p.name, waitErr, tailSuffix(run.tail))
}

// teardown cleans up after a run, once: ends the stream and the control
// connection, stops the detached engine, removes the ring, releases the port,
// clears the serial, and tells OnExit. It runs after the process is gone, or
// before it started.
func (p *Process) teardown(run *apksimRun, cause error) {
	run.once.Do(func() {
		run.cancel()
		// tearing, set with the snapshot, makes an OpenVideo still opening
		// close its stream instead of publishing one this teardown misses.
		p.mu.Lock()
		run.tearing = true
		stream, ctl, listening := run.stream, run.ctl, run.listening
		p.mu.Unlock()
		if stream != nil {
			streamErr := cause
			if streamErr == nil {
				streamErr = fmt.Errorf("%w: %s stopped", ErrNotRunning, p.name)
			}
			stream.closeWith(streamErr)
		}
		if ctl != nil {
			_ = ctl.Close()
		}
		// The run is still published here, so no boot of this simulator has
		// started an engine or an adbd that the reap could take for this run's.
		run.stopMu.Lock()
		termBy, stopped := run.reapBy, run.stopping && run.stopCause == nil
		run.stopMu.Unlock()
		if len(run.pids) > 0 {
			if termBy.IsZero() { // adbd exited by itself
				termBy = time.Now().Add(run.grace)
			}
			var pairs map[int]bool
			if run.cmd != nil {
				pairs = map[int]bool{run.port: true}
			}
			if err := p.reapEngine(termBy, run, pairs); err != nil {
				run.reapErr = fmt.Errorf("%w; console port %d stays reserved until the process table shows its adbd gone", err, run.port)
				log.Printf("%v", run.reapErr)
			}
		}
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := p.rt.cfg.Video.RemoveRing(rctx, run.dir); err != nil {
			log.Printf("apksim %s: %v", p.name, err)
		}
		cancel()
		// A run that never started, or whose processes the table shows gone,
		// gives its pair back even when something else answers on the adb
		// port: the next reservation checks for that. One whose adbd may still
		// run keeps it until a later read of the table shows that adbd gone.
		clean := run.cmd != nil && listening && stopped && run.reapErr == nil && !apksimAdbdAnswers(run.port+1)
		sock := p.rt.cfg.Store.ControlSocket(p.name)
		if clean && !apksimEngineListens(sock) {
			p.removeStaleSocket()
		}
		p.mu.Lock()
		if run.reapErr != nil {
			if p.withheld == nil {
				p.withheld = map[int]bool{}
			}
			p.withheld[run.port] = true
		} else {
			android.ReleasePort(run.port)
		}
		if p.run == run {
			p.cleanStop = time.Time{}
			if clean {
				p.cleanStop = time.Now()
			}
			p.run, p.serial, p.stage, p.adb, p.listed = nil, "", "", android.DeviceInfo{}, false
			if cause != nil {
				p.lastErr = cause.Error()
			}
		}
		p.mu.Unlock()
		close(run.tornDown)
		if listening && p.rt.cfg.OnExit != nil {
			p.rt.cfg.OnExit(p.name, cause)
		}
	})
}

// fatal is the control connection's failure: it records the error, ends the
// stream with it and stops the process.
func (p *Process) fatal(run *apksimRun, err error) {
	p.setLastError(err.Error())
	p.mu.Lock()
	stream := run.stream
	p.mu.Unlock()
	if stream != nil {
		stream.closeWith(err)
	}
	p.stopRun(run, err)
}

func (p *Process) signalRun(run *apksimRun, sig syscall.Signal) {
	if run.cmd != nil {
		_ = target.SignalGroup(run.cmd.Process.Pid, sig)
		return
	}
	// An adopted pid may have exited and gone to another process since the
	// last look, so each signal goes only to a pid a fresh read of the table
	// still shows running this simulator's adbd. A table that cannot be read
	// signals nothing.
	pids, err := p.adoptedPids(run)
	if err != nil {
		log.Printf("apksim %s: not signalling adopted engine %v: %v", p.name, run.pids, err)
	}
	for _, pid := range pids {
		_ = target.SignalPID(pid, sig)
	}
}

// videoState is the current run's pack and video error, read under the
// lock the listening line writes them under. Both are zero with no run.
func (p *Process) videoState() (packDir string, videoErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run == nil {
		return "", nil
	}
	return p.run.packDir, p.run.videoErr
}

// adoptedPids reads the process table and returns the pids of the adopted
// run whose rows still parse as this simulator's adbd on the run's port.
func (p *Process) adoptedPids(run *apksimRun) ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ps, err := apksimProcesses(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the process table: %w", err)
	}
	instance, cli := InstanceName(p.name), p.rt.cfg.CLI()
	var live []int
	for _, pr := range ps {
		if !slices.Contains(run.pids, pr.pid) {
			continue
		}
		if inst, port, ok := android.DroidsimAdbd(pr.args, cli); ok && inst == instance && port == run.port+1 {
			live = append(live, pr.pid)
		}
	}
	return live, nil
}

// settleWithheld releases each withheld console port that no adbd of this
// simulator serves in a fresh read of the process table. adbPorts holds the
// adb ports those adbds listen on.
func (p *Process) settleWithheld(adbPorts map[int]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for port := range p.withheld {
		if !adbPorts[port+1] {
			android.ReleasePort(port)
			delete(p.withheld, port)
		}
	}
}

// removeStaleSocket removes the control socket a run that is gone left.
func (p *Process) removeStaleSocket() {
	if err := os.Remove(p.rt.cfg.Store.ControlSocket(p.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("apksim %s: remove stale socket: %v", p.name, err)
	}
}

// stopRun sends adbd and the detached engine SIGTERM, then SIGKILL after the
// run's grace, one grace for both, and returns once the run is cleaned up. It
// returns the error of an engine that could not be stopped.
func (p *Process) stopRun(run *apksimRun, cause error) error {
	run.stopMu.Lock()
	if !run.stopping {
		run.stopping, run.stopCause = true, cause
		run.reapBy = time.Now().Add(run.grace)
	}
	run.stopMu.Unlock()
	select {
	case <-run.done:
	default:
		p.signalRun(run, syscall.SIGTERM)
		p.signalEngine(run, syscall.SIGTERM)
		select {
		case <-run.done:
		case <-time.After(run.grace):
			p.signalRun(run, syscall.SIGKILL)
			<-run.done
		}
	}
	<-run.tornDown
	return run.reapErr
}

// withStopErr adds to a failed boot's err the error of the stop it ran: an
// adbd or engine that may still run.
func withStopErr(err, stopErr error) error {
	if stopErr == nil {
		return err
	}
	return fmt.Errorf("%w; %w", err, stopErr)
}

// cancelBoot ends a Boot in progress with cause.
func (p *Process) cancelBoot(cause error) {
	p.mu.Lock()
	cancel := p.bootCancel
	p.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

// Stop stops the simulator if it runs, or is booting: SIGTERM, then SIGKILL after 5 s. The
// helper, any adbd it forked and the engine it started end, the ring is
// removed, and the port is released, before it returns. With no run it stops
// an engine left running with no adbd. It fails when an engine or adbd is
// still running at the end, or the process table cannot be read; the port
// then stays reserved until a later Stop, Boot or Delete reads the table and
// finds no adbd on it.
func (p *Process) Stop(ctx context.Context) error {
	p.cancelBoot(fmt.Errorf("apksim %s: stopped while booting", p.name))
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if run := p.current(); run != nil {
		return p.stopRun(run, nil)
	}
	return p.reapOrphan()
}

// Delete stops the simulator, adopting first an engine a previous loupe left
// running, then removes its ring, file, instance directory and sandbox. An
// adbd for it that does not answer is left alone and Delete fails, as it does
// when the detached engine cannot be stopped, so a sandbox is never removed
// under a live engine.
func (p *Process) Delete(ctx context.Context) error {
	p.cancelBoot(fmt.Errorf("apksim %s: deleted while booting", p.name))
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if p.current() == nil {
		if _, err := p.adoptLocked(ctx); err != nil {
			return err
		}
	}
	if run := p.current(); run != nil {
		if err := p.stopRun(run, nil); err != nil {
			return err
		}
	}
	store := p.rt.cfg.Store
	if dir, err := filepath.EvalSymlinks(store.InstanceDir(p.name)); err == nil {
		if err := p.rt.cfg.Video.RemoveRing(ctx, dir); err != nil {
			log.Printf("apksim %s: %v", p.name, err)
		}
	}
	return store.RemoveFiles(p.name)
}

// Adopt takes over an engine a previous loupe started for this simulator: a
// process with `--instance loupe-<name>` that answers ping on its socket. With
// no such process it stops a detached engine left without one, removes a stale
// socket and reports false. A process that does not answer is an error and is
// left running.
func (p *Process) Adopt(ctx context.Context) (bool, error) {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	if p.current() != nil {
		return false, nil
	}
	return p.adoptLocked(ctx)
}

func (p *Process) adoptLocked(ctx context.Context) (bool, error) {
	cfg := p.rt.cfg
	ps, err := apksimProcesses(ctx)
	if err != nil {
		return false, fmt.Errorf("apksim %s: read the process table: %w", p.name, err)
	}
	instance, engineConfig, cli := InstanceName(p.name), p.engineConfig(), cfg.CLI()
	var pids []int
	adbPorts := map[int]bool{}
	orphan := false
	for _, pr := range ps {
		if apksimEngineOf(pr.args, engineConfig) {
			orphan = true
		}
		// The launcher and the front end it runs both match, on one port.
		if inst, n, ok := android.DroidsimAdbd(pr.args, cli); ok && inst == instance {
			pids = append(pids, pr.pid)
			adbPorts[n] = true
		}
	}
	p.settleWithheld(adbPorts)
	sock := cfg.Store.ControlSocket(p.name)
	if len(pids) == 0 {
		// The engine outlives adbd unless something stops it, and with adbd
		// gone nothing can reach it. A boot beside it would start a second
		// engine on the same sandbox.
		if orphan {
			if err := p.reapOrphan(); err != nil {
				return false, err
			}
		}
		p.removeStaleSocket()
		return false, nil
	}
	if len(adbPorts) > 1 {
		return false, fmt.Errorf("apksim %s: adbd processes %v serve different ports %v, so none is adopted", p.name, pids, slices.Sorted(maps.Keys(adbPorts)))
	}
	port := 0
	for n := range adbPorts {
		port = n - 1
	}
	if port <= 0 {
		return false, fmt.Errorf("apksim %s: engine %v runs without --port, so its serial is unknown", p.name, pids)
	}
	sim, err := cfg.Store.Get(p.name)
	if err != nil {
		return false, err
	}
	profile, _ := ProfileByID(sim.Profile)

	// The ping goes through a control of its own with no fatal callback: a
	// candidate that accepts and does not answer is not stopped, since it is
	// not adopted. Before its first app an engine runs adbd alone, with no
	// socket yet; an adbd that answers on its port is adopted without a ping.
	engineUp := apksimEngineListens(sock)
	if engineUp {
		probe := NewControl(sock, nil)
		err := probe.Ping(ctx)
		_ = probe.Close()
		if err != nil {
			return false, fmt.Errorf("apksim %s: engine %v does not answer ping: %w", p.name, pids, err)
		}
	} else if !apksimAdbdAnswers(port + 1) {
		return false, fmt.Errorf("apksim %s: engine %v does not answer ping, and nothing accepts on its adb port %d", p.name, pids, port+1)
	}
	dir, err := cfg.Store.PrepareInstanceDir(p.name)
	if err != nil {
		return false, err
	}
	// An engine a boot started without the capture library never makes a
	// ring; that is this run's limit, not the pack's.
	video := cfg.Video
	video.ensureChecked(ctx)
	var videoErr error
	if _, capLib, _ := video.paths(); capLib != "" {
		if _, err := os.Stat(filepath.Join(dir, apksimCaptureName)); err != nil {
			videoErr = fmt.Errorf("%w: the adopted engine runs without %s in %s", ErrNoVideo, apksimCaptureName, dir)
		}
	}

	// Another loupe holding the pair's lock runs this engine itself; a lock
	// file that cannot be taken fails the adoption too, before any signal.
	if err := android.ClaimPort(port); err != nil {
		return false, fmt.Errorf("apksim %s: engine %v is on console port %d: %w", p.name, pids, port, err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	run := &apksimRun{
		port: port, adopted: true, pids: pids, dir: dir, profile: profile, tail: &apksimTail{max: 4096},
		done: make(chan struct{}), tornDown: make(chan struct{}), cancel: cancel,
		grace: apksimStopGrace, videoErr: videoErr, seq: nextBootSeq(),
	}
	if engineUp {
		run.engineAt = time.Now()
	}
	// The run's own control, which stops the run when it fails, exists only
	// from here on: the run is published and watched before anything can
	// send through it.
	ctl := NewControl(sock, func(err error) { p.fatal(run, err) })
	run.listening, run.ctl, run.packDir = true, ctl, cfg.PackDir()
	p.mu.Lock()
	delete(p.withheld, port) // the adopted run holds it now
	p.run, p.serial, p.stage, p.adb, p.listed = run, "emulator-"+strconv.Itoa(port), "", android.DeviceInfo{}, false
	p.mu.Unlock()
	go p.watchAdopted(run)
	go p.watchEngine(runCtx, run)
	log.Printf("apksim %s: adopted engine %v on emulator-%d (engine up: %v)", p.name, pids, port, engineUp)
	return true, nil
}

// watchAdopted polls an adopted engine, which is not loupe's child, until
// none of its processes is left. A pid can outlive its process by going to
// another one, so every apksimAdoptVerify the table is read as well, and a pid
// whose row no longer runs the adbd counts as gone. A table that cannot be
// read counts the pids as still running.
func (p *Process) watchAdopted(run *apksimRun) {
	t := time.NewTicker(apksimAdoptPoll)
	defer t.Stop()
	var verified time.Time
	for range t.C {
		alive := false
		for _, pid := range run.pids {
			if target.SignalPID(pid, 0) == nil {
				alive = true
				break
			}
		}
		if alive && time.Since(verified) >= apksimAdoptVerify {
			if pids, err := p.adoptedPids(run); err == nil {
				alive = len(pids) > 0
			}
			verified = time.Now()
		}
		if !alive {
			close(run.done)
			p.teardown(run, p.exitCause(run, nil))
			return
		}
	}
}

// OpenVideo opens the running simulator's picture. A stream already open is
// closed first, since the ring admits one encoder. foreground reports whether
// an app is in the foreground (L4's `windows` reply), for the frames check.
func (p *Process) OpenVideo(ctx context.Context, opts target.Options, foreground func() bool) (*VideoStream, error) {
	p.videoMu.Lock()
	defer p.videoMu.Unlock()
	p.mu.Lock()
	run := p.run
	if run == nil || !run.listening || run.tearing {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, p.name)
	}
	old := run.stream
	run.stream = nil
	dir, packDir, profile, videoErr := run.dir, run.packDir, run.profile, run.videoErr
	p.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	if videoErr != nil {
		return nil, videoErr
	}
	s, err := p.rt.cfg.Video.OpenStream(ctx, StreamConfig{
		Dir: dir, PackDir: packDir, Profile: profile, Name: p.name,
		Foreground: foreground, OnError: p.setLastError,
		EngineUp:    func() time.Time { return p.engineUp(run) },
		EngineAlive: func() bool { return apksimEngineListens(p.rt.cfg.Store.ControlSocket(p.name)) },
		BeforeStart: func(ctx context.Context) { p.checkRealFrame(ctx, run) },
		BeforeAttach: func(ctx context.Context, attach func()) {
			p.videoMu.Lock()
			defer p.videoMu.Unlock()
			if ctx.Err() != nil {
				return // a newer stream replaced this one while it waited
			}
			p.checkRealFrame(ctx, run)
			attach()
		},
	}, opts)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.run != run || run.tearing {
		p.mu.Unlock()
		_ = s.Close()
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, p.name)
	}
	run.stream = s
	p.mu.Unlock()
	return s, nil
}
