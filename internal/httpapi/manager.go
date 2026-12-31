// Package httpapi exposes the target registry and streaming endpoint over HTTP.
package httpapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/target/ios"

	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/android/apksim"

	"github.com/bmcreations/loupe/internal/clipshare"
	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// idleGrace is how long a session with no viewers stays alive before it is
// torn down. Without it, a page refresh would cost a full scrcpy relaunch,
// which is the better part of a second on a real device. It is a var only so
// tests can shorten it before a manager starts.
var idleGrace = 15 * time.Second

// Manager owns the set of known targets and the sessions running against them.
type Manager struct {
	follow followChanges
	// onUnregister runs after UnregisterAs forgets a target (SetOnUnregister).
	onUnregister func(id string)
	trace        *trace.Writer

	mu sync.Mutex
	// opts is under mu because the settings API replaces it while sessions are
	// being opened. It is read into a local before Acquire drops the lock.
	opts target.Options
	// clientBufferMs is the jitter-buffer ceiling handed to each new session.
	// It is not a target.Option: it configures the browser, not the capture,
	// and target.Options is passed straight to the device launcher.
	clientBufferMs int
	humanHold      time.Duration
	// emulatorPause is how long a headless emulator goes unused before it is
	// paused, or 0 for never. See emupause.go.
	emulatorPause time.Duration
	// claimed reports whether a target has a live claim. Nil means none do.
	// A claimed emulator is never paused or shut down by the idle clock.
	claimed func(id string) bool
	// stopReserver reserves a target for a stop in the claims book every
	// server on the machine reads, so no claim is granted on it until the
	// returned release runs; see claimBook.reserveStop. Nil reserves nothing,
	// for a Manager with no claims. Called without mu held: the book's lock
	// comes after the Manager's, never before.
	stopReserver   func(id string) (release func(), err error)
	beforeIdleStop func(string) (func(), error)
	settingsReady  func(string)
	retrySettings  func() error
	// stopping reports whether a server on the machine, this one included,
	// holds a stop reservation on a target (claimBook.isStopping). Acquire
	// refuses to open one: another server's shutdown or delete arms no guard
	// in this Manager's shutAt. Nil means none is. Called without mu held,
	// since the book may wait on another server's claims lock.
	stopping func(id string) bool
	// rescanAVDs re-reads the AVD directory and registers any AVD not yet a
	// target, so one made by avdmanager or Android Studio appears without a
	// restart. Nil means no rescan. rescanAt throttles a lookup's rescan and
	// listRescanAt a listing's, apart, so the picker's poll never spends a
	// lookup's turn.
	rescanAVDs func()
	// rescanAPKSims lists apksim simulators not yet rows and reports whether
	// it added one, so a lookup finds one listed late. Nil means none.
	rescanAPKSims func(id string) bool
	// rescanGlos is the same for aglose apksim rows (gloshost.go).
	rescanGlos   func(id string) bool
	rescanAt     time.Time
	listRescanAt time.Time
	// avdScanDone is open while an AVD scan runs and closes when it ends, so
	// a lookup or listing arriving meanwhile waits for it rather than
	// answering without an AVD the scan is about to register. avdScanBy is
	// the throttle stamp that started it.
	avdScanDone chan struct{}
	avdScanBy   *time.Time
	// avdScanWaiters counts the callers waiting on an AVD scan, so a test
	// can see a second caller has joined one before it ends.
	avdScanWaiters atomic.Int32
	// rescanSims lists simctl and syncs the simulators, so one made by
	// `simctl create` is found before the next poll. Nil means no rescan.
	// simRescanAt throttles a lookup's rescan and simListRescanAt a
	// listing's, apart, so the picker's poll never spends a lookup's turn.
	// simSetChangedAt is when a simulator was last created or deleted, by
	// loupe or not. Nil or a zero time means unknown.
	rescanSims      func()
	simSetChangedAt func() time.Time
	simRescanAt     time.Time
	simListRescanAt time.Time
	// simScanDone is open while a simctl listing runs and closes when it
	// ends. Lookups and lists without a snapshot wait on it. Only one
	// rescan runs at a time (the 5s poll lists apart from them).
	// simScanBy is the throttle stamp that started it.
	simScanDone chan struct{}
	simScanBy   *time.Time
	// simScanWaiters counts the callers waiting on a simctl listing, so a
	// test can see a second caller has joined one before it ends.
	simScanWaiters atomic.Int32
	// emulatorShutdown is how long one goes unused before it is shut down,
	// or 0 for never.
	emulatorShutdown time.Duration
	// simulatorPause and simulatorShutdown are the same for simulators a
	// loupe server booted slim. See simpause.go.
	simulatorPause, simulatorShutdown time.Duration
	// handsOff reports whether the person marked a target hands off. Nil
	// means none is. A hands-off simulator is never frozen or shut down.
	handsOff func(id string) bool
	// iosSimcap is the simcap physical iPhones stream through, or "".
	iosSimcap string
	// xcrunner is the built XCUITest runner phones below iOS 27 take
	// touches through, or "".
	xcrunner string
	// simListedAt is when the simctl listing last applied began; see
	// SyncSimulatorsAt.
	simListedAt time.Time
	// adaptiveBitRate turns the per-session bitrate controller on. When it is
	// set, opts.BitRate is a ceiling the session may relaunch below rather than
	// the rate it holds for its whole life.
	adaptiveBitRate bool
	// simSlim is whether boots a simulator target starts are slim. Atomic
	// because a booting simulator reads it without m.mu.
	simSlim atomic.Bool
	targets map[string]target.Target
	// peerRows is the peers' own rows as last merged, ids already
	// namespaced. The PeerTargets in targets mirror it, and Targets lists it
	// as it is rather than recomputing it from anything local.
	peerRows []TargetInfo
	// peerDial opens a stream to a peer's target, set by SetPeers.
	peerDial target.PeerDialer
	// peerCall reaches a peer's HTTP routes, set by SetPeers.
	peerCall target.PeerCaller
	sessions map[string]*session.Session
	// overlays is what extensions have put over each target; see overlay.go.
	overlays *overlayStore
	reapers  map[string]*time.Timer

	// clipShare is the shared clipboard each local session feeds and is
	// written from, or nil. See clipshare_targets.go.
	clipShare *clipshare.Service
	// clipSent is the Seq of the newest shared value written to each
	// target's current session, so the fan-out and the on-open write never
	// send one value twice or an older one after it. Guarded by clipSentMu,
	// not m.mu: the writers run off m.mu.
	clipSentMu sync.Mutex
	clipSent   map[string]uint64

	// presence is adb's word for each device it tracks, or "missing" once adb
	// stops listing it. A target adb does not track -- synthetic, an AVD not
	// yet booted -- has no entry and is always available.
	presence map[string]string
	// missingAt is when each adb serial went missing, for the ones that are.
	missingAt map[string]time.Time
	// pendingSerials holds the emulator-* serials SyncDevices is keeping off
	// the list until they are known not to be droidsim, so each is logged once
	// on the way in and once on the way out.
	pendingSerials map[string]bool
	// lastErr is why the most recent Acquire of a target failed, cleared by
	// the next one that succeeds. A browser cannot read the 502 that carries
	// it: a WebSocket that fails before upgrading reports only that it closed,
	// so the client asks for it here instead.
	lastErr map[string]string
	// adbStates is adb's word for each serial in the latest SyncDevices
	// listing, replaced on each call, and adbSynced is when that was: zero
	// until the first one. checkUnready reads both.
	adbStates map[string]string
	adbSynced time.Time
	// adbDown is why adb is unreachable, or "" while it answers. While it is
	// set, every adb device and every AVD without a live session is
	// unavailable with that reason, rather than failing at the jar push or
	// trying to boot an AVD that is already running.
	adbDown string
	// shutAt is the reopen guard EndSession arms on each target. While the
	// shutdown or delete runs, and for shutDownGrace after it returns, Acquire
	// refuses the target: a viewer that never got the end message, or a stale
	// tab, would otherwise reconnect and boot the device again.
	shutAt map[string]endedAt
	// lifeBusy holds the targets with a shutdown or delete running, whether
	// a request or the idle check started it, so a second one answers 409
	// rather than racing the first.
	lifeBusy map[string]bool
	// lifeGens counts each target's lifeBegin calls, so a preview can tell
	// that a shutdown began and ended while it was not looking.
	lifeGens map[string]uint64
	// opening holds an apksim target's session open in flight, closed once
	// it is published or failed. An apksim engine serves one video stream,
	// and a second open closes the first one's encoder.
	opening map[string]chan struct{}
	// gone is when Unregister forgot each target. A listing or scan that began
	// before then still names the device, and must not register it again.
	gone map[string]time.Time
	// goneWhy is the reason a target left for, when it was not a delete: a
	// remote device that was released or expired. Pruned with gone.
	goneWhy map[string]string
}

// endedAt is one target's reopen guard. armed is EndSession's token, which
// ClearEnded and FinishEnded match so a request touches only its own guard.
// While pending the shutdown or delete is still running and the guard does
// not expire; FinishEnded sets at, from which shutDownGrace counts.
type endedAt struct {
	armed   time.Time
	at      time.Time
	reason  string
	pending bool
}

// refuses reports whether the guard still refuses an open at now.
func (e endedAt) refuses(now time.Time) bool {
	return e.pending || now.Sub(e.at) < shutDownGrace
}

// goneFor is how long Unregister's mark outlives the target. A simctl listing
// takes about 0.24s and an AVD scan less, so for those it only bounds the map.
// For that long Acquire also answers the id as deleted rather than unknown.
const goneFor = time.Minute

// shutDownGrace is how long a target shut down by EndSession refuses to open
// after the shutdown returns. A var so tests can shorten it.
var shutDownGrace = 10 * time.Second

// ErrJustShutDown is what Acquire returns for a target whose shutdown or
// delete is running or returned within shutDownGrace, or one shut down while
// this open was running. The
// handlers match it to close with the same reason the original close gave.
var ErrJustShutDown = errors.New("target was just shut down")

// refusedError is Acquire's refusal of a target EndSession just ended. It
// matches ErrJustShutDown and carries the reason EndSession was given
// ("shutDown" or "deleted"), so a reconnect hears what the original close said.
type refusedError struct {
	label, reason string
}

func (e *refusedError) Error() string   { return e.label + ": " + ErrJustShutDown.Error() }
func (e *refusedError) Is(t error) bool { return t == ErrJustShutDown }

// endedReason is the reason a refused Acquire carries, "shutDown" when err
// does not name one.
func endedReason(err error) string {
	var re *refusedError
	if errors.As(err, &re) && re.reason != "" {
		return re.reason
	}
	return "shutDown"
}

// NewManager builds an empty manager with the given default stream options.
func NewManager(opts target.Options) *Manager {
	return &Manager{
		opts:           opts,
		targets:        make(map[string]target.Target),
		sessions:       make(map[string]*session.Session),
		reapers:        make(map[string]*time.Timer),
		presence:       make(map[string]string),
		missingAt:      make(map[string]time.Time),
		pendingSerials: make(map[string]bool),
		lastErr:        make(map[string]string),
		adbStates:      make(map[string]string),
		shutAt:         make(map[string]endedAt),
		lifeBusy:       make(map[string]bool),
		lifeGens:       make(map[string]uint64),
		opening:        make(map[string]chan struct{}),
		gone:           make(map[string]time.Time),
		goneWhy:        make(map[string]string),
		overlays:       newOverlayStore(),
	}
}

// SetTrace attaches a trace writer so session termination is recorded. Without
// it a stream that ends on its own is indistinguishable in the trace from one
// that is merely quiet: every counter freezes either way.
func (m *Manager) SetTrace(tr *trace.Writer) { m.trace = tr }

// Options returns the stream options new sessions will be opened with.
func (m *Manager) Options() target.Options {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.opts
}

// SetOptions replaces the options new sessions will be opened with.
//
// Running sessions keep the options they were opened with. scrcpy takes its
// encoder settings at launch and offers no way to change them afterwards, so
// applying these to a live session would mean tearing it down and rebuilding
// it -- a visible interruption in exchange for a setting the user can get by
// reconnecting.
func (m *Manager) SetOptions(o target.Options) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts = o
}

// SetClientBuffer sets the jitter-buffer ceiling new sessions report to their
// viewers. Sessions already open keep the value they were built with, for the
// same reason SetOptions does: init is cached per session.
func (m *Manager) SetClientBuffer(ms int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clientBufferMs = ms
}

// SetHumanHold sets how long a viewer's last input holds new sessions'
// targets against agents. Sessions already open keep the hold they opened
// with, like SetClientBuffer.
func (m *Manager) SetHumanHold(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.humanHold = d
}

// SetSimulatorSlim sets whether boots a simulator target starts from now on
// are slim (target/simslim.go). A simulator already booted keeps the services
// it booted with until it next boots.
func (m *Manager) SetSimulatorSlim(on bool) { m.simSlim.Store(on) }

// SetAdaptiveBitRate turns the bitrate controller on or off for sessions
// opened from now on. Like the stream options it does not reach a session that
// is already running, which is why the settings API reports it as applying next
// session.
func (m *Manager) SetAdaptiveBitRate(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adaptiveBitRate = on
}

// AdaptiveBitRate reports whether new sessions run the bitrate controller.
func (m *Manager) AdaptiveBitRate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.adaptiveBitRate
}

// Register adds or replaces a target.
func (m *Manager) Register(t target.Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.targets[t.ID()] = t
	m.follow.notify()
}

// SyncDevices brings the registered adb devices in line with what adb lists
// now. A new serial is registered through build; a known one whose state or
// model changed is rebuilt, since an android.Device keeps the state it was built
// with; one adb no longer lists is kept and marked "missing" rather than
// removed, so the picker can say where it went instead of it silently
// vanishing from under a viewer that had it selected. A loopback serial,
// localhost:<port>, is a tunnel's port rather than a device, and is dropped
// once it has been missing for lostTunnelFor: see dropLostTunnels.
//
// An emulator is the exception. One whose AVD has a target -- devices carry
// the name once android.AVDResolver has read it -- is that target running,
// not a device of its own, so it is attached to the AVD rather than listed
// twice. An AVD adb no longer lists has stopped, and is detached so the next
// Open boots it again.
//
// Every other emulator-* serial is listed only once it is known not to be a
// droidsim instance (android.AVDResolver fills in Class). One that a target
// of loupe's own started (android.SerialOwner) is handed to that target. Any
// other droidsim serial is dropped, and one not yet known is held as pending:
// no row at all, in any adb state, until it resolves. A device row already
// registered for such a serial, from a different emulator on a reused port,
// is removed. The count of serials held pending is returned, so the caller
// knows to try them again.
func (m *Manager) SyncDevices(devices []android.DeviceInfo, build func(android.DeviceInfo) target.Target) (pending int) {
	var stale []*session.Session
	defer func() {
		for _, s := range stale {
			_ = s.Close()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()

	avds := map[string]*android.Emulator{}
	// An emulator this server is booting shows up in adb before it can say
	// which AVD it is, so its serial is claimed by the port it was given.
	booting := map[string]*android.Emulator{}
	// A simulator this server started knows its serial before adb lists it.
	owners := map[string]android.SerialOwner{}
	for _, t := range m.targets {
		if e, ok := t.(*android.Emulator); ok {
			avds[e.AVD()] = e
			if s := e.BootingAs(); s != "" {
				booting[s] = e
			}
		}
		if o, ok := t.(android.SerialOwner); ok {
			if s := o.OwnedSerial(); s != "" {
				owners[s] = o
			}
		}
	}

	running := map[string]bool{}
	seen := map[string]bool{}
	listed := map[string]bool{}
	// Every serial's state is recorded first in the loop: one a simulator of
	// loupe's owns, an attached AVD's that went offline and a pending one each
	// end in `continue`, and checkUnready needs their states too.
	m.adbStates = make(map[string]string, len(devices))
	m.adbSynced = time.Now()
	for _, d := range devices {
		listed[d.Serial] = true
		m.adbStates[d.Serial] = d.State
		if o := owners[d.Serial]; o != nil {
			m.dropSerialRow(d.Serial, &stale)
			m.settlePending(d.Serial, "loupe's own simulator")
			o.SyncSerial(d, true)
			continue
		}
		e := avds[d.AVD]
		if e == nil {
			e = booting[d.Serial]
		}
		if e != nil {
			m.settlePending(d.Serial, "avd:"+e.AVD())
			running[e.AVD()] = true
			if d.Ready() && d.AVD == e.AVD() {
				was := e.Serial()
				e.Attach(d)
				if was != d.Serial {
					m.traceAVD(e, "running", d.Serial)
					// An error about the emulator that was there before
					// is not about this one.
					delete(m.lastErr, e.ID())
				}
			}
			// A serial target from before its name was known.
			if cur, ok := m.targets[d.Serial]; ok && isADB(cur) {
				delete(m.targets, d.Serial)
				m.follow.notify()
				delete(m.presence, d.Serial)
				delete(m.missingAt, d.Serial)
			}
			continue
		}
		// A named AVD with no target of its own is listed as a device, as it
		// always was; only an emulator nothing has named is held.
		if d.Emulator && d.AVD == "" {
			switch d.Class {
			case android.EmulatorDroidsim:
				m.dropSerialRow(d.Serial, &stale)
				m.settlePending(d.Serial, "a droidsim instance loupe did not start; not listed")
				continue
			case android.EmulatorOther:
				m.settlePending(d.Serial, "another device")
			default:
				m.dropSerialRow(d.Serial, &stale)
				m.holdPending(d)
				pending++
				continue
			}
		}
		// A remote device this server just released stays in adb's list
		// until its tunnel closes; do not bring its row back.
		if _, ok := m.targets[d.Serial]; !ok {
			if at, gone := m.gone[d.Serial]; gone && time.Since(at) < goneFor {
				continue
			}
		}
		seen[d.Serial] = true
		switch cur, ok := m.targets[d.Serial]; {
		case !ok:
			m.targets[d.Serial] = build(d)
		case isADB(cur) && cur.(*android.Device).Info() != d:
			m.targets[d.Serial] = build(d)
		}
		m.setPresence(d.Serial, d.State)
	}
	for id, t := range m.targets {
		if isADB(t) && !seen[id] {
			m.setPresence(id, "missing")
		}
	}
	for name, e := range avds {
		if !running[name] && e.Serial() != "" {
			m.traceAVD(e, "stopped", e.Serial())
			e.Detach()
			delete(m.lastErr, e.ID())
		}
	}
	for s, o := range owners {
		if !listed[s] {
			o.SyncSerial(android.DeviceInfo{Serial: s}, false)
		}
	}
	for s := range m.pendingSerials {
		if !listed[s] {
			fmt.Printf("target: %s left adb while pending\n", s)
			delete(m.pendingSerials, s)
		}
	}
	return pending
}

// holdPending records an emulator serial nothing has classified yet, logging
// it the first time. Called with mu held.
func (m *Manager) holdPending(d android.DeviceInfo) {
	if m.pendingSerials[d.Serial] {
		return
	}
	m.pendingSerials[d.Serial] = true
	fmt.Printf("target: %s pending (adb state %q): not yet known as an AVD, a droidsim instance or another device; not listed until it is\n", d.Serial, d.State)
	m.trace.Record(map[string]any{"kind": "target-state", "target": d.Serial, "state": "pending", "adb": d.State})
}

// settlePending logs a pending serial resolving, once. Called with mu held.
func (m *Manager) settlePending(serial, as string) {
	if !m.pendingSerials[serial] {
		return
	}
	delete(m.pendingSerials, serial)
	fmt.Printf("target: %s resolved as %s\n", serial, as)
	m.trace.Record(map[string]any{"kind": "target-state", "target": serial, "state": "resolved", "as": as})
}

// dropSerialRow removes the device row registered for serial, if there is
// one, because the serial now belongs to something that is not that device:
// an emulator on a reused port that is droidsim or not yet known. A viewer
// still streaming it is ended once mu is released. Called with mu held.
func (m *Manager) dropSerialRow(serial string, stale *[]*session.Session) {
	cur, ok := m.targets[serial]
	if !ok || !isADB(cur) {
		return
	}
	delete(m.targets, serial)
	m.follow.notify()
	delete(m.presence, serial)
	delete(m.missingAt, serial)
	if s, live := m.sessions[serial]; live {
		delete(m.sessions, serial)
		*stale = append(*stale, s)
	}
	fmt.Printf("target: %s no longer listed as a device: the serial now belongs to another emulator\n", serial)
}

// SyncSimulators brings the registered iOS simulators in line with a simctl
// listing. A new one is registered; a known one takes the fresh listing, so
// "Boots on open" follows a simulator booted or shut down from Xcode. One
// simctl no longer lists has been deleted and is dropped. A deleted simulator
// never comes back, and test runs create and delete them all day. One still
// being watched is kept and marked missing, so its viewer can say where it
// went, and is dropped by the first listing after its session ends.
func (m *Manager) SyncSimulators(sims []ios.SimInfo, simcap string) {
	m.SyncSimulatorsAt(time.Now(), sims, simcap)
}

// SyncSimulatorsAt is SyncSimulators for a listing whose simctl call began at
// listedAt. A listing that began before the one last applied is dropped: the
// 5s poll can start before `simctl create` returns and apply after the
// creator's own sync, and would mark the new simulator missing until the next
// poll.
func (m *Manager) SyncSimulatorsAt(listedAt time.Time, sims []ios.SimInfo, simcap string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if listedAt.Before(m.simListedAt) {
		return
	}
	first := m.simListedAt.IsZero()
	m.simListedAt = listedAt
	arrivedUp := false

	seen := map[string]bool{}
	for _, info := range sims {
		id := ios.SimulatorID(info.UDID)
		if at, ok := m.gone[id]; ok && !listedAt.After(at) {
			// Deleted after this listing began: simctl had not yet dropped it.
			continue
		}
		seen[id] = true
		if cur, ok := m.targets[id].(*ios.Simulator); ok {
			if was := cur.Info(); was.State != info.State {
				m.follow.notify()
				m.trace.Record(map[string]any{
					"kind": "target-state", "target": id, "state": info.State, "was": was.State,
				})
			}
			cur.UpdateListed(info, listedAt)
		} else {
			sim := ios.NewSimulator(info, simcap)
			sim.SetBootHooks(m.simSlim.Load, func(r map[string]any) { m.trace.Record(r) })
			m.targets[id] = sim
			// Booted outside loupe since the last listing: a boot beside a
			// frozen simulator stalls, so thaw them. The first listing
			// finds every simulator already up, and thaws nothing.
			arrivedUp = arrivedUp || !first && (info.State == "Booting" || info.State == "Booted")
		}
		m.setPresence(id, "device")
	}
	if arrivedUp && ios.AnyFrozen() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), pauseBudget)
			defer cancel()
			ios.ThawAll(ctx, "outside-boot")
		}()
	}
	for id, t := range m.targets {
		if _, ok := t.(*ios.Simulator); !ok || seen[id] {
			continue
		}
		if _, live := m.sessions[id]; live {
			m.setPresence(id, "missing")
			continue
		}
		// Deleted or gone without loupe, or a listing missed it. Nothing
		// holds this object after the delete, so its input helper goes
		// now; the freeze files go only once that is shown safe.
		sim := t.(*ios.Simulator)
		go func() {
			sim.Drop()
			ios.ForgetDeleted(context.Background(), sim.UDID(), listedAt)
		}()
		delete(m.targets, id)
		m.follow.notify()
		delete(m.presence, id)
		delete(m.lastErr, id)
		delete(m.shutAt, id)
		m.gone[id] = time.Now()
	}
	// Simulator.app and Device Hub may show any simulator, frozen ones
	// included, so either one's start thaws them. The process table is read
	// only while one is frozen.
	if ios.AnyFrozen() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), pauseBudget)
			defer cancel()
			if app := ios.ViewerApp(ctx); app != "" {
				ios.ThawAll(ctx, app)
			}
		}()
	}
}

// SetIOSSimcap names the simcap that streams physical iPhones, for devices
// already listed and those to come.
func (m *Manager) SetIOSSimcap(bin string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.iosSimcap = bin
	for _, t := range m.targets {
		if d, ok := t.(*ios.Device); ok {
			d.SetSimcap(bin)
		}
	}
}

// SetXCRunner names the built XCUITest runner's products directory, for
// devices already listed and those to come.
func (m *Manager) SetXCRunner(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.xcrunner = dir
	for _, t := range m.targets {
		if d, ok := t.(*ios.Device); ok {
			d.SetXCRunner(dir)
		}
	}
}

// SyncIOSDevices brings the registered physical iOS devices in line with a
// devicectl listing. devicectl keeps a paired device listed while the Mac
// cannot reach it, so presence is "device" while it has a transport and
// "offline" while it does not, and a device it stops listing, unpaired, is
// kept and marked missing. A change of transport, cable to Wi-Fi or back, is
// traced, since it changes what the device can carry.
func (m *Manager) SyncIOSDevices(devs []ios.DeviceInfo) {
	var stale []*session.Session
	defer func() {
		for _, s := range stale {
			_ = s.Close()
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()

	seen := map[string]bool{}
	for _, info := range devs {
		id := ios.DeviceID(info)
		seen[id] = true
		if cur, ok := m.targets[id].(*ios.Device); ok {
			was := cur.Info()
			if was.Transport != info.Transport || was.OSVersion != info.OSVersion {
				m.follow.notify()
			}
			if was.Transport != info.Transport {
				m.trace.Record(map[string]any{
					"kind": "target-state", "target": id, "transport": info.Transport, "was": was.Transport,
				})
			}
			if m.presence[id] == "missing" || (!was.Reachable() && info.Reachable()) {
				cur.ClearAppFileFailures()
			}
			cur.Update(info)
		} else {
			d := ios.NewDevice(info)
			d.SetSimcap(m.iosSimcap)
			d.SetXCRunner(m.xcrunner)
			m.targets[id] = d
		}
		state := "offline"
		if info.Reachable() {
			state = "device"
		}
		// A phone back from offline is on a new tunnel address. simcap stays
		// bound to the old one and waits on a socket nothing reaches, so the
		// viewers see the last picture forever. Closing the stream makes them
		// reconnect, and that opens simcap on the tunnel that exists now.
		if was, known := m.presence[id]; known && was != "device" && state == "device" {
			if s, live := m.sessions[id]; live {
				delete(m.sessions, id)
				stale = append(stale, s)
				fmt.Printf("target: %s is back; reopening its stream on the new connection\n", id)
			}
		}
		m.setPresence(id, state)
	}
	for id, t := range m.targets {
		if d, ok := t.(*ios.Device); ok && !seen[id] {
			d.CloseAppFiles()
			m.setPresence(id, "missing")
		}
	}
}

// traceAVD records an AVD starting or stopping. It is not presence: an AVD
// that is not running is still available, since opening it boots it.
func (m *Manager) traceAVD(e *android.Emulator, state, serial string) {
	m.follow.notify()
	fmt.Printf("target: %s is %s as %s\n", e.ID(), state, serial)
	m.trace.Record(map[string]any{
		"kind": "target-state", "target": e.ID(), "state": state, "serial": serial,
	})
}

// canonical maps a requested id to a registered one. An AVD's running serial
// is accepted for the AVD, so an agent or a bookmark that named
// emulator-5554 before AVDs had ids of their own still reaches it. Called
// with mu held.
func (m *Manager) canonical(id string) string {
	if _, ok := m.targets[id]; ok {
		return id
	}
	for _, t := range m.targets {
		if e, ok := t.(*android.Emulator); ok && e.Serial() == id {
			return e.ID()
		}
	}
	return id
}

func isADB(t target.Target) bool {
	_, ok := t.(*android.Device)
	return ok
}

// lostTunnelFor is how long a loopback adb serial stays listed as missing
// before dropLostTunnels forgets it.
const lostTunnelFor = time.Minute

// isLoopbackSerial reports whether an adb serial is a TCP port on this Mac,
// localhost:<port> or 127.0.0.1:<port>. A tunnel puts those there: a
// Firebase device's connect daemon, an ssh forward. A tunnel that comes back
// comes back on a new port as a new serial, so the old one never returns.
func isLoopbackSerial(id string) bool {
	host, port, err := net.SplitHostPort(id)
	if err != nil {
		return false
	}
	if _, err := strconv.Atoi(port); err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// dropLostTunnels forgets each loopback adb serial missing since before
// now less lostTunnelFor. Kept as missing forever, every dropped Firebase
// tunnel would leave a dead row behind, and one loupe never hears of the
// release of a device another loupe reserved.
func (m *Manager) dropLostTunnels(now time.Time) {
	m.mu.Lock()
	var lost []string
	for id, at := range m.missingAt {
		if t, ok := m.targets[id]; ok && isADB(t) && isLoopbackSerial(id) && m.presence[id] == "missing" && now.Sub(at) >= lostTunnelFor {
			lost = append(lost, id)
		}
	}
	m.mu.Unlock()
	for _, id := range lost {
		m.trace.Record(map[string]any{"kind": "target-state", "target": id, "state": "dropped", "was": "missing"})
		fmt.Printf("target: %s dropped after %s missing\n", id, lostTunnelFor)
		m.UnregisterAs(id, "deleted")
	}
}

// Presence is adb's word for an adb serial: "device", "offline" and the
// like, "missing" once adb stops listing it, or "" when it is not a target
// adb tracks.
func (m *Manager) Presence(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.presence[id]
}

// setPresence records a device's state, tracing only a change. Called with mu
// held. A loopback serial going missing arms dropLostTunnels.
func (m *Manager) setPresence(id, state string) {
	was, known := m.presence[id]
	if known && was == state {
		return
	}
	m.presence[id] = state
	m.follow.notify()
	if state == "missing" {
		m.missingAt[id] = time.Now()
		if isLoopbackSerial(id) {
			time.AfterFunc(lostTunnelFor+time.Second, func() { m.dropLostTunnels(time.Now()) })
		}
	} else {
		delete(m.missingAt, id)
	}
	fmt.Printf("target: %s is %s\n", id, state)
	m.trace.Record(map[string]any{
		"kind": "target-state", "target": id, "state": state, "was": was,
	})
}

// clearLastErr forgets why the last open of id failed, for when that is no
// longer true: the target was shut down, booted, or changed state.
func (m *Manager) clearLastErr(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.lastErr, id)
}

// SetADBDown records that adb has stopped answering, and why, or with "" that
// it answers again. A target already streaming keeps its session: the scrcpy
// server it runs has its own forwarded socket and does not need adb to go on.
func (m *Manager) SetADBDown(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if (m.adbDown == "") != (reason == "") {
		m.follow.notify()
	}
	m.adbDown = reason
}

// adbState is the state reported for a target adb cannot reach.
const adbState = "adbUnreachable"

// adbBlocked reports whether a target needs adb to open. Called with mu held.
func (m *Manager) adbBlocked(id string, t target.Target) bool {
	if m.adbDown == "" {
		return false
	}
	if _, live := m.sessions[id]; live {
		return false
	}
	_, emu := t.(*android.Emulator)
	return emu || isADB(t)
}

// unavailable explains why a target cannot be opened, or returns nil if it
// can. Called with mu held.
func (m *Manager) unavailable(id string, t target.Target) error {
	if m.adbBlocked(id, t) {
		return fmt.Errorf("adb is not responding, so %s cannot be opened (%s). loupe restarts the adb server if this lasts; `adb kill-server && adb start-server` on the Mac does it now", t.Label(), m.adbDown)
	}
	if _, peer := t.(*target.PeerTarget); peer {
		for _, row := range m.peerRows {
			if row.ID == id && !row.Available {
				return fmt.Errorf("%s is not available: %s", t.Label(), row.Reason)
			}
		}
		return nil
	}
	state, tracked := m.presence[id]
	if !tracked || state == "device" {
		return nil
	}
	if t.Kind() == target.KindIOSDevice {
		switch state {
		case "missing":
			return fmt.Errorf("%s is no longer paired with this Mac: devicectl no longer lists it", t.Label())
		default:
			return fmt.Errorf("%s is paired but this Mac cannot reach it: plug it in, or bring it onto the same network", t.Label())
		}
	}
	switch state {
	case "missing":
		if t.Kind() == target.KindSimulator {
			return fmt.Errorf("%s no longer exists: simctl no longer lists it", t.Label())
		}
		return fmt.Errorf("%s is not connected: adb no longer lists it", t.Label())
	case "unauthorized":
		return fmt.Errorf("%s has not authorized this computer: accept the USB debugging prompt on the device", t.Label())
	case "offline":
		return fmt.Errorf("%s is offline: adb can see it but cannot talk to it", t.Label())
	default:
		return fmt.Errorf("%s is in adb state %q, not ready to stream", t.Label(), state)
	}
}

// A reachable phone can still require a cable for video. Keep its OS and
// transport in the listing and leave non-streaming agent calls available.
func (row *TargetInfo) checkStream(t target.Target) {
	phone, ok := t.(*ios.Device)
	if !ok || !row.Available {
		return
	}
	info := phone.Info()
	major, _, _ := strings.Cut(info.OSVersion, ".")
	if v, err := strconv.Atoi(major); info.Transport == "localNetwork" && err == nil && v < 27 {
		row.Available = false
		row.Reason = ios.ErrIOSStreamNeedsCable.Error()
	}
}

// describeTimeout bounds how long a single target's Describe may take before
// its fields are simply omitted from the response. /api/targets is on the
// page-load path, and a device that is slow to answer getprop -- or an AVD
// that has not finished booting -- must not hold up every other target's
// listing.
//
// A package var, not a const, so a test can shrink it well below 2s and
// still assert real wall-clock timing without the test suite paying for a
// 2s sleep per case.
var describeTimeout = 2 * time.Second

// TargetInfo is the JSON shape returned by the targets endpoint. Description
// is embedded rather than nested so its fields (os, osVersion, apiLevel,
// form) sit at the top level of the JSON; a target that cannot describe
// itself, or has not yet, simply omits them rather than guessing.
type TargetInfo struct {
	// SaveSkipped explains why a successful shutdown skipped a snapshot.
	SaveSkipped string `json:"saveSkipped,omitempty"`
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	Active      bool   `json:"active"`
	// Profile is the device profile an apksim simulator was created with,
	// such as phone or tablet. Omitted for every other kind.
	Profile string `json:"profile,omitempty"`
	// Limitations lists what an agent cannot do on this target, as fixed
	// codes it can read before claiming it (an apksim simulator has no long
	// press or pinch, for one). Omitted when there are none.
	Limitations []string `json:"limitations,omitempty"`
	// BootsOnOpen is true for a registered AVD that ensureBooted has never
	// seen attached, so opening it will boot the emulator rather than join
	// something already running. Omitted (rather than false) for every target
	// that is not a target.Booter at all -- a device, a running emulator
	// already adopted as an android.Device, or synthetic -- since those never
	// boot anything on Open and "false" would otherwise be indistinguishable
	// from "not applicable".
	BootsOnOpen bool `json:"bootsOnOpen,omitempty"`
	// Serial is the adb serial a running AVD is attached as. A client that
	// saved the serial before AVDs had ids of their own matches on it.
	Serial string `json:"serial,omitempty"`
	// Headless is true for a running AVD whose emulator has no window on the
	// Mac, read from its qemu process, so it holds for one Android Studio
	// started too. Omitted for one with its window and for everything else.
	Headless bool `json:"headless,omitempty"`
	// Paused is true for a running AVD paused for being idle. The next open
	// or agent call resumes it.
	Paused bool `json:"paused,omitempty"`
	// StartSavedAt is when an AVD's start state was last saved on purpose
	// (shutdown with save=1), RFC 3339. Omitted when it boots from the
	// snapshot loupe took after its first boot.
	StartSavedAt string `json:"startSavedAt,omitempty"`
	// Server names the peer that owns the target. Omitted for this server's
	// own rows. On a peer's row, ID is "<server>/<owner's id>" and every
	// other field is the owner's, apart from Active and LastError, which
	// are about sessions on this server.
	Server string `json:"server,omitempty"`
	// Remote is set on a Firebase remote device loupe reserved, and on the
	// row that stands for one still being reserved (remote.go).
	Remote *RemoteInfo `json:"remote,omitempty"`
	// Cloud is set on any target owned by a cloud device provider
	// (Firebase, Revyl, AWS Device Farm, BrowserStack, Sauce Labs, Limrun,
	// Argent Cloud, ...), and on placeholder rows still starting.
	Cloud *cloud.Info `json:"cloud,omitempty"`
	target.Description

	// Available is false for a device adb cannot stream right now, and State
	// and Reason say why. State is adb's own word, or "missing".
	Available bool   `json:"available"`
	State     string `json:"state,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// LastError is why the last attempt to open this target failed, if it did.
	LastError string `json:"lastError,omitempty"`

	// Claim is the agent that has claimed this target, if one has.
	Claim *ClaimInfo `json:"claim,omitempty"`
	// HandsOff is true when the person has marked the target off limits to
	// every agent.
	HandsOff bool `json:"handsOff,omitempty"`
	// DrivenBy names the agent whose input last went through on this target,
	// for 10s after it did, whether or not a session is open.
	DrivenBy    string `json:"drivenBy,omitempty"`
	drivenSince time.Time
	// Waiting is an agent a person's hold is keeping off this target.
	Waiting *WaitingInfo `json:"waiting,omitempty"`
	// Refused is the last agent refused on this target, for a minute.
	Refused *RefusedInfo `json:"refused,omitempty"`
}

// Targets lists everything registered, marking which already have a session.
//
// Describing each target costs an adb call, so it happens outside m.mu and in
// parallel across targets -- collecting the snapshot under the lock and then
// releasing it before any of that work starts, so a slow device cannot block
// a concurrent Acquire or a second call to Targets. A target that only
// implements target.Target, not target.Describer (there are none today, but
// nothing requires there to be), is listed with its Description fields
// omitted rather than skipped.
//
// The order is fixed -- devices, then physical iOS devices, then emulators,
// then simulators, then the pattern, each by ID -- because a client polling the list reads a new order as a changed list
// and rebuilds a picker the viewer may have open.
func (m *Manager) Targets(ctx context.Context) []TargetInfo {
	return m.targetRows(ctx, true)
}

// LocalTargets is Targets without the peers' rows: what GET /api/targets
// answers a hub that polls it with ?local=1, so two servers that peer with
// each other list one another's devices once.
func (m *Manager) LocalTargets(ctx context.Context) []TargetInfo {
	return m.targetRows(ctx, false)
}

func (m *Manager) targetRows(ctx context.Context, withPeers bool) []TargetInfo {
	m.mu.Lock()
	out := make([]TargetInfo, 0, len(m.targets))
	for id, t := range m.targets {
		// A peer's row is the owner's, listed below; nothing here that reads
		// local adb, qemu or simctl state applies to it.
		if _, peer := t.(*target.PeerTarget); peer {
			continue
		}
		_, active := m.sessions[id]
		info := TargetInfo{
			ID:        id,
			Kind:      string(t.Kind()),
			Label:     t.Label(),
			Active:    active,
			Available: true,
			State:     m.presence[id],
			LastError: m.lastErr[id],
		}
		if m.adbBlocked(id, t) {
			info.State = adbState
		}
		if err := m.unavailable(id, t); err != nil {
			info.Available = false
			info.Reason = err.Error()
		}
		if b, ok := t.(target.Booter); ok {
			info.BootsOnOpen = b.BootsOnOpen()
		}
		if ss, ok := t.(target.StartStater); ok {
			if at := ss.StartSavedAt(); !at.IsZero() {
				info.StartSavedAt = at.UTC().Format(time.RFC3339)
			}
		}
		if e, ok := t.(*android.Emulator); ok {
			info.Serial = e.Serial()
			// Available stays true: the picker's Shut Down is how the
			// person gets out of it. Not when adb itself is down, which is
			// the better explanation.
			if info.Reason == "" {
				info.Reason = e.UnreadyNote(time.Now())
			}
		}
		if a, ok := t.(*apksim.Target); ok {
			info.Profile = a.Profile()
			info.Limitations = a.Limitations()
			info.Serial = a.Serial()
			if info.LastError == "" {
				info.LastError = a.LastError()
			}
		}
		if g, ok := t.(*apksim.GlosTarget); ok {
			info.Limitations = g.Limitations()
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b TargetInfo) int {
		return cmp.Or(
			cmp.Compare(kindRank(a.Kind), kindRank(b.Kind)),
			simulatorOrder(a, b),
			cmp.Compare(a.ID, b.ID),
		)
	})
	targets := make(map[string]target.Target, len(m.targets))
	for id, t := range m.targets {
		targets[id] = t
	}
	var peers []TargetInfo
	if withPeers {
		peers = m.peerRowsLocked()
	}
	m.mu.Unlock()

	m.markHeadless(ctx, out, targets)

	var wg sync.WaitGroup
	for i := range out {
		// A device adb no longer lists would only spend describeTimeout
		// failing to answer getprop.
		if !out[i].Available {
			continue
		}
		d, ok := targets[out[i].ID].(target.Describer)
		if !ok {
			continue
		}
		wg.Add(1)
		go func(i int, d target.Describer) {
			defer wg.Done()
			dctx, cancel := context.WithTimeout(ctx, describeTimeout)
			defer cancel()
			desc, err := d.Describe(dctx)
			if err != nil {
				return
			}
			out[i].Description = desc
		}(i, d)
	}
	wg.Wait()

	// After Describe, which is what asks the console about an emulator a
	// previous process paused.
	for i := range out {
		out[i].checkStream(targets[out[i].ID])
		if e, ok := targets[out[i].ID].(*android.Emulator); ok && !out[i].BootsOnOpen {
			out[i].Paused = e.Paused()
		}
		// One stat each: a listing must not wake a frozen simulator.
		if sim, ok := targets[out[i].ID].(*ios.Simulator); ok {
			out[i].Paused = sim.Paused()
		}
	}
	// After the local rows and not sorted in with them: a peer's rows keep
	// the order the owner listed them in, grouped by server, so a poll that
	// changes nothing does not reorder a picker the viewer has open.
	return append(out, peers...)
}

// peerRowsLocked copies the peers' rows with this hub's own view of them: a
// session is open on the hub, and the hub's last failed open. The owner's
// availability, state, claim and hands-off stand as it reported them.
// m.mu must be held.
func (m *Manager) peerRowsLocked() []TargetInfo {
	out := make([]TargetInfo, len(m.peerRows))
	for i, row := range m.peerRows {
		_, row.Active = m.sessions[row.ID]
		row.LastError = m.lastErr[row.ID]
		out[i] = row
	}
	return out
}

// peerTarget reports whether id is a peer's target.
func (m *Manager) peerTarget(id string) (*target.PeerTarget, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pt, ok := m.targets[id].(*target.PeerTarget)
	return pt, ok
}

// SetPeerCaller sets how a PeerTarget calls the owner's HTTP routes. Call it
// before SetPeerRows, like SetPeerDialer.
func (m *Manager) SetPeerCaller(c target.PeerCaller) {
	m.mu.Lock()
	m.peerCall = c
	m.mu.Unlock()
}

// SetPeerDialer sets how a PeerTarget opens its stream. Call it before
// SetPeerRows: targets registered earlier keep the dialer they were made with.
func (m *Manager) SetPeerDialer(d target.PeerDialer) {
	m.mu.Lock()
	m.peerDial = d
	m.mu.Unlock()
}

// SetPeerRows replaces the peers' rows with rows, whose ids are already
// "<server>/<owner id>", and registers a PeerTarget for each so the handlers'
// s.mgr.Target(id) resolves it. A row that has gone ends its session and is
// forgotten like a deleted device, so a viewer is told rather than left on a
// dead stream.
func (m *Manager) SetPeerRows(rows []TargetInfo) {
	want := make(map[string]TargetInfo, len(rows))
	for _, r := range rows {
		want[r.ID] = r
	}
	m.mu.Lock()
	next := slices.Clone(rows)
	m.followPeers(next)
	m.peerRows = next
	for _, r := range rows {
		owner := strings.TrimPrefix(r.ID, r.Server+"/")
		if cur, ok := m.targets[r.ID].(*target.PeerTarget); ok && cur.Kind() == target.Kind(r.Kind) && cur.Label() == r.Label {
			continue
		}
		m.targets[r.ID] = target.NewPeerTarget(r.Server, owner, target.Kind(r.Kind), r.Label, m.peerDial, m.peerCall)
		delete(m.gone, r.ID)
	}
	var gone []string
	for id, t := range m.targets {
		if _, peer := t.(*target.PeerTarget); !peer {
			continue
		}
		if _, ok := want[id]; !ok {
			gone = append(gone, id)
		}
	}
	m.mu.Unlock()
	for _, id := range gone {
		m.Unregister(id)
	}
}

// UpdatePeerRow replaces one cached peer target row in place when a forwarded
// lifecycle call (boot or shutdown) returns a fresh TargetInfo from the owner,
// so reads and immediate follow-up actions do not see a stale BootsOnOpen or
// state while the asynchronous peer poll catches up.
func (m *Manager) UpdatePeerRow(row TargetInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.peerRows {
		if m.peerRows[i].ID == row.ID {
			if updateFollowPeer(&row, m.peerRows[i], time.Now()) {
				m.follow.notify()
			}
			m.peerRows[i] = row
			return
		}
	}
}

// markHeadless sets Headless on each running AVD whose emulator has no
// window. It reads the process table once, and only when an AVD is running.
func (m *Manager) markHeadless(ctx context.Context, out []TargetInfo, targets map[string]target.Target) {
	var running []int
	for i := range out {
		if _, ok := targets[out[i].ID].(*android.Emulator); ok && !out[i].BootsOnOpen {
			running = append(running, i)
		}
	}
	if len(running) == 0 {
		return
	}
	headless := headlessAVDs(ctx)
	for _, i := range running {
		e := targets[out[i].ID].(*android.Emulator)
		out[i].Headless = headless[e.AVD()]
	}
}

// headlessAVDs is a var so a test can say which AVDs run headless.
var headlessAVDs = android.HeadlessAVDs

// simulatorOrder puts running simulators first, then sorts by name. Their ids
// are UDIDs, so ordering by id alone would scatter a dozen iPhones at random.
func simulatorOrder(a, b TargetInfo) int {
	if target.Kind(a.Kind) != target.KindSimulator || target.Kind(b.Kind) != target.KindSimulator {
		return 0
	}
	boot := func(t TargetInfo) int {
		if t.BootsOnOpen {
			return 1
		}
		return 0
	}
	return cmp.Or(cmp.Compare(boot(a), boot(b)), cmp.Compare(a.Label, b.Label))
}

func kindRank(k string) int {
	switch target.Kind(k) {
	case target.KindDevice:
		return 0
	case target.KindIOSDevice:
		return 1
	case target.KindEmulator, target.KindAPKSim:
		return 2
	case target.KindSimulator:
		return 3
	case target.KindCloud, target.KindRevyl:
		return 4
	default:
		return 5
	}
}

// AllStats returns the live counters for every running session.
func (m *Manager) AllStats() []map[string]any {
	m.mu.Lock()
	sessions := make([]*session.Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()

	out := make([]map[string]any, 0, len(sessions))
	for _, s := range sessions {
		st := s.Stats()
		if cs := s.ClientStats(); cs != nil {
			st["client"] = cs
		}
		out = append(out, st)
	}
	return out
}

// Acquire returns the session for a target, starting one if needed. Every
// successful Acquire must be paired with a Release.
func (m *Manager) Acquire(ctx context.Context, targetID string) (*session.Session, error) {
	m.mu.Lock()
	targetID = m.canonical(targetID)
	if stopping := m.stopping; stopping != nil {
		if t, ok := m.targets[targetID]; ok {
			label := t.Label()
			m.mu.Unlock()
			// A shutdown or delete through another server on the machine arms
			// no guard here, only its reservation in the claims file. Refused
			// before reusing a live session or cancelling its reaper, so no
			// viewer or recording joins a stream about to go, nor boots the
			// target under the stop. Asked with m.mu released: the book can
			// wait on another server's claims lock.
			if stopping(targetID) {
				return nil, &refusedError{label, "shutDown"}
			}
			m.mu.Lock()
			targetID = m.canonical(targetID)
		}
	}

	// A pending teardown means a viewer left moments ago. Cancel it: this is
	// the page-refresh case, and reusing the live session makes the reload
	// near-instant.
	if timer, ok := m.reapers[targetID]; ok {
		timer.Stop()
		delete(m.reapers, targetID)
	}

	if s, ok := m.sessions[targetID]; ok {
		select {
		case <-s.Done():
			// Session died since it was created; fall through and rebuild it.
			delete(m.sessions, targetID)
		default:
			m.mu.Unlock()
			return s, nil
		}
	}

	t, ok := m.targets[targetID]
	if !ok {
		err := m.unknownLocked(targetID)
		m.mu.Unlock()
		return nil, err
	}
	if ended, ok := m.shutAt[targetID]; ok {
		if ended.refuses(time.Now()) {
			m.mu.Unlock()
			return nil, &refusedError{t.Label(), ended.reason}
		}
		delete(m.shutAt, targetID)
	}
	// Fail here rather than in adb: a device adb has stopped listing fails at
	// the jar push with "failed to get feature set", which is true and says
	// nothing about what to do.
	if err := m.unavailable(targetID, t); err != nil {
		m.lastErr[targetID] = err.Error()
		m.mu.Unlock()
		return nil, err
	}
	opts := m.opts
	clientBuf := m.clientBufferMs
	humanHold := m.humanHold
	adaptive := m.adaptiveBitRate
	share := m.clipShare
	// A relaunch would reconnect to the owner and wait for a keyframe, and
	// the owner's own controller already adapts to the link it can see.
	_, isPeer := t.(*target.PeerTarget)
	if isPeer {
		adaptive = false
	}
	if !isPeer && strings.HasPrefix(targetID, apksim.Prefix) {
		// Wait out an open already under way, then take what it published.
		if ch, ok := m.opening[targetID]; ok {
			m.mu.Unlock()
			select {
			case <-ch:
				return m.Acquire(ctx, targetID)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		m.opening[targetID] = ch
		defer func() {
			m.mu.Lock()
			delete(m.opening, targetID)
			m.mu.Unlock()
			close(ch)
		}()
	}
	ready := m.settingsReady
	m.mu.Unlock()
	began := time.Now()

	// Open outside the lock: launching scrcpy takes hundreds of milliseconds
	// and must not block the targets listing or other sessions.
	var finishBoot func()
	if b, ok := t.(target.Booter); ok && b.BootsOnOpen() {
		finishBoot = m.follow.boot(targetID, inputCaller{}, began)
	}
	s, err := session.Open(ctx, targetID, t, opts)
	if finishBoot != nil {
		finishBoot()
	}
	m.mu.Lock()
	if err != nil {
		var ended *peer.StreamEndedError
		if isPeer && errors.As(err, &ended) && (ended.Reason == "shutDown" || ended.Reason == "deleted") {
			m.mu.Unlock()
			return nil, &refusedError{t.Label(), ended.Reason}
		}
		// A caller that went away says nothing about the target. The test
		// is the context, not err: a boot's error is flattened to text and
		// no longer wraps context.Canceled. A boot that ran out of its
		// budget (a deadline) is still recorded.
		if !errors.Is(ctx.Err(), context.Canceled) {
			m.lastErr[targetID] = err.Error()
		}
	} else {
		delete(m.lastErr, targetID)
	}
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ready != nil {
		ready(targetID)
	}
	// Before publishing, so no viewer can join and cache init without it.
	s.SetClientBuffer(clientBuf)
	if humanHold > 0 {
		s.SetHumanHold(humanHold)
	}
	// One record per change of hold or of agent state, never one per touch:
	// a finger dragging only refreshes a timestamp inside the arbiter, so
	// the fsync Record makes lands on a viewer's read loop only for the
	// first touch after the hold lapsed. Recorded in place rather than from
	// a goroutine, because Record stamps "t" and a goroutine could reorder
	// a driving/waiting pair.
	s.SetControlObserver(func(c session.ControlChange) {
		rec := map[string]any{"kind": "control", "target": targetID}
		if c.State != "" {
			rec["state"] = c.State
			rec["viewer"] = c.Viewer
			if c.State == "free" {
				rec["heldMs"] = c.HeldMs
			}
		} else {
			rec["state"] = c.Agent
			if c.AgentName != "" {
				rec["agent"] = c.AgentName
			}
		}
		m.trace.Record(rec)
	})

	// The resize and event observers go on here too, before the session is
	// published to m.sessions and before m.mu is even taken for that -- not
	// after, the way they used to be. A viewer cannot join before Acquire
	// returns this session to its caller, so the old position was not racing
	// a viewer; it was racing the pump goroutine session.Open above already
	// started, which can call onResize before anything here has set it.
	// Moving the calls earlier narrows that window but does not close it:
	// closing it needs the observer passed into Open itself, which is a wider
	// change than this task makes. This is the earliest point available
	// without it.
	s.SetResizeObserver(func(oldW, oldH, newW, newH int) {
		m.trace.Record(map[string]any{
			"kind":   "resize",
			"target": targetID,
			"from":   strconv.Itoa(oldW) + "x" + strconv.Itoa(oldH),
			"to":     strconv.Itoa(newW) + "x" + strconv.Itoa(newH),
		})
	})

	s.SetLiftObserver(func(viewer uint64, n int) {
		m.trace.Record(map[string]any{
			"kind":     "touch",
			"target":   targetID,
			"action":   "lifted",
			"viewer":   viewer,
			"pointers": n,
		})
	})

	s.SetClipboardObserver(func(runes, viewers int) {
		m.trace.Record(map[string]any{
			"kind":    "clipboard",
			"target":  targetID,
			"from":    "device",
			"textLen": runes,
			"viewers": viewers,
		})
	})
	// A peer's copies reach this server through its own shared clipboard,
	// not through the relay.
	if share != nil && !isPeer {
		s.SetClipboardSink(func(text string) {
			share.Publish(clipshare.Value{Text: text, Origin: clipOrigin(targetID)})
		})
	}

	// PublishEvent's observer runs synchronously on whichever viewer's read
	// loop published the event, and m.trace.Record fsyncs. Recording directly
	// there would make every viewer's touch wait on a disk write, so the
	// callback only ever hands the event to a buffered channel; one goroutine
	// drains it and does the actual, slower Record call. eventDrops counts
	// what the buffer could not hold when the drain goroutine falls behind --
	// traced on stream-end rather than silently discarded, because a channel
	// that is comfortably keeping up looks identical to one about to
	// overflow if nothing is counting drops.
	//
	// s.Done() closing does not mean events have stopped: a viewer's own
	// teardown (RemoveViewer's trailing-scroll flush, for one) can still call
	// PublishEvent after the stream has ended. So closing is a two-step
	// handoff rather than the goroutine simply returning: on Done it drains
	// whatever is already buffered non-blockingly, then flips eventClosed,
	// after which the observer counts every further call as a drop instead of
	// writing into a channel nothing will ever read again. eventClosed and the
	// observer's check-and-send are both under eventMu so the two goroutines
	// cannot race past each other -- either the send is ordered before the
	// drain sees it, or the closed flag is ordered before the observer's
	// check, never neither.
	eventCh := make(chan session.Event, 256)
	var eventDrops atomic.Uint64
	var eventMu sync.Mutex
	eventClosed := false
	eventDrainDone := make(chan struct{})
	go func() {
		defer close(eventDrainDone)
		recordEvent := func(e session.Event) {
			m.trace.Record(map[string]any{
				"kind":   "event",
				"target": targetID,
				"event":  e,
			})
		}
		for {
			select {
			case e := <-eventCh:
				recordEvent(e)
			case <-s.Done():
				eventMu.Lock()
				eventClosed = true
				eventMu.Unlock()
				// Drain what was already queued before the flag flipped.
				// Nothing new can arrive in the channel after this point,
				// since the observer now routes straight to eventDrops.
				for {
					select {
					case e := <-eventCh:
						recordEvent(e)
					default:
						return
					}
				}
			}
		}
	}()
	s.SetEventObserver(func(e session.Event) {
		eventMu.Lock()
		defer eventMu.Unlock()
		if eventClosed {
			eventDrops.Add(1)
			return
		}
		select {
		case eventCh <- e:
		default:
			eventDrops.Add(1)
		}
	})

	m.mu.Lock()
	// Unregister may have removed the target while it opened: publishing the
	// session would leave one nothing can reach or end.
	if _, ok := m.targets[targetID]; !ok {
		err := m.unknownLocked(targetID)
		m.mu.Unlock()
		_ = s.Close()
		return nil, err
	}
	// A shut down that landed while Open ran found no session to end.
	if ended, ok := m.shutAt[targetID]; ok && (ended.pending || ended.at.After(began)) {
		m.mu.Unlock()
		_ = s.Close()
		return nil, &refusedError{t.Label(), ended.reason}
	}
	// Another request may have won the race while we were opening.
	if existing, ok := m.sessions[targetID]; ok {
		m.mu.Unlock()
		_ = s.Close()
		return existing, nil
	}
	m.forgetClipSend(targetID)
	m.sessions[targetID] = s
	m.mu.Unlock()

	// After publishing, so a post that lands while this runs either finds
	// the session itself or is already in the store this reads.
	m.overlays.apply(targetID, s)
	if share != nil && !isPeer {
		m.applySharedClipboard(targetID, t, share)
	}

	// Started after publishing, so the controller cannot relaunch a session
	// that is about to be discarded as a lost race.
	s.SetRemoteObserver(func(r session.RemoteSecond) {
		rec := map[string]any{
			"kind":             "remote",
			"target":           targetID,
			"remoteGate":       round3(r.Gate),
			"remoteHeldMs":     math.Round(r.HeldMs),
			"remoteFrames":     r.Frames,
			"remoteKeys":       r.Keys,
			"remoteUnstuck":    r.Unstuck,
			"remoteCapBps":     r.CapBps,
			"remoteRateReason": r.RateReason,
			"viewers":          r.Viewers,
		}
		// An adb remote track runs at one of a few rates; remoteCapBps is
		// what rate control asked for, this is what the encoder runs at.
		if r.EncoderBps > 0 {
			rec["remoteEncBps"] = r.EncoderBps
		}
		m.trace.Record(rec)
	})
	if adaptive {
		s.SetBitrateObserver(func(rep session.BitrateReport) {
			m.recordBitrate(targetID, rep)
		})
		// The return value is the difference between a controller that ran and
		// found nothing to do and one that never started, and discarding it is
		// how the second stayed invisible.
		if !s.AdaptBitRate() {
			m.trace.Record(map[string]any{
				"kind":   "bitrate",
				"target": targetID,
				"gate":   "notStarted",
			})
		}
	} else {
		gate := "disabled"
		if isPeer {
			gate = "peer"
		}
		m.trace.Record(map[string]any{
			"kind":   "bitrate",
			"target": targetID,
			"gate":   gate,
		})
	}

	// Clean up the map when the underlying stream ends on its own, for example
	// because the cable was pulled.
	started := time.Now()
	go func() {
		<-s.Done()
		// Wait for the event-trace drain goroutine to finish flushing what it
		// had buffered before reading eventDrops: otherwise the stream-end
		// record's eventTraceDrops could be read mid-drain, before the count
		// (and the drained records' own position in the file, ahead of this
		// one) has settled.
		<-eventDrainDone
		m.mu.Lock()
		if m.sessions[targetID] == s {
			delete(m.sessions, targetID)
		}
		m.mu.Unlock()

		err := s.Err()
		if err != nil {
			fmt.Printf("[session %s] ended: %v\n", targetID, err)
		}
		if m.trace != nil {
			rec := map[string]any{
				"kind":      "stream-end",
				"target":    targetID,
				"uptimeMs":  time.Since(started).Milliseconds(),
				"framesOut": s.Stats()["framesOut"],
				// What the encoder produced, which framesOut cannot answer:
				// it counts per viewer, so two viewers double it and a latched
				// one stops moving it. A session that ends with framesIn 0 and
				// no err had a device that sent nothing.
				"framesIn": s.FrameCount(),
				"keysIn":   s.KeyCount(),
				"awaitKey": s.WaitCount(),
				"drop":     s.DropCount(),
				"shed":     s.ShedCount(),
				// eventsDropped is PublishEvent's own fan-out drop -- a
				// viewer's control channel was full. eventTraceDrops is a
				// second, separate count: this manager's forwarding channel
				// to the trace-writing goroutine was full. Either can be
				// nonzero on its own.
				"eventsDropped":   s.EventsDroppedCount(),
				"eventTraceDrops": eventDrops.Load(),
			}
			if err != nil {
				rec["err"] = err.Error()
			}
			m.trace.Record(rec)
		}
	}()

	return s, nil
}

// Release signals that a viewer has left. When the last one goes and no hold
// is outstanding (see session.Hold), the session is scheduled for teardown
// after the idle grace period. A hold counts as a viewer here and in the reaper.
func (m *Manager) Release(targetID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[targetID]
	if !ok || s.ViewerCount()+s.Holds() > 0 {
		return
	}
	if _, pending := m.reapers[targetID]; pending {
		return
	}

	var timer *time.Timer
	timer = time.AfterFunc(idleGrace, func() {
		// timer is read under m.mu, which Release holds while assigning it.
		m.mu.Lock()
		dead := m.reapLocked(targetID, s, timer)
		m.mu.Unlock()
		if dead != nil {
			_ = dead.Close()
		}
	})
	m.reapers[targetID] = timer
}

// reapLocked is the reaper timer self firing for session s: it returns the
// session to close, or nil. A timer that fired while Acquire waited on m.mu
// has been cancelled and its entry deleted, and Acquire has handed s back to
// a viewer that has not attached yet, so ViewerCount still reads 0. Only the
// timer still in m.reapers may act.
func (m *Manager) reapLocked(targetID string, s *session.Session, self *time.Timer) *session.Session {
	if m.reapers[targetID] != self {
		return nil
	}
	delete(m.reapers, targetID)
	cur, ok := m.sessions[targetID]
	if !ok || cur != s || cur.ViewerCount()+cur.Holds() > 0 {
		return nil
	}
	delete(m.sessions, targetID)
	return cur
}

// Shutdown closes every running session.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	for _, t := range m.targets {
		if d, ok := t.(*ios.Device); ok {
			d.StopAppFiles()
		}
	}
	sessions := make([]*session.Session, 0, len(m.sessions))
	for id, s := range m.sessions {
		sessions = append(sessions, s)
		delete(m.sessions, id)
	}
	for id, t := range m.reapers {
		t.Stop()
		delete(m.reapers, id)
	}
	m.mu.Unlock()

	for _, s := range sessions {
		_ = s.Close()
	}
}

// EndSession tells the viewers of one target's session why it is ending, then
// closes it. The target stays registered. A target with no session is a no-op.
//
// For "shutDown", "deleted" and "preview" (a new build is being installed)
// it arms the reopen guard and returns its token.
// The guard refuses every open until the caller reports the outcome:
// FinishEnded when the device went down, which starts shutDownGrace, or
// ClearEnded when it did not. Any other reason returns the zero time.
func (m *Manager) EndSession(id, reason string) time.Time {
	m.mu.Lock()
	end, armed := m.endSessionLocked(m.canonical(id), reason)
	m.mu.Unlock()
	end()
	return armed
}

// endSessionLocked is EndSession's part under m.mu. The caller runs end
// after unlocking.
func (m *Manager) endSessionLocked(id, reason string) (end func(), armed time.Time) {
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	if t, pending := m.reapers[id]; pending {
		t.Stop()
		delete(m.reapers, id)
	}
	if reason == "shutDown" || reason == "deleted" || reason == "preview" {
		armed = time.Now()
		m.shutAt[id] = endedAt{armed: armed, at: armed, reason: reason, pending: true}
	}
	return func() {
		if ok {
			_ = s.End(reason)
		}
	}, armed
}

// lifeBegin claims the target for one shutdown or delete, and reports false
// when one is already running.
func (m *Manager) lifeBegin(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	id = m.canonical(id)
	if m.lifeBusy[id] {
		return false
	}
	m.lifeBusy[id] = true
	m.lifeGens[id]++
	return true
}

// lifeGen is how many shutdowns and deletes of the target have begun.
func (m *Manager) lifeGen(id string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lifeGens[m.canonical(id)]
}

// endPreview is EndSession(id, "preview"), and also returns lifeGen. It
// arms nothing and reports false while a shutdown or delete is running or
// its guard is still pending, since that guard is not the preview's to
// replace.
func (m *Manager) endPreview(id string) (time.Time, uint64, bool) {
	m.mu.Lock()
	id = m.canonical(id)
	if e, ok := m.shutAt[id]; m.lifeBusy[id] || ok && e.pending && e.reason != "preview" {
		m.mu.Unlock()
		return time.Time{}, 0, false
	}
	gen := m.lifeGens[id]
	end, armed := m.endSessionLocked(id, "preview")
	m.mu.Unlock()
	end()
	return armed, gen, true
}

// lifeInFlight reports whether a shutdown or delete of the target is running.
func (m *Manager) lifeInFlight(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lifeBusy[m.canonical(id)]
}

func (m *Manager) lifeEnd(id string) {
	m.mu.Lock()
	delete(m.lifeBusy, m.canonical(id))
	m.mu.Unlock()
}

// ClearEnded lifts the refusal EndSession armed, but only if armed is still
// the entry there: a later EndSession's guard is not this caller's to lift. A
// shut down or delete that failed left the device up, and "Start it" must
// reach it at once.
func (m *Manager) ClearEnded(id string, armed time.Time) {
	m.mu.Lock()
	id = m.canonical(id)
	if e, ok := m.shutAt[id]; ok && e.armed.Equal(armed) {
		delete(m.shutAt, id)
	}
	m.mu.Unlock()
}

// FinishEnded reports that the shutdown EndSession armed armed for has
// returned, so the guard expires shutDownGrace from now rather than from the
// request's start. A later EndSession's guard is left alone.
func (m *Manager) FinishEnded(id string, armed time.Time) {
	m.mu.Lock()
	id = m.canonical(id)
	if e, ok := m.shutAt[id]; ok && e.armed.Equal(armed) {
		e.pending = false
		e.at = time.Now()
		m.shutAt[id] = e
		m.follow.notify()
	}
	m.mu.Unlock()
}

// ClearShutDown lifts the reopen guard for an explicit Start, but only when
// the target was shut down: a deleted target stays refused, and so does one
// whose shutdown is still running. The guard stops automatic reconnects; a
// person pressing Start is not one.
func (m *Manager) ClearShutDown(id string) {
	m.mu.Lock()
	id = m.canonical(id)
	if e, ok := m.shutAt[id]; ok && e.reason == "shutDown" && !e.pending {
		delete(m.shutAt, id)
	}
	m.mu.Unlock()
}

// Unregister ends a target's session as deleted and forgets the target. It
// marks the id gone, so a simctl listing or an AVD scan that began before now
// cannot register it again.
func (m *Manager) Unregister(id string) { m.UnregisterAs(id, "deleted") }

// UnregisterAs is Unregister with the reason viewers hear, for a target that
// left some other way: a remote device that was "released" or "expired". A
// client that opens the id within goneFor hears the same reason.
func (m *Manager) UnregisterAs(id, reason string) {
	m.mu.Lock()
	id = m.canonical(id)
	m.mu.Unlock()

	if reason != "deleted" {
		m.EndSession(id, reason)
	}
	m.EndSession(id, "deleted")

	m.mu.Lock()
	delete(m.targets, id)
	m.follow.notify()
	delete(m.presence, id)
	delete(m.missingAt, id)
	delete(m.lastErr, id)
	delete(m.shutAt, id)
	now := time.Now()
	for g, at := range m.gone {
		if now.Sub(at) > goneFor {
			delete(m.gone, g)
			delete(m.goneWhy, g)
		}
	}
	m.gone[id] = now
	if reason == "deleted" {
		delete(m.goneWhy, id)
	} else {
		m.goneWhy[id] = reason
	}
	forget := m.onUnregister
	m.mu.Unlock()
	// Outside m.mu: the hook takes its own lock, and nothing may take one
	// while holding the manager's.
	if forget != nil {
		forget(id)
	}
}

// SetOnUnregister sets what runs after a target is forgotten, outside the
// manager's lock. The server drops the target's preview state with it.
func (m *Manager) SetOnUnregister(f func(id string)) {
	m.mu.Lock()
	m.onUnregister = f
	m.mu.Unlock()
}

// unknownLocked is Acquire's error for an id that is not a target. One
// Unregister forgot within goneFor is refused as deleted, so a tab that missed
// the end message shows the deleted screen rather than retrying a failed open.
// m.mu must be held.
func (m *Manager) unknownLocked(id string) error {
	if at, ok := m.gone[id]; ok && time.Since(at) < goneFor {
		if why, ok := m.goneWhy[id]; ok {
			return &refusedError{id, why}
		}
		return &refusedError{id, "deleted"}
	}
	return fmt.Errorf("unknown target %q", id)
}

// RegisterScanned registers t unless its id is already a target, or
// Unregister forgot it after scannedAt, when the scan that found it began. It
// reports whether t was registered.
func (m *Manager) RegisterScanned(t target.Target, scannedAt time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := t.ID()
	if _, ok := m.targets[id]; ok {
		return false
	}
	if at, ok := m.gone[id]; ok && !scannedAt.After(at) {
		return false
	}
	m.targets[id] = t
	m.follow.notify()
	return true
}

// Info returns the picker's row for one target.
func (m *Manager) Info(ctx context.Context, id string) (TargetInfo, bool) {
	m.mu.Lock()
	id = m.canonical(id)
	m.mu.Unlock()
	for _, ti := range m.Targets(ctx) {
		if ti.ID == id {
			return ti, true
		}
	}
	return TargetInfo{}, false
}

// Target looks up a registered target by id. It reports whether one exists
// rather than returning a nil interface, because a nil target.Target inside a
// non-nil interface value is not nil and the caller's check would pass.
func (m *Manager) Target(id string) (target.Target, bool) {
	return m.TargetContext(context.Background(), id)
}

// TargetContext is Target for a request: an unknown sim: id stops waiting
// on simctl when ctx ends, as well as after simLookupWait.
func (m *Manager) TargetContext(ctx context.Context, id string) (target.Target, bool) {
	if t, ok := m.RegisteredTarget(id); ok {
		return t, true
	}
	rescanned := false
	switch {
	case strings.HasPrefix(id, "avd:"):
		rescanned = m.RescanAVDs(id)
	case strings.HasPrefix(id, "sim:"):
		rescanned = m.RescanSimulators(ctx, id)
	case strings.HasPrefix(id, apksim.Prefix):
		m.mu.Lock()
		f := m.rescanAPKSims
		m.mu.Unlock()
		rescanned = f != nil && f(id)
	case strings.HasPrefix(id, apksim.GlosPrefix):
		m.mu.Lock()
		f := m.rescanGlos
		m.mu.Unlock()
		rescanned = f != nil && f(id)
	}
	if !rescanned {
		return nil, false
	}
	return m.RegisteredTarget(id)
}

// Registered reports whether id is a registered target. Unlike Target it
// never rescans the AVD directory or simctl, so a rescan itself may call it.
func (m *Manager) Registered(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.targets[m.canonical(id)]
	return ok
}

// RegisteredTarget is Target without the rescan: it never reads the AVD
// directory or lists simctl, so a caller holding a lock may call it.
func (m *Manager) RegisteredTarget(id string) (target.Target, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.targets[m.canonical(id)]
	return t, ok
}

// SetAPKSimRescan sets the function a lookup of an unknown apksim: id calls
// to list simulators that are not rows yet.
func (m *Manager) SetAPKSimRescan(f func(id string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rescanAPKSims = f
}

// SetGlosRescan sets the func an unknown glos: id calls to list APKs added
// since the last scan.
func (m *Manager) SetGlosRescan(f func(id string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rescanGlos = f
}

// APKSimIDs lists the registered apksim rows' ids.
func (m *Manager) APKSimIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id := range m.targets {
		if strings.HasPrefix(id, apksim.Prefix) {
			out = append(out, id)
		}
	}
	return out
}

// avdRescanEvery bounds how often an unknown avd: id or a listing triggers a
// scan of the AVD directory.
const avdRescanEvery = 2 * time.Second

// SetAVDRescan sets the function that re-reads the AVD directory and
// registers what is new.
func (m *Manager) SetAVDRescan(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rescanAVDs = f
}

// RescanAVDsForList looks for AVDs created outside loupe for GET /api/targets, at
// most once per avdRescanEvery, on a throttle of its own so the picker's poll
// leaves a lookup's rescan alone. A scan already running is waited for rather
// than skipped. It reports whether a scan ended during the call.
func (m *Manager) RescanAVDsForList() bool {
	return m.awaitAVDRescan(&m.listRescanAt, nil)
}

// RescanAVDs is RescanAVDsForList for a lookup of id, on the lookup's throttle.
// A scan that began before the AVD was made may be the one it waits on, so
// while id is still unknown afterwards it takes a turn of its own.
func (m *Manager) RescanAVDs(id string) bool {
	return m.awaitAVDRescan(&m.rescanAt, func() bool { return m.Registered(id) })
}

// awaitAVDRescan waits for the AVD scan in flight, or runs one when *at
// allows. A scan, on either throttle, may have read the directory before the
// AVD was made, so after waiting on one a lookup checks found and, while
// that is false, takes one turn of its own. A listing (found nil) has no id
// to look for: it is done after a scan of its own throttle, and takes its own
// turn after the other's. A scan the waiter's own throttle started stamped
// it, so that turn ignores the stamp. It reports whether a scan ended during
// the call.
func (m *Manager) awaitAVDRescan(at *time.Time, found func() bool) bool {
	listed, retry := false, false
	for range 2 {
		m.mu.Lock()
		if done := m.avdScanDone; done != nil {
			own := m.avdScanBy == at
			m.mu.Unlock()
			m.avdScanWaiters.Add(1)
			<-done
			m.avdScanWaiters.Add(-1)
			listed = true
			if found == nil && own || found != nil && found() {
				return true
			}
			retry = own
			continue
		}
		f := m.rescanAVDs
		if f == nil || (!retry && time.Since(*at) < avdRescanEvery) {
			m.mu.Unlock()
			return listed
		}
		*at = time.Now()
		done := make(chan struct{})
		m.avdScanDone, m.avdScanBy = done, at
		m.mu.Unlock()
		m.runAVDRescan(f, done)
		return true
	}
	return listed
}

// runAVDRescan runs f as the scan in flight and, however f ends, clears it
// and wakes every caller waiting on done. m.mu is not held while f runs: it
// registers AVDs.
func (m *Manager) runAVDRescan(f func(), done chan struct{}) {
	m.avdScanWaiters.Add(1)
	defer func() {
		m.avdScanWaiters.Add(-1)
		m.mu.Lock()
		m.avdScanDone, m.avdScanBy = nil, nil
		m.mu.Unlock()
		close(done)
	}()
	f()
}

// simRescanEvery bounds how often an unknown sim: id triggers a simctl
// listing, and apart from it how often GET /api/targets does.
const simRescanEvery = 2 * time.Second

// simListRescanWait is how long GET /api/targets waits on its simctl
// listing. One takes about 0.24s. A hung simctl runs out its 5s timeout in
// the background, and the list answers without it.
const simListRescanWait = time.Second

// simLookupWait bounds the whole wait of a lookup of an unknown sim: id: the
// listing in flight and then its own turn together. A peer forwards a call
// with a 5s timeout (internal/peer/client.go), and simctl's own timeout is
// 5s, so waiting on each in turn could outlast it; 3s leaves the handler 2s
// to answer. One listing takes about 0.24s, so it fits both turns many times.
const simLookupWait = 3 * time.Second

// SetSimulatorRescan sets the function that lists simctl and syncs the
// simulators. It must take m.mu itself (SyncSimulatorsAt does): Target calls
// it with m.mu released.
func (m *Manager) SetSimulatorRescan(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rescanSims = f
}

// SetSimulatorSetChanged sets the function that says when a simulator was last
// created or deleted. GET /api/targets calls it every time, so it must be cheap.
func (m *Manager) SetSimulatorSetChanged(f func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.simSetChangedAt = f
}

// RescanSimulators lists simctl for simulators made since the last poll, at
// most once per simRescanEvery, so a lookup of id finds one just made. A
// lookup made while a listing runs waits for that listing. It waits at most
// simLookupWait in all, or until ctx ends, and reports whether a listing
// ended.
func (m *Manager) RescanSimulators(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, simLookupWait)
	defer cancel()
	return m.awaitSimRescan(ctx, &m.simRescanAt, func() bool { return m.Registered(id) })
}

// RescanSimulatorsForList refreshes an aging simulator list in the
// background, on its own throttle so polls leave a lookup's turn alone.
// GET /api/targets waits, up to simListRescanWait, only when the list it has
// is known to be wrong: no listing has worked yet, or a simulator was created
// or deleted since the last one began.
func (m *Manager) RescanSimulatorsForList(ctx context.Context) {
	m.mu.Lock()
	listedAt, changedAt := m.simListedAt, m.simSetChangedAt
	m.mu.Unlock()
	if !listedAt.IsZero() && (changedAt == nil || !changedAt().After(listedAt)) {
		if time.Since(listedAt) >= simRescanEvery && ctx.Err() == nil {
			m.joinSimRescan(&m.simListRescanAt)
		}
		return
	}
	ctx, cancel := context.WithTimeout(ctx, simListRescanWait)
	defer cancel()
	m.awaitSimRescan(ctx, &m.simListRescanAt, func() bool { return false })
}

// awaitSimRescan waits for the simctl listing in flight, or for one it starts
// when *at allows. A listing started on the other throttle may have begun
// before the simulator was made, so after one it checks found and, while
// that is false, takes a turn of its own. It gives up when ctx ends, and
// starts no listing after that; one it left keeps running to its end. It
// reports whether a listing ended.
func (m *Manager) awaitSimRescan(ctx context.Context, at *time.Time, found func() bool) bool {
	listed := false
	for range 2 {
		if ctx.Err() != nil {
			break
		}
		done, own := m.joinSimRescan(at)
		if done == nil {
			break
		}
		m.simScanWaiters.Add(1)
		ended := false
		select {
		case <-done:
			ended = true
		case <-ctx.Done():
		}
		m.simScanWaiters.Add(-1)
		if !ended {
			break
		}
		listed = true
		if own || found() {
			break
		}
	}
	return listed
}

// joinSimRescan returns the channel that closes when the simctl listing in
// flight ends, and whether *at's throttle started it. When none is in flight
// and *at is at least simRescanEvery ago it starts one, so at most one
// rescan runs at a time. It returns nil when there is no rescan or *at is
// too recent. m.mu is not held while simctl runs.
func (m *Manager) joinSimRescan(at *time.Time) (<-chan struct{}, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.simScanDone != nil {
		return m.simScanDone, m.simScanBy == at
	}
	if m.rescanSims == nil || time.Since(*at) < simRescanEvery {
		return nil, false
	}
	*at = time.Now()
	f, done := m.rescanSims, make(chan struct{})
	m.simScanDone, m.simScanBy = done, at
	go func() {
		defer func() {
			m.mu.Lock()
			m.simScanDone, m.simScanBy = nil, nil
			m.mu.Unlock()
			close(done)
		}()
		f()
	}()
	return done, true
}

// Session looks up the running session for a target, if one exists. Unlike
// Acquire it never opens a device: a target with no viewers and no one
// driving it through /api/input has nothing to report, which is not an error
// -- GET /api/events reads this and answers an empty list rather than 404.
// It can also return a session that has already ended but is still waiting
// out idleGrace before the reaper deletes it from m.sessions; reading its
// ring is harmless, since EventsAfter and EventsSince both work off state
// that Close does not touch.
func (m *Manager) Session(id string) (*session.Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[m.canonical(id)]
	return s, ok
}

// HasViewer reports whether id is attached to any session now. The picker's
// actions on one target carry the viewer id of the session open on another,
// and claims and hands-off must not count that person as an agent.
func (m *Manager) HasViewer(id uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.HasViewer(id) {
			return true
		}
	}
	return false
}

// recordBitrate writes one interval of the bitrate controller to the trace.
//
// One record per second per session is deliberate. The controller's problem
// was never that it logged too little at the moment it acted -- it printed on
// both success and failure -- but that a run which never reached the decision
// looked exactly like one that reached it and declined. Only the gate that
// returned separates them, and a gate is per-interval.
func (m *Manager) recordBitrate(targetID string, rep session.BitrateReport) {
	rec := map[string]any{
		"kind":       "bitrate",
		"target":     targetID,
		"gate":       string(rep.Gate),
		"current":    rep.Current,
		"windowMs":   rep.WindowMs,
		"activeMs":   rep.ActiveMs,
		"awaitMs":    rep.AwaitMs,
		"frames":     rep.Frames,
		"shed":       rep.Shed,
		"bytes":      rep.Bytes,
		"offered":    rep.Offered,
		"shedFrac":   round3(rep.ShedFrac),
		"awaitKey":   rep.AwaitKey,
		"awaitFrac":  round3(rep.AwaitFrac),
		"goodputBps": rep.GoodputBps,
		"changes":    rep.Changes,
	}
	if rep.To != 0 {
		rec["from"], rec["to"] = rep.From, rep.To
		rec["live"] = rep.Live
		if rep.MaxSize != 0 {
			rec["maxSize"] = rep.MaxSize
		}
	}
	if rep.Err != "" {
		rec["err"] = rep.Err
	}
	m.trace.Record(rec)
}

// round3 keeps shedFrac readable in a trace meant to be scanned by eye.
func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

// AVDNames lists the AVDs registered as targets, running or not.
func (m *Manager) AVDNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id := range m.targets {
		if name, ok := strings.CutPrefix(id, "avd:"); ok {
			out = append(out, name)
		}
	}
	return out
}

// SimulatorNames lists the names of the simulators registered as targets, as
// of the last listing.
func (m *Manager) SimulatorNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, t := range m.targets {
		if s, ok := t.(*ios.Simulator); ok {
			out = append(out, s.Info().Name)
		}
	}
	return out
}
