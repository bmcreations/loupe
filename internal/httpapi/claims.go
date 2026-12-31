package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// Claims and hands-off keep agents off each other's devices, and all of them
// off a device the person has marked.
//
// A claim is one agent saying "this device is mine for now". While it lasts,
// any other agent's input on that target answers 409 claimedBy, so a second
// Claude session cannot tap through the middle of the first one's test. It is
// a lease: every call the holder makes renews it, and claimLease after the
// last one it lapses on its own, so a session that ended without releasing
// does not lock the device for good. Claims are written to their own file,
// because every `make build` restarts the server and an agent mid-test should
// not lose its device to that.
//
// Hands-off is the person saying "no agent on this one". It refuses every
// agent, the holder of a claim included, and it is written to disk for the
// same reason.
//
// Neither ever refuses a person at a viewer. Like the human hold, this is
// coordination between callers that name themselves honestly, not a security
// boundary: the token is shared, and a caller that sends another's name is
// that caller as far as this file knows.

// HeaderSession names the agent's session, so two sessions sharing an agent
// name are still told apart. A claim made with one is held by that session.
const HeaderSession = "X-Loupe-Session"

// claimLease is how long a claim lasts after the holder's last call. Long
// enough for an agent to think between steps, short enough that a crashed
// session frees the device before anyone goes looking for why.
const claimLease = 10 * time.Minute

// claimLapsedFor is how long loupe remembers that a holder's claim lapsed.
// It outlasts the lease several times over, so an agent that waits on a long
// build or on a person still hears about it, and it is bounded so a holder
// that never comes back leaves nothing behind.
const claimLapsedFor = time.Hour

// claimDropTTL is how long a deleted target's marker stays in claims.json so
// waiters polling on other servers end with 404 instead of claiming it.
const claimDropTTL = time.Minute

// drivingShown matches the arbiter's agentShown: a target reads as driven for
// this long after an agent's input went through.
const drivingShown = 10 * time.Second

// waitingShown is how long a waiting agent stays on the row after its last
// refusal: the arbiter's hold plus the retry an agent makes after it, so an
// agent that is still retrying never drops off between refusals.
const waitingShown = 20 * time.Second

// refusedShown is how long the last refusal stays on the row.
const refusedShown = time.Minute

// claimLinkMax bounds the link a claim carries, which is drawn in the picker.
const claimLinkMax = 512

// claimSaveEvery bounds how often a renewal alone rewrites the file. A claim
// restored after a restart can be this much older than it was, which the
// lease absorbs.
const claimSaveEvery = time.Minute

// ClaimInfo is a claim as /api/targets, /api/claims and a claimedBy 409 show
// it. Agent and Session are what the holder sent; Link, when present, is an
// https URL the holder says leads back to it.
type ClaimInfo struct {
	Disposable bool      `json:"disposable,omitempty"`
	Target     string    `json:"target"`
	Agent      string    `json:"agent,omitempty"`
	Session    string    `json:"session,omitempty"`
	Link       string    `json:"link,omitempty"`
	Since      time.Time `json:"since"`
	// IdleMs is how long since the holder's last call; the claim lapses at
	// claimLease.
	IdleMs int64 `json:"idleMs"`
	// LeaseExpiresAt is the earliest the claim lapses if the holder makes no
	// further call: claimLease after its last call, or after now while a hold
	// such as a boot keeps it, since the hold's end renews it.
	LeaseExpiresAt time.Time `json:"leaseExpiresAt"`
	// RecentHumanInputMs is set only on a claim's 200: how long ago a person
	// last used the device through a viewer. It is missing when nobody has
	// the device open, or nobody has touched it since it was opened, because
	// only an open session sees a person's input.
	RecentHumanInputMs *int64 `json:"recentHumanInputMs,omitempty"`
	// Waiters are the agents waiting in line for the claim on this server
	// (POST /api/claims?wait=), first in line first. A claim taken through
	// another server lists only the waiters on that one.
	Waiters []WaitingInfo `json:"waiters,omitempty"`
	// grant is the grant or renewal this info answers, set by take and by a
	// wait's grant; see claimBook.rollback.
	grant claimGrant
}

// claimGrant is one grant or renewal of a claim through this server. gen is
// the claim's gen when it was made, so a later renewal on any server tells
// it apart. fresh is set when it made the claim rather than renewing one.
type claimGrant struct {
	fresh bool
	since time.Time
	gen   uint64
}

// WaitingInfo is an agent refused because a person holds the target, from
// its first refusal in a run. It stays on the row until the agent's next
// action goes through, or waitingShown after its last refusal.
type WaitingInfo struct {
	Agent   string    `json:"agent"`
	Session string    `json:"session,omitempty"`
	Since   time.Time `json:"since"`
}

// RefusedInfo is the last refusal of an agent on a target, for refusedShown.
type RefusedInfo struct {
	Agent string    `json:"agent"`
	Code  string    `json:"code"`
	At    time.Time `json:"at"`
}

// claimHoldMax bounds a hold as the claims file records it, so a server that
// dies mid-boot keeps the device from other agents no longer than the boot
// could have run. A boot is the only request that holds a claim.
const claimHoldMax = bootWaitMax

// claimWaitMax caps ?wait= on a claim. The longest claim-retry loop agents
// wrote by hand before there was a wait ran for an hour.
const claimWaitMax = time.Hour

// claimWaitGrace is how long a waiter that hung up or ran out its wait keeps
// its place in line, so the same caller waiting again keeps its turn. A
// waiter in it is passed over when the claim ends.
const claimWaitGrace = 10 * time.Second

// claimWaitTick is how often a wait looks for a claim that ended where
// this server's lock does not see it: through another server, or by lapsing
// with nothing else reading the book. A var so tests can shorten it.
var claimWaitTick = time.Second

type claim struct {
	borrowed, disposable bool
	agent, session, link string
	since, seen          time.Time
	// saved is the seen last written to or read from the file.
	saved time.Time
	// holds counts the holder's requests still running on this server that
	// keep the claim alive however long they take, such as a boot waiting on
	// ?wait=.
	holds int
	// holdUntil is the latest a hold on any server ends, as the file says,
	// so a boot running through one server keeps the claim alive on all.
	holdUntil time.Time
	// via is the server the claim was last taken through; see savedClaim.Via.
	via string
	// gen changes, from claimBook.grants, each time the claim is granted or
	// renewed: through this server, or through another as the file shows. A
	// rollback ends the claim only while gen is still the one it granted.
	gen uint64
}

// stopReserveWork is the longest a shutdown or delete runs once its sessions
// have ended: deviceLifeTimeout, then the claims-lock wait of a delete's drop
// (claimLockWait at its default).
const stopReserveWork = deviceLifeTimeout + 5*time.Second

// stopReserveTTL bounds a stop reservation: stopReserveWork, and slack for
// ending the sessions before the timeout starts. Ending them has no bound of
// its own, so deviceLife renews the reservation once they have ended
// (stopHold.renew). A server that dies mid-stop holds the target no longer
// than this past the reservation's last renewal.
const stopReserveTTL = stopReserveWork + 10*time.Second

// A stop reservation refused, for reserveStop and take, or lost before its
// stop's work began, for stopHold.renew.
var (
	errTargetStopping = errors.New("target is being shut down or deleted")
	errTargetClaimed  = errors.New("target is claimed")
	errStopLost       = errors.New("stop reservation ran out before the stop began")
)

// stopRes is a stop reservation in memory; see savedStop.
type stopRes struct {
	until time.Time
	// savedUntil is the until last written to or read from the file.
	savedUntil time.Time
	token      string
	via        string
	pid        int
	// own is set on the reservations this book made. Only its own release or
	// expiry removes one, and a file's contents never add or drop it, so a
	// release that could not write the file is not read back from it, and a
	// server that rewrote the file without stops does not end it.
	own bool
}

// stopReserveOpts is who is stopping a target, for reserveStop.
type stopReserveOpts struct {
	// wait is how long to wait for another server's lock on the claims file.
	wait time.Duration
	// allowClaimed lets the stop through a claim: a person at a viewer or
	// the picker may stop a target an agent holds.
	allowClaimed bool
	// callerKey is the agent stopping it (callerKey), whose own claim does
	// not refuse it. Empty for an automatic stop, which any claim refuses.
	callerKey string
}

// stopOpts is the reservation an automatic stop takes: any claim refuses it,
// and it does not wait for the lock, since the next pass tries again.
var stopOpts = stopReserveOpts{}

// key is who holds the claim: the session when one was named, else the agent.
func (c *claim) key() string { return callerKey(c.agent, c.session) }

// runOut reports whether the claim has lapsed: no call from the holder for
// claimLease, and no hold on it anywhere.
func (c *claim) runOut(now time.Time) bool {
	return c.holds == 0 && !now.Before(c.holdUntil) && now.Sub(c.seen) >= claimLease
}

func callerKey(agent, session string) string {
	if session != "" {
		return "s:" + session
	}
	if agent != "" {
		return "a:" + agent
	}
	return ""
}

// splitKey is callerKey backwards.
func splitKey(key string) (agent, session string) {
	if s, ok := strings.CutPrefix(key, "s:"); ok {
		return "", s
	}
	return strings.TrimPrefix(key, "a:"), ""
}

// machineWide reports whether id names the same device on every loupe server
// on this machine, so its claim belongs in the file they share. The synthetic
// target is each server's own test pattern.
func machineWide(id string) bool { return id != "synthetic" }

type driver struct {
	agent     string
	since, at time.Time
}

type waiter struct {
	agent, session string
	since, last    time.Time
}

// queued is a caller waiting in line for a target's claim, in a POST
// /api/claims?wait= that is still running, or within claimWaitGrace after it
// ended without the claim.
type queued struct {
	agent, session, link string
	since                time.Time
	// gone is when the wait ended without the claim; zero while it runs.
	gone time.Time
	// ctx is the waiting request's, so a caller that hung up is passed over
	// even before its wait notices.
	ctx context.Context
	// done gets the wait's end, once. Buffered, since it is sent with mu held.
	done chan waitEnd
}

func (q *queued) key() string { return callerKey(q.agent, q.session) }

// waitEnd is how a wait ended from the book's side: got is the claim it was
// granted, or reason says why it ended without one.
type waitEnd struct {
	got    *ClaimInfo
	reason string
}

// Why a wait ends without the claim.
const (
	waitDropped  = "dropped"  // the target was deleted
	waitHandsOff = "handsOff" // the person marked the target hands off
	waitReplaced = "replaced" // the same caller started another wait
	waitClosing  = "closing"  // the server is shutting down
	waitTimeout  = "timeout"
	waitHungUp   = "hungUp"
	// waitShareEnded: the share the waiting session belongs to ended.
	waitShareEnded = "shareEnded"
)

// lapseKey is a target and the callerKey that held it.
type lapseKey struct{ target, caller string }

type refusalNote struct {
	agent, code string
	at          time.Time
}

// claimBook holds every claim, the hands-off set and who last drove each
// target. It is apart from the session's arbiter because a session exists
// only while something streams, and an agent driving a device nobody is
// watching is exactly the case this has to cover.
type claimBook struct {
	follow *followChanges
	mu     sync.Mutex
	// grants numbers the claims' gens. Guarded by mu.
	grants   uint64
	now      func() time.Time
	record   func(map[string]any)
	claims   map[string]*claim
	handsOff map[string]bool
	driving  map[string]driver
	waiting  map[string]waiter
	refused  map[string]refusalNote
	// lapsed remembers who held a target whose claim ran out, until the
	// holder claims it again or claimLapsedFor passes. Guarded by mu with
	// claims.
	lapsed map[lapseKey]time.Time
	// dropped remembers when a target was deleted, for claimDropTTL, so
	// waiters queued on other servers end with 404 instead of claiming it.
	// Guarded by mu with claims.
	dropped map[string]time.Time
	// stopping holds the targets a server on this machine is shutting down,
	// deleting or stopping on its own, by target. While one lasts no claim is
	// granted on the target, except the holder's renewal. Guarded by mu with
	// claims, and kept in the claims files like them.
	stopping map[string]*stopRes
	// pid is this process's, which a reservation records so another server
	// can tell when the one that made it has died.
	pid int
	// pidAlive reports whether a process is still running. A field so tests
	// can stand in a dead server.
	pidAlive func(pid int) bool
	// path is the hands-off file. Empty keeps it in memory only. It is apart
	// from the claims files so it says only what the person marked, and
	// nothing an agent did.
	path string
	// shared is the claims file every loupe server on the machine reads, so
	// a claim taken through one refuses other agents through all of them.
	// local is this server's own, beside its config, for the targets only it
	// has, and the one claims were kept in before they were shared. Either
	// nil keeps those claims in memory only; with no shared file, local
	// keeps them all.
	shared, local *claimFile
	// self is this server's listen address, which a claim taken through it
	// records as its via. Two servers running at once cannot share one, and
	// a restart with the same flags keeps it.
	self string
	// queues holds each target's waiters, first in line first. Only this
	// server's: waiters are requests running here, so they are not in the
	// file.
	queues map[string][]*queued
	// closing is set once EndClaimWaits has run, so a wait that starts
	// after it cannot hold up the server's shutdown.
	closing bool
	// freed says how each target's last claim ended (release, forced, lapse,
	// elsewhere) until a waiter is granted it, for the claimGranted record.
	freed map[string]string
	// ended, when set, is called with mu held for each claim that lapses,
	// whose target is dropped, or that another server's write ended. A release
	// through this server does not call it. It must not block or call back
	// into the book.
	ended func(id string)
	// barred holds the sessions whose share has ended. They are granted no
	// claim and wait in no line, so a request that passed authentication
	// before the end cannot take a claim after its share's were released.
	barred map[string]bool
}

func newClaimBook(record func(map[string]any)) *claimBook {
	return &claimBook{
		now:      time.Now,
		record:   record,
		claims:   map[string]*claim{},
		handsOff: map[string]bool{},
		driving:  map[string]driver{},
		waiting:  map[string]waiter{},
		refused:  map[string]refusalNote{},
		queues:   map[string][]*queued{},
		freed:    map[string]string{},
		stopping: map[string]*stopRes{},
		dropped:  map[string]time.Time{},
		pid:      os.Getpid(),
		pidAlive: pidAlive,
		barred:   map[string]bool{},
	}
}

// load reads the hands-off set from path and keeps writing it there. A
// missing file is an empty set.
func (b *claimBook) load(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.path = path
	var f struct {
		HandsOff []string `json:"handsOff"`
	}
	if err := readJSONFile(path, &f); err != nil {
		return err
	}
	for _, id := range f.HandsOff {
		if !b.handsOff[id] {
			b.handsOff[id] = true
			b.follow.notify()
		}
	}
	return nil
}

// loadClaims reads the claims from the local and shared files and keeps them
// there; see claimBook.shared. A missing file is no claims, and a claim that
// lapsed while no server was running is dropped. Claims a server from before
// the shared file left in the local one move to the shared file, unless it
// already has a claim on that target.
func (b *claimBook) loadClaims(local, shared string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if shared != "" {
		b.shared = &claimFile{path: shared}
	}
	if local != "" && local != shared {
		b.local = &claimFile{path: local}
	}
	var errs []error
	for _, f := range b.files() {
		d, changed, err := f.read()
		if err != nil {
			errs = append(errs, err)
		}
		if changed {
			b.fold(f, d)
		}
	}
	var old claimData
	if b.local != nil && b.shared != nil {
		if err := readJSONFile(b.local.path, &old); err != nil {
			old = claimData{}
		}
	}
	// Another server holding the lock leaves the move to the next start: the
	// file beside the config is rewritten only when the move is.
	_ = b.update(claimLockWait, func() bool {
		now := b.now()
		moved := false
		for _, sc := range old.Claims {
			if !machineWide(sc.Target) || callerKey(sc.Agent, sc.Session) == "" {
				continue
			}
			// The local file is rewritten without it either way.
			moved = true
			if b.claims[sc.Target] == nil && now.Sub(sc.Seen) < claimLease {
				b.claims[sc.Target] = &claim{
					agent: sc.Agent, session: sc.Session, link: sc.Link,
					since: sc.Since, seen: sc.Seen, saved: sc.Seen,
					// Only this server read the file beside its config.
					via: b.self,
				}
				b.follow.notify()
			}
		}
		return moved
	})
	now := b.now()
	for id, c := range b.claims {
		b.trace(map[string]any{"action": "claimRestored", "target": id, "agent": c.agent, "session": c.session, "idleMs": now.Sub(c.seen).Milliseconds()})
	}
	return errors.Join(errs...)
}

// files is the claims files this book keeps, shared first, which is the
// order they are locked in.
func (b *claimBook) files() []*claimFile {
	var out []*claimFile
	for _, f := range []*claimFile{b.shared, b.local} {
		if f != nil {
			out = append(out, f)
		}
	}
	return out
}

// fileFor is the file id's claim is kept in, or nil for memory only.
func (b *claimBook) fileFor(id string) *claimFile {
	if machineWide(id) && b.shared != nil {
		return b.shared
	}
	return b.local
}

// fold makes memory's claims and lapse markers for f's targets what f says.
// A claim this server already has keeps its holds and, when it heard from
// the holder after the file was written, its seen. Called with mu held.
func (b *claimBook) fold(f *claimFile, d claimData) {
	now := b.now()
	inFile := map[string]bool{}
	for _, sc := range d.Claims {
		key := callerKey(sc.Agent, sc.Session)
		if sc.Target == "" || key == "" || b.fileFor(sc.Target) != f {
			continue
		}
		inFile[sc.Target] = true
		c := b.claims[sc.Target]
		if c == nil || c.key() != key || !c.since.Equal(sc.Since) {
			if c != nil {
				b.freed[sc.Target] = "elsewhere"
			}
			if c != nil && b.ended != nil {
				b.ended(sc.Target)
			}
			c = &claim{session: sc.Session, since: sc.Since}
			b.claims[sc.Target] = c
			b.follow.notify()
		} else if c.agent != sc.Agent {
			b.follow.notify()
		}
		c.borrowed, c.disposable = sc.Borrowed, sc.Disposable
		c.agent, c.link, c.saved, c.holdUntil, c.via = sc.Agent, sc.Link, sc.Seen, sc.HoldUntil, sc.Via
		if sc.Seen.After(c.seen) {
			// The holder renewed it through another server.
			c.seen, c.gen = sc.Seen, b.nextGrant()
		}
	}
	for id := range b.claims {
		if b.fileFor(id) == f && !inFile[id] {
			delete(b.claims, id)
			b.follow.notify()
			b.freed[id] = "elsewhere"
			if b.ended != nil {
				b.ended(id)
			}
		}
	}
	for k := range b.lapsed {
		if b.fileFor(k.target) == f {
			delete(b.lapsed, k)
		}
	}
	for _, l := range d.Lapsed {
		key := callerKey(l.Agent, l.Session)
		if l.Target == "" || key == "" || b.fileFor(l.Target) != f || now.Sub(l.At) >= claimLapsedFor {
			continue
		}
		if b.lapsed == nil {
			b.lapsed = map[lapseKey]time.Time{}
		}
		b.lapsed[lapseKey{l.Target, key}] = l.At
	}
	// Other servers' reservations are what the file says. This book's own
	// stay as memory has them while they last: an entry with its address and
	// pid is one it made, and released if memory no longer has it. One of its
	// own that ran out gives way to the file's: another server may have
	// reserved the target since, and this book's late release or expiry
	// must not write that reservation out of the file.
	for id, s := range b.stopping {
		if !s.own && b.fileFor(id) == f {
			delete(b.stopping, id)
		}
	}
	for _, ss := range d.Stops {
		if ss.Target == "" || b.fileFor(ss.Target) != f || (ss.Via == b.self && ss.PID == b.pid) {
			continue
		}
		if cur := b.stopping[ss.Target]; cur != nil && cur.own && b.stopLive(cur, now) {
			continue
		}
		s := &stopRes{until: ss.Until, savedUntil: ss.Until, token: ss.Token, via: ss.Via, pid: ss.PID}
		if b.stopLive(s, now) {
			b.stopping[ss.Target] = s
		}
	}
	for id, at := range b.dropped {
		if b.fileFor(id) == f && now.Sub(at) >= claimDropTTL {
			delete(b.dropped, id)
		}
	}
	for _, sd := range d.Dropped {
		if sd.Target == "" || b.fileFor(sd.Target) != f || now.Sub(sd.At) >= claimDropTTL {
			continue
		}
		if b.dropped == nil {
			b.dropped = map[string]time.Time{}
		}
		if sd.At.After(b.dropped[sd.Target]) {
			b.dropped[sd.Target] = sd.At
			b.endWaitsBefore(sd.Target, sd.At, waitDropped)
		}
	}
}

// stopLive reports whether a reservation still holds: before its until, and
// made by a process still running. Called with mu held.
func (b *claimBook) stopLive(s *stopRes, now time.Time) bool {
	if s == nil || !now.Before(s.until) {
		return false
	}
	return s.own || b.pidAlive == nil || b.pidAlive(s.pid)
}

// stoppingNow reports whether id has a live stop reservation. Called with mu
// held.
func (b *claimBook) stoppingNow(id string) bool {
	return b.stopLive(b.stopping[id], b.now())
}

// sync folds in whatever another server changed in the files since this one
// last read them. Called with mu held.
func (b *claimBook) sync() {
	for _, f := range b.files() {
		d, changed, err := f.read()
		if b.failing(f, "claimReadFailed", err) {
			continue
		}
		if changed {
			b.fold(f, d)
		}
	}
}

// failing traces err once while it lasts, and reports whether there was one.
func (b *claimBook) failing(f *claimFile, action string, err error) bool {
	if err == nil {
		f.failed = ""
		return false
	}
	if msg := err.Error(); msg != f.failed {
		f.failed = msg
		b.trace(map[string]any{"action": action, "error": msg})
	}
	return true
}

// view brings memory up to date for a read: it folds in other servers'
// changes and lapses claims that have run out, writing the lapse so every
// server sees it. A read does not wait for the lock: when another server
// holds it, the lapse stands in memory, and the next change writes it. Called
// with mu held.
func (b *claimBook) view() {
	b.sync()
	now := b.now()
	for _, c := range b.claims {
		if c.runOut(now) {
			if err := b.update(0, func() bool { return false }); err != nil {
				b.expire()
			}
			return
		}
	}
}

// update makes a change with the files locked: it reads them again, lapses
// claims that have run out, runs fn, and writes the files when either changed
// anything. A lock another server still holds after wait fails the change
// with errClaimLockBusy before fn runs. A file whose lock cannot be taken at
// all, such as one in a directory that cannot be written, is changed anyway,
// and the change stands in memory when it cannot be written. Called with mu
// held.
func (b *claimBook) update(wait time.Duration, fn func() bool) error {
	var unlocks []func()
	defer func() {
		for _, unlock := range unlocks {
			unlock()
		}
	}()
	for _, f := range b.files() {
		unlock, err := f.lock(wait)
		if errors.Is(err, errClaimLockBusy) {
			if wait > 0 {
				b.trace(map[string]any{"action": "claimLockBusy", "error": err.Error()})
			}
			return err
		}
		if b.failing(f, "claimLockFailed", err) {
			continue
		}
		unlocks = append(unlocks, unlock)
	}
	b.sync()
	lapsed := b.expire()
	// A claim that ended before fn goes to the first waiter before fn runs,
	// so a plain claim cannot step in ahead of the line; one fn ends goes to
	// it after.
	granted := b.grantWaiters()
	changed := fn()
	if b.grantWaiters() {
		granted = true
	}
	if changed || lapsed || granted {
		b.write()
	}
	return nil
}

// expire drops every claim that has run out and remembers who held it.
// Called with mu held.
func (b *claimBook) expire() bool {
	now := b.now()
	dropped := false
	for id, c := range b.claims {
		if !c.runOut(now) {
			continue
		}
		delete(b.claims, id)
		b.follow.notify()
		b.freed[id] = "lapse"
		b.noteLapse(id, c.key())
		b.trace(map[string]any{"action": "claimExpired", "target": id, "agent": c.agent, "session": c.session, "idleMs": now.Sub(c.seen).Milliseconds()})
		if b.ended != nil {
			b.ended(id)
		}
		dropped = true
	}
	// A reservation past its until, or left by a server that died, ends here
	// and is written out of the file.
	for id, s := range b.stopping {
		if b.stopLive(s, now) {
			continue
		}
		delete(b.stopping, id)
		b.trace(map[string]any{"action": "stopReserveExpired", "target": id, "via": s.via, "pid": s.pid, "own": s.own})
		if b.fileFor(id) != nil {
			dropped = true
		}
	}
	return dropped
}

// write saves every file from memory. A claim that cannot be saved still
// holds in memory; the failure is traced, since the caller that changed it
// has nothing to do about it. Called with mu held and the files locked.
func (b *claimBook) write() {
	now := b.now()
	for _, f := range b.files() {
		d := claimData{Claims: []savedClaim{}}
		for id, c := range b.claims {
			if b.fileFor(id) == f {
				d.Claims = append(d.Claims, savedClaim{
					Target: id, Agent: c.agent, Session: c.session, Link: c.link, Borrowed: c.borrowed, Disposable: c.disposable,
					Since: c.since, Seen: c.seen, HoldUntil: c.holdUntil, Via: c.via,
				})
			}
		}
		for k, at := range b.lapsed {
			if b.fileFor(k.target) == f && now.Sub(at) < claimLapsedFor {
				agent, session := splitKey(k.caller)
				d.Lapsed = append(d.Lapsed, savedLapse{Target: k.target, Agent: agent, Session: session, At: at})
			}
		}
		for id, s := range b.stopping {
			if b.fileFor(id) == f && b.stopLive(s, now) {
				d.Stops = append(d.Stops, savedStop{Target: id, Until: s.until, Token: s.token, Via: s.via, PID: s.pid})
			}
		}
		for id, at := range b.dropped {
			if b.fileFor(id) == f && now.Sub(at) < claimDropTTL {
				d.Dropped = append(d.Dropped, savedDrop{Target: id, At: at})
			}
		}
		slices.SortFunc(d.Claims, func(a, b savedClaim) int { return strings.Compare(a.Target, b.Target) })
		slices.SortFunc(d.Lapsed, func(a, b savedLapse) int { return a.At.Compare(b.At) })
		slices.SortFunc(d.Stops, func(a, b savedStop) int { return strings.Compare(a.Target, b.Target) })
		slices.SortFunc(d.Dropped, func(a, b savedDrop) int { return strings.Compare(a.Target, b.Target) })
		if err := f.write(d); err != nil {
			b.trace(map[string]any{"action": "claimSaveFailed", "error": err.Error()})
			continue
		}
		for id, c := range b.claims {
			if b.fileFor(id) == f {
				c.saved = c.seen
			}
		}
		for id, s := range b.stopping {
			if b.fileFor(id) == f && b.stopLive(s, now) {
				s.savedUntil = s.until
			}
		}
	}
}

// readJSONFile decodes path into v. A missing file leaves v as it is.
func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeJSONFile writes v to path by renaming a new file over it. The new file
// has a name no other write shares, so two writers at once, in this process
// or another, never write into one file, and it is synced to disk before the
// rename, so a crash or power loss leaves the old file or the new one rather
// than an empty one.
func writeJSONFile(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	syncDir(dir)
	return nil
}

// syncDir syncs a directory so a rename in it reaches the disk, where the
// system can. Windows cannot sync a directory and does not need it.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// save writes the hands-off set. Called with mu held.
func (b *claimBook) save() error {
	if b.path == "" {
		return nil
	}
	ids := make([]string, 0, len(b.handsOff))
	for id := range b.handsOff {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return writeJSONFile(b.path, map[string]any{"handsOff": ids})
}

// noteLapse remembers that key's claim on id ran out, and forgets markers
// past claimLapsedFor. Called with mu held.
func (b *claimBook) noteLapse(id, key string) {
	now := b.now()
	for k, at := range b.lapsed {
		if now.Sub(at) >= claimLapsedFor {
			delete(b.lapsed, k)
		}
	}
	if key == "" {
		return
	}
	if b.lapsed == nil {
		b.lapsed = map[lapseKey]time.Time{}
	}
	b.lapsed[lapseKey{id, key}] = now
}

func (b *claimBook) info(id string, c *claim) *ClaimInfo {
	now := b.now()
	idle, expires := now.Sub(c.seen), c.seen.Add(claimLease)
	if c.holds > 0 || now.Before(c.holdUntil) {
		// The holder is waiting on loupe, not idle.
		idle, expires = 0, now.Add(claimLease)
	}
	return &ClaimInfo{
		Disposable: c.disposable,
		Target:     id, Agent: c.agent, Session: c.session, Link: c.link,
		Since: c.since, IdleMs: idle.Milliseconds(), LeaseExpiresAt: expires,
		Waiters: b.waiters(id),
	}
}

func (b *claimBook) trace(rec map[string]any) {
	if b.record == nil {
		return
	}
	rec["kind"] = "agent"
	for k, v := range rec {
		if v == "" {
			delete(rec, k)
		}
	}
	b.record(rec)
}

// take claims id for the caller, or renews the caller's own claim and
// replaces its link. It fails with the holder when someone else holds it, and
// with errClaimLockBusy, granting nothing, when another server holds the lock
// past claimLockWait, and with errSessionEnded for a barred session. While a
// server stops the target (reserveStop) it fails with errTargetStopping,
// granting nothing; the holder's renewal still passes.
func (b *claimBook) take(id, agent, session, link string) (got, holder *ClaimInfo, err error) {
	return b.takeAvailable(id, agent, session, link, false)
}

func (b *claimBook) takeAvailable(id, agent, session, link string, freeOnly bool) (got, holder *ClaimInfo, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.barred[session] {
		return nil, nil, errSessionEnded
	}
	key := callerKey(agent, session)
	stopping := false
	err = b.update(claimLockWait, func() bool {
		now := b.now()
		c := b.claims[id]
		// The stop read the claims when it reserved the target, under this
		// same lock, so a claim written now would stand on a target about to
		// be stopped.
		if b.stoppingNow(id) && (c == nil || c.key() != key) {
			stopping = true
			return false
		}
		if freeOnly && (c != nil || b.handsOff[id]) {
			return false
		}
		if c != nil {
			if c.key() != key {
				holder = b.info(id, c)
				return false
			}
			if c.agent != agent {
				b.follow.notify()
			}
			changed := c.agent != agent || (link != "" && link != c.link) || c.via != b.self
			c.agent, c.seen, c.via, c.gen = agent, now, b.self, b.nextGrant()
			if link != "" {
				c.link = link
			}
			got = b.info(id, c)
			got.grant = claimGrant{since: c.since, gen: c.gen}
			return changed || now.Sub(c.saved) >= claimSaveEvery
		}
		c = &claim{agent: agent, session: session, link: link, since: now, seen: now, via: b.self, gen: b.nextGrant()}
		b.claims[id] = c
		b.follow.notify()
		delete(b.lapsed, lapseKey{id, key})
		// A caller whose wait ran out takes its place in line with it.
		b.queues[id] = slices.DeleteFunc(b.queues[id], func(q *queued) bool { return q.key() == key && !q.gone.IsZero() })
		if len(b.queues[id]) == 0 {
			delete(b.queues, id)
		}
		b.trace(map[string]any{"action": "claim", "target": id, "agent": agent, "session": session})
		got = b.info(id, c)
		got.grant = claimGrant{fresh: true, since: c.since, gen: c.gen}
		return true
	})
	if err == nil && stopping {
		err = errTargetStopping
	}
	return got, holder, err
}

// release ends the target's claim. A caller that does not hold it is refused
// with the holder unless force is set, which is for a person in the picker.
// Releasing a target nobody holds succeeds. released reports whether a claim
// ended and gone is its holder's agent name; the holder's driving badge ends
// with the claim. It fails with errClaimLockBusy, ending nothing, as take
// does.
func (b *claimBook) release(id, agent, session string, force bool) (holder *ClaimInfo, gone string, released bool, err error) {
	return b.releaseSince(id, agent, session, force, time.Time{})
}

func (b *claimBook) releaseSince(id, agent, session string, force bool, since time.Time) (holder *ClaimInfo, gone string, released bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	err = b.update(claimLockWait, func() bool {
		c := b.claims[id]
		if c == nil {
			return false
		}
		if !force && (c.key() != callerKey(agent, session) || !since.IsZero() && !c.since.Equal(since)) {
			holder = b.info(id, c)
			return false
		}
		delete(b.claims, id)
		b.follow.notify()
		if d, ok := b.driving[id]; ok && d.agent == cmpOr(c.agent, "agent") {
			delete(b.driving, id)
		}
		forced := force && c.key() != callerKey(agent, session)
		b.freed[id] = "release"
		if forced {
			b.freed[id] = "forced"
		}
		b.trace(map[string]any{"action": "release", "target": id, "agent": c.agent, "session": c.session, "forced": forced})
		gone, released = c.agent, true
		return true
	})
	return holder, gone, released, err
}

// rollback ends the claim got made, after the thaw behind it failed. It
// ends it only while it is still that grant: got's holder and since, last
// taken through this server, with no renewal and no hold since on any
// server. A renewal in between was answered 200 and drives on the claim, so
// the claim stays. A renewal (got.grant.fresh unset) ends nothing. It reports
// whether the claim ended, and fails with errClaimLockBusy, ending nothing,
// as release does.
func (b *claimBook) rollback(id string, got *ClaimInfo) (ended bool, err error) {
	g := got.grant
	if !g.fresh {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := callerKey(got.Agent, got.Session)
	err = b.update(claimLockWait, func() bool {
		c := b.claims[id]
		if c == nil || c.key() != key || !c.since.Equal(g.since) || c.via != b.self || c.gen != g.gen ||
			c.holds > 0 || b.now().Before(c.holdUntil) {
			return false
		}
		delete(b.claims, id)
		b.follow.notify()
		if d, ok := b.driving[id]; ok && d.agent == cmpOr(c.agent, "agent") {
			delete(b.driving, id)
		}
		b.freed[id] = "release"
		b.trace(map[string]any{"action": "claimRollback", "target": id, "agent": c.agent, "session": c.session})
		ended = true
		return true
	})
	return ended, err
}

// nextGrant returns a new claim gen. Called with mu held.
func (b *claimBook) nextGrant() uint64 {
	b.grants++
	return b.grants
}

// reserveStop marks id as being stopped in the claims file, so no server on
// the machine grants a claim on it until the returned release runs. It reads
// the claims under the same lock take writes them under, so a claim and a
// stop cannot both go through. It fails with errTargetStopping when another
// stop holds id, with errTargetClaimed when a claim opts does not let
// through holds it, and with errClaimLockBusy when another server holds the
// lock past opts.wait. release is safe to call more than once; when it cannot
// take the lock, the reservation ends in memory here and at its until on
// other servers.
func (b *claimBook) reserveStop(id string, opts stopReserveOpts) (release func(), err error) {
	h, err := b.holdStop(id, opts)
	if err != nil {
		return func() {}, err
	}
	return h.release, nil
}

// stopHold is a stop reservation reserveStop or holdStop took.
type stopHold struct {
	b     *claimBook
	id    string
	token string
	once  sync.Once
}

// holdStop is reserveStop, for a stop that may need to renew its
// reservation before its work starts.
func (b *claimBook) holdStop(id string, opts stopReserveOpts) (*stopHold, error) {
	if b == nil {
		return &stopHold{}, nil
	}
	token := newStopToken()
	b.mu.Lock()
	defer b.mu.Unlock()
	var refused error
	err := b.update(opts.wait, func() bool {
		if b.stoppingNow(id) {
			refused = errTargetStopping
			return false
		}
		if c := b.claims[id]; c != nil && !opts.allowClaimed && c.key() != opts.callerKey {
			refused = errTargetClaimed
			return false
		}
		b.stopping[id] = &stopRes{until: b.now().Add(stopReserveTTL), token: token, via: b.self, pid: b.pid, own: true}
		return b.fileFor(id) != nil
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		return nil, err
	}
	return &stopHold{b: b, id: id, token: token}, nil
}

// release ends the reservation; see reserveStop.
func (h *stopHold) release() {
	h.once.Do(func() {
		if h.b != nil {
			h.b.unreserveStop(h.id, h.token)
		}
	})
}

// renew moves the reservation's until a full stopReserveTTL past now, for a
// stop about to start work that could outlast what is left of it. It fails
// with errStopLost when the reservation has already run out or been
// released: a server may have claimed or stopped the target since, so the
// stop must not go on. It fails with errClaimLockBusy when another server
// holds the lock past claimLockWait, unless what is left still covers
// stopReserveWork.
func (h *stopHold) renew() error {
	b := h.b
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	mine := func() *stopRes {
		if s := b.stopping[h.id]; s != nil && s.own && s.token == h.token && b.stopLive(s, b.now()) {
			return s
		}
		return nil
	}
	lost := false
	var prevUntil time.Time
	err := b.update(claimLockWait, func() bool {
		s := mine()
		if s == nil {
			lost = true
			return false
		}
		prevUntil = s.until
		s.until = b.now().Add(stopReserveTTL)
		return b.fileFor(h.id) != nil
	})
	if errors.Is(err, errClaimLockBusy) {
		if s := mine(); s != nil && s.savedUntil.Sub(b.now()) >= stopReserveWork {
			return nil
		}
		return err
	}
	if err != nil {
		return err
	}
	if lost {
		return errStopLost
	}
	// If the reservation is backed by a shared file and was previously
	// persisted there, a failed write during renewal leaves other servers
	// seeing the older savedUntil. Fail closed when that cannot cover the
	// stop's work, and restore memory's until so it does not outrun disk.
	if b.fileFor(h.id) != nil {
		if s := mine(); s != nil && !s.savedUntil.IsZero() && s.savedUntil.Sub(b.now()) < stopReserveWork {
			s.until = prevUntil
			return errStopLost
		}
	}
	return nil
}

// unreserveStop ends the reservation token names on id, and hands the target
// to the first waiter in line. A later reservation on id is left alone.
func (b *claimBook) unreserveStop(id, token string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	mine := func() bool {
		if s := b.stopping[id]; s != nil && s.own && s.token == token {
			delete(b.stopping, id)
			return true
		}
		return false
	}
	if err := b.update(claimLockWait, mine); err != nil {
		// The file keeps the entry until its until; this server's next write
		// drops it, since fold never reads back one of its own.
		mine()
	}
}

// newStopToken is a token no other reservation shares.
func newStopToken() string { return rand.Text() }

// isStopping reports whether a server on this machine is stopping id.
func (b *claimBook) isStopping(id string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	return b.stoppingNow(id)
}

// has reports whether id has a live claim.
func (b *claimBook) has(id string) bool {
	if b == nil {
		return false
	}
	return b.held(id)
}

// heldBySession lists the targets whose claim session holds, so a share's
// claims can be released when it ends.
func (b *claimBook) heldBySession(session string) []string {
	if b == nil || session == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	var ids []string
	for id, c := range b.claims {
		if c.session == session {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// sessionsHereWithPrefix lists the distinct sessions starting with prefix
// that hold a claim taken through this server, so a restart can release the
// claims of shares that ended while it was down. A claim another server took
// through the shared file is left to that server.
func (b *claimBook) sessionsHereWithPrefix(prefix string) []string {
	if b == nil || prefix == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	set := map[string]bool{}
	for id, c := range b.claims {
		if !strings.HasPrefix(c.session, prefix) {
			continue
		}
		if b.shared != nil && b.fileFor(id) == b.shared && c.via != b.self {
			continue
		}
		set[c.session] = true
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// drop removes id's claim, whoever holds it, because the target is gone, and
// ends every wait for it. When another server holds the lock the claim stays
// until it lapses, which refuses nobody a device that no longer exists.
func (b *claimBook) drop(id, reason string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// A device that is gone goes to no waiter, so their waits end first,
	// even when the lock is busy and the claim stays.
	b.endWaits(id, waitDropped)
	_ = b.update(claimLockWait, func() bool {
		if b.dropped == nil {
			b.dropped = map[string]time.Time{}
		}
		b.dropped[id] = b.now()
		c := b.claims[id]
		if c == nil {
			return b.fileFor(id) != nil
		}
		delete(b.claims, id)
		b.follow.notify()
		delete(b.freed, id)
		b.trace(map[string]any{"action": "release", "target": id, "agent": c.agent, "session": c.session, "reason": reason})
		if b.ended != nil {
			b.ended(id)
		}
		return true
	})
}

// seen renews the claim when the caller holds it. Every agent endpoint calls
// it, reads included, so an agent reading the screen keeps its claim. The
// renewal reaches the file at most every claimSaveEvery, and not while
// another server holds the lock: seen does not wait for it, and the next call
// tries again.
func (b *claimBook) seen(id, agent, session string) {
	if b == nil {
		return
	}
	key := callerKey(agent, session)
	if key == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	c := b.claims[id]
	if c == nil || c.key() != key {
		return
	}
	c.seen, c.gen = b.now(), b.nextGrant()
	if c.seen.Sub(c.saved) >= claimSaveEvery {
		_ = b.update(0, func() bool {
			c := b.claims[id]
			return c != nil && c.key() == key
		})
	}
}

// hold keeps the caller's claim on id from lapsing until the returned func
// runs, which renews it. A request that waits on the device longer than the
// lease, such as a boot with a long ?wait=, calls it so the holder does not
// lose the device to its own wait. The file records the hold as lasting
// claimHoldMax, so it keeps the claim alive on every server, and no longer
// than that if this one dies. A caller without the claim holds nothing. The
// holder's hold fails with errClaimLockBusy, holding nothing, as take does.
func (b *claimBook) hold(id, agent, session string) (func(), error) {
	key := callerKey(agent, session)
	if b == nil || key == "" {
		return func() {}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// A caller without the claim holds nothing, so it never waits on the lock.
	b.view()
	if c := b.claims[id]; c == nil || c.key() != key {
		return func() {}, nil
	}
	var c *claim
	err := b.update(claimLockWait, func() bool {
		c = b.claims[id]
		if c == nil || c.key() != key {
			c = nil
			return false
		}
		c.holds++
		if until := b.now().Add(claimHoldMax); until.After(c.holdUntil) {
			c.holdUntil = until
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if c == nil {
		return func() {}, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			end := func() bool {
				c.holds--
				// A claim released or replaced during the hold is not renewed.
				if b.claims[id] != c {
					return false
				}
				c.seen, c.gen = b.now(), b.nextGrant()
				if c.holds == 0 {
					c.holdUntil = time.Time{}
				}
				return true
			}
			// The hold ends here either way. When another server holds the
			// lock, the end stands in memory and the next change writes it;
			// the file's holdUntil bounds it on the others meanwhile.
			if b.update(claimLockWait, end) != nil {
				end()
			}
		})
	}, nil
}

// refusal says why an agent may not act on id, or nil when it may. Hands-off
// comes first: it refuses the holder of a claim too.
func (b *claimBook) refusal(id, agent, session string) *ErrorResponse {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handsOff[id] {
		return &ErrorResponse{
			Error: fmt.Sprintf("%s is marked hands off; only a person at a viewer may drive it", id),
			Code:  ErrCodeHandsOff,
		}
	}
	b.view()
	c := b.claims[id]
	if c == nil {
		// A lapsed holder is told until it claims again; see ErrCodeClaimLapsed.
		key := callerKey(agent, session)
		at, ok := b.lapsed[lapseKey{id, key}]
		if !ok || b.now().Sub(at) >= claimLapsedFor {
			return nil
		}
		return &ErrorResponse{
			Error: fmt.Sprintf("your claim on %s lapsed after %s without a call; claim it again (POST /api/claims) before driving it", id, claimLease),
			Code:  ErrCodeClaimLapsed,
		}
	}
	if c.key() == callerKey(agent, session) {
		return nil
	}
	who := c.agent
	if who == "" {
		who = "another agent"
	}
	holder := b.info(id, c)
	if hint := otherSessionHint(holder, agent, session); hint != "" {
		return &ErrorResponse{
			Error: fmt.Sprintf("%s is claimed by %s%s", id, who, hint),
			Code:  ErrCodeClaimed, Claim: holder,
		}
	}
	return &ErrorResponse{
		Error: fmt.Sprintf("%s is claimed by %s; pick another device or wait for the claim to end", id, who),
		Code:  ErrCodeClaimed,
		Claim: holder,
	}
}

// acted notes that an agent's input went through on id, for the picker's
// driving badge.
func (b *claimBook) acted(id, agent string) {
	if b == nil {
		return
	}
	if agent == "" {
		agent = "agent"
	}
	b.mu.Lock()
	now := b.now()
	d := b.driving[id]
	if d.agent != agent || now.Sub(d.at) >= drivingShown {
		d.agent, d.since = agent, now
		b.follow.notify()
	}
	d.at = now
	b.driving[id] = d
	delete(b.waiting, id)
	b.mu.Unlock()
}

// allowed ends the wait of the caller agent and session on id, for one told
// it may act without an action reaching loupe. It is not shown driving, and
// another caller's wait stays.
func (b *claimBook) allowed(id, agent, session string) {
	if b == nil {
		return
	}
	if agent == "" {
		agent = "agent"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if w, ok := b.waiting[id]; ok && w.agent == agent && w.session == session {
		delete(b.waiting, id)
	}
}

// refusedAgent notes that agent was refused on id with code. A humanHeld
// refusal also shows the agent waiting; one that was already waiting keeps
// its first refusal's time.
func (b *claimBook) refusedAgent(id, agent, session, code string) {
	if b == nil {
		return
	}
	if agent == "" {
		agent = "agent"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.refused[id] = refusalNote{agent: agent, code: code, at: now}
	if code != ErrCodeHumanHeld {
		return
	}
	w, ok := b.waiting[id]
	if !ok || w.agent != agent || w.session != session || now.Sub(w.last) >= waitingShown {
		w = waiter{agent: agent, session: session, since: now}
	}
	w.last = now
	b.waiting[id] = w
}

// setHandsOff marks or clears id and writes the set. The change stands in
// memory even when the write fails, and the error says it will not survive a
// restart.
func (b *claimBook) setHandsOff(id string, on bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handsOff[id] == on {
		return nil
	}
	if on {
		b.handsOff[id] = true
		b.endWaits(id, waitHandsOff)
	} else {
		delete(b.handsOff, id)
	}
	b.follow.notify()
	b.trace(map[string]any{"action": "handsOff", "target": id, "on": on})
	return b.save()
}

// list returns every live claim, oldest first: this server's and those taken
// through other servers on the machine.
func (b *claimBook) list() []ClaimInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	out := []ClaimInfo{}
	for id, c := range b.claims {
		out = append(out, *b.info(id, c))
	}
	slices.SortFunc(out, func(a, b ClaimInfo) int {
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return strings.Compare(a.Target, b.Target)
	})
	return out
}

// isHandsOff reports whether the person marked id hands off.
func (b *claimBook) isHandsOff(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.handsOff[id]
}

// held reports whether id has a live claim. It does not renew it.
func (b *claimBook) held(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	return b.claims[id] != nil
}

// heldBy reports whether agent and session hold id's claim now.
func (b *claimBook) heldBy(id, agent, session string) bool {
	a, sess, ok := b.holderOf(id)
	return ok && callerKey(a, sess) == callerKey(agent, session)
}

// holderOf returns who holds id's claim, or ok false when nobody does.
func (b *claimBook) holderOf(id string) (agent, session string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	c := b.claims[id]
	if c == nil {
		return "", "", false
	}
	return c.agent, c.session, true
}

// heldSince reports when the claim that key (callerKey) holds on id began, or
// ok false when key does not hold it. Renewing keeps the time, so it tells one
// claim from the next by the same holder.
func (b *claimBook) heldSince(id, key string) (since time.Time, ok bool) {
	if b == nil || key == "" {
		return time.Time{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	c := b.claims[id]
	if c == nil || c.key() != key {
		return time.Time{}, false
	}
	return c.since, true
}

// holderHere is holderOf for a holder whose claim was last taken through this
// server, which is where its flag listener is. A claim taken through another
// server still refuses other agents here, but a flag raised here goes to
// whoever listens here, so it names no holder.
func (b *claimBook) holderHere(id string) (agent, session string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	c := b.claims[id]
	if c == nil || (b.shared != nil && b.fileFor(id) == b.shared && c.via != b.self) {
		return "", "", false
	}
	return c.agent, c.session, true
}

// lockBusy answers a change refused because another server holds the claims
// lock, and reports whether err was that.
func lockBusy(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errClaimLockBusy) {
		return false
	}
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{
		Error: "the claim lock is busy: another loupe server on this Mac has held it for " +
			claimLockWait.String() + "; nothing changed, retry",
		Code: ErrCodeClaimLockBusy,
	})
	return true
}

// shareGone answers a claim refused because the caller's share ended with
// 401, as the next request on its credential is, and reports whether it did.
func shareGone(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errSessionEnded) {
		return false
	}
	writeJSON(w, http.StatusUnauthorized, ErrorResponse{Error: "loupe: " + errSessionEnded.Error()})
	return true
}

// pollFollow checks for changes with no local writer. A writer may be
// waiting for a file lock; leave that check for the next tick so a
// disconnected viewer can still cancel its wait.
func (b *claimBook) pollFollow() {
	if b == nil || !b.mu.TryLock() {
		return
	}
	defer b.mu.Unlock()
	b.view()
	b.expireDrivers(b.now())
}

func (b *claimBook) expireDrivers(now time.Time) {
	for id, d := range b.driving {
		if now.Sub(d.at) >= drivingShown {
			delete(b.driving, id)
			b.follow.notify()
		}
	}
}

// decorate fills each row's claim, hands-off and driving fields.
func (b *claimBook) decorate(rows []TargetInfo) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	now := b.now()
	b.expireDrivers(now)
	for i := range rows {
		// A peer's claim, hands-off and driving are the owner's, which
		// arbitrates them; this book has nothing under a namespaced id.
		if rows[i].Server != "" {
			continue
		}
		id := rows[i].ID
		if c := b.claims[id]; c != nil {
			rows[i].Claim = b.info(id, c)
		}
		rows[i].HandsOff = b.handsOff[id]
		if d, ok := b.driving[id]; ok {
			rows[i].DrivenBy, rows[i].drivenSince = d.agent, d.since
		}
		if w, ok := b.waiting[id]; ok && now.Sub(w.last) < waitingShown {
			rows[i].Waiting = &WaitingInfo{Agent: w.agent, Session: w.session, Since: w.since}
		}
		if r, ok := b.refused[id]; ok && now.Sub(r.at) < refusedShown {
			rows[i].Refused = &RefusedInfo{Agent: r.agent, Code: r.code, At: r.at}
		}
	}
}

// validLink keeps a claim's link to an absolute https URL, the only kind the
// picker draws as a link.
func validLink(v string) bool {
	if v == "" {
		return true
	}
	if len(v) > claimLinkMax {
		return false
	}
	u, err := url.Parse(v)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// ClaimRequest is POST /api/claims' optional body. Agent and Session default
// to the X-Loupe-Agent and X-Loupe-Session headers.
type ClaimRequest struct {
	Agent   string `json:"agent,omitempty"`
	Session string `json:"session,omitempty"`
	Link    string `json:"link,omitempty"`
}

// handleClaims serves /api/claims: GET lists every claim, POST ?target=
// claims or renews one, and with ?wait= waits in line for one another agent
// holds, DELETE ?target= releases one.
func (s *Server) handleClaims(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		list := s.claims.list()
		// A share sees the claim on its own target only.
		if sc := credOf(r).scope(); sc != nil {
			matches := s.scopeMatcher(sc)
			kept := []ClaimInfo{}
			for _, c := range list {
				if matches(c.Target) {
					kept = append(kept, c)
				}
			}
			list = kept
		}
		writeJSON(w, http.StatusOK, list)
		return
	}
	if r.Method == http.MethodDelete {
		// A claim outlives its target when the device goes away under it, so
		// it can be released without one.
		if id := r.URL.Query().Get("target"); id != "" {
			if _, listed := s.mgr.TargetContext(r.Context(), id); !listed {
				s.releaseClaim(w, r, id)
				return
			}
		}
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	agent, session := agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession))
	wait, err := parseWait(r.URL.Query().Get("wait"), 0, claimWaitMax)
	if err != nil && r.Method == http.MethodPost {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	if pt, ok := t.(*target.PeerTarget); ok {
		if wait > 0 && r.Method == http.MethodPost {
			// The owner would hold the forwarded call past agentTimeout.
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				Error: fmt.Sprintf("?wait= is not supported for %s, a target on another loupe server; claim it through that server", id),
			})
			return
		}
		s.forwardToOwner(w, r, pt, "/api/claims", agent, session)
		return
	}
	if r.Method == http.MethodDelete {
		s.releaseClaim(w, r, id)
		return
	}
	var req ClaimRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "body: " + err.Error()})
			return
		}
	}
	if req.Agent != "" {
		agent = agentName(req.Agent)
	}
	// A share's claim is held as the share (serveScoped), so the body may
	// not name another session.
	if req.Session != "" && credOf(r).scope() == nil {
		session = agentName(req.Session)
	}
	if agent == "" && session == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: "a claim needs a name: send X-Loupe-Agent (and X-Loupe-Session), or agent in the body; printable ASCII, 64 bytes at most",
		})
		return
	}
	if !validLink(req.Link) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "link must be an absolute https URL of at most 512 bytes"})
		return
	}
	if wait > 0 {
		s.waitForClaim(w, r, id, agent, session, req.Link, wait)
		return
	}
	got, holder, err := s.claims.take(id, agent, session, req.Link)
	if errors.Is(err, errTargetStopping) {
		s.claimStopping(w, r, id, agent, session)
		return
	}
	if lockBusy(w, err) || shareGone(w, err) {
		return
	}
	if holder != nil {
		s.claimRefused(w, r, id, agent, session, holder, "")
		return
	}
	s.claimTaken(w, r, id, got)
}

// waitForClaim is POST /api/claims?wait=: the claim now, or once its holder's
// ends, or a refusal when the wait ends without it.
func (s *Server) waitForClaim(w http.ResponseWriter, r *http.Request, id, agent, session, link string, wait time.Duration) {
	if session == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: "waiting for a claim needs a session, which keeps your place in line: send X-Loupe-Session (loupe claim: LOUPE_SESSION or -session)",
		})
		return
	}
	got, holder, reason, err := s.claims.wait(r.Context(), id, agent, session, link, wait)
	if errors.Is(err, errTargetStopping) {
		s.claimStopping(w, r, id, agent, session)
		return
	}
	if lockBusy(w, err) || shareGone(w, err) {
		return
	}
	if got != nil {
		s.claimTaken(w, r, id, got)
		return
	}
	switch reason {
	case waitHungUp:
		return
	case waitShareEnded:
		shareGone(w, errSessionEnded)
	case waitHandsOff:
		s.trace.Record(map[string]any{"kind": "agent", "target": id, "action": "claim", "refused": ErrCodeHandsOff, "agent": agent, "session": session, "ua": r.UserAgent()})
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is marked hands off; only a person at a viewer may drive it", id),
			Code:  ErrCodeHandsOff,
		})
	case waitDropped:
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("%s was deleted while you waited for it", id)})
	case waitClosing:
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "loupe is restarting, which ends every wait; wait again once it is back"})
	case waitReplaced:
		s.claimRefused(w, r, id, agent, session, holder, "; a newer wait from this session took this one's place in line")
	default:
		s.claimRefused(w, r, id, agent, session, holder, fmt.Sprintf("; waited %s, and your place in line is kept for %s if you wait again", wait, claimWaitGrace))
	}
}

// claimRefused answers a claim another agent holds with 409 claimedBy, and
// traces it. note ends the error.
func (s *Server) claimRefused(w http.ResponseWriter, r *http.Request, id, agent, session string, holder *ClaimInfo, note string) {
	rec := map[string]any{"kind": "agent", "target": id, "action": "claim", "refused": ErrCodeClaimed, "agent": agent, "session": session, "ua": r.UserAgent()}
	if holder != nil {
		rec["claimedBy"] = holder.Agent
	}
	s.trace.Record(rec)
	if holder == nil {
		// The claim ended as the wait did; nothing holds it now.
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s was not granted to you%s; claim it again", id, note),
			Code:  ErrCodeClaimed,
		})
		return
	}
	writeJSON(w, http.StatusConflict, ErrorResponse{
		Error: fmt.Sprintf("%s is already claimed by %s%s%s", id, cmpOr(holder.Agent, "another agent"), otherSessionHint(holder, agent, session), note),
		Code:  ErrCodeClaimed, Claim: holder,
	})
}

// claimTaken answers a claim taken or renewed with its 200, or with 502
// when the simulator behind it stays frozen, or 401 when the share guest
// asking was signed out meanwhile. On either failure a claim this call made
// ends, unless the caller renewed it since (claimBook.rollback); a renewed
// one stays the caller's. A rollback that fails says so in the 502.
func (s *Server) claimTaken(w http.ResponseWriter, r *http.Request, id string, got *ClaimInfo) {
	// A claim keeps the emulator out of the idle pause (see pauseIdle), so one
	// the clock paused before the claim is resumed now: raw `adb install` on
	// a paused VM hangs. Best effort; the pause pass never starts on a claimed
	// emulator, so a failed resume is not a claim failure.
	s.mgr.WakeEmulator(r.Context(), id)
	// The same for a frozen simulator, and its idle clock restarts: an
	// agent's raw simctl call does not pass through loupe's thaw.
	if err := s.mgr.WakeSimulator(r.Context(), id); err != nil {
		msg := fmt.Sprintf("claim %s: %v", id, err)
		if _, rerr := s.claims.rollback(id, got); rerr != nil {
			msg += fmt.Sprintf("; the claim could not be ended, so it stands until you release it or it lapses: %v", rerr)
			s.trace.Record(map[string]any{"kind": "agent", "target": id, "action": "claimRollback", "agent": got.Agent, "session": got.Session, "error": rerr.Error()})
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: msg})
		return
	}
	// A claim that lapsed before this one left its settings to put back.
	s.settleSettings(id)
	if sess, ok := s.mgr.Session(id); ok {
		if since, ok := sess.SinceHumanInput(); ok {
			ms := since.Milliseconds()
			got.RecentHumanInputMs = &ms
		}
	}
	// The guest was signed out meanwhile. Its share may live on, so the claim
	// this call made is ended here.
	if setupEnded(r.Context()) {
		if _, err := s.claims.rollback(id, got); err != nil {
			s.trace.Record(map[string]any{"kind": "agent", "target": id, "action": "claimRollback", "agent": got.Agent, "session": got.Session, "error": err.Error()})
		}
		shareGone(w, errSessionEnded)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// claimStopping answers 409 busy to a claim refused because a server on
// this machine is shutting down, deleting or stopping the target
// (errTargetStopping). Nothing was granted.
func (s *Server) claimStopping(w http.ResponseWriter, r *http.Request, id, agent, session string) {
	s.trace.Record(map[string]any{"kind": "agent", "target": id, "action": "claim", "refused": ErrCodeBusy, "agent": agent, "session": session, "ua": r.UserAgent()})
	writeJSON(w, http.StatusConflict, ErrorResponse{
		Error: fmt.Sprintf("%s is being shut down or deleted; claim it again once that has ended", id),
		Code:  ErrCodeBusy,
	})
}

// releaseClaim is DELETE /api/claims for id. A target that is not listed
// and has no claim is 404, as any other call naming it is.
func (s *Server) releaseClaim(w http.ResponseWriter, r *http.Request, id string) {
	agent, session := agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession))
	if _, listed := s.mgr.TargetContext(r.Context(), id); !listed && !s.claims.has(id) {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("no target %q", id)})
		return
	}
	force := r.URL.Query().Get("force") == "1"
	holder, gone, released, err := s.claims.release(id, agent, session, force)
	if lockBusy(w, err) {
		return
	}
	if holder != nil {
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is claimed by someone else%s; ?force=1 releases it anyway", id, otherSessionHint(holder, agent, session)),
			Code:  ErrCodeClaimed, Claim: holder,
		})
		return
	}
	if released {
		s.settleSettings(id)
		if sess, ok := s.mgr.Session(id); ok {
			sess.AgentGone(gone)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandsOffResponse is POST /api/devices/handsoff's 200. Warning is set when
// the change took effect but could not be saved.
type HandsOffResponse struct {
	Target   string `json:"target"`
	HandsOff bool   `json:"handsOff"`
	Warning  string `json:"warning,omitempty"`
}

// handleHandsOff is POST /api/devices/handsoff?target=&on=1|0.
func (s *Server) handleHandsOff(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, ok := t.(*target.PeerTarget); ok {
		s.forwardToOwner(w, r, pt, "/api/devices/handsoff", "", "")
		return
	}
	on := r.URL.Query().Get("on")
	if on != "1" && on != "0" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "?on= must be 1 or 0"})
		return
	}
	resp := HandsOffResponse{Target: t.ID(), HandsOff: on == "1"}
	if err := s.claims.setHandsOff(t.ID(), on == "1"); err != nil {
		resp.Warning = "applied, but not saved, so a restart forgets it: " + err.Error()
	}
	// Other servers on the Mac cannot read this server's mark, so it goes
	// into the shared idle clock before the answer, and a freeze or idle
	// shutdown already deciding is waited out. Outside m.mu and b.mu, which
	// a freeze takes under the simulator's lock.
	if sim, ok := t.(*ios.Simulator); ok && on == "1" {
		if err := sim.MarkHeld(r.Context()); err != nil {
			resp.Warning = strings.TrimPrefix(resp.Warning+"; ", "; ") + "marked here, but a freeze or shutdown already under way could not be waited out: " + err.Error()
		} else if sim.Paused() {
			resp.Warning = strings.TrimPrefix(resp.Warning+"; ", "; ") + "marked, but it froze before the mark; the next use thaws it"
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// SetHandsOffPath loads the hands-off set from path and keeps it there.
func (s *Server) SetHandsOffPath(path string) error { return s.claims.load(path) }

// SetClaimsPaths loads the claims from local, this server's own file, and
// shared, the file every loupe server on the machine reads, and keeps them
// there. self is this server's listen address: a claim records the server it
// was taken through, and only that one names the holder on a flag.
func (s *Server) SetClaimsPaths(local, shared, self string) error {
	s.claims.self = self
	return s.claims.loadClaims(local, shared)
}

func cmpOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// otherSessionHint ends a claimedBy refusal whose holder has the caller's
// agent name under a different session, which is most often the caller
// itself: a session ID that changed, or loupe mcp and the agent's own HTTP
// calls sending different ones.
func otherSessionHint(holder *ClaimInfo, agent, session string) string {
	if holder == nil || agent == "" || holder.Agent != agent || holder.Session == session {
		return ""
	}
	return fmt.Sprintf(" under session %q, not this call's %q; if that claim is yours, send that session as X-Loupe-Session (loupe mcp: -session or LOUPE_SESSION)", holder.Session, session)
}

// forwardToOwner sends a claims or hands-off request for a peer target to the
// owner, which arbitrates them, and writes its answer back with the owner's
// target id turned into this server's. This server's book never holds a peer
// id.
func (s *Server) forwardToOwner(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, route, agent, session string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "body: " + err.Error()})
		return
	}
	q := r.URL.Query()
	q.Del("target")
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	ctx = target.WithPeerAs(ctx, target.PeerAs{Agent: agent, Session: session})
	status, out, retry, err := pt.Forward(ctx, r.Method, route, q, body)
	if err != nil {
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	if len(out) == 0 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(pt.HubID(out))
}
