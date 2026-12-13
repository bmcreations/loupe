package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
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
			ev = ShareHoldEvent{Event: holdEnded, Why: cause}
		case <-beat.C:
			if row, ok := s.pairing.Get(resp.ID); !ok || !row.Live(time.Now()) {
				ev = ShareHoldEvent{Event: holdEnded, Why: "revoke"}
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
