package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bmcreations/loupe/internal/target"
)

// extensionAction is the action name an arbitration answer is decided,
// traced and listed in Activity under. It is a held action like a tap.
const extensionAction = "extension"

// ArbitrationResponse is POST /api/arbitrate's 200. Allowed is always true:
// a refusal is a 409. A caller checks it, so that a 200 from something that
// is not this route does not read as leave to act.
type ArbitrationResponse struct {
	Target  string `json:"target"`
	Allowed bool   `json:"allowed"`
}

// handleArbitrate is POST /api/arbitrate?target=. It answers whether the
// agent in X-Loupe-Agent and X-Loupe-Session may act on the target now, with
// the 409 its tap would get, and does nothing to the device. An extension
// asks before it changes the app by a way that does not pass through loupe.
//
// The caller is always an agent. X-Loupe-Viewer is not read, because a live
// viewer id skips the claim, hands-off and the hold, and would start a hold
// of its own.
func (s *Server) handleArbitrate(w http.ResponseWriter, r *http.Request) {
	c := inputCaller{agent: agentName(r.Header.Get(HeaderAgent)), session: agentName(r.Header.Get(HeaderSession))}
	// A dropped name would have the answer be about a different caller from
	// the one named.
	if (c.agent == "" && r.Header.Get(HeaderAgent) != "") || (c.session == "" && r.Header.Get(HeaderSession) != "") {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("X-Loupe-Agent and X-Loupe-Session must be printable ASCII of at most %d characters", agentNameMax),
		})
		return
	}
	if c.agent == "" && c.session == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: "arbitration needs a name: send X-Loupe-Agent (and X-Loupe-Session)",
		})
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	// For a peer target this covers what this server holds: an interrupt
	// raised here and not read yet, and a person at its own viewers.
	if !s.arbitrate(w, r, t.ID(), extensionAction, c) {
		return
	}
	if pt, ok := t.(*target.PeerTarget); ok {
		s.arbitrateAtOwner(w, r, pt, c)
		return
	}
	s.agentAllowed(t.ID(), c)
	s.traceInput(r, t.ID(), extensionAction, c, nil)
	writeJSON(w, http.StatusOK, ArbitrationResponse{Target: t.ID(), Allowed: true})
}

// arbitrateAtOwner asks a peer target's owner, which holds its claims,
// hands-off, own interrupts and own viewers. Only its own allowed answer
// becomes a 200, and only that ends a wait the caller has here. A refusal keeps its status and Retry-After, and its body when
// that is loupe's error JSON. Anything else, such as the plain text 404 of an
// owner without the route, is replaced by an error that parses.
func (s *Server) arbitrateAtOwner(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, c inputCaller) {
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	ctx = target.WithPeerAs(ctx, target.PeerAs{Agent: c.agent, Session: c.session})
	status, out, retry, err := pt.Forward(ctx, http.MethodPost, "/api/arbitrate", nil, nil)
	if err != nil {
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if status >= 200 && status < 300 {
		var got ArbitrationResponse
		if status != http.StatusOK || json.Unmarshal(out, &got) != nil || !got.Allowed || got.Target != pt.OwnerID() {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{
				Error: fmt.Sprintf("%s's owner did not answer the arbitration", pt.ID()),
			})
			return
		}
		s.agentAllowed(pt.ID(), c)
		writeJSON(w, http.StatusOK, ArbitrationResponse{Target: pt.ID(), Allowed: true})
		return
	}
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	var e ErrorResponse
	if json.Unmarshal(out, &e) != nil || e.Error == "" {
		msg := fmt.Sprintf("%s's owner answered the arbitration with status %d", pt.ID(), status)
		if status == http.StatusNotFound {
			msg += "; its loupe may be older than POST /api/arbitrate"
		}
		writeJSON(w, status, ErrorResponse{Error: msg})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(pt.HubID(out))
}
