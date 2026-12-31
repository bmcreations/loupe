package httpapi

import (
	"net/http"
	"strings"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// Older sweepers only assign queued work addressed to their listen
// address. Keep scoped jobs out of their queues even after a downgrade.
// Unlike a new JSON field, Via survives an older writer's round trip.
const scopedBorrowVia = "scoped/"

func (b borrowRow) scoped() bool { return strings.HasPrefix(b.Via, scopedBorrowVia) }

// scopeMatcher takes one snapshot per request, including list requests.
// Claims alone aren't proof of creation. A new lease, even for the same
// token and target, cannot revive an old registry row.
func (s *Server) scopeMatcher(sc *pairing.Scope) func(string) bool {
	if !sc.DisposableOnly {
		return sc.Matches
	}
	// Writers replace both files atomically. A viewer need not wait for
	// the registry writer on every input. Join only the same original
	// lease across snapshots, never a cached row or a replacement claim.
	var rows []borrowRow
	var data claimData
	path := s.borrowPath()
	if path == "" || readJSONFile(path, &rows) != nil || readJSONFile(s.claims.shared.path, &data) != nil {
		return func(string) bool { return false }
	}
	allowed := map[string]bool{}
	for _, b := range rows {
		if !b.belongsTo(sc.Share, sc) || b.State != "ready" || !b.Finished.IsZero() || b.Created == "" || b.Since.IsZero() || !s.createdTarget(b) {
			continue
		}
		for _, c := range data.Claims {
			if c.Target == b.Target && c.Session == sc.Share && c.Borrowed && c.Disposable &&
				c.Since.Equal(b.Since) && s.claims.disposableLeaseLive(c) {
				allowed[b.Target] = true
				break
			}
		}
	}
	return func(id string) bool { return allowed[id] }
}

// A renewal less than claimSaveEvery after the last write can still be
// local. Only consult it when the same lease is present on disk but looks
// expired. Never extend the deadline by a grace period.
func (book *claimBook) disposableLeaseLive(c savedClaim) bool {
	now := book.now()
	if now.Sub(c.Seen) < claimLease || now.Before(c.HoldUntil) {
		return true
	}
	book.mu.Lock()
	defer book.mu.Unlock()
	local := book.claims[c.Target]
	return local != nil && local.session == c.Session && local.since.Equal(c.Since) &&
		local.borrowed && local.disposable && local.seen.After(c.Seen) && book.now().Sub(local.seen) < claimLease
}

// A simulator ID includes the UDID. An AVD name can be reused, so also
// check the marker written by this create job.
func (s *Server) createdTarget(b borrowRow) bool {
	if b.Request.Create == nil || !localBorrowID(b.Target) {
		return false
	}
	switch b.Request.Create.Platform {
	case "ios":
		return b.Target == ios.SimulatorID(b.Created)
	case "android":
		if s.devs == nil || b.Target != "avd:"+b.Name {
			return false
		}
		ok, err := android.BorrowAVDMatches(s.devs.cfg.AVDHome, b.Name, b.Created, b.ID)
		return err == nil && ok
	}
	return false
}

// Polls and returns can refer to a queued job without a target or to a
// completed job without a claim. Only the requesting identity can see it.
func (b borrowRow) belongsTo(session string, sc *pairing.Scope) bool {
	if b.Session != session || b.scoped() != (sc != nil) {
		return false
	}
	if sc == nil {
		return true
	}
	return sc.Share == session && (!sc.DisposableOnly || b.Disposable && b.Request.Create != nil) && (b.Target == "" || sc.Matches(b.Target))
}

// The owner checks its peer token here too. Never forward an incoming
// scoped request under the hub's own, possibly broader, peer credential.
func (s *Server) scopedBorrow(r *http.Request, sc *pairing.Scope, q *BorrowRequest, ret ReturnRequest) bool {
	query := r.URL.Query()
	if q.Server != "" || query.Get("server") != "" || strings.Contains(query.Get("id"), "/") || strings.Contains(ret.ID, "/") || strings.Contains(ret.Target, "/") || q.Snapshot != "" {
		return false
	}
	if r.Method == "GET" || r.URL.Path == "/api/return" {
		return true
	}
	if q.Create != nil {
		if q.Target != "" || q.Match != nil {
			return false
		}
		// The generated suffix is unknown. Require a prefix covering every
		// possible ID, then check the actual ID again before claiming it.
		var stem string
		switch q.Create.Platform {
		case "ios":
			stem = "sim:"
		case "android":
			stem = "avd:loupe-borrow-"
		default:
			return false
		}
		for _, p := range sc.Prefixes {
			if strings.HasPrefix(stem, p) {
				return true
			}
		}
		return false
	}
	if sc.DisposableOnly {
		return false
	}
	if q.Target != "" {
		id, ok := s.scopedTarget(r.Context(), sc, q.Target)
		if !ok || !localBorrowID(id) {
			return false
		}
		q.Target = id
		return true
	}
	if q.Match == nil {
		return false
	}
	kind := "sim:"
	if q.Match.Platform == "android" {
		kind = "avd:"
	} else if q.Match.Platform != "ios" {
		return false
	}
	for _, selectors := range [][]string{sc.Targets, sc.Prefixes} {
		for _, id := range selectors {
			if strings.HasPrefix(id, kind) {
				return true
			}
		}
	}
	return false
}

// A queued request can outlive the token, including across a restart.
// Re-open its scope on the issuing server before creating or assigning.
func (s *Server) borrowScope(b *borrowRow) (*pairing.Scope, bool) {
	if !b.scoped() {
		return nil, true
	}
	if s.pairing == nil || !s.pairing.ScopedLive(b.Session) {
		return nil, false
	}
	row, ok := s.pairing.Get(b.Session)
	sc := row.Scope
	return sc, ok && sc.Allows(pairing.PermDevelop) && b.belongsTo(b.Session, sc) && b.Request.Snapshot == ""
}
