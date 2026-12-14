package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
)

// A held share lives exactly as long as its owner's connection. POST
// /api/shares with hold set answers the share as the first line of an
// NDJSON stream and keeps the response open; the share is revoked, the same
// way DELETE /api/shares/{id} revokes it, the moment that request ends for
// any reason: the owner closes it, the owner's process dies, the server
// shuts down. A restart cannot carry the connection over, so the next start
// revokes every held share (armLiveShares), and its direct credentials and
// streams end with it. Re-sharing is the only way back.

// ShareHoldEvent is every line of a held POST /api/shares after the first,
// which is the ShareResponse.
type ShareHoldEvent struct {
	// Event is "alive", the heartbeat, or "ended", the last line: the share
	// was revoked or reached its deadline while the owner held it.
	Event string `json:"event"`
	// Why is the end's cause, "revoke" or "deadline", on "ended".
	Why string `json:"why,omitempty"`
}

const (
	holdAlive = "alive"
	holdEnded = "ended"
)

// shareHoldBeat is how often a held share's connection carries a line. The
// owner takes a long silence as a lost server, and a failed write here ends
// the share. A var so tests can shorten it.
var shareHoldBeat = 2 * time.Second

// shareHolds are the owner connections open now, by share id. The zero
// value is ready to use.
type shareHolds struct {
	mu     sync.Mutex
	byID   map[string]*shareHold
	closed bool
}

type shareHold struct {
	cancel context.CancelFunc
	// ended carries the end's cause when the share ends while held.
	ended chan string
}

func (h *shareHolds) add(id string, cancel context.CancelFunc) (*shareHold, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	if h.byID == nil {
		h.byID = map[string]*shareHold{}
	}
	hold := &shareHold{cancel: cancel, ended: make(chan string, 1)}
	h.byID[id] = hold
	return hold, true
}

func (h *shareHolds) remove(id string, hold *shareHold) {
	h.mu.Lock()
	if h.byID[id] == hold {
		delete(h.byID, id)
	}
	h.mu.Unlock()
}

// ended tells a share's owner connection that the share ended.
func (h *shareHolds) ended(id, why string) {
	h.mu.Lock()
	hold := h.byID[id]
	h.mu.Unlock()
	if hold == nil {
		return
	}
	select {
	case hold.ended <- why:
	default:
	}
}

// closeAll ends every owner connection, and refuses new ones.
func (h *shareHolds) closeAll() {
	h.mu.Lock()
	h.closed = true
	holds := make([]*shareHold, 0, len(h.byID))
	for _, hold := range h.byID {
		holds = append(holds, hold)
	}
	h.mu.Unlock()
	for _, hold := range holds {
		hold.cancel()
	}
}

// EndShareHolds ends every held share, for a server shutting down: Shutdown
// waits for running requests, and an owner connection runs until it ends.
func (s *Server) EndShareHolds() {
	s.shares.holds.closeAll()
}

// holdShare answers a share the server just created and holds the response
// open as its owner connection. Returning revokes the share.
func (s *Server) holdShare(w http.ResponseWriter, r *http.Request, resp ShareResponse) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	why := "disconnect"
	hold, ok := s.shares.holds.add(resp.ID, cancel)
	if !ok {
		// The server is shutting down: the share would not outlive this
		// answer, so it is not handed out.
		s.revokeHeld(r, resp.ID, "shutdown")
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "the server is shutting down; share again once it is back"})
		return
	}
	defer func() {
		s.shares.holds.remove(resp.ID, hold)
		s.revokeHeld(r, resp.ID, why)
	}()

	// HTTP/1 notices a closed connection only once the body has been read
	// to its end, which the JSON decoder does not do.
	_, _ = io.Copy(io.Discard, r.Body)

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusCreated)
	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)
	if enc.Encode(resp) != nil || rc.Flush() != nil {
		why = "write"
		return
	}
	beat := time.NewTicker(shareHoldBeat)
	defer beat.Stop()
	for {
		ev := ShareHoldEvent{Event: holdAlive}
		select {
		case <-ctx.Done():
			if s.shares.holds.isClosed() {
				why = "shutdown"
			}
			return
		case cause := <-hold.ended:
			row, ok := s.pairing.Get(resp.ID)
			ev = ShareHoldEvent{Event: holdEnded, Why: noticedEndCause(cause, row, ok)}
		case <-beat.C:
			row, ok := s.pairing.Get(resp.ID)
			// After Get: it can wait on the store's lock behind a revoke,
			// and a time read before it could predate that revoke's stamp.
			now := time.Now()
			if !ok || !row.Live(now) {
				ev = ShareHoldEvent{Event: holdEnded, Why: heldEndCause(row, ok, resp.NotAfter, now)}
			}
		}
		if enc.Encode(ev) != nil || rc.Flush() != nil {
			why = "write"
			return
		}
		if ev.Event == holdEnded {
			why = "ended"
			return
		}
	}
}

// rowEndCause names a held share's end from its row's revoke stamp: a
// revoke stamped before the share's deadline (the earlier of ExpiresAt and
// Scope.NotAfter) is "revoke", one stamped at the deadline or after it is
// "deadline". It is "" when the row is gone or not revoked. The heartbeat
// and the owner connection's notice both read the cause from here, so the
// owner hears the same cause whichever of them, the deadline timer or the
// revoke, reaches it first.
func rowEndCause(row pairing.Session, ok bool) string {
	if !ok || row.RevokedAt == nil {
		return ""
	}
	if row.RevokedAt.Before(rowDeadline(row)) {
		return "revoke"
	}
	return "deadline"
}

func rowDeadline(row pairing.Session) time.Time {
	if row.Scope != nil && row.Scope.NotAfter.Before(row.ExpiresAt) {
		return row.Scope.NotAfter
	}
	return row.ExpiresAt
}

// noticedEndCause is the cause the owner hears for a notice on hold.ended.
// The deadline timer and a revoke each send one and the first wins, so a
// "deadline" or "revoke" notice yields to the row's revoke stamp. With no
// stamp, or for any other notice, the notice stands.
func noticedEndCause(notice string, row pairing.Session, ok bool) string {
	if notice != "deadline" && notice != "revoke" {
		return notice
	}
	if why := rowEndCause(row, ok); why != "" {
		return why
	}
	return notice
}

// heldEndCause names why a held share the heartbeat found ended has ended.
// The heartbeat can see the end before the deadline timer or the revoke
// tells the owner connection, so the cause comes from the row's revoke
// stamp when it has one (rowEndCause). An unrevoked share past its deadline
// is "deadline". The store drops an expired row, so a row gone after
// notAfter reached its deadline; one gone before it was revoked.
func heldEndCause(row pairing.Session, ok bool, notAfter, now time.Time) string {
	if why := rowEndCause(row, ok); why != "" {
		return why
	}
	if ok {
		notAfter = rowDeadline(row)
	}
	if !now.Before(notAfter) {
		return "deadline"
	}
	return "revoke"
}

func (h *shareHolds) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// revokeHeld revokes a held share whose owner connection ended, as DELETE
// /api/shares/{id} would. A save that fails still signs its sessions out
// here (RevokeNow), and the share's streams, requests and claims end all
// the same; the next start revokes it on disk.
func (s *Server) revokeHeld(r *http.Request, id, why string) {
	revoked, _, err := s.pairing.RevokeNow(id)
	if err != nil {
		s.trace.Record(map[string]any{"kind": "share", "op": "owner-revoke-unsaved", "share": id, "error": err.Error()})
	}
	// endShare runs for the root even when it was already revoked (a DELETE
	// or the deadline got there first): ending an ended share is a no-op,
	// and it keeps a failed revoke from leaving a stream open.
	if len(revoked) > 0 {
		s.recordRevoke(r, revoked)
	}
	if !containsID(revoked, id) {
		s.endShare(id, "owner")
	}
	s.trace.Record(map[string]any{"kind": "share", "op": "owner-end", "share": id, "why": why, "revoked": len(revoked)})
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// revokeHeldShares runs at startup, before live shares are armed: no owner
// connection outlives the process that held it.
func (s *Server) revokeHeldShares() {
	revoked, err := s.pairing.RevokeHeldShares()
	if err != nil {
		s.trace.Record(map[string]any{"kind": "share", "op": "startup-revoke-unsaved", "error": err.Error()})
	}
	if len(revoked) > 0 || err != nil {
		s.trace.Record(map[string]any{"kind": "share", "op": "startup-revoke", "sessions": revoked})
	}
}
