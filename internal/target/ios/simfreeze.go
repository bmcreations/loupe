package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// An idle loupe-booted simulator is frozen by stopping its launchd_sim and
// every process under it with SIGSTOP, and thawed with SIGCONT before
// anything reaches inside it again. A frozen simulator costs no CPU and
// keeps its memory; a thaw takes tens of milliseconds where a boot takes
// tens of seconds.
//
// The state is shared by every loupe server on the Mac through files in
// freezeDir, one set per UDID:
//
//	<udid>.used    mtime is the last use, touched at most once a second
//	<udid>.frozen  JSON: the root launchd_sim pid and the server that froze it
//	<udid>.booted  JSON: the root pid of a loupe boot and whether it was slim
//	<udid>.awake   mtime starts a hold that keeps it from refreezing
//	<udid>.lock    flock held around a freeze or a thaw
//
// A use stamps .used and then checks for .frozen; a freeze writes .frozen
// and then checks .used. Whichever runs second sees the other, so a call is
// never sent into a tree that is being stopped. Signals go only to pids read
// from a fresh process table, never to a pid from a file or from memory.

// ErrNotThawed is returned by a call that found the simulator frozen and
// could not start it again. Nothing is sent into a frozen simulator.
var ErrNotThawed = errors.New("simulator did not thaw")

// Freeze and thaw bounds. The rounds catch a child forked between the scan
// and the signal.
const (
	freezeRounds  = 5
	freezeWithin  = 2 * time.Second
	thawRounds    = 3
	thawWithin    = 2 * time.Second
	stampEvery    = time.Second
	lockWait      = 5 * time.Second
	hubPeekBudget = time.Second
)

// freezeDir holds the shared files. LOUPE_SIMFREEZE_DIR moves it, so a test
// server can keep its state apart from the servers already running.
func freezeDir() string {
	if d := os.Getenv("LOUPE_SIMFREEZE_DIR"); d != "" {
		return d
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "loupe", "simfreeze")
	}
	return filepath.Join(cache, "loupe", "simfreeze")
}

func freezeFile(udid, ext string) string { return filepath.Join(freezeDir(), udid+ext) }

// proc is one row of the process table.
type proc struct {
	pid, ppid int
	stat, cmd string
}

func (p proc) stopped() bool { return strings.HasPrefix(p.stat, "T") }
func (p proc) zombie() bool  { return strings.HasPrefix(p.stat, "Z") }

// psTable reads the process table. A var so tests can give a fake one.
var psTable = func(ctx context.Context) ([]proc, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,stat=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return parsePS(string(out)), nil
}

func parsePS(out string) []proc {
	var ps []proc
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		// command is everything after stat, spaces kept.
		rest := strings.TrimLeft(line, " ")
		for range 3 {
			rest = strings.TrimLeft(rest[strings.IndexByte(rest, ' ')+1:], " ")
		}
		ps = append(ps, proc{pid: pid, ppid: ppid, stat: f[2], cmd: rest})
	}
	return ps
}

// signalPID sends sig to pid. A var so tests can record instead.
var signalPID = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// pidAlive reports whether pid names a process. A var for tests.
var pidAlive = func(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// simRoot is the launchd_sim whose bootstrap plist sits in udid's device
// directory, or ok false when that simulator is not running.
func simRoot(ps []proc, udid string) (proc, bool) {
	want := "/Devices/" + udid + "/data/var/run/launchd_bootstrap.plist"
	for _, p := range ps {
		if strings.HasPrefix(p.cmd, "launchd_sim ") && strings.Contains(p.cmd, want) {
			return p, true
		}
	}
	return proc{}, false
}

// simRoots maps each running simulator's UDID to its launchd_sim.
func simRoots(ps []proc) map[string]proc {
	roots := map[string]proc{}
	for _, p := range ps {
		if !strings.HasPrefix(p.cmd, "launchd_sim ") {
			continue
		}
		_, after, ok := strings.Cut(p.cmd, "/Devices/")
		if !ok {
			continue
		}
		udid, _, ok := strings.Cut(after, "/data/var/run/launchd_bootstrap.plist")
		if ok && !strings.Contains(udid, "/") {
			roots[udid] = p
		}
	}
	return roots
}

// simTree is udid's launchd_sim and its descendants by ppid, root first.
func simTree(ps []proc, udid string) []proc {
	root, ok := simRoot(ps, udid)
	if !ok {
		return nil
	}
	kids := map[int][]proc{}
	for _, p := range ps {
		kids[p.ppid] = append(kids[p.ppid], p)
	}
	tree := []proc{root}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, kids[tree[i].pid]...)
	}
	return tree
}

// viewerApp names the open app a person may be looking at any simulator in,
// or "" when neither is open: Simulator.app, or Device Hub, which replaced it
// in Xcode 27. Device Hub's process is the one sign of it that this server's
// own input helper cannot fake: simcap's CoreDevice route raises the same
// flag inside the simulator that Device Hub does.
func viewerApp(ps []proc) string {
	for _, p := range ps {
		switch {
		case strings.Contains(p.cmd, "/Simulator.app/Contents/MacOS/Simulator"):
			return "simulator-app"
		case strings.Contains(p.cmd, "/DeviceHub.app/Contents/MacOS/"):
			return "device-hub"
		}
	}
	return ""
}

// simctlInFlight reports whether any simctl process names udid, ours or
// another server's: a command still running inside the simulator.
func simctlInFlight(ps []proc, udid string) bool {
	for _, p := range ps {
		if simctlNaming(p.cmd, udid) {
			return true
		}
	}
	return false
}

// freezeState is what this process knows about one simulator.
type freezeState struct {
	// holds counts calls and streams in flight; none freezes while > 0.
	holds atomic.Int32
	// stamped is when this process last touched .used, unix nanos.
	stamped atomic.Int64
	// onThaw runs once after the next thaw: work a passive path put off
	// rather than wake the simulator for.
	mu     sync.Mutex
	onThaw func()
}

var (
	freezeMu  sync.Mutex
	freezeMap = map[string]*freezeState{}
	// freezeOn is whether this server freezes idle simulators (pause > 0).
	freezeOn atomic.Bool
	// freezeOwner is this server's listen address, for the marker.
	freezeOwner atomic.Pointer[string]
	// freezeTrace records freeze and thaw events.
	freezeTrace atomic.Pointer[func(map[string]any)]
	// exitMu puts every freeze before or after ThawMine: a freeze holds it
	// shared while it decides and stops the tree, and once ThawMine has
	// set exiting, none starts.
	exitMu  sync.RWMutex
	exiting bool
)

func freezeOf(udid string) *freezeState {
	freezeMu.Lock()
	defer freezeMu.Unlock()
	f := freezeMap[udid]
	if f == nil {
		f = &freezeState{}
		freezeMap[udid] = f
	}
	return f
}

// SetFreezeHooks sets the address written in this server's markers and the
// trace freeze and thaw events go to.
func SetFreezeHooks(owner string, trace func(map[string]any)) {
	freezeOwner.Store(&owner)
	if trace != nil {
		freezeTrace.Store(&trace)
	}
}

// SetFreezeEnabled says whether this server freezes idle simulators. While
// it does, a freeze-managed simulator's input helper stays open.
func SetFreezeEnabled(on bool) { freezeOn.Store(on) }

// freezeManaged reports whether this server may freeze udid or has: the
// pause is on and the simulator is frozen or was booted slim by loupe.
func freezeManaged(udid string) bool {
	return freezeOn.Load() && (Paused(udid) || slimBootRecorded(udid))
}

func traceFreeze(rec map[string]any) {
	rec["kind"] = "sim-pause"
	if t := freezeTrace.Load(); t != nil {
		(*t)(rec)
	}
}

// hold keeps udid from freezing until the returned func runs, which stamps
// it used.
func holdSim(udid string) func() {
	f := freezeOf(udid)
	f.holds.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			stampUsed(udid, true)
			f.holds.Add(-1)
		})
	}
}

// holdQuiet is hold without the stamp, for a read that should not count as
// use, such as a boot-status poll.
func holdQuiet(udid string) func() {
	f := freezeOf(udid)
	f.holds.Add(1)
	var once sync.Once
	return func() { once.Do(func() { f.holds.Add(-1) }) }
}

// stampUsed touches udid's .used, at most once a second unless force.
func stampUsed(udid string, force bool) {
	f := freezeOf(udid)
	now := time.Now()
	if last := f.stamped.Load(); !force && now.UnixNano()-last < int64(stampEvery) {
		return
	}
	f.stamped.Store(now.UnixNano())
	touch(freezeFile(udid, ".used"), now)
}

func touch(path string, t time.Time) {
	if err := os.Chtimes(path, t, t); err == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Close()
		_ = os.Chtimes(path, t, t)
	}
}

// freshFile reports whether path's mtime is less than d before now.
func freshFile(path string, d time.Duration, now time.Time) bool {
	st, err := os.Stat(path)
	return err == nil && now.Sub(st.ModTime()) < d
}

// IdleFor is how long since anything used udid, by any server; a simulator
// with no stamp has been idle since it was first seen by the caller.
func IdleFor(udid string, now time.Time) (time.Duration, bool) {
	st, err := os.Stat(freezeFile(udid, ".used"))
	if err != nil {
		return 0, false
	}
	return now.Sub(st.ModTime()), true
}

// Paused reports whether udid is frozen. It costs one stat.
func Paused(udid string) bool {
	_, err := os.Stat(freezeFile(udid, ".frozen"))
	return err == nil
}

// wakeSim is the wake behind every guarded simctl door and every input:
// stamp the use, then thaw if frozen.
func wakeSim(ctx context.Context, udid string) error {
	if udid == "" {
		return nil
	}
	stampUsed(udid, false)
	if !Paused(udid) {
		return nil
	}
	return thawSim(ctx, udid, "use", false)
}

// Wake stamps udid used and thaws it if frozen, as a call into it would.
func Wake(ctx context.Context, udid string) error { return wakeSim(ctx, udid) }

// lockSim takes udid's flock, polling so ctx and lockWait bound the wait.
func lockSim(ctx context.Context, udid string) (func(), error) {
	path := freezeFile(udid, ".lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("lock %s: held for %s", filepath.Base(path), lockWait)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// frozenMarker is the .frozen file.
type frozenMarker struct {
	Root  int       `json:"root"`
	Owner int       `json:"owner"`
	Addr  string    `json:"addr,omitempty"`
	At    time.Time `json:"at"`
}

func readMarker(udid string) (frozenMarker, bool) {
	var m frozenMarker
	b, err := os.ReadFile(freezeFile(udid, ".frozen"))
	if err != nil {
		return m, false
	}
	_ = json.Unmarshal(b, &m)
	return m, true
}

func writeJSONFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, b)
}

// bootRecord is the .booted file: a boot a loupe server ran.
type bootRecord struct {
	Root int  `json:"root"`
	Slim bool `json:"slim"`
}

// recordBoot writes the boot record for a boot this server just ran. It
// takes the lock so a late forget, which removes the record only when no
// launchd_sim runs, cannot remove it after this write.
func recordBoot(ctx context.Context, udid string, slim bool) {
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return
	}
	defer unlock()
	ps, err := psTable(ctx)
	if err != nil {
		return
	}
	root, ok := simRoot(ps, udid)
	if !ok {
		return
	}
	_ = writeJSONFile(freezeFile(udid, ".booted"), bootRecord{Root: root.pid, Slim: slim})
}

func readBootRecord(udid string) (bootRecord, bool) {
	var r bootRecord
	b, err := os.ReadFile(freezeFile(udid, ".booted"))
	if err != nil || json.Unmarshal(b, &r) != nil {
		return r, false
	}
	return r, true
}

// slimBootRecorded reports whether a loupe server booted udid slim, from the
// record alone; the pid is checked by the pass, which has a process table.
func slimBootRecorded(udid string) bool {
	r, ok := readBootRecord(udid)
	return ok && r.Slim
}

// eligible reports whether udid may freeze: a loupe server booted it slim
// and the launchd_sim running now is the one that boot started.
func eligible(ps []proc, udid string) bool {
	r, ok := readBootRecord(udid)
	if !ok || !r.Slim {
		return false
	}
	root, ok := simRoot(ps, udid)
	return ok && root.pid == r.Root
}

// setAwake starts the hold that keeps udid from refreezing.
func setAwake(udid string) { touch(freezeFile(udid, ".awake"), time.Now()) }

// freezeChecks are the parts of a freeze decision only the caller knows.
type freezeChecks struct {
	// idle is the pause setting: unused that long, and the awake hold's span.
	idle time.Duration
	// hub reports whether Device Hub holds the simulator. It runs last,
	// under the lock, on an awake simulator; an error means no freeze.
	hub func(ctx context.Context) (bool, error)
	// still rechecks, outside the lock, what the caller found idle before a
	// wait for listings; false drops the action.
	still func() bool
}

// idleChecks reports whether nothing holds udid and nothing has used it for
// c.idle, on every rule a freeze and an idle shutdown share. The caller holds
// udid's lock. It returns the launchd_sim and how long udid has been idle,
// or errListing while a listing covers udid.
func idleChecks(ctx context.Context, udid string, c freezeChecks) (proc, int, bool, error) {
	f := freezeOf(udid)
	now := time.Now()
	if f.holds.Load() > 0 || freshFile(freezeFile(udid, ".used"), c.idle, now) {
		return proc{}, 0, false, nil
	}
	if listingBusy(udid) {
		return proc{}, 0, false, errListing
	}
	ps, err := psTable(ctx)
	if err != nil {
		return proc{}, 0, false, err
	}
	root, ok := simRoot(ps, udid)
	if !ok || !eligible(ps, udid) || viewerApp(ps) != "" || simctlInFlight(ps, udid) {
		return proc{}, 0, false, nil
	}
	// Device Hub's flag lives inside the simulator, so it cannot be read
	// while frozen; it was read before the freeze, and nothing reaches a
	// frozen simulator.
	if c.hub != nil && !Paused(udid) {
		hctx, cancel := context.WithTimeout(ctx, hubPeekBudget)
		held, err := c.hub(hctx)
		cancel()
		if err != nil || held {
			return proc{}, 0, false, nil
		}
	}
	idleSec := 0
	if st, err := os.Stat(freezeFile(udid, ".used")); err == nil {
		idleSec = int(time.Since(st.ModTime()).Seconds())
	}
	return root, idleSec, true, nil
}

// freezeIfIdle freezes udid when nothing has used it for c.idle and nothing
// holds it, once no listing covers it. It reports whether it froze it.
func freezeIfIdle(ctx context.Context, udid string, c freezeChecks) (bool, error) {
	return afterListings(ctx, udid, "freeze", c.still, func(waited time.Duration) (bool, error) {
		return freezeOnce(ctx, udid, c, waited)
	})
}

// freezeOnce is one try of freezeIfIdle, after a wait for listings that
// took waited.
func freezeOnce(ctx context.Context, udid string, c freezeChecks, waited time.Duration) (bool, error) {
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return false, err
	}
	defer unlock()
	exitMu.RLock()
	defer exitMu.RUnlock()
	if exiting || Paused(udid) || freshFile(freezeFile(udid, ".awake"), c.idle, time.Now()) {
		return false, nil
	}
	f := freezeOf(udid)
	root, idleSec, ok, err := idleChecks(ctx, udid, c)
	if !ok || err != nil {
		return false, err
	}
	owner := ""
	if p := freezeOwner.Load(); p != nil {
		owner = *p
	}
	started := time.Now()
	marker := frozenMarker{Root: root.pid, Owner: os.Getpid(), Addr: owner, At: started}
	if err := writeJSONFile(freezeFile(udid, ".frozen"), marker); err != nil {
		return false, err
	}
	// A use that stamped before the marker landed is seen here; one after it
	// sees the marker and waits on the lock to thaw.
	if f.holds.Load() > 0 || freshFile(freezeFile(udid, ".used"), c.idle, time.Now()) {
		os.Remove(freezeFile(udid, ".frozen"))
		return false, nil
	}
	n, err := stopTree(ctx, udid)
	if err != nil {
		_, cerr := contTree(ctx, udid)
		if cerr == nil {
			os.Remove(freezeFile(udid, ".frozen"))
		}
		setAwake(udid)
		traceFreeze(withWait(map[string]any{"action": "freeze", "target": "sim:" + udid, "tookMs": time.Since(started).Milliseconds(), "procs": n, "idleSec": idleSec, "error": err.Error()}, waited))
		return false, err
	}
	traceFreeze(withWait(map[string]any{"action": "freeze", "target": "sim:" + udid, "tookMs": time.Since(started).Milliseconds(), "procs": n, "idleSec": idleSec}, waited))
	return true, nil
}

// stopTree sends SIGSTOP to udid's launchd_sim and then its descendants,
// rescanning until none is left running. It returns the tree's size.
func stopTree(ctx context.Context, udid string) (int, error) {
	deadline := time.Now().Add(freezeWithin)
	for round := 0; ; round++ {
		ps, err := psTable(ctx)
		if err != nil {
			return 0, err
		}
		tree := simTree(ps, udid)
		if len(tree) == 0 {
			return 0, errors.New("launchd_sim is gone")
		}
		var todo []proc
		for _, p := range tree {
			if !p.stopped() && !p.zombie() {
				todo = append(todo, p)
			}
		}
		if len(todo) == 0 {
			return len(tree), nil
		}
		if round == freezeRounds || time.Now().After(deadline) {
			return len(tree), fmt.Errorf("%d of %d processes still running after %d rounds", len(todo), len(tree), round)
		}
		// todo keeps the tree's order, so the root is stopped first and
		// cannot start a child the rest of the round misses.
		for _, p := range todo {
			_ = signalPID(p.pid, syscall.SIGSTOP)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// contTree sends SIGCONT to udid's launchd_sim and then each stopped
// descendant, until none is stopped. A tree that is gone counts as thawed.
func contTree(ctx context.Context, udid string) (int, error) {
	deadline := time.Now().Add(thawWithin)
	for round := 0; ; round++ {
		ps, err := psTable(ctx)
		if err != nil {
			return 0, err
		}
		tree := simTree(ps, udid)
		var todo []proc
		for _, p := range tree {
			if p.stopped() {
				todo = append(todo, p)
			}
		}
		if len(todo) == 0 {
			return len(tree), nil
		}
		if round == thawRounds || time.Now().After(deadline) {
			return len(tree), fmt.Errorf("%d of %d processes still stopped after %d rounds", len(todo), len(tree), round)
		}
		for _, p := range todo {
			_ = signalPID(p.pid, syscall.SIGCONT)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// thawSim thaws udid under its lock and removes the marker. hold says
// whether to start the awake hold, for a thaw nobody asked for. A thaw that
// fails keeps the marker, so the next call tries again rather than run.
func thawSim(ctx context.Context, udid, reason string, hold bool) error {
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotThawed, err)
	}
	if !Paused(udid) {
		unlock()
		return nil
	}
	started := time.Now()
	n, err := contTree(ctx, udid)
	rec := map[string]any{"action": "thaw", "target": "sim:" + udid, "tookMs": time.Since(started).Milliseconds(), "procs": n, "reason": reason}
	if err != nil {
		unlock()
		rec["error"] = err.Error()
		traceFreeze(rec)
		return fmt.Errorf("%w: %v", ErrNotThawed, err)
	}
	os.Remove(freezeFile(udid, ".frozen"))
	if hold {
		setAwake(udid)
	}
	unlock()
	traceFreeze(rec)
	// After the lock: the deferred work may call into the simulator, and
	// that wake takes the lock again.
	f := freezeOf(udid)
	f.mu.Lock()
	run := f.onThaw
	f.onThaw = nil
	f.mu.Unlock()
	if run != nil {
		run()
	}
	return nil
}

// deferUntilThaw keeps fn for the next thaw of udid when it is frozen now,
// and reports whether it did. A passive path uses it so as not to wake.
func deferUntilThaw(udid string, fn func()) bool {
	if !Paused(udid) {
		return false
	}
	f := freezeOf(udid)
	f.mu.Lock()
	f.onThaw = fn
	f.mu.Unlock()
	// A thaw between the check and the store would leave fn waiting for
	// the next one; run it now instead.
	if !Paused(udid) {
		f.mu.Lock()
		run := f.onThaw
		f.onThaw = nil
		f.mu.Unlock()
		if run != nil {
			go run()
		}
	}
	return true
}

// frozenUDIDs lists the simulators with a marker, by any server.
func frozenUDIDs() []string {
	m, _ := filepath.Glob(filepath.Join(freezeDir(), "*.frozen"))
	out := make([]string, 0, len(m))
	for _, p := range m {
		out = append(out, strings.TrimSuffix(filepath.Base(p), ".frozen"))
	}
	return out
}

// AnyFrozen reports whether any server has a simulator frozen.
func AnyFrozen() bool { return len(frozenUDIDs()) > 0 }

// ThawAll thaws every frozen simulator, whoever froze it, and starts each
// one's awake hold without stamping a use: a boot beside a frozen simulator
// stalls, so this runs before any boot. It returns how many it thawed.
func ThawAll(ctx context.Context, reason string) int {
	udids := frozenUDIDs()
	if len(udids) == 0 {
		return 0
	}
	started := time.Now()
	n := 0
	var errs []string
	for _, u := range udids {
		if err := thawSim(ctx, u, reason, true); err != nil {
			errs = append(errs, u+": "+err.Error())
			continue
		}
		n++
	}
	rec := map[string]any{"action": "thaw-all", "tookMs": time.Since(started).Milliseconds(), "procs": n, "reason": reason}
	if len(errs) > 0 {
		rec["error"] = strings.Join(errs, "; ")
	}
	traceFreeze(rec)
	return n
}

// ThawMine thaws the simulators this process froze, for a graceful exit,
// after the last freeze in flight, and no freeze starts after it.
func ThawMine(ctx context.Context) {
	exitMu.Lock()
	exiting = true
	exitMu.Unlock()
	me := os.Getpid()
	for _, u := range frozenUDIDs() {
		if m, ok := readMarker(u); ok && m.Owner == me {
			_ = thawSim(ctx, u, "exit", false)
		}
	}
}

// SweepAtStart thaws what a server that died left frozen: markers whose
// owner is gone, and trees stopped with no marker. A marker whose owner
// still runs is that server's to thaw.
func SweepAtStart(ctx context.Context) {
	for _, u := range frozenUDIDs() {
		if m, ok := readMarker(u); ok && !pidAlive(m.Owner) {
			_ = thawSim(ctx, u, "owner-gone", false)
		}
	}
	SweepStopped(ctx)
}

// SweepStopped thaws each simulator whose launchd_sim is stopped with no
// marker. A freeze writes its marker before the first SIGSTOP, so such a
// tree is left over from a freeze that crashed. Only the root decides: a
// stopped child under a running root may be someone's debugger.
func SweepStopped(ctx context.Context) {
	ps, err := psTable(ctx)
	if err != nil {
		return
	}
	for udid, root := range simRoots(ps) {
		if !root.stopped() || Paused(udid) {
			continue
		}
		unlock, err := lockSim(ctx, udid)
		if err != nil {
			continue
		}
		if !Paused(udid) {
			started := time.Now()
			n, err := contTree(ctx, udid)
			rec := map[string]any{"action": "thaw", "target": "sim:" + udid, "tookMs": time.Since(started).Milliseconds(), "procs": n, "reason": "unmarked"}
			if err != nil {
				rec["error"] = err.Error()
			}
			traceFreeze(rec)
		}
		unlock()
	}
}

// Forget drops udid's marker and boot record after it shut down without
// loupe. See forget for what it leaves alone.
func Forget(ctx context.Context, udid string) { forget(ctx, udid, time.Time{}) }

// ForgetDeleted is Forget for a simulator missing from a listing that began
// at listedAt. Its use stamps go too, as Delete's do, but only once its
// device directory is gone: one missed listing does not prove a deletion.
func ForgetDeleted(ctx context.Context, udid string, listedAt time.Time) {
	forget(ctx, udid, listedAt)
}

// deviceDir is udid's directory in the default device set. A var for tests.
var deviceDir = func(udid string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices", udid)
}

// forget runs off the listing, so it can land after the simulator booted
// again, and the files then belong to that boot. Under udid's lock, it
// removes nothing while a launchd_sim runs for udid or when it cannot tell:
// a lost stamp freezes a simulator in use, and a file left behind costs
// nothing. A marked tree that still runs is thawed after the lock instead: a
// stopped launchd_sim ignores an outside shutdown's SIGTERM until
// CoreSimulator kills it, which leaves its children stopped for good.
func forget(ctx context.Context, udid string, deletedBy time.Time) {
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return
	}
	defer unlock()
	ps, err := psTable(ctx)
	if err != nil {
		return
	}
	if _, running := simRoot(ps, udid); running {
		if Paused(udid) {
			go func() { _ = thawSim(ctx, udid, "not-booted", false) }()
		}
		return
	}
	if Paused(udid) {
		os.Remove(freezeFile(udid, ".frozen"))
		traceFreeze(map[string]any{"action": "thaw", "target": "sim:" + udid, "procs": 0, "reason": "gone"})
	}
	os.Remove(freezeFile(udid, ".booted"))
	if deletedBy.IsZero() {
		return
	}
	if _, err := os.Stat(deviceDir(udid)); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	for _, ext := range []string{".used", ".awake"} {
		path := freezeFile(udid, ext)
		if st, err := os.Stat(path); err == nil && !st.ModTime().After(deletedBy) {
			os.Remove(path)
		}
	}
}

// forgetDeleted removes what a deleted simulator left in the freeze
// directory. The lock file stays: another server may hold it, and a lock on
// an unlinked file would no longer exclude the next one to open it.
func forgetDeleted(udid string) {
	for _, ext := range []string{".used", ".awake", ".frozen", ".booted"} {
		os.Remove(freezeFile(udid, ext))
	}
}

// ViewerApp names the open Simulator.app or Device Hub, as viewerApp does,
// or "" when neither is open or the process table cannot be read.
func ViewerApp(ctx context.Context) string {
	ps, err := psTable(ctx)
	if err != nil {
		return ""
	}
	return viewerApp(ps)
}

// Paused reports whether the simulator is frozen, by any server. One stat.
func (s *Simulator) Paused() bool { return Paused(s.UDID()) }

// MarkUsed stamps the simulator used now, for every server to see. The idle
// pass calls it for each simulator with a viewer or a claim.
func (s *Simulator) MarkUsed() { stampUsed(s.UDID(), false) }

// FreezeIfIdle freezes the simulator when nothing has used it for idle and
// nothing holds it, and reports whether it did. Only a simulator a loupe
// server booted slim is frozen, never one booting. still, if set, repeats
// the caller's own checks after a wait for a listing.
func (s *Simulator) FreezeIfIdle(ctx context.Context, idle time.Duration, still func() bool) (bool, error) {
	if s.bootBusy() {
		return false, nil
	}
	return freezeIfIdle(ctx, s.UDID(), s.idleRules(idle, still))
}

// StopIfIdle shuts the simulator down when nothing has used it for idle,
// on the rules a freeze follows, thawing it first, and reports whether it
// did. still is as for FreezeIfIdle; the wait for listings comes out of ctx.
func (s *Simulator) StopIfIdle(ctx context.Context, idle time.Duration, still func() bool) (bool, error) {
	if s.bootBusy() {
		return false, nil
	}
	c := s.idleRules(idle, still)
	return afterListings(ctx, s.UDID(), "shutdown", c.still, func(waited time.Duration) (bool, error) {
		return s.stopOnce(ctx, c, waited)
	})
}

// stopOnce is one try of StopIfIdle.
func (s *Simulator) stopOnce(ctx context.Context, c freezeChecks, waited time.Duration) (bool, error) {
	udid := s.UDID()
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return false, err
	}
	_, idleSec, ok, err := idleChecks(ctx, udid, c)
	if ok && err == nil && Paused(udid) {
		// Thawed under the same lock, so nothing freezes it again before
		// the shutdown, which would hang on a frozen simulator.
		if _, err = contTree(ctx, udid); err == nil {
			os.Remove(freezeFile(udid, ".frozen"))
		}
	}
	unlock()
	if !ok || err != nil {
		return false, err
	}
	started := time.Now()
	err = s.Stop(ctx)
	rec := map[string]any{"action": "shutdown", "target": s.ID(), "tookMs": time.Since(started).Milliseconds(), "idleSec": idleSec}
	if err != nil {
		rec["error"] = err.Error()
	}
	traceFreeze(withWait(rec, waited))
	return err == nil, err
}

// bootBusy reports whether a boot is running or a caller's wait on one ran
// out before it finished; no simulator is frozen or stopped then.
func (s *Simulator) bootBusy() bool {
	inFlight, _ := s.boot.snapshot()
	return inFlight || s.boot.unfinished() || !s.booted.Load()
}

// idleRules are the checks only a Simulator can make: Device Hub's flag,
// read without waking or stamping.
//
// simcap's CoreDevice route starts dtuhidd inside the simulator, and dtuhidd
// raises the flag for the rest of the boot, after the helper exits too. Once
// this server's helper has taken that route, the flag is its own and says
// nothing about Device Hub, as in checkHub, so it is not read.
//
// After a wait for listings, a boot that began meanwhile ends the action, as
// does the caller's still.
func (s *Simulator) idleRules(idle time.Duration, still func() bool) freezeChecks {
	udid := s.UDID()
	recheck := func() bool { return !s.bootBusy() && (still == nil || still()) }
	return freezeChecks{idle: idle, still: recheck, hub: func(ctx context.Context) (bool, error) {
		if s.input().viaHub.Load() {
			return false, nil
		}
		out, err := simctlPeek(ctx, udid, "spawn", udid, "notifyutil", "-g", hubFlag)
		if err != nil {
			return false, err
		}
		f := strings.Fields(string(out))
		if len(f) != 2 {
			return false, fmt.Errorf("read %s: %q", hubFlag, strings.TrimSpace(string(out)))
		}
		return f[1] != "0", nil
	}}
}

// IdleFor is how long since any server last stamped the simulator used.
// ok is false when none has.
func (s *Simulator) IdleFor(now time.Time) (time.Duration, bool) { return IdleFor(s.UDID(), now) }

// Thaw thaws the simulator if frozen, without stamping a use: for idle
// shutdown, which must not count as one.
func (s *Simulator) Thaw(ctx context.Context, reason string) error {
	return thawSim(ctx, s.UDID(), reason, false)
}
