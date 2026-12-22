package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
)

// maxHandoffTargets matches the web client's pane grid.
const maxHandoffTargets = 4

// HandoffResponse is GET /api/handoff's body.
type HandoffResponse struct {
	URL string `json:"url"`
	// ExpiresAt is when the one-use code in URL ends, if it carries one.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// SetHandoffURL sets the link another device can open: the startup banner's
// phone link, whose host the TLS certificate covers. Empty turns
// /api/handoff off.
func (s *Server) SetHandoffURL(u string) { s.handoffURL = u }

// handleHandoff answers with the web client's link for the given targets,
// so a native viewer can pass what it shows to a browser elsewhere: the
// first target is the focused pane, as in the web's own URL (panes.js).
//
// The link signs its browser in with no more than the caller holds. The
// master token gets it back in the link. A session never sees that token,
// which would outlive its revocation: one that may pair devices gets a /pair
// link with a one-use code, whose session ends with the caller's, and any
// other gets a link that signs nobody in.
func (s *Server) handleHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.handoffURL == "" {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "this server has no address another device can open"})
		return
	}
	u, err := url.Parse(s.handoffURL)
	if err != nil {
		// err quotes the whole URL, token included.
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "this server's address for other devices is not a valid URL; check -addr"})
		return
	}
	q := u.Query()
	q.Del("target")
	seen := map[string]bool{}
	for _, t := range r.URL.Query()["target"] {
		if t == "" || seen[t] {
			continue
		}
		if len(seen) == maxHandoffTargets {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "at most 4 targets"})
			return
		}
		seen[t] = true
		q.Add("target", t)
	}
	var resp HandoffResponse
	if c := credOf(r); c.method != credMaster {
		q.Del("token")
		// The mux sends HEAD here too, and nobody reads a link from that.
		if c.canPair() && s.pairing != nil && r.Method == http.MethodGet {
			if fromAnotherOrigin(r) {
				writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "a page on another origin can't ask for a sign-in link"})
				return
			}
			code, raw, err := s.pairing.Mint(pairing.MintRequest{Target: q["target"], Label: "Handoff", Parent: c.parent()})
			if errors.Is(err, pairing.ErrParentGone) {
				writeJSON(w, http.StatusForbidden, ErrorResponse{Error: err.Error()})
				return
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "saving the code: " + err.Error()})
				return
			}
			s.trace.Record(map[string]any{"kind": "pairing", "op": "mint", "id": code.ID, "parent": code.Parent, "canPair": false, "targets": code.Target})
			u.Path, u.Fragment = PairPagePath, "code="+raw
			resp.ExpiresAt = &code.ExpiresAt
		}
	}
	u.RawQuery = q.Encode()
	resp.URL = u.String()
	writeJSON(w, http.StatusOK, resp)
}

// fromAnotherOrigin reports whether a browser says another origin's page sent
// this request. A GET need not carry Origin, so sameOrigin lets one through
// with the cookie; Sec-Fetch-Site is there on any request to an https server.
// "none" is a person opening the URL, and clients that aren't browsers send
// nothing.
func fromAnotherOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "none", "same-origin":
		return false
	}
	return true
}
