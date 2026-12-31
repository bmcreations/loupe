package pairing

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	PermDevelop  = "develop"
	ScopedPrefix = "scp_"
	// Readers that ignore disposableOnly require scp_ on both redemption
	// and authentication. Give them an identity they will reject.
	DisposablePrefix = "dsp_"
	MaxSelectors     = 32
	MaxScopeTTL      = 30 * 24 * time.Hour
)

var avdPrefix = regexp.MustCompile(`^avd:[A-Za-z0-9._-]{3,64}$`)

func (sc Scope) sessionPrefix() string {
	if sc.DisposableOnly {
		return DisposablePrefix
	}
	return ScopedPrefix
}

// ValidSelectors checks a paired token's target set. Exact ids have already
// been resolved by the manager. A peer's targets are never delegated.
func (sc Scope) ValidSelectors() bool {
	n := len(sc.Targets) + len(sc.Prefixes)
	if sc.DisposableOnly && sc.Perm != PermDevelop {
		return false
	}
	if sc.Target != "" || n == 0 || n > MaxSelectors || permRank(sc.Perm) == 0 {
		return false
	}
	for _, id := range sc.Targets {
		if !validTargetID(id) || strings.Contains(id, "/") {
			return false
		}
	}
	for _, p := range sc.Prefixes {
		switch p {
		case "sim:", "avd:", "ios:":
		default:
			if !avdPrefix.MatchString(p) {
				return false
			}
		}
	}
	return true
}

// Matches takes a canonical local target id. A legacy share can only
// match its original target, even if other selectors appear on disk.
func (sc Scope) Matches(id string) bool {
	if sc.Target != "" {
		return sc.Target == id
	}
	if id == "" || strings.Contains(id, "/") {
		return false
	}
	if slices.Contains(sc.Targets, id) {
		return true
	}
	for _, p := range sc.Prefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// DefaultTarget leaves the choice explicit for a set or prefix.
func (sc Scope) DefaultTarget() string {
	if len(sc.Targets) == 1 && len(sc.Prefixes) == 0 {
		return sc.Targets[0]
	}
	return sc.Target
}

// MintScoped issues a single-use code. Its session has its own claim and
// stream identity, with no share root or right to mint more codes.
func (s *Store) MintScoped(kind, label string, sc Scope, ttl time.Duration) (Code, string, error) {
	if (kind != "agent" && kind != KindPeer) || !sc.ValidSelectors() || ttl < 0 || ttl > MaxScopeTTL {
		return Code{}, "", ErrBadScope
	}
	if ttl == 0 {
		ttl = 24 * time.Hour
		if kind == KindPeer {
			ttl = MaxScopeTTL
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sc.NotAfter = now.Add(ttl)
	sc.Share = sc.sessionPrefix() + newID()
	raw := newCode()
	c := &Code{ID: newID(), Hash: hashString(raw), Parent: ParentMaster, Label: label, Agent: kind == "agent", Scope: sc.clone(), CreatedAt: now, ExpiresAt: now.Add(min(ttl, CodeTTL))}
	s.codes[c.Hash] = c
	if err := s.saveLocked(); err != nil {
		delete(s.codes, c.Hash)
		return Code{}, "", err
	}
	return c.clone(), formatCode(raw), nil
}

func (s *Store) scopeLiveLocked(row *Session, now time.Time) bool {
	sc := row.Scope
	if sc.Target != "" {
		return s.shareHoldsLocked(sc.Share, *sc, now)
	}
	return row.Parent == ParentMaster && row.ID == sc.Share && strings.HasPrefix(row.ID, sc.sessionPrefix()) && sc.ValidSelectors()
}
