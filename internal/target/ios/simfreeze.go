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

// freezeDir holds the shared files. It sits under Application Support, not
// the cache: macOS may purge a cache, and a frozen simulator whose marker
// went with it would read as awake while every call into it hung.
// LOUPE_SIMFREEZE_DIR moves it, so a test server can keep its state apart
// from the servers already running; each directory is its own namespace.
func freezeDir() string {
	if d := os.Getenv("LOUPE_SIMFREEZE_DIR"); d != "" {
		return d
	}
	conf, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "loupe", "simfreeze")
	}
	return filepath.Join(conf, "loupe", "simfreeze")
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
var signalPID = killPID

// pidAlive reports whether pid names a process. A var for tests.
var pidAlive = func(pid int) bool { return pid > 0 && pidExists(pid) }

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
	// stamped is when this process last touched .used, unix nanos, stored
	// only after the touch landed. stampMu makes one caller write.
	stamped atomic.Int64
	stampMu sync.Mutex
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
	// exiting is set by ThawMine. A freeze checks it after writing its
	// marker and before each stop round, and rolls back once it is set, so
	// every marker of this process is either seen by ThawMine or removed.
	exiting atomic.Bool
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
			stampUsed(udid)
			f.holds.Add(-1)
		})
	}
}

// stampUsed touches udid's .used, at most once a second. A stamp skipped
// for that limit leaves one under a second old, fresh to every idle check.
func stampUsed(udid string) {
	f := freezeOf(udid)
	recent := func(now time.Time) bool { return now.UnixNano()-f.stamped.Load() < int64(stampEvery) }
	if recent(time.Now()) {
		return
	}
	f.stampMu.Lock()
	defer f.stampMu.Unlock()
	if now := time.Now(); !recent(now) && touch(freezeFile(udid, ".used"), now) {
		f.stamped.Store(now.UnixNano())
	}
}

// touch sets path's mtime to t, creating it if needed, and reports whether
// it did.
func touch(path string, t time.Time) bool {
	if err := os.Chtimes(path, t, t); err == nil {
		return true
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	f.Close()
	return os.Chtimes(path, t, t) == nil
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
	stampUsed(udid)
	// An idle shutdown reserved before this stamp did not see it: wait for
	// it to end rather than run into it. Its own shutdown call skips this.
	if ctx.Value(stopKey{}) != udid && stopping(udid) {
		unlock, err := lockFile(ctx, freezeFile(udid, ".stopping"), false, stopWait)
		if err != nil {
			return err
		}
		unlock()
	}
	if !Paused(udid) {
		return nil
	}
	return thawSim(ctx, udid, "use", false)
}

// stopKey marks the context of an idle shutdown's own Stop.
type stopKey struct{}

// stopWait bounds a use's wait for an idle shutdown, as long as the idle
// pass gives one. A var so tests can shorten it.
var stopWait = 45 * time.Second

// stopping reports whether an idle shutdown, by any server, holds udid's
// reservation (stopOnce).
func stopping(udid string) bool {
	unlock, ok := tryLockFile(freezeFile(udid, ".stopping"), false)
	if ok {
		unlock()
	}
	return !ok
}

// Wake stamps udid used and thaws it if frozen, as a call into it would.
func Wake(ctx context.Context, udid string) error { return wakeSim(ctx, udid) }

// lockSim takes udid's flock, polling so ctx and lockWait bound the wait.
func lockSim(ctx context.Context, udid string) (func(), error) {
	return lockFile(ctx, freezeFile(udid, ".lock"), true, lockWait)
}

// lockFile takes path's flock, exclusive or shared, polling so ctx and wait
// bound the wait. The kernel drops it if this process dies holding it.
func lockFile(ctx context.Context, path string, exclusive bool, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		ok, err := tryFlock(f, exclusive)
		if ok {
			return func() { funlock(f); f.Close() }, nil
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("lock %s: held for %s", filepath.Base(path), wait)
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

// readMarker reads udid's marker; ok is false when there is none. A marker
// that does not parse, or names no launchd_sim, comes back with Root 0 (see
// valid).
func readMarker(udid string) (frozenMarker, bool) {
	var m frozenMarker
	b, err := os.ReadFile(freezeFile(udid, ".frozen"))
	if err != nil {
		return m, false
	}
	if json.Unmarshal(b, &m) != nil {
		m = frozenMarker{}
	}
	return m, true
}

// valid reports whether the marker names the launchd_sim it froze.
func (m frozenMarker) valid() bool { return m.Root > 0 }

// errBadMarker is a malformed marker over a stopped launchd_sim that this
// freeze directory has no boot record for: it may be another namespace's
// freeze, a debugger's or a person's, so it is not signalled.
var errBadMarker = errors.New("its freeze marker does not parse, and its stopped launchd_sim is not one this freeze state booted; resume that process or remove the marker")

// markerRoot is the launchd_sim a thaw signals for a marker that does not
// name one, decided on the tree as it stands: 0 when nothing of this
// namespace's is left to thaw (no launchd_sim, or a running one this freeze
// state did not boot), the root when the slim boot record names it, and
// errBadMarker for a stopped root the record does not name.
func markerRoot(ctx context.Context, udid string) (int, error) {
	ps, err := psTable(ctx)
	if err != nil {
		return 0, err
	}
	root, ok := simRoot(ps, udid)
	if !ok {
		return 0, nil
	}
	if r, ok := readBootRecord(udid); ok && r.Slim && r.Root == root.pid {
		return root.pid, nil
	}
	if root.stopped() {
		return 0, errBadMarker
	}
	return 0, nil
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
//
// pin is the launchd_sim this server's simctl boot started. A different root
// now, or none found then, means an outside shutdown and boot may have
// replaced it, and the read back may describe that boot instead: the record
// is then not slim, so nothing freezes or idle-stops it.
func recordBoot(ctx context.Context, udid string, slim bool, pin int) {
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
	_ = writeJSONFile(freezeFile(udid, ".booted"), bootRecord{Root: root.pid, Slim: slim && pin != 0 && root.pid == pin})
}

// liveRoot is udid's launchd_sim pid, or 0 if it has none or ps fails.
func liveRoot(ctx context.Context, udid string) int {
	ps, err := psTable(ctx)
	if err != nil {
		return 0
	}
	root, ok := simRoot(ps, udid)
	if !ok {
		return 0
	}
	return root.pid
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

// bg counts the goroutines a listing, probe or boot starts in the
// background, so a test can wait them out before its fakes go.
var bg sync.WaitGroup

// goBG runs f on its own goroutine, counted in bg.
func goBG(f func()) {
	bg.Add(1)
	go func() {
		defer bg.Done()
		f()
	}()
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
	if exiting.Load() || Paused(udid) || stopping(udid) || freshFile(freezeFile(udid, ".awake"), c.idle, time.Now()) {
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
	// sees the marker and waits on the lock to thaw. ThawMine sets exiting
	// before it lists markers, so it sees this one or this sees exiting. The
	// caller's checks run again too: a claim or a hands-off mark can land
	// during the hub read.
	if exiting.Load() || f.holds.Load() > 0 || freshFile(freezeFile(udid, ".used"), c.idle, time.Now()) || c.still != nil && !c.still() {
		os.Remove(freezeFile(udid, ".frozen"))
		return false, nil
	}
	// A boot holds this from before its thaw-all until it is up: either it
	// started first and this backs off, or its thaw-all waits for the stop
	// and finds this marker.
	unboots, ok := tryFreezeBoots()
	if !ok {
		os.Remove(freezeFile(udid, ".frozen"))
		return false, nil
	}
	defer unboots()
	n, err := stopTree(ctx, udid, root.pid)
	if err != nil {
		// The caller's context may be the reason, so the rollback gets its own.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thawWithin)
		_, _, cerr := contTree(rctx, udid, root.pid)
		cancel()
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

// ourTree is udid's process tree, root first, while its launchd_sim is
// still root: another pid there is another boot, which a freeze did not
// decide on and a thaw must not touch. ok is false for that other boot,
// and the tree is empty when no launchd_sim runs.
func ourTree(ps []proc, udid string, root int) ([]proc, bool) {
	tree := simTree(ps, udid)
	if len(tree) > 0 && tree[0].pid != root {
		return nil, false
	}
	return tree, true
}

// stopTree sends SIGSTOP to udid's launchd_sim, which must still be root,
// and then its descendants, rescanning until none is left running, within
// freezeWithin. It returns the tree's size.
func stopTree(ctx context.Context, udid string, root int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, freezeWithin)
	defer cancel()
	for round := 0; ; round++ {
		if exiting.Load() {
			return 0, errors.New("server exiting")
		}
		ps, err := psTable(ctx)
		if err != nil {
			return 0, err
		}
		tree, ours := ourTree(ps, udid, root)
		if !ours {
			return 0, errors.New("launchd_sim changed")
		}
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
		if round == freezeRounds || ctx.Err() != nil {
			return len(tree), fmt.Errorf("%d of %d processes still running after %d rounds", len(todo), len(tree), round)
		}
		// todo keeps the tree's order, so the root is stopped first and
		// cannot start a child the rest of the round misses.
		for _, p := range todo {
			_ = signalPID(p.pid, sigStop)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// contTree sends SIGCONT to udid's launchd_sim and then each stopped
// descendant, until none is stopped, within thawWithin. A tree that is gone,
// or whose root is no longer root, counts as thawed: stale reports the
// second, whose processes are left alone.
func contTree(ctx context.Context, udid string, root int) (n int, stale bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, thawWithin)
	defer cancel()
	for round := 0; ; round++ {
		ps, err := psTable(ctx)
		if err != nil {
			return 0, false, err
		}
		tree, ours := ourTree(ps, udid, root)
		if !ours {
			return 0, true, nil
		}
		var todo []proc
		for _, p := range tree {
			if p.stopped() {
				todo = append(todo, p)
			}
		}
		if len(todo) == 0 {
			return len(tree), false, nil
		}
		if round == thawRounds || ctx.Err() != nil {
			return len(tree), false, fmt.Errorf("%d of %d processes still stopped after %d rounds", len(todo), len(tree), round)
		}
		for _, p := range todo {
			_ = signalPID(p.pid, sigCont)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// thawSim thaws udid under its lock and removes the marker. hold says
// whether to start the awake hold, for a thaw nobody asked for. A thaw that
// fails keeps the marker, so the next call tries again rather than run. Only
// the marker's launchd_sim is signalled: a marker left from an earlier boot
// is dropped, and a debugger's stopped process in the new one stays stopped.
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
	m, _ := readMarker(udid)
	rec := map[string]any{"action": "thaw", "target": "sim:" + udid, "reason": reason}
	root := m.Root
	if !m.valid() {
		rec["badMarker"] = true
		if root, err = markerRoot(ctx, udid); err != nil {
			unlock()
			rec["tookMs"], rec["procs"], rec["error"] = time.Since(started).Milliseconds(), 0, err.Error()
			traceFreeze(rec)
			return fmt.Errorf("%w: %v", ErrNotThawed, err)
		}
	}
	n, stale := 0, root == 0
	if root != 0 {
		n, stale, err = contTree(ctx, udid, root)
	}
	rec["tookMs"], rec["procs"] = time.Since(started).Milliseconds(), n
	if stale {
		rec["stale"] = true
	}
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

// runThawed runs the work deferred to udid's thaw once the simulator is no
// longer frozen. A thaw through this process runs it itself; this is for a
// thaw by another server, which never sees this process's work. A listing
// that finds the simulator booted calls it.
func runThawed(udid string) {
	freezeMu.Lock()
	f := freezeMap[udid]
	freezeMu.Unlock()
	if f == nil {
		return
	}
	f.mu.Lock()
	run := f.onThaw
	if run == nil || Paused(udid) {
		f.mu.Unlock()
		return
	}
	f.onThaw = nil
	f.mu.Unlock()
	goBG(run)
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
// stalls, so this runs before any boot. It returns how many it thawed, and
// an error naming each that stayed frozen.
func ThawAll(ctx context.Context, reason string) (int, error) {
	udids := frozenUDIDs()
	if len(udids) == 0 {
		return 0, nil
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
		traceFreeze(rec)
		return n, fmt.Errorf("%w: %s", ErrNotThawed, strings.Join(errs, "; "))
	}
	traceFreeze(rec)
	return n, nil
}

// holdBoots marks a boot in progress on this Mac until the returned func
// runs. Boots share the hold; a freeze needs it alone (freezeOnce), so none
// lands between a boot's thaw-all and the simulator coming up.
func holdBoots(ctx context.Context) (func(), error) {
	unlock, err := lockFile(ctx, filepath.Join(freezeDir(), "boot.lock"), false, lockWait)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(unlock) }, nil
}

// tryFreezeBoots takes the boot hold alone without waiting; ok false means a
// boot is in progress.
func tryFreezeBoots() (func(), bool) {
	return tryLockFile(filepath.Join(freezeDir(), "boot.lock"), true)
}

// tryLockFile takes path's flock, exclusive or shared, without waiting.
func tryLockFile(path string, exclusive bool) (func(), bool) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if ok, _ := tryFlock(f, exclusive); !ok {
		f.Close()
		return nil, false
	}
	return func() { funlock(f); f.Close() }, true
}

// ThawMine thaws the simulators this process froze, for a graceful exit,
// all at once within ctx. No freeze starts after it, and one in flight rolls
// back.
func ThawMine(ctx context.Context) {
	exiting.Store(true)
	me := os.Getpid()
	var wg sync.WaitGroup
	for _, u := range frozenUDIDs() {
		if m, ok := readMarker(u); ok && m.Owner == me {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = thawSim(ctx, u, "exit", false)
			}()
		}
	}
	wg.Wait()
}

// SweepAtStart thaws what a server that died left frozen: markers whose
// owner is gone, and trees stopped with no marker. A marker whose owner
// still runs is that server's to thaw. One that does not parse names no
// owner, so it is tried here, and thawSim decides on the tree.
func SweepAtStart(ctx context.Context) {
	for _, u := range frozenUDIDs() {
		if m, ok := readMarker(u); ok && !pidAlive(m.Owner) {
			_ = thawSim(ctx, u, "owner-gone", false)
		}
	}
	SweepStopped(ctx)
}

// SweepStopped thaws each simulator whose launchd_sim is stopped with no
// marker and is the one a boot record in this freezeDir names. A freeze
// writes its marker before the first SIGSTOP, so such a tree is left over
// from a freeze that crashed. Any other stopped root is not this
// namespace's: a server with its own freezeDir, a debugger, or a person.
// Only the root decides: a stopped child under a running root may be
// someone's debugger.
func SweepStopped(ctx context.Context) {
	ps, err := psTable(ctx)
	if err != nil {
		return
	}
	for udid, root := range simRoots(ps) {
		if r, ok := readBootRecord(udid); !root.stopped() || !ok || !r.Slim || r.Root != root.pid || Paused(udid) {
			continue
		}
		unlock, err := lockSim(ctx, udid)
		if err != nil {
			continue
		}
		if !Paused(udid) {
			started := time.Now()
			n, _, err := contTree(ctx, udid, root.pid)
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

// SimulatorSetChangedAt is when a simulator was last created or deleted in the
// default device set, or zero when that can't be read. Each one is a directory
// there, so the parent's mtime moves with them. A boot or a rename doesn't
// move it.
func SimulatorSetChangedAt() time.Time {
	fi, err := os.Stat(deviceDir(""))
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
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
			goBG(func() { _ = thawSim(ctx, udid, "not-booted", false) })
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
func (s *Simulator) MarkUsed() { stampUsed(s.UDID()) }

// MarkHeld puts a hold that only this server can read, such as the
// hands-off mark, into every server's idle decision before the caller
// answers. It stamps the shared idle clock, then waits for a freeze or an
// idle shutdown already deciding: one holding the lock now either sees the
// stamp when it checks again or has finished by the time this returns, and
// a shutdown already reserved has ended. It neither wakes nor thaws.
func (s *Simulator) MarkHeld(ctx context.Context) error {
	udid := s.UDID()
	stampUsed(udid)
	unlock, err := lockSim(ctx, udid)
	if err != nil {
		return err
	}
	unlock()
	if stopping(udid) {
		unlock, err := lockFile(ctx, freezeFile(udid, ".stopping"), false, stopWait)
		if err != nil {
			return err
		}
		unlock()
	}
	return nil
}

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
	release, idleSec, ok, err := reserveStop(ctx, udid, c)
	unlock()
	if !ok || err != nil {
		return false, err
	}
	defer release()
	started := time.Now()
	err = s.Stop(context.WithValue(ctx, stopKey{}, udid))
	rec := map[string]any{"action": "shutdown", "target": s.ID(), "tookMs": time.Since(started).Milliseconds(), "idleSec": idleSec}
	if err != nil {
		rec["error"] = err.Error()
	}
	traceFreeze(withWait(rec, waited))
	return err == nil, err
}

// reserveStop decides an idle shutdown of udid under its lock and reserves
// it: until release runs, no server freezes udid and a use waits (wakeSim).
// A frozen udid is thawed first, since a shutdown hangs on a stopped tree.
// The hub read and the thaw take time, so the use, hold and caller checks
// run again once the reservation is held; a use after that waits for it.
func reserveStop(ctx context.Context, udid string, c freezeChecks) (release func(), idleSec int, ok bool, err error) {
	root, idleSec, ok, err := idleChecks(ctx, udid, c)
	if !ok || err != nil {
		return nil, 0, false, err
	}
	release, ok = tryLockFile(freezeFile(udid, ".stopping"), true)
	if !ok {
		return nil, 0, false, nil
	}
	if Paused(udid) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thawWithin)
		_, stale, err := contTree(rctx, udid, root.pid)
		cancel()
		if err != nil || stale {
			release()
			return nil, 0, false, err
		}
		os.Remove(freezeFile(udid, ".frozen"))
	}
	if freezeOf(udid).holds.Load() > 0 || freshFile(freezeFile(udid, ".used"), c.idle, time.Now()) || c.still != nil && !c.still() {
		release()
		return nil, 0, false, nil
	}
	// An outside shutdown and boot during the hub read leaves a launchd_sim
	// loupe did not boot, which the shutdown by UDID would stop.
	ps, err := psTable(ctx)
	if err != nil {
		release()
		return nil, 0, false, err
	}
	if now, ok := simRoot(ps, udid); !ok || now.pid != root.pid || !eligible(ps, udid) {
		release()
		return nil, 0, false, nil
	}
	return release, idleSec, true, nil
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
		out, err := simctlHubFlag(ctx, udid)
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
