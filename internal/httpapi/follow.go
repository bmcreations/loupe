package httpapi

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func init() { AddCapability(CapFollow) }

// followChanges is shared by the manager and its claim book. Writers may
// hold either lock, so nothing holding mu can call back into either one.
type followChanges struct {
	mu      sync.Mutex
	rev     int64
	changed chan struct{}
	boots   []*followBoot
}

type followBoot struct {
	id, agent, session string
	since              time.Time
	detached           bool
}

func (f *followChanges) notify() {
	if f == nil { // A standalone claim book has no followers.
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bump()
}

func (f *followChanges) bump() {
	f.rev++
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

// Two callers can be waiting for the same device to boot. One timing out
// must not remove the other's boot.
func (f *followChanges) boot(id string, c inputCaller, since time.Time) func() {
	return f.startBoot(id, c, since, false)
}

// A wait=0 boot has one worker but may be followed by several sessions.
// Only the first caller gets a finish function and starts the worker.
func (f *followChanges) startBoot(id string, c inputCaller, since time.Time, detached bool) func() {
	if c.person || c.viewer != 0 {
		c = inputCaller{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	joined := false
	if detached {
		for _, active := range f.boots {
			if active.detached && active.id == id {
				if c.session == "" || active.session == c.session {
					return nil
				}
				joined = true
			}
		}
	}
	b := &followBoot{id, c.agent, c.session, since, detached}
	f.boots = append(f.boots, b)
	f.bump()
	if joined {
		return nil
	}
	return func() {
		f.mu.Lock()
		f.boots = slices.DeleteFunc(f.boots, func(active *followBoot) bool {
			return active == b || detached && active.detached && active.id == id
		})
		f.bump()
		f.mu.Unlock()
	}
}

func (f *followChanges) watch() (int64, <-chan struct{}, []*followBoot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{})
	}
	// Zero is reserved for the first request, even with no devices.
	return f.rev + 1, f.changed, slices.Clone(f.boots)
}

// followRows uses only the inventory already in memory. Targets would also
// describe devices, and agentTarget would wake them and renew claims.
func (m *Manager) followRows() []TargetInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.peerRowsLocked()
	for id, t := range m.targets {
		if _, peer := t.(*target.PeerTarget); peer {
			continue
		}
		row := TargetInfo{ID: id, Available: m.unavailable(id, t) == nil}
		row.checkStream(t)
		if b, ok := t.(target.Booter); ok {
			row.BootsOnOpen = b.BootsOnOpen()
		}
		if b, ok := t.(bootUnfinisher); ok && b.BootUnfinished() {
			row.State = "booting"
		}
		if sim, ok := t.(*ios.Simulator); ok && sim.Info().State == "Booting" {
			row.State = "booting"
		}
		if avd, ok := t.(*android.Emulator); ok && avd.BootingAs() != "" {
			row.State = "booting"
		}
		rows = append(rows, row)
	}
	return rows
}

func pickFollow(mode string, rows []TargetInfo, boots []*followBoot) FollowResponse {
	session := strings.TrimPrefix(mode, "session:")
	out := FollowResponse{Mode: mode, Reason: FollowNone, Readiness: FollowNone}
	best := 0
	for _, row := range rows {
		state := "up"
		if row.BootsOnOpen {
			state = "stopped"
		}
		if row.State == "booting" || row.State == "stopped" {
			state = row.State
		}
		var boot *followBoot
		for _, b := range boots {
			if b.id != row.ID {
				continue
			}
			state = "booting"
			if (mode == "active" || b.session == session) && (boot == nil || b.since.After(boot.since)) {
				boot = b
			}
		}
		var rank int
		var reason, agent, owner string
		var since time.Time
		switch c := row.Claim; {
		case c != nil && (mode == "active" || c.Session == session):
			rank, reason, agent, owner, since = 3, FollowClaim, c.Agent, c.Session, c.Since
		case mode == "active" && row.DrivenBy != "":
			rank, reason, agent, since = 2, FollowDriven, row.DrivenBy, row.drivenSince
		case boot != nil:
			rank, reason, agent, owner, since = 1, FollowBoot, boot.agent, boot.session, boot.since
		default:
			continue
		}
		if rank < best {
			continue
		}
		if rank == best && (since.Before(*out.Since) || since.Equal(*out.Since) && row.ID >= *out.Target) {
			continue
		}
		best = rank
		out.Reason, out.Agent, out.Session, out.Since = reason, agent, owner, &since
		out.Target, out.State = &row.ID, state
		switch {
		case row.HandsOff || !row.Available:
			out.Readiness = FollowBlocked
		case state != "up":
			out.Readiness = FollowWaiting
		default:
			out.Readiness = FollowReady
		}
	}
	return out
}

func (s *Server) handleFollow(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("mode")
	id, ok := strings.CutPrefix(mode, "session:")
	if mode != "active" && (!ok || id == "" || agentName(id) != id) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "mode must be active or session:<id>"})
		return
	}
	var after int64
	if q.Has("after") {
		n, err := strconv.ParseInt(q.Get("after"), 10, 64)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "after must be a revision"})
			return
		}
		after = n
	}
	wait := 25 * time.Second
	if q.Has("waitMs") {
		n, err := strconv.ParseUint(q.Get("waitMs"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "waitMs must be a number of milliseconds"})
			return
		}
		wait = time.Duration(min(n, 30000)) * time.Millisecond
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	// As with a claim wait, check for leases expiring or another server
	// writing the shared file. Neither has a local writer to wake us.
	tick := time.NewTicker(claimWaitTick)
	defer tick.Stop()
	for r.Context().Err() == nil {
		rev, changed, boots := s.mgr.follow.watch()
		if rev == after && wait > 0 {
			// Refresh only the book while waiting. No inventory scan
			// is needed until a change or the caller's deadline.
			s.claims.pollFollow()
			select {
			case <-r.Context().Done():
				return
			case <-changed:
			case <-tick.C:
			case <-timer.C:
				wait = 0
			}
			continue
		}
		rows := s.mgr.followRows()
		s.claims.decorate(rows)
		// Subscribe before reading either source. If a change crossed
		// those reads, never attach the newer revision to stale rows.
		select {
		case <-r.Context().Done():
			return
		case <-changed:
			continue
		default:
		}
		answer := pickFollow(mode, rows, boots)
		answer.Rev = rev
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, answer)
		return
	}
}

// The peer's row gives the driver but no timestamp. Date each run from
// the first poll that saw it. Idle time and lease renewals change on most
// polls and must not keep waking followers.
func updateFollowPeer(row *TargetInfo, old TargetInfo, now time.Time) bool {
	if row.DrivenBy != "" {
		row.drivenSince = old.drivenSince
		if row.DrivenBy != old.DrivenBy {
			row.drivenSince = now
		}
	}
	a, b := row.Claim, old.Claim
	return row.ID != old.ID || row.DrivenBy != old.DrivenBy ||
		row.Available != old.Available || row.HandsOff != old.HandsOff ||
		row.BootsOnOpen != old.BootsOnOpen || row.State != old.State ||
		(a == nil) != (b == nil) || a != nil && (a.Agent != b.Agent || a.Session != b.Session || !a.Since.Equal(b.Since))
}

func (m *Manager) followPeers(rows []TargetInfo) {
	old := make(map[string]TargetInfo, len(m.peerRows))
	for _, row := range m.peerRows {
		old[row.ID] = row
	}
	now := time.Now()
	for i := range rows {
		if updateFollowPeer(&rows[i], old[rows[i].ID], now) {
			m.follow.notify()
		}
	}
}
