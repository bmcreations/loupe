// Package pairing keeps device sessions and the one-time codes that create
// them.
//
// A pairing code is minted by the master token or by a session allowed to
// pair, and a person moves it to a new device, which exchanges it for a
// session of its own. Only hashes are stored: a copy of sessions.json holds
// no usable credential.
package pairing

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// SessionPrefix starts every session token, so the middleware tells one
	// from the master token without trying each check, and a secret scanner
	// can match a pasted one.
	SessionPrefix = "lsn_"

	// CodeTTL is how long a minted code can be redeemed.
	CodeTTL = 5 * time.Minute
	// SessionTTL is how long a session lives past its last use. It slides,
	// so a peer hub or a remote agent that keeps using its session never
	// has to be re-paired by hand.
	SessionTTL = 30 * 24 * time.Hour

	// touchEvery bounds how often a session's lastUsedAt reaches the disk.
	// Every request moves it in memory; a hub polling every 2 seconds must
	// not turn into a write every 2 seconds.
	touchEvery = 5 * time.Minute
	// keepRevoked is how long a revoked row stays listed, so the list can
	// show what was signed out.
	keepRevoked = 7 * 24 * time.Hour

	// ParentMaster is the parent of a session paired through a code the
	// master token minted.
	ParentMaster = "master"

	// codeAlphabet has no 0, 1, I or O, because the code is typed on a phone.
	codeAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	codeLen      = 12
)

// Kinds of session. A browser holds its session in a cookie; the others
// hold the token and send it as Authorization: Bearer.
const (
	KindBrowser = "browser"
	KindBearer  = "bearer"
	KindPeer    = "peer"
	// KindShare is a share's root row (CreateShare). It has no token: it
	// exists so its browser code and agent token are its children, and one
	// revoke of it ends the whole share.
	KindShare = "share"
	// KindEmbed is a view inside another app's webview. Like a browser it
	// holds its session in a cookie, but its own one, which a cross-site
	// iframe may send.
	KindEmbed = "embed"
)

// Shares: one device, one permission, an absolute deadline.
const (
	// SharePrefix starts a share's id, so `loupe sessions revoke shr_…`
	// reads as a share and a root row is never mistaken for a device.
	SharePrefix = "shr_"
	// PermView streams and reads the screen and UI tree; PermControl adds
	// input and claims on the same target.
	PermView    = "view"
	PermControl = "control"
	// ShareTTL is a share's deadline when none is asked for, and
	// ShareMaxTTL the longest one allowed.
	ShareTTL    = time.Hour
	ShareMaxTTL = 24 * time.Hour
	// sharesFile sits next to sessions.json and holds share rows.
	// An older binary reads only sessions.json, so a downgrade drops scoped
	// sessions instead of loading them without their scope.
	sharesFile = "shares.json"
)

// ErrBadScope refuses a share whose target, permission or deadline is not
// one CreateShare can grant.
var ErrBadScope = errors.New("pairing: share scope is not valid")

// ErrNoShare refuses a code mint for a share that is not live.
var ErrNoShare = errors.New("pairing: no live share with that id")

// Scope narrows a session to local targets, one permission and a deadline.
// A nil Scope is an unscoped session, with the master token's authority.
type Scope struct {
	// Target is the one target id the session may reach.
	Target         string   `json:"target,omitempty"`
	Targets        []string `json:"targets,omitempty"`
	Prefixes       []string `json:"prefixes,omitempty"`
	NoInstall      bool     `json:"noInstall,omitempty"`
	DisposableOnly bool     `json:"disposableOnly,omitempty"`
	// Perm is view, control or develop.
	Perm string `json:"perm"`
	// NotAfter is absolute. Authenticate never slides past it.
	NotAfter time.Time `json:"notAfter"`
	// Share identifies the share or the individual paired token for claims and streams.
	Share string `json:"share"`
}

func permRank(p string) int {
	switch p {
	case PermView:
		return 1
	case PermControl:
		return 2
	case PermDevelop:
		return 3
	}
	return 0
}

// Allows reports whether the scope grants perm: control includes view.
func (sc *Scope) Allows(perm string) bool {
	return sc != nil && permRank(perm) > 0 && permRank(sc.Perm) >= permRank(perm)
}

// Within reports whether sc is at least as narrow as parent: the same
// target and share, no more permission, and no later deadline.
func (sc Scope) Within(parent Scope) bool {
	return sc.Target != "" && sc.Target == parent.Target &&
		sc.Share != "" && sc.Share == parent.Share &&
		sc.Perm != PermDevelop && permRank(sc.Perm) > 0 && permRank(sc.Perm) <= permRank(parent.Perm) &&
		!sc.NotAfter.IsZero() && !sc.NotAfter.After(parent.NotAfter)
}

func (sc *Scope) clone() *Scope {
	if sc == nil {
		return nil
	}
	c := *sc
	c.Targets = slices.Clone(sc.Targets)
	c.Prefixes = slices.Clone(sc.Prefixes)
	return &c
}

// validTargetID keeps a share's target to what a target id looks like:
// printable, no spaces, bounded.
func validTargetID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r > '~' {
			return false
		}
	}
	return true
}

// ErrBadCode is every reason a redemption fails: unknown, expired, already
// spent, or minted by a session since revoked. One error for all of them, so
// a guesser learns nothing from which it was.
var ErrBadCode = errors.New("pairing code is not valid")

// ErrParentGone refuses a mint by a session that is no longer live.
var ErrParentGone = errors.New("the session minting this code is no longer valid")

// Session is one row of sessions.json.
type Session struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	Kind string `json:"kind"`
	// Label names the device or client, as the person or client gave it.
	Label string `json:"label,omitempty"`
	// Parent is the session that minted the code this one was paired with,
	// or ParentMaster.
	Parent string `json:"parent"`
	// CanPair lets this session mint codes of its own.
	CanPair bool `json:"canPair,omitempty"`
	// Agent marks a token minted for an AI agent rather than a paired
	// device or browser.
	Agent      bool       `json:"agent,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt time.Time  `json:"lastUsedAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	// UserAgent and RemoteAddr are the redeeming request's, at pairing.
	UserAgent  string `json:"userAgent,omitempty"`
	RemoteAddr string `json:"remoteAddr,omitempty"`
	// CodeID is the id of the code this session was redeemed with, so a
	// client that minted the code can find the session it produced. It
	// is the public id, never the code itself. Sessions that did not come
	// from a redeemed code, and those paired before the field existed,
	// leave it empty.
	CodeID string `json:"codeId,omitempty"`
	// Scope narrows the session to one target until a deadline. Nil keeps
	// the master token's authority. Shares live in shares.json and scoped pairings in scopes.json.
	Scope *Scope `json:"scope,omitempty"`
	// Held marks a share root whose owner holds a connection open to this
	// server for the share's life. It never outlives that connection, so
	// the next start revokes it (RevokeHeldShares).
	Held bool `json:"held,omitempty"`
}

// Live reports whether the session can still authenticate at now. A scoped
// session also ends at its scope's deadline, whatever ExpiresAt says.
func (s *Session) Live(now time.Time) bool {
	if s.RevokedAt != nil || !now.Before(s.ExpiresAt) {
		return false
	}
	return s.Scope == nil || now.Before(s.Scope.NotAfter)
}

func (s *Session) clone() Session {
	c := *s
	c.Scope = s.Scope.clone()
	return c
}

// Code is a pending pairing code. The code itself is never kept.
type Code struct {
	ID        string    `json:"id"`
	Hash      string    `json:"hash"`
	Target    []string  `json:"target,omitempty"`
	Label     string    `json:"label,omitempty"`
	CanPair   bool      `json:"canPair,omitempty"`
	Agent     bool      `json:"agent,omitempty"`
	Parent    string    `json:"parent"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	// EmbedOnly holds the code to a KindEmbed session.
	EmbedOnly bool `json:"embedOnly,omitempty"`
	// Scope is set on a share's browser code and passed to the session it
	// is redeemed for. Scoped pairing codes use scopes.json.
	Scope *Scope `json:"scope,omitempty"`
}

func (c *Code) clone() Code {
	cp := *c
	cp.Target = append([]string(nil), c.Target...)
	cp.Scope = c.Scope.clone()
	return cp
}

// MintRequest is what a code is minted for.
type MintRequest struct {
	Target []string
	Label  string
	// CanPair is passed on to the session the code is redeemed for.
	CanPair bool
	// Agent is passed on to the session, marking it as an agent's token.
	Agent bool
	// EmbedOnly makes a code that redeems only as KindEmbed. The session never
	// takes CanPair or Agent from it.
	EmbedOnly bool
	// TTL is how long the code lives. Zero is CodeTTL.
	TTL time.Duration
	// Parent is the minting session's id, or ParentMaster.
	Parent string
}

// RedeemRequest describes the device exchanging a code.
type RedeemRequest struct {
	Kind       string
	Label      string
	UserAgent  string
	RemoteAddr string
	// Share, when set, redeems only a code of that share: the share
	// listener's binding (X-Loupe-Share). Any other code fails as a bad
	// code and stays unspent.
	Share string
}

// Store holds sessions and pending codes behind one lock, and writes every
// change through to its file before the change is visible.
type Store struct {
	mu   sync.Mutex
	path string
	// sharesPath is shares.json beside path; empty when path is.
	sharesPath   string
	scopesPath   string
	scopesOnDisk bool
	// sharesOnDisk is whether shares.json exists or has been written, so
	// a server that never shares never creates it.
	sharesOnDisk bool
	now          func() time.Time

	sessions map[string]*Session // by hash
	byID     map[string]*Session
	codes    map[string]*Code // by hash
	// flushed is the lastUsedAt each session last had on disk.
	flushed map[string]time.Time
}

// Open loads the store at path. A missing file is an empty store. An
// unreadable one is an error and no store, rather than an empty store whose
// first write would sign every device out. An empty path keeps nothing on
// disk, which is what a test wants.
func Open(path string) (*Store, error) {
	s := &Store{
		path:     path,
		now:      time.Now,
		sessions: map[string]*Session{},
		byID:     map[string]*Session{},
		codes:    map[string]*Code{},
		flushed:  map[string]time.Time{},
	}
	if path == "" {
		return s, nil
	}
	s.sharesPath = filepath.Join(filepath.Dir(path), sharesFile)
	s.scopesPath = filepath.Join(filepath.Dir(path), "scopes.json")
	if err := s.load(path); err != nil {
		return nil, err
	}
	// shares.json is read the same way: unreadable is an error, so a
	// broken file never turns into an empty one on the next write.
	if err := s.load(s.sharesPath); err != nil {
		return nil, err
	}
	if err := s.load(s.scopesPath); err != nil {
		return nil, err
	}
	return s, nil
}

// fileForScope separates credentials by the oldest reader that can enforce them.
func (s *Store) fileForScope(sc *Scope) string {
	if sc == nil {
		return s.path
	}
	if sc.Target != "" {
		return s.sharesPath
	}
	return s.scopesPath
}

// load reads one file into the store. From shares.json only scoped rows are
// taken: an unscoped row there would be a credential with the master
// token's authority that sessions.json never listed.
func (s *Store) load(path string) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if path == s.sharesPath {
		s.sharesOnDisk = true
	}
	if path == s.scopesPath {
		s.scopesOnDisk = true
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, row := range f.Sessions {
		if row == nil || row.ID == "" || row.Hash == "" {
			continue
		}
		if path != s.fileForScope(row.Scope) || (row.Kind == KindShare && row.Scope == nil) {
			continue
		}
		s.sessions[row.Hash] = row
		s.byID[row.ID] = row
		s.flushed[row.ID] = row.LastUsedAt
	}
	for _, c := range f.Codes {
		if c == nil || c.Hash == "" || path != s.fileForScope(c.Scope) {
			continue
		}
		s.codes[c.Hash] = c
	}
	if path != s.path {
		return nil
	}
	for _, c := range f.EmbedCodes {
		if c == nil || c.Hash == "" || c.Scope != nil {
			continue
		}
		c.EmbedOnly = true
		s.codes[c.Hash] = c
	}
	return nil
}

// SetClock replaces the store's clock, for tests.
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

type file struct {
	Sessions []*Session `json:"sessions"`
	Codes    []*Code    `json:"codes"`
	// EmbedCodes holds the EmbedOnly codes, apart from Codes. A binary older
	// than EmbedOnly ignores the flag, so from Codes it would redeem one for a
	// full session. It does not know this key, and drops the codes instead.
	EmbedCodes []*Code `json:"embedCodes,omitempty"`
}

// Mint makes a pairing code and returns its public id and the code itself,
// formatted XXXX-XXXX-XXXX. The code is returned once and never again.
func (s *Store) Mint(req MintRequest) (Code, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if req.Parent == "" {
		req.Parent = ParentMaster
	}
	if req.Parent != ParentMaster {
		// A scoped session never mints through Mint: its codes would carry
		// no scope. A share's codes come from CreateShare and MintShareCode.
		if p := s.byID[req.Parent]; p == nil || !p.Live(now) || !p.CanPair || p.Scope != nil {
			return Code{}, "", ErrParentGone
		}
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = CodeTTL
	}
	raw := newCode()
	c := &Code{
		ID:        newID(),
		Hash:      hashString(raw),
		Target:    append([]string(nil), req.Target...),
		Label:     req.Label,
		CanPair:   req.CanPair,
		Agent:     req.Agent,
		EmbedOnly: req.EmbedOnly,
		Parent:    req.Parent,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	s.codes[c.Hash] = c
	if err := s.saveLocked(); err != nil {
		delete(s.codes, c.Hash)
		return Code{}, "", err
	}
	return *c, formatCode(raw), nil
}

// Redeem exchanges a code for a new session and returns the session and its
// token. Check, spend and insert happen under one lock, so two redemptions of
// one code cannot both succeed, and a failed write leaves the code unspent.
func (s *Store) Redeem(code string, req RedeemRequest) (Session, string, Code, error) {
	norm, ok := NormalizeCode(code)
	if !ok {
		return Session{}, "", Code{}, ErrBadCode
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	h := hashString(norm)
	c := s.codes[h]
	if c == nil || !now.Before(c.ExpiresAt) {
		return Session{}, "", Code{}, ErrBadCode
	}
	// The listener's binding: through a share's tunnel only that share's
	// codes redeem.
	if req.Share != "" && (c.Scope == nil || c.Scope.Share != req.Share) {
		return Session{}, "", Code{}, ErrBadCode
	}
	if c.EmbedOnly && req.Kind != KindEmbed {
		return Session{}, "", Code{}, ErrBadCode
	}
	switch {
	case c.Scope != nil && c.Scope.Target == "":
		if req.Share != "" || c.Parent != ParentMaster || !c.Scope.ValidSelectors() || !strings.HasPrefix(c.Scope.Share, c.Scope.sessionPrefix()) ||
			!now.Before(c.Scope.NotAfter) || (c.Agent && req.Kind != KindBearer) || (!c.Agent && req.Kind != KindPeer) {
			return Session{}, "", Code{}, ErrBadCode
		}
	case c.Scope != nil:
		// A share's code redeems only into a browser session, only while
		// its share is live, and only for a scope inside the share's.
		if req.Kind != KindBrowser || !now.Before(c.Scope.NotAfter) || !s.shareHoldsLocked(c.Parent, *c.Scope, now) {
			return Session{}, "", Code{}, ErrBadCode
		}
	case c.Parent != ParentMaster:
		// A code outlives nothing it was minted by: a session revoked after
		// minting must not reach a new device through a code it left behind.
		if p := s.byID[c.Parent]; p == nil || !p.Live(now) || !p.CanPair || p.Scope != nil {
			return Session{}, "", Code{}, ErrBadCode
		}
	}
	token := SessionPrefix + base64.RawURLEncoding.EncodeToString(randomBytes(32))
	label := req.Label
	// An embed is named by whoever minted its code. The page that redeems it
	// knows less, and its name for itself must not hide the minter.
	if label == "" || (req.Kind == KindEmbed && c.Label != "") {
		label = c.Label
	}
	row := &Session{
		ID:         newID(),
		Hash:       hashString(token),
		Kind:       req.Kind,
		Label:      label,
		Parent:     c.Parent,
		CanPair:    c.CanPair,
		Agent:      c.Agent,
		CreatedAt:  now,
		LastUsedAt: now,
		ExpiresAt:  now.Add(SessionTTL),
		UserAgent:  req.UserAgent,
		RemoteAddr: req.RemoteAddr,
		CodeID:     c.ID,
	}
	if c.Scope != nil {
		row.Scope = c.Scope.clone()
		row.CanPair, row.Agent = false, false
		row.ExpiresAt = c.Scope.NotAfter
		if c.Scope.Target == "" {
			row.ID = c.Scope.Share
			row.Agent = c.Agent
		}
	}
	if row.Kind == KindEmbed {
		row.CanPair, row.Agent = false, false
	}
	delete(s.codes, h)
	s.sessions[row.Hash] = row
	s.byID[row.ID] = row
	if err := s.saveLocked(); err != nil {
		s.codes[h] = c
		delete(s.sessions, row.Hash)
		delete(s.byID, row.ID)
		return Session{}, "", Code{}, err
	}
	s.flushed[row.ID] = now
	return row.clone(), token, c.clone(), nil
}

// shareHoldsLocked reports whether shareID is a live share root whose scope
// contains sc.
func (s *Store) shareHoldsLocked(shareID string, sc Scope, now time.Time) bool {
	root := s.byID[shareID]
	return root != nil && root.Kind == KindShare && root.ID == sc.Share &&
		root.Scope != nil && root.Live(now) && sc.Within(*root.Scope)
}

// ShareRequest is what CreateShare grants.
type ShareRequest struct {
	// Target is the one target id, already resolved by the caller.
	Target string
	// Perm is PermView or PermControl.
	Perm string
	// TTL is how long the share lasts. Zero is ShareTTL; more than
	// ShareMaxTTL is refused.
	TTL   time.Duration
	Label string
	// Agent also mints a bearer token for a remote agent.
	Agent bool
	// Held marks the root Held: its owner keeps a connection open for it.
	Held bool
}

// ShareGrant is a new share and its credentials. CodeRaw and AgentToken
// are returned here once and never again.
type ShareGrant struct {
	Share      Session
	Code       Code
	CodeRaw    string
	Agent      *Session
	AgentToken string
}

// CreateShare makes a share root and its credentials: one browser code,
// redeemable once until the deadline, and, when asked, an agent bearer
// token. Both are the root's children, so revoking the root ends them.
func (s *Store) CreateShare(req ShareRequest) (ShareGrant, error) {
	if req.TTL == 0 {
		req.TTL = ShareTTL
	}
	if !validTargetID(req.Target) || (req.Perm != PermView && req.Perm != PermControl) || req.TTL < 0 || req.TTL > ShareMaxTTL {
		return ShareGrant{}, ErrBadScope
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	id := SharePrefix + newID()
	scope := Scope{Target: req.Target, Perm: req.Perm, NotAfter: now.Add(req.TTL), Share: id}
	root := &Session{
		ID: id,
		// No token is ever issued for a root; the hash is of a secret
		// nobody holds, so the row cannot be presented.
		Hash:       hashString("share-root:" + hex.EncodeToString(randomBytes(32))),
		Kind:       KindShare,
		Label:      req.Label,
		Parent:     ParentMaster,
		CreatedAt:  now,
		LastUsedAt: now,
		ExpiresAt:  scope.NotAfter,
		Scope:      scope.clone(),
		Held:       req.Held,
	}
	code, raw := s.newShareCodeLocked(root, now)
	var agent *Session
	var token string
	if req.Agent {
		token = SessionPrefix + base64.RawURLEncoding.EncodeToString(randomBytes(32))
		agent = &Session{
			ID: newID(), Hash: hashString(token), Kind: KindBearer, Label: req.Label,
			Parent: id, Agent: true, CreatedAt: now, LastUsedAt: now,
			ExpiresAt: scope.NotAfter, Scope: scope.clone(),
		}
	}
	s.sessions[root.Hash] = root
	s.byID[root.ID] = root
	s.codes[code.Hash] = code
	if agent != nil {
		s.sessions[agent.Hash] = agent
		s.byID[agent.ID] = agent
	}
	if err := s.saveLocked(); err != nil {
		delete(s.sessions, root.Hash)
		delete(s.byID, root.ID)
		delete(s.codes, code.Hash)
		if agent != nil {
			delete(s.sessions, agent.Hash)
			delete(s.byID, agent.ID)
		}
		return ShareGrant{}, err
	}
	s.flushed[root.ID] = now
	g := ShareGrant{Share: root.clone(), Code: code.clone(), CodeRaw: formatCode(raw)}
	if agent != nil {
		s.flushed[agent.ID] = now
		a := agent.clone()
		g.Agent, g.AgentToken = &a, token
	}
	return g, nil
}

// MintShareCode makes another one-use browser code for a live share, for a
// second person. It expires with the share.
func (s *Store) MintShareCode(shareID string) (Code, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	root := s.byID[shareID]
	if root == nil || root.Kind != KindShare || root.Scope == nil || !root.Live(now) {
		return Code{}, "", ErrNoShare
	}
	code, raw := s.newShareCodeLocked(root, now)
	s.codes[code.Hash] = code
	if err := s.saveLocked(); err != nil {
		delete(s.codes, code.Hash)
		return Code{}, "", err
	}
	return code.clone(), formatCode(raw), nil
}

// newShareCodeLocked builds a browser code for root. It lasts as long as
// the share does rather than CodeTTL, since a share link is sent and opened
// later; it still redeems once.
func (s *Store) newShareCodeLocked(root *Session, now time.Time) (*Code, string) {
	raw := newCode()
	return &Code{
		ID:        newID(),
		Hash:      hashString(raw),
		Target:    []string{root.Scope.Target},
		Label:     root.Label,
		Parent:    root.ID,
		CreatedAt: now,
		ExpiresAt: root.Scope.NotAfter,
		Scope:     root.Scope.clone(),
	}, raw
}

// Shares lists share roots, oldest first, live and revoked until pruned.
func (s *Store) Shares() []Session {
	var out []Session
	for _, row := range s.Sessions() {
		if row.Kind == KindShare {
			out = append(out, row)
		}
	}
	return out
}

// ScopedLive reports whether the scoped session id can still authenticate:
// itself live, and its share live and containing its scope. It does not
// touch the session. An unscoped or unknown id is false.
func (s *Store) ScopedLive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.byID[id]
	now := s.now()
	return row != nil && row.Kind != KindShare && row.Scope != nil && row.Live(now) &&
		s.scopeLiveLocked(row, now)
}

// Authenticate looks a session token up and, when it is live, slides its
// expiry. The lookup is by hash, so the comparison never touches the secret.
// The new lastUsedAt reaches the disk at most every touchEvery.
func (s *Store) Authenticate(token string) (Session, bool) {
	if !strings.HasPrefix(token, SessionPrefix) {
		return Session{}, false
	}
	h := hashString(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.sessions[h]
	now := s.now()
	if row == nil || row.Kind == KindShare || !row.Live(now) {
		return Session{}, false
	}
	// A scoped session is good only while its share is, and only for a
	// scope inside the share's.
	if row.Scope != nil && !s.scopeLiveLocked(row, now) {
		return Session{}, false
	}
	row.LastUsedAt = now
	// A scoped session's deadline is absolute: it never slides.
	if row.Scope == nil {
		row.ExpiresAt = now.Add(SessionTTL)
	}
	if now.Sub(s.flushed[row.ID]) >= touchEvery {
		// A failed write costs only the slide since the last one.
		// Either way the next try waits touchEvery, so a failing disk is not
		// rewritten on every request under the store's lock.
		_ = s.saveLocked()
		s.flushed[row.ID] = now
	}
	return row.clone(), true
}

// Get returns a session by id, live or not.
func (s *Store) Get(id string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.byID[id]
	if row == nil {
		return Session{}, false
	}
	return row.clone(), true
}

// Sessions lists every row, oldest first: live ones, and revoked ones until
// they are pruned.
func (s *Store) Sessions() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	out := make([]Session, 0, len(s.byID))
	for _, row := range s.byID {
		out = append(out, row.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// Codes lists pending codes, oldest first. Each carries its hash, never the
// code.
func (s *Store) Codes() []Code {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	out := make([]Code, 0, len(s.codes))
	for _, c := range s.codes {
		out = append(out, c.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// DeleteCode withdraws a pending code. It reports false when no pending code
// has that id.
func (s *Store) DeleteCode(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h, c := range s.codes {
		if c.ID == id {
			delete(s.codes, h)
			if err := s.saveLocked(); err != nil {
				s.codes[h] = c
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// Revoke signs a session out, and with it every session paired through a
// code it minted, theirs in turn, and every code they left pending. Without
// the cascade a stolen session that can pair would survive its own
// revocation on the second device it paired. It returns the ids newly
// revoked; ok is false when no session has that id.
func (s *Store) Revoke(id string) (revoked []string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID[id] == nil {
		return nil, false, nil
	}
	revoked, err = s.revokeLocked(s.subtreeLocked(id))
	return revoked, true, err
}

// RevokeDescendants revokes every session paired, directly or down the
// line, through codes that id minted, and keeps id itself.
func (s *Store) RevokeDescendants(id string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.subtreeLocked(id)
	delete(set, id)
	return s.revokeLocked(set)
}

// Descends reports whether id was paired through a code ancestor minted,
// directly or down the line. A session does not descend from itself.
func (s *Store) Descends(id, ancestor string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for row := s.byID[id]; row != nil && !seen[row.ID]; row = s.byID[row.Parent] {
		seen[row.ID] = true
		if row.Parent == ancestor {
			return true
		}
	}
	return false
}

// subtreeLocked is id and every session paired through it, down the line.
func (s *Store) subtreeLocked(id string) map[string]bool {
	set := map[string]bool{id: true}
	for grew := true; grew; {
		grew = false
		for _, row := range s.byID {
			if !set[row.ID] && set[row.Parent] {
				set[row.ID] = true
				grew = true
			}
		}
	}
	return set
}

// RevokeOthers revokes every session but keep, which may be empty to revoke
// them all. keep survives even when its own parent goes.
func (s *Store) RevokeOthers(keep string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := map[string]bool{}
	for _, row := range s.byID {
		if row.ID != keep {
			set[row.ID] = true
		}
	}
	return s.revokeLocked(set)
}

func (s *Store) revokeLocked(set map[string]bool) ([]string, error) {
	return s.revokeSetLocked(set, true)
}

// RevokeNow is Revoke for a share whose owner is gone: a failed save still
// leaves the sessions signed out here, since access has to end now, and
// returns the error. A held share left live on disk by that failure is
// revoked at the next start. ok is false when no session has that id.
func (s *Store) RevokeNow(id string) (revoked []string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID[id] == nil {
		return nil, false, nil
	}
	revoked, err = s.revokeSetLocked(s.subtreeLocked(id), false)
	return revoked, true, err
}

// RevokeHeldShares revokes every held share and everything under it. It
// runs at startup: no owner connection survives a restart, so no held share
// may either. Like RevokeNow, a failed save keeps them revoked here.
func (s *Store) RevokeHeldShares() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := map[string]bool{}
	for _, row := range s.byID {
		if row.Kind == KindShare && row.Held && row.RevokedAt == nil {
			for id := range s.subtreeLocked(row.ID) {
				set[id] = true
			}
		}
	}
	if len(set) == 0 {
		return nil, nil
	}
	return s.revokeSetLocked(set, false)
}

// revokeSetLocked revokes set and drops the codes its sessions left
// pending. rollback puts them back when the save fails.
func (s *Store) revokeSetLocked(set map[string]bool, rollback bool) ([]string, error) {
	now := s.now()
	type undo struct {
		row *Session
		was *time.Time
	}
	var undos []undo
	var revoked []string
	for id := range set {
		row := s.byID[id]
		if row == nil || row.RevokedAt != nil {
			continue
		}
		undos = append(undos, undo{row, row.RevokedAt})
		at := now
		row.RevokedAt = &at
		revoked = append(revoked, id)
	}
	dropped := map[string]*Code{}
	for h, c := range s.codes {
		if set[c.Parent] {
			dropped[h] = c
			delete(s.codes, h)
		}
	}
	if len(undos) == 0 && len(dropped) == 0 {
		return nil, nil
	}
	if err := s.saveLocked(); err != nil {
		if !rollback {
			sort.Strings(revoked)
			return revoked, err
		}
		for _, u := range undos {
			u.row.RevokedAt = u.was
		}
		for h, c := range dropped {
			s.codes[h] = c
		}
		return nil, err
	}
	sort.Strings(revoked)
	return revoked, nil
}

// pruneLocked drops spent-by-time codes, expired sessions, and revoked
// sessions older than keepRevoked.
func (s *Store) pruneLocked(now time.Time) {
	for h, c := range s.codes {
		if !now.Before(c.ExpiresAt) {
			delete(s.codes, h)
		}
	}
	dropped := map[string]*Session{}
	for _, row := range s.sessions {
		switch {
		case row.RevokedAt != nil:
			if now.Sub(*row.RevokedAt) > keepRevoked {
				dropped[row.ID] = row
			}
		case !now.Before(row.ExpiresAt):
			dropped[row.ID] = row
		}
	}
	if len(dropped) == 0 {
		return
	}
	// A session outlives a parent that expired from disuse. It takes the
	// nearest ancestor still kept as its parent, so revoking that ancestor
	// still reaches it.
	for _, row := range s.sessions {
		if dropped[row.ID] != nil {
			continue
		}
		for p := dropped[row.Parent]; p != nil; p = dropped[p.Parent] {
			row.Parent = p.Parent
		}
	}
	// A pending code dies with its minter rather than move to an ancestor
	// whose authority it never had.
	for h, c := range s.codes {
		if dropped[c.Parent] != nil {
			delete(s.codes, h)
		}
	}
	for h, row := range s.sessions {
		if dropped[row.ID] != nil {
			delete(s.sessions, h)
			delete(s.byID, row.ID)
			delete(s.flushed, row.ID)
		}
	}
}

// saveLocked prunes and writes the store atomically, 0600, the way
// peer.Store does. Nothing in the file is a credential, so the mode is
// defence in depth.
//
// Keep token sets out of both files read by pre-scoped-token binaries.
func (s *Store) saveLocked() error {
	s.pruneLocked(s.now())
	if s.path == "" {
		return nil
	}
	plain, scoped, tokens := file{}, file{}, file{}
	files := map[string]*file{s.path: &plain, s.sharesPath: &scoped, s.scopesPath: &tokens}
	for _, row := range s.byID {
		f := files[s.fileForScope(row.Scope)]
		f.Sessions = append(f.Sessions, row)
	}
	for _, c := range s.codes {
		f := files[s.fileForScope(c.Scope)]
		if c.EmbedOnly {
			f.EmbedCodes = append(f.EmbedCodes, c)
		} else {
			f.Codes = append(f.Codes, c)
		}
	}
	if len(tokens.Sessions) > 0 || len(tokens.Codes) > 0 || s.scopesOnDisk {
		if err := writeFile(s.scopesPath, tokens); err != nil {
			return err
		}
		s.scopesOnDisk = true
	}
	if len(scoped.Sessions) > 0 || len(scoped.Codes) > 0 || s.sharesOnDisk {
		if err := writeFile(s.sharesPath, scoped); err != nil {
			return err
		}
		s.sharesOnDisk = true
	}
	return writeFile(s.path, plain)
}

func writeFile(path string, f file) error {
	if f.Codes == nil {
		f.Codes = []*Code{}
	}
	if f.Sessions == nil {
		f.Sessions = []*Session{}
	}
	sort.Slice(f.Sessions, func(i, j int) bool { return f.Sessions[i].ID < f.Sessions[j].ID })
	sort.Slice(f.Codes, func(i, j int) bool { return f.Codes[i].ID < f.Codes[j].ID })
	sort.Slice(f.EmbedCodes, func(i, j int) bool { return f.EmbedCodes[i].ID < f.EmbedCodes[j].ID })
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	// WriteFile keeps the mode of a tmp file left over by a crashed run.
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// NormalizeCode reads a code the way a person types it: any case, with or
// without dashes and spaces. ok is false for anything that is not 12 symbols
// of the alphabet.
func NormalizeCode(in string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(in) {
		switch {
		case r == '-' || r == ' ':
			continue
		case strings.ContainsRune(codeAlphabet, r):
			b.WriteRune(r)
		default:
			return "", false
		}
	}
	if b.Len() != codeLen {
		return "", false
	}
	return b.String(), true
}

func formatCode(norm string) string {
	return norm[0:4] + "-" + norm[4:8] + "-" + norm[8:12]
}

// newCode draws 12 symbols. 256 is a multiple of 32, so masking a byte to
// five bits is unbiased.
func newCode() string {
	raw := randomBytes(codeLen)
	out := make([]byte, codeLen)
	for i, b := range raw {
		out[i] = codeAlphabet[b&31]
	}
	return string(out)
}

func newID() string { return hex.EncodeToString(randomBytes(8)) }

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("loupe: no entropy: " + err.Error())
	}
	return b
}
