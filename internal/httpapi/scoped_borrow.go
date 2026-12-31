package httpapi

import (
	"net/http"
	"strings"
	"time"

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
	allowed := map[string]bool{}
	err := s.editBorrows(func(rows *[]borrowRow) bool {
		var data claimData
		// Read the atomically replaced file directly. The claim book retains
		// cached claims on read failure, which is unsafe for authorization.
		if readJSONFile(s.claims.shared.path, &data) != nil {
			return false
		}
		for _, b := range *rows {
			if !b.belongsTo(sc.Share, sc) || b.State != "ready" || !b.Finished.IsZero() || b.Created == "" || b.Since.IsZero() || !s.createdTarget(b) {
				continue
			}
			for _, c := range data.Claims {
				if c.Target == b.Target && c.Session == sc.Share && c.Borrowed && c.Disposable &&
					c.Since.Equal(b.Since) && (time.Since(c.Seen) < claimLease || time.Now().Before(c.HoldUntil)) {
					allowed[b.Target] = true
				}
			}
		}
		return false
	})
	return func(id string) bool { return err == nil && allowed[id] }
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
