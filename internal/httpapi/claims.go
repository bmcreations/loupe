package httpapi

import (
	"context"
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
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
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
	Target  string    `json:"target"`
	Agent   string    `json:"agent,omitempty"`
	Session string    `json:"session,omitempty"`
	Link    string    `json:"link,omitempty"`
	Since   time.Time `json:"since"`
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
	// fresh is set on the answer to the call that made the claim, as
	// against one that renewed it. It never leaves the server.
	fresh bool
	// token names the take or grant that last made this claim provisional,
	// so claimUndone gives back that one and not a later call's. It never
	// leaves the server.
	token uint64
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
	// provisional is set from the take or grant that made the claim until
	// claimTaken has checked it against a shutdown or delete of the target.
	// Until then it may still be given back, so a second call from the same
	// caller is not a renewal of something the caller holds. In memory only.
	provisional bool
	// token is the take or grant that last set provisional; see
	// ClaimInfo.token. Zero for a claim that was never provisional here.
	token uint64
}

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
	agent string
	at    time.Time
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
	mu       sync.Mutex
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
	// owed is who holds each claim that was refused but could not be given
	// back (claimUndone), by target. That holder's next take answers as a
	// new claim does, so it is checked again instead of passing as a
	// renewal. In memory only. Guarded by mu with claims.
	owed map[string]string
	// lastToken is the newest claim.token handed out. Guarded by mu.
	lastToken uint64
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
		owed:     map[string]string{},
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
		b.handsOff[id] = true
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
		}
		c.agent, c.link, c.saved, c.holdUntil, c.via = sc.Agent, sc.Link, sc.Seen, sc.HoldUntil, sc.Via
		if sc.Seen.After(c.seen) {
			c.seen = sc.Seen
		}
	}
	for id := range b.claims {
		if b.fileFor(id) == f && !inFile[id] {
			delete(b.claims, id)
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
		b.freed[id] = "lapse"
		b.noteLapse(id, c.key())
		b.trace(map[string]any{"action": "claimExpired", "target": id, "agent": c.agent, "session": c.session, "idleMs": now.Sub(c.seen).Milliseconds()})
		if b.ended != nil {
			b.ended(id)
		}
		dropped = true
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
					Target: id, Agent: c.agent, Session: c.session, Link: c.link,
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
		slices.SortFunc(d.Claims, func(a, b savedClaim) int { return strings.Compare(a.Target, b.Target) })
		slices.SortFunc(d.Lapsed, func(a, b savedLapse) int { return a.At.Compare(b.At) })
		if err := f.write(d); err != nil {
			b.trace(map[string]any{"action": "claimSaveFailed", "error": err.Error()})
			continue
		}
		for id, c := range b.claims {
			if b.fileFor(id) == f {
				c.saved = c.seen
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
		Target: id, Agent: c.agent, Session: c.session, Link: c.link,
		Since: c.since, IdleMs: idle.Milliseconds(), LeaseExpiresAt: expires,
		Waiters: b.waiters(id), token: c.token,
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
// past claimLockWait.
func (b *claimBook) take(id, agent, session, link string) (got, holder *ClaimInfo, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := callerKey(agent, session)
	err = b.update(claimLockWait, func() bool {
		now := b.now()
		if c := b.claims[id]; c != nil {
			if c.key() != key {
				holder = b.info(id, c)
				return false
			}
			changed := c.agent != agent || (link != "" && link != c.link) || c.via != b.self
			c.agent, c.seen, c.via = agent, now, b.self
			if link != "" {
				c.link = link
			}
			// A claim still waiting for claimTaken's check is not yet the
			// caller's to renew: it may be given back a moment later, and a
			// renewal that skipped the check would be answered 200 for it.
			// This call takes the check over, so an earlier call's give-back
			// (claimUndone) no longer reaches the claim.
			fresh := b.owed[id] == key || c.provisional
			if fresh {
				c.provisional = true
				c.token = b.newToken()
			}
			got = b.info(id, c)
			got.fresh = fresh
			delete(b.owed, id)
			return changed || now.Sub(c.saved) >= claimSaveEvery
		}
		c := &claim{agent: agent, session: session, link: link, since: now, seen: now, via: b.self, provisional: true, token: b.newToken()}
		b.claims[id] = c
		delete(b.lapsed, lapseKey{id, key})
		delete(b.owed, id)
		// A caller whose wait ran out takes its place in line with it.
		b.queues[id] = slices.DeleteFunc(b.queues[id], func(q *queued) bool { return q.key() == key && !q.gone.IsZero() })
		if len(b.queues[id]) == 0 {
			delete(b.queues, id)
		}
		b.trace(map[string]any{"action": "claim", "target": id, "agent": agent, "session": session})
		got = b.info(id, c)
		got.fresh = true
		return true
	})
	return got, holder, err
}

// release ends the target's claim. A caller that does not hold it is refused
// with the holder unless force is set, which is for a person in the picker.
// Releasing a target nobody holds succeeds. released reports whether a claim
// ended and gone is its holder's agent name; the holder's driving badge ends
// with the claim. It fails with errClaimLockBusy, ending nothing, as take
// does.
func (b *claimBook) release(id, agent, session string, force bool) (holder *ClaimInfo, gone string, released bool, err error) {
	return b.releaseToken(id, agent, session, force, 0)
}

// newToken is the next claim.token. Called with mu held.
func (b *claimBook) newToken() uint64 {
	b.lastToken++
	return b.lastToken
}

// releaseToken is release for the one claim a take made: a non-zero token
// ends the claim only while it is still that one's. A later call from the
// same caller that took the check over (take) has its own token, so this
// leaves its claim alone and releases nothing.
func (b *claimBook) releaseToken(id, agent, session string, force bool, token uint64) (holder *ClaimInfo, gone string, released bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	err = b.update(claimLockWait, func() bool {
		c := b.claims[id]
		if c == nil || (token != 0 && c.token != token) {
			return false
		}
		if !force && c.key() != callerKey(agent, session) {
			holder = b.info(id, c)
			return false
		}
		delete(b.claims, id)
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

// owe records that the caller's claim on id, the one token names, was refused
// and is still in the book, so its next take is not passed as a renewal.
func (b *claimBook) owe(id, agent, session string, token uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.claims[id]; c != nil && c.key() == callerKey(agent, session) && c.token == token {
		b.owed[id] = c.key()
	}
}

// settle ends the caller's claim on id being provisional: claimTaken has
// checked it, and a later call from the caller is a renewal. It reports
// whether the caller still holds the claim. It does not when another call from
// the same caller gave it back (claimUndone) after this one's take renewed it.
func (b *claimBook) settle(id, agent, session string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.claims[id]
	if c == nil || c.key() != callerKey(agent, session) {
		return false
	}
	c.provisional = false
	return true
}

// has reports whether id has a live claim.
func (b *claimBook) has(id string) bool {
	if b == nil {
		return false
	}
	return b.held(id)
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
		c := b.claims[id]
		if c == nil {
			return false
		}
		delete(b.claims, id)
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
	c.seen = b.now()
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
				c.seen = b.now()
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
	b.driving[id] = driver{agent: agent, at: b.now()}
	delete(b.waiting, id)
	b.mu.Unlock()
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

// held reports whether id has a live claim. It does not renew it.
func (b *claimBook) held(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	return b.claims[id] != nil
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

// decorate fills each row's claim, hands-off and driving fields.
func (b *claimBook) decorate(rows []TargetInfo) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	now := b.now()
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
		if d, ok := b.driving[id]; ok && now.Sub(d.at) < drivingShown {
			rows[i].DrivenBy = d.agent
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
		writeJSON(w, http.StatusOK, s.claims.list())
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
	if req.Session != "" {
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
	if lockBusy(w, err) {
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
	if lockBusy(w, err) {
		return
	}
	if got != nil {
		s.claimTaken(w, r, id, got)
		return
	}
	switch reason {
	case waitHungUp:
		return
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

// claimTaken answers a claim taken or renewed with its 200, or gives back
// one made while the target is being shut down or deleted.
func (s *Server) claimTaken(w http.ResponseWriter, r *http.Request, id string, got *ClaimInfo) {
	// A shutdown, a delete and both automatic stops reserve the target
	// (lifeBusy) before they read its claims for the last time, and this
	// claim was written before lifeInFlight is read here. So one side always
	// sees the other: a claim that lands after that last read is given back
	// here instead of standing on an emulator about to be killed. Both can
	// back off at once, the stop for this pass and the claim with a 409,
	// which is safe. A renewal is the holder's own and passes. The Manager's
	// lock and the book's are taken one at a time here; where they nest the
	// order is Manager.mu, then claimBook.mu, and nothing under the book's
	// lock calls the Manager.
	if got.fresh && s.lifeInFlight(id) {
		s.claimUndone(w, r, id, got)
		return
	}
	// Two calls from one caller can both be fresh (the second renewed a claim
	// the first had not yet checked). If the first gave the claim back during
	// a shutdown that has since ended, this one's check above passes with
	// nothing left to settle: it must not answer 200 for a claim not held.
	if !s.claims.settle(id, got.Agent, got.Session) {
		s.claimGivenBack(w, r, id, got)
		return
	}
	// A claim keeps the emulator out of the idle pause (see pauseIdle), so one
	// the clock paused before the claim is resumed now: raw `adb install` on
	// a paused VM hangs. Best effort; the pause pass never starts on a claimed
	// emulator, so a failed resume is not a claim failure.
	s.mgr.WakeEmulator(r.Context(), id)
	// A claim that lapsed before this one left its settings to put back.
	s.settleSettings(id)
	if sess, ok := s.mgr.Session(id); ok {
		if since, ok := sess.SinceHumanInput(); ok {
			ms := since.Milliseconds()
			got.RecentHumanInputMs = &ms
		}
	}
	writeJSON(w, http.StatusOK, got)
}

// claimGivenBack answers 409 busy to a call whose claim ended before this one
// was checked. Nothing is left to release; the caller takes the claim again.
// A fresh call lost it to another call from the same caller that gave it back
// during a shutdown or delete. A plain renewal lost it to a release of the
// holder's own, and no shutdown or delete need have happened.
func (s *Server) claimGivenBack(w http.ResponseWriter, r *http.Request, id string, got *ClaimInfo) {
	s.trace.Record(map[string]any{"kind": "agent", "target": id, "action": "claim", "refused": ErrCodeBusy, "agent": got.Agent, "session": got.Session, "ua": r.UserAgent()})
	msg := fmt.Sprintf("the claim on %s was released while this call renewed it; claim it again", id)
	if got.fresh {
		msg = fmt.Sprintf("%s was being shut down or deleted when the claim was made, and it was given back; claim it again", id)
	}
	writeJSON(w, http.StatusConflict, ErrorResponse{Error: msg, Code: ErrCodeBusy})
}

// claimUndone gives back a claim made during a shutdown or delete of id and
// answers 409 busy. When the release cannot take the claim lock the claim
// stands until its holder releases it or it lapses, and the answer is the
// same: the caller is told it does not have the target. Its next take is
// then checked as a new claim is (claimBook.owe), so trying again during the
// shutdown is refused again and the claim given back.
func (s *Server) claimUndone(w http.ResponseWriter, r *http.Request, id string, got *ClaimInfo) {
	// Only the claim this call took: a later call from the same caller may
	// have taken the check over and been answered 200 for it by now.
	_, _, _, err := s.claims.releaseToken(id, got.Agent, got.Session, false, got.token)
	rec := map[string]any{"kind": "agent", "target": id, "action": "claim", "refused": ErrCodeBusy, "agent": got.Agent, "session": got.Session, "ua": r.UserAgent()}
	if err != nil {
		// Another server holds the claims lock, so the claim stays in the
		// book. The caller's next try would be a renewal of it and pass.
		s.claims.owe(id, got.Agent, got.Session, got.token)
		rec["err"] = err.Error()
	}
	s.trace.Record(rec)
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
