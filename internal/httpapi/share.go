package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
)

// HeaderShare binds a request to one share. The share listener sets it on
// everything it forwards, after deleting any copy the caller sent. With it
// set, only a session scoped to that share authenticates: the master token,
// an unscoped session and another share's session are all refused, and
// POST /api/pair redeems only that share's codes. It can only narrow what a
// request may do, so a caller who sets it by hand gains nothing.
const HeaderShare = "X-Loupe-Share"

// shareEndGrace is how long an ended share's stream gets to write MsgEnded
// before its connection is closed under it, so a client that stopped
// reading still loses the stream within the 2 s the share promises.
const shareEndGrace = time.Second

// errOutsideScope is the body of every scoped refusal.
const errOutsideScope = "outside this share's scope"

// scope is the credential's scope, nil for the master token, an unscoped
// session and no credential.
func (c credential) scope() *pairing.Scope {
	if c.session != nil {
		return c.session.Scope
	}
	return nil
}

// stripMaster removes every place the master token could ride on a request
// that came through a share's tunnel: ?token=, the loupe_token cookie, and an
// Authorization that is not an lsn_ bearer. The listener strips them first;
// this is the server's own copy of that rule.
func stripMaster(r *http.Request) {
	if q := r.URL.Query(); q.Has("token") {
		q.Del("token")
		r.URL.RawQuery = q.Encode()
	}
	if r.Header.Get("Authorization") != "" && !strings.HasPrefix(bearer(r), pairing.SessionPrefix) {
		r.Header.Del("Authorization")
	}
	if cookies := r.Cookies(); len(cookies) > 0 {
		r.Header.Del("Cookie")
		for _, c := range cookies {
			if c.Name != tokenCookie {
				r.AddCookie(c)
			}
		}
	}
}

// serveBound authenticates a request carrying HeaderShare. Nothing here
// looks at the master token, which stripMaster has already removed, and no
// refusal serves the token prompt, which would invite a visitor to paste the
// master token through the tunnel.
func (s *Server) serveBound(w http.ResponseWriter, r *http.Request, share string, next http.Handler) {
	r = r.Clone(r.Context())
	stripMaster(r)
	if r.URL.Path == "/healthz" || isHomeScreenAsset(r.URL.Path) {
		next.ServeHTTP(w, withCred(r, credential{method: credNone, bound: share}))
		return
	}
	var sess *pairing.Session
	if tok := bearer(r); tok != "" {
		if sess = s.sessionFromToken(tok); sess == nil {
			s.refuseBound(w, r, share, "that token is not valid for this share")
			return
		}
	} else if cs := s.sessionFromCookie(r); cs != nil {
		if !sameOrigin(r) {
			forbidCrossOriginCookie(w, r)
			return
		}
		sess = cs
	}
	if sess != nil {
		if sess.Scope == nil || sess.Scope.Share != share {
			s.refuseBound(w, r, share, "that credential does not belong to this share")
			return
		}
		s.serveScoped(w, withCred(r, credential{method: credSession, session: sess, bound: share}), next)
		return
	}
	if isOpenAuthPath(r.URL.Path) {
		next.ServeHTTP(w, withCred(r, credential{method: credNone, bound: share}))
		return
	}
	s.refuseBound(w, r, share, "this share needs its link or its agent token")
}

func (s *Server) refuseBound(w http.ResponseWriter, r *http.Request, share, msg string) {
	s.trace.Record(map[string]any{"kind": "share", "op": "unauthorized", "share": share, "path": r.URL.Path})
	w.Header().Set("WWW-Authenticate", `Bearer realm="loupe"`)
	writeJSON(w, http.StatusUnauthorized, ErrorResponse{Error: "loupe: " + msg})
}

// serveSession runs next for a session credential, through the scope check
// when the session has a scope.
func (s *Server) serveSession(w http.ResponseWriter, r *http.Request, sess *pairing.Session, next http.Handler) {
	r = withCred(r, credential{method: credSession, session: sess})
	if sess.Scope != nil {
		s.serveScoped(w, r, next)
		return
	}
	next.ServeHTTP(w, r)
}

// scopedRoute is the share allowlist: the permission a route needs, and
// whether a scoped credential may reach it at all. Everything not named
// here is refused, so a route added later is outside every share until it
// is listed.
func scopedRoute(method, path string) (perm string, ok bool) {
	get := method == http.MethodGet || method == http.MethodHead
	switch path {
	case "/healthz", "/api/version", "/api/auth":
		return "", get
	case "/api/pair":
		return "", method == http.MethodPost
	case "/api/targets":
		return pairing.PermView, get
	case "/ws":
		return pairing.PermView, get
	case "/wt":
		return pairing.PermView, get || method == http.MethodConnect
	case "/api/screenshot", "/api/ui", "/api/frame", "/api/frame/asset":
		return pairing.PermView, get
	case "/api/preview":
		// A guest's pane waits here for a new build to be ready. Only the
		// read: starting or installing a preview is the owner's.
		return pairing.PermView, get
	case "/api/input", "/api/sequence", "/api/control/release":
		return pairing.PermControl, method == http.MethodPost
	case "/api/devices/boot", "/api/record", "/api/borrow":
		return pairing.PermDevelop, get || method == http.MethodPost
	case "/api/devices/shutdown", "/api/return":
		return pairing.PermDevelop, method == http.MethodPost
	case "/api/install":
		return pairing.PermDevelop, method == http.MethodPost || method == http.MethodDelete
	case "/api/logcat":
		return pairing.PermDevelop, get
	case "/api/settings":
		return pairing.PermDevelop, get || method == http.MethodPut
	case "/api/claims":
		return pairing.PermControl, get || method == http.MethodPost || method == http.MethodDelete
	}
	if strings.HasPrefix(path, "/api/record/") {
		return pairing.PermDevelop, get || method == http.MethodPost || method == http.MethodDelete
	}
	// The static client: index, scripts, styles, icons. None of it is
	// secret, and the manifest carries a token only to a master caller.
	if get && !strings.HasPrefix(path, "/api/") && path != "/ws" && path != "/wt" {
		return "", true
	}
	return "", false
}

// scopedTargetRoute names the routes whose ?target= is pinned to the scope.
func scopedTargetRoute(path string) bool {
	switch path {
	case "/ws", "/wt", "/api/screenshot", "/api/ui", "/api/frame", "/api/frame/asset",
		"/api/input", "/api/sequence", "/api/control/release", "/api/claims", "/api/preview",
		"/api/devices/boot", "/api/devices/shutdown", "/api/record", "/api/logcat", "/api/settings", "/api/install":
		return true
	}
	return false
}

// scopedInputActions are the /api/input actions a control share may send:
// what a person's finger, keys and the rotate button do. launch, terminate,
// openURL and reclaim reach past the screen and are refused. So is answer: it
// grants an app a permission, which is not the share's to give by name.
var scopedInputActions = map[string]bool{
	"tap": true, "swipe": true, "text": true, "key": true, "button": true,
	"pinch": true, "longPress": true, "rotate": true, "scroll": true,
	"wait": true, "move": true, "hardwareKeyboard": true,
}

// serveScoped holds a scoped credential to its scope before any handler
// runs: the route allowlist, the permission, the one target, and the claim
// identity.
func (s *Server) serveScoped(w http.ResponseWriter, r *http.Request, next http.Handler) {
	c := credOf(r)
	sc := c.scope()
	perm, ok := scopedRoute(r.Method, r.URL.Path)
	if !ok || (perm != "" && !sc.Allows(perm)) || (sc.Target == "" && r.URL.Path == "/api/pair") {
		s.outsideScope(w, r, sc)
		return
	}
	// Every request but a stream runs on a context the share's end cancels:
	// a sequence, a match or claim wait, a screenshot. A stream is left out
	// because the stream it opens outlives the request's context on the
	// shared session; its shareConn ends it instead.
	ctx := r.Context()
	tracked := r.URL.Path != "/ws" && r.URL.Path != "/wt" && c.session != nil
	if tracked {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		req := s.shares.track(c.session.ID, sc.Share, func() { cancel(errSessionEnded) })
		defer s.shares.untrack(req)
		s.armShare(sc.Share, sc.NotAfter)
		// Tracked first, then checked, so an end between the request's
		// authentication and here is not missed.
		if s.pairing == nil || !s.pairing.ScopedLive(c.session.ID) {
			s.refuseBound(w, r, sc.Share, errSessionEnded.Error())
			return
		}
	}
	r = r.Clone(ctx)
	// A HEAD on a read/write route must take its read branch.
	if r.Method == http.MethodHead {
		r.Method = http.MethodGet
	}
	list := r.Method == http.MethodGet && (r.URL.Path == "/api/claims" || r.URL.Path == "/api/record") && !r.URL.Query().Has("target")
	if scopedTargetRoute(r.URL.Path) && !(list && sc.Target == "") {
		q := r.URL.Query()
		id, allowed := s.scopedTarget(ctx, sc, q.Get("target"))
		if len(q["target"]) > 1 || !allowed || changesAPKSim(r, id, sc.NoInstall) ||
			(r.URL.Path == "/api/install" && (sc.NoInstall || q.Get("launch") == "1")) ||
			(r.URL.Path == "/api/devices/shutdown" && q.Get("save") == "1") {
			s.outsideScope(w, r, sc)
			return
		}
		q.Set("target", id)
		// Some APK simulators boot on a read, which launches the APK.
		if r.URL.Path != "/api/devices/boot" && (r.URL.Path != "/api/record" || strings.HasPrefix(id, "glos:")) {
			r = r.WithContext(target.WithRunningOnly(r.Context()))
		}
		// start=1 lifts the guard on a target its owner just shut down,
		// and force=1 releases another caller's claim: neither is a
		// share's to send.
		q.Del("start")
		q.Del("force")
		r.URL.RawQuery = q.Encode()
	}
	// Claims and arbitration key on X-Loupe-Session, so a share's claim is
	// the share's, whatever the caller sent, and ends with it.
	r.Header.Set(HeaderSession, sc.Share)
	if r.Header.Get(HeaderAgent) == "" {
		r.Header.Set(HeaderAgent, "share")
	}
	// A viewer id names whose hold an input or release acts on: only a
	// viewer streaming through this share.
	if v := r.Header.Get(HeaderViewer); v != "" {
		id, err := strconv.ParseUint(v, 10, 64)
		if err != nil || !s.shares.ownsViewer(sc.Share, r.URL.Query().Get("target"), id) {
			s.outsideScope(w, r, sc)
			return
		}
	}
	if !tracked {
		// A stream takes over the connection, which a recorder would hide.
		next.ServeHTTP(w, r)
		return
	}
	rec := &statusRecorder{ResponseWriter: w}
	next.ServeHTTP(rec, r)
	// A handler whose context is cancelled returns without answering, since
	// its client is normally gone. Here the client is still there, and would
	// read the empty 200 net/http sends as a claim granted or a step run.
	if rec.status == 0 && setupEnded(ctx) {
		s.refuseBound(w, r, sc.Share, errSessionEnded.Error())
	}
}

func (s *Server) outsideScope(w http.ResponseWriter, r *http.Request, sc *pairing.Scope) {
	rec := map[string]any{"kind": "share", "op": "refused", "path": r.URL.Path, "method": r.Method}
	if sc != nil {
		rec["share"] = sc.Share
	}
	s.trace.Record(rec)
	writeJSON(w, http.StatusForbidden, ErrorResponse{Error: errOutsideScope})
}

// ScopeInfo is a session's scope on the wire.
type ScopeInfo pairing.Scope

func scopeInfo(sc *pairing.Scope) *ScopeInfo { return (*ScopeInfo)(sc) }

// ShareRequest is POST /api/shares' body.
type ShareRequest struct {
	// Target is the one target to share.
	Target string `json:"target"`
	// Perm is "control" (the default) or "view".
	Perm string `json:"perm,omitempty"`
	// TTLSeconds is how long the share lasts: 0 is 3600, at most 86400.
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
	Label      string `json:"label,omitempty"`
	// Agent also mints a bearer token for a remote agent.
	Agent bool `json:"agent,omitempty"`
	// Hold keeps the response open as the share's owner connection: an
	// NDJSON stream whose first line is the ShareResponse, then a
	// ShareHoldEvent every few seconds. The share is revoked when the
	// connection ends, and at the server's next start.
	Hold bool `json:"hold,omitempty"`
}

// ShareResponse is a new share. Code and AgentToken are returned here once
// and never again.
type ShareResponse struct {
	ID       string    `json:"id"`
	Target   string    `json:"target"`
	Perm     string    `json:"perm"`
	NotAfter time.Time `json:"notAfter"`
	Label    string    `json:"label,omitempty"`
	// CodeID and Code are the one-use browser code, redeemed with POST
	// /api/pair {code, kind:"browser"} until NotAfter.
	CodeID string `json:"codeId"`
	Code   string `json:"code"`
	// AgentSession and AgentToken are set when Agent was asked for.
	AgentSession string `json:"agentSession,omitempty"`
	AgentToken   string `json:"agentToken,omitempty"`
}

// ShareInfo is a share as GET /api/shares lists it, with no credential.
type ShareInfo struct {
	ID        string     `json:"id"`
	Label     string     `json:"label,omitempty"`
	Target    string     `json:"target"`
	Perm      string     `json:"perm"`
	CreatedAt time.Time  `json:"createdAt"`
	NotAfter  time.Time  `json:"notAfter"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
	// Live is false once the share is revoked or past NotAfter.
	Live bool `json:"live"`
	// Sessions are the share's browser and agent sessions.
	Sessions []SessionInfo `json:"sessions"`
	// PendingCodes counts browser codes not yet redeemed.
	PendingCodes int `json:"pendingCodes"`
}

// ShareCodeResponse is another one-use browser code for a share.
type ShareCodeResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (s *Server) shareOwner(w http.ResponseWriter, r *http.Request) bool {
	if s.pairingOff(w) {
		return false
	}
	if credOf(r).method != credMaster {
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: "only the master token can share a device"})
		return false
	}
	return true
}

// handleShares creates a share (POST) or lists them (GET). Master token
// only.
func (s *Server) handleShares(w http.ResponseWriter, r *http.Request) {
	if !s.shareOwner(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, s.listShares())
		return
	}
	var req ShareRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "body: " + err.Error()})
		return
	}
	if req.Perm == "" {
		req.Perm = pairing.PermControl
	}
	if req.Perm != pairing.PermControl && req.Perm != pairing.PermView {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: `perm must be "control" or "view"`})
		return
	}
	if req.TTLSeconds < 0 || time.Duration(req.TTLSeconds)*time.Second > pairing.ShareMaxTTL {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("ttlSeconds must be 0 to %d", int(pairing.ShareMaxTTL/time.Second))})
		return
	}
	if req.Target == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "missing target; GET /api/targets lists them"})
		return
	}
	t, ok := s.mgr.TargetContext(r.Context(), req.Target)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("no target %q", req.Target)})
		return
	}
	// A peer's device is that server's to share; forwarding would spend
	// this server's peer credentials on the share's behalf.
	if _, peer := t.(*target.PeerTarget); peer {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("%s is on another loupe server; share it from that server", t.ID())})
		return
	}
	g, err := s.pairing.CreateShare(pairing.ShareRequest{
		Target: t.ID(), Perm: req.Perm, TTL: time.Duration(req.TTLSeconds) * time.Second,
		Label: req.Label, Agent: req.Agent, Held: req.Hold,
	})
	if errors.Is(err, pairing.ErrBadScope) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "saving the share: " + err.Error()})
		return
	}
	sc := g.Share.Scope
	s.armShare(g.Share.ID, sc.NotAfter)
	s.trace.Record(map[string]any{"kind": "share", "op": "create", "share": g.Share.ID, "target": sc.Target,
		"perm": sc.Perm, "notAfter": sc.NotAfter, "agent": g.Agent != nil, "code": g.Code.ID, "held": req.Hold})
	resp := ShareResponse{
		ID: g.Share.ID, Target: sc.Target, Perm: sc.Perm, NotAfter: sc.NotAfter, Label: g.Share.Label,
		CodeID: g.Code.ID, Code: g.CodeRaw,
	}
	if g.Agent != nil {
		resp.AgentSession, resp.AgentToken = g.Agent.ID, g.AgentToken
	}
	if req.Hold {
		s.holdShare(w, r, resp)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) listShares() []ShareInfo {
	now := time.Now()
	rows := s.pairing.Sessions()
	codes := s.pairing.Codes()
	out := []ShareInfo{}
	for _, root := range rows {
		if root.Kind != pairing.KindShare || root.Scope == nil {
			continue
		}
		info := ShareInfo{
			ID: root.ID, Label: root.Label, Target: root.Scope.Target, Perm: root.Scope.Perm,
			CreatedAt: root.CreatedAt, NotAfter: root.Scope.NotAfter, RevokedAt: root.RevokedAt,
			Live: root.Live(now), Sessions: []SessionInfo{},
		}
		for _, row := range rows {
			if row.Parent == root.ID {
				info.Sessions = append(info.Sessions, sessionInfo(row, ""))
			}
		}
		for _, c := range codes {
			if c.Parent == root.ID {
				info.PendingCodes++
			}
		}
		out = append(out, info)
	}
	return out
}

// handleShareItem is DELETE /api/shares/{id}, which revokes the share and
// everything under it, and POST /api/shares/{id}/codes, which mints another
// one-use browser code. Master token only.
func (s *Server) handleShareItem(w http.ResponseWriter, r *http.Request) {
	if !s.shareOwner(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/shares/")
	id, sub, _ := strings.Cut(rest, "/")
	row, ok := s.pairing.Get(id)
	if !ok || row.Kind != pairing.KindShare {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "no share " + id})
		return
	}
	switch {
	case r.Method == http.MethodDelete && sub == "":
		revoked, _, err := s.pairing.Revoke(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
			return
		}
		// recordRevoke ends the share's streams and claims.
		s.recordRevoke(r, revoked)
		writeJSON(w, http.StatusOK, RevokeResponse{Revoked: nonNil(revoked)})
	case r.Method == http.MethodPost && sub == "codes":
		code, raw, err := s.pairing.MintShareCode(id)
		if errors.Is(err, pairing.ErrNoShare) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "share " + id + " has ended"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
			return
		}
		s.trace.Record(map[string]any{"kind": "share", "op": "code", "share": id, "code": code.ID})
		writeJSON(w, http.StatusCreated, ShareCodeResponse{ID: code.ID, Code: raw, ExpiresAt: code.ExpiresAt})
	default:
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "DELETE /api/shares/{id} or POST /api/shares/{id}/codes"})
	}
}

// shareHub tracks the open streams of scoped sessions and each share's
// deadline timer, so a revoke or a deadline ends them. The zero value is
// ready to use.
type shareHub struct {
	mu     sync.Mutex
	conns  map[*shareConn]struct{}
	timers map[string]*time.Timer
	at     map[string]time.Time
	// reqs are the scoped requests running now, other than streams, so a
	// share's end cancels them.
	reqs map[*shareReq]struct{}
	// retrying names the shares whose claim release is being retried.
	retrying map[string]bool
	// holds are the owner connections of held shares (shareowner.go).
	holds shareHolds
}

// shareReq is one running request of a scoped session, or one stream's
// setup.
type shareReq struct {
	session, share string
	cancel         func()
}

func (h *shareHub) track(sessionID, share string, cancel func()) *shareReq {
	q := &shareReq{session: sessionID, share: share, cancel: cancel}
	h.mu.Lock()
	if h.reqs == nil {
		h.reqs = map[*shareReq]struct{}{}
	}
	h.reqs[q] = struct{}{}
	h.mu.Unlock()
	return q
}

func (h *shareHub) untrack(q *shareReq) {
	h.mu.Lock()
	delete(h.reqs, q)
	h.mu.Unlock()
}

// cancelWhere cancels every running request match picks and returns how
// many.
func (h *shareHub) cancelWhere(match func(session, share string) bool) int {
	h.mu.Lock()
	var hit []*shareReq
	for q := range h.reqs {
		if match(q.session, q.share) {
			hit = append(hit, q)
		}
	}
	h.mu.Unlock()
	for _, q := range hit {
		q.cancel()
	}
	return len(hit)
}

// running counts the requests running for share, for tests.
func (h *shareHub) running(share string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for q := range h.reqs {
		if q.share == share {
			n++
		}
	}
	return n
}

// shareConn is one open stream of a scoped session.
type shareConn struct {
	session, share, target string
	viewer                 atomic.Uint64
	// ended carries the reason once; the viewer loop writes MsgEnded and
	// closes on it.
	ended chan string
	once  sync.Once
	// gone is set once the stream is ended, before ended is sent, so input
	// already queued behind a slow device is dropped rather than sent.
	gone atomic.Bool
	// closer closes the connection outright, shareEndGrace after ended, for
	// a writer stuck behind a client that stopped reading.
	closer func()
}

func (c *shareConn) end(reason string) {
	c.once.Do(func() {
		c.gone.Store(true)
		c.ended <- reason
		if c.closer != nil {
			time.AfterFunc(shareEndGrace, c.closer)
		}
	})
}

func (h *shareHub) add(sessionID, share, targetID string, closer func()) *shareConn {
	c := &shareConn{session: sessionID, share: share, target: targetID, ended: make(chan string, 1), closer: closer}
	h.mu.Lock()
	if h.conns == nil {
		h.conns = map[*shareConn]struct{}{}
	}
	h.conns[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *shareHub) remove(c *shareConn) {
	h.mu.Lock()
	delete(h.conns, c)
	h.mu.Unlock()
}

// endWhere ends every stream match picks and returns how many.
func (h *shareHub) endWhere(match func(*shareConn) bool, reason string) int {
	h.mu.Lock()
	var hit []*shareConn
	for c := range h.conns {
		if match(c) {
			hit = append(hit, c)
		}
	}
	h.mu.Unlock()
	for _, c := range hit {
		c.end(reason)
	}
	return len(hit)
}

func (h *shareHub) ownsViewer(share, targetID string, viewer uint64) bool {
	if viewer == 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.conns {
		if c.share == share && c.target == targetID && c.viewer.Load() == viewer {
			return true
		}
	}
	return false
}

// open counts the streams open for share, for tests and status.
func (h *shareHub) open(share string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for c := range h.conns {
		if c.share == share {
			n++
		}
	}
	return n
}

// arm runs fire at the share's deadline. Arming again keeps the earlier
// time.
func (h *shareHub) arm(share string, at time.Time, fire func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.timers == nil {
		h.timers, h.at = map[string]*time.Timer{}, map[string]time.Time{}
	}
	if t, ok := h.timers[share]; ok {
		if !at.Before(h.at[share]) {
			return
		}
		t.Stop()
	}
	h.at[share] = at
	h.timers[share] = time.AfterFunc(time.Until(at), fire)
}

func (h *shareHub) disarm(share string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.timers[share]; ok {
		t.Stop()
		delete(h.timers, share)
		delete(h.at, share)
	}
}

// armShare schedules the end of a share at its deadline.
func (s *Server) armShare(share string, notAfter time.Time) {
	s.shares.arm(share, notAfter, func() { s.endShare(share, "deadline") })
}

// armLiveShares arms every live share in the store, at startup, and releases
// the claims of any share that ended while the server was down. The claims
// are loaded before the sessions (cmd/loupe), so they are here to release.
func (s *Server) armLiveShares() {
	if s.pairing == nil {
		return
	}
	// A held share's owner connection did not survive the restart.
	s.revokeHeldShares()
	now := time.Now()
	live := map[string]bool{}
	for _, root := range s.pairing.Sessions() {
		if root.Scope != nil && root.ID == root.Scope.Share && root.Live(now) {
			live[root.ID] = true
			s.armShare(root.ID, root.Scope.NotAfter)
		}
	}
	ids := s.claims.sessionsHereWithPrefix(pairing.SharePrefix)
	ids = append(ids, s.claims.sessionsHereWithPrefix(pairing.ScopedPrefix)...)
	ids = append(ids, s.claims.sessionsHereWithPrefix(pairing.DisposablePrefix)...)
	for _, share := range ids {
		if live[share] {
			continue
		}
		released := s.releaseShareClaims(share)
		s.trace.Record(map[string]any{"kind": "share", "op": "end", "share": share, "why": "startup", "claims": released})
	}
}

// endShare ends a share's open streams and releases its claims. why is
// "deadline" or "revoke", for the trace.
//
// The order matters. The share is barred from claims first, which ends its
// waits in line, so nothing still running can take a claim after the
// release. Its running requests are cancelled next, so a sequence stops at
// its next step and a wait returns, then its streams end, then its claims
// are released.
func (s *Server) endShare(share, why string) {
	s.shares.disarm(share)
	s.claims.barSession(share)
	reqs := s.shares.cancelWhere(func(_, sh string) bool { return sh == share })
	n := s.shares.endWhere(func(c *shareConn) bool { return c.share == share }, session.EndedShareEnded)
	released := s.releaseShareClaims(share)
	s.shares.holds.ended(share, why)
	s.trace.Record(map[string]any{"kind": "share", "op": "end", "share": share, "why": why, "streams": n, "requests": reqs, "claims": released})
}

// endRevoked ends the streams of sessions a revoke just signed out, and
// every share among them.
func (s *Server) endRevoked(ids []string) {
	if len(ids) == 0 {
		return
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	s.shares.cancelWhere(func(sess, share string) bool { return set[sess] || set[share] })
	s.shares.endWhere(func(c *shareConn) bool { return set[c.session] || set[c.share] }, session.EndedShareEnded)
	for _, id := range ids {
		if strings.HasPrefix(id, pairing.SharePrefix) || strings.HasPrefix(id, pairing.ScopedPrefix) || strings.HasPrefix(id, pairing.DisposablePrefix) {
			s.endShare(id, "revoke")
		}
	}
}

// shareReleaseRetry is how long a share's claim release waits before each
// retry, when another loupe server held the claims lock. A var so tests can
// shorten it. Past the last, a claim left over lapses after claimLease.
var shareReleaseRetry = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}

// releaseShareClaims releases every claim a share holds, which is every
// claim whose session is the share's id (serveScoped sets it), and returns
// the targets released. A release the claims lock refused is retried in the
// background, on shareReleaseRetry.
func (s *Server) releaseShareClaims(share string) []string {
	released, busy := s.releaseShareClaimsOnce(share)
	if busy {
		s.retryShareRelease(share)
	}
	return released
}

// releaseShareClaimsOnce is one pass of releaseShareClaims. busy reports
// whether the lock refused any release.
func (s *Server) releaseShareClaimsOnce(share string) (released []string, busy bool) {
	if s.claims == nil {
		return nil, false
	}
	for _, id := range s.claims.heldBySession(share) {
		_, gone, ok, err := s.claims.release(id, "", share, false)
		if errors.Is(err, errClaimLockBusy) {
			busy = true
			continue
		}
		// A claim someone else holds now, or that already ended, is not
		// the share's to release.
		if err != nil || !ok {
			continue
		}
		released = append(released, id)
		s.settleSettings(id)
		if sess, ok := s.mgr.Session(id); ok {
			sess.AgentGone(gone)
		}
	}
	sort.Strings(released)
	return released, busy
}

// retryShareRelease releases a share's claims again in the background until
// the lock lets every release through or shareReleaseRetry runs out. One
// runs per share at a time. The share is barred, so no claim of its can
// appear meanwhile.
func (s *Server) retryShareRelease(share string) {
	h := &s.shares
	h.mu.Lock()
	if h.retrying[share] {
		h.mu.Unlock()
		return
	}
	if h.retrying == nil {
		h.retrying = map[string]bool{}
	}
	h.retrying[share] = true
	delays := slices.Clone(shareReleaseRetry)
	h.mu.Unlock()
	go func() {
		defer func() {
			h.mu.Lock()
			delete(h.retrying, share)
			h.mu.Unlock()
		}()
		for i, d := range delays {
			time.Sleep(d)
			released, busy := s.releaseShareClaimsOnce(share)
			rec := map[string]any{"kind": "share", "op": "releaseRetry", "share": share, "attempt": i + 1, "claims": released}
			if busy {
				rec["busy"] = true
			}
			s.trace.Record(rec)
			if !busy {
				return
			}
		}
		s.trace.Record(map[string]any{"kind": "share", "op": "releaseGaveUp", "share": share, "left": s.claims.heldBySession(share)})
	}()
}

// errScopedNoBoot refuses a share's stream on a target that is not running:
// opening it would boot it, which a share never does. It reads as the
// shut-down refusal, so every transport answers it as one.
type errScopedNoBoot struct{ label string }

func (e *errScopedNoBoot) Error() string {
	return e.label + " is not running, and a share never boots it"
}
func (e *errScopedNoBoot) Is(t error) bool { return t == ErrJustShutDown }

// scopedSetup tracks a scoped stream's setup -- a wait for the client's
// control stream, the target's acquire -- so a share's end cancels it, as it
// does a running request. The returned context carries errSessionEnded as
// its cause once the share ends, and is ended at once for a share that
// already has; acquireFor then refuses with Ended shareEnded. done untracks
// it once the setup is over: serveViewerFor registers the stream after, and
// checks the share again then. An unscoped credential's context is returned
// as it is.
func (s *Server) scopedSetup(ctx context.Context, cred credential) (_ context.Context, done func()) {
	sc := cred.scope()
	if sc == nil || cred.session == nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	req := s.shares.track(cred.session.ID, sc.Share, func() { cancel(errSessionEnded) })
	s.armShare(sc.Share, sc.NotAfter)
	// Registered first, then checked, so an end between authentication and
	// here is not missed.
	if s.pairing == nil || !s.pairing.ScopedLive(cred.session.ID) {
		cancel(errSessionEnded)
	}
	// The cancel itself waits for the parent: the context may be the one a
	// target opened its stream under, and that must outlive the setup.
	return ctx, func() { s.shares.untrack(req) }
}

// setupEnded reports whether the share of a scoped setup or request ended.
func setupEnded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errSessionEnded)
}

// acquireFor is Manager.Acquire for a credential. An unscoped one acquires
// as before. A scoped one is refused a target whose open would boot it --
// a stopped AVD or simulator -- even though its share was made while the
// target ran: the target's state is read again first, as a boot's is.
func (s *Server) acquireFor(ctx context.Context, cred credential, targetID string) (*session.Session, error) {
	if cred.scope() != nil {
		if setupEnded(ctx) {
			return nil, &refusedError{label: targetID, reason: session.EndedShareEnded}
		}
		if t, ok := s.mgr.RegisteredTarget(targetID); ok {
			if b, ok := t.(target.Booter); ok {
				if rf, ok := t.(target.StateRefresher); ok {
					rf.RefreshState(ctx)
				}
				if b.BootsOnOpen() {
					return nil, &errScopedNoBoot{label: t.Label()}
				}
			}
		}
		// The check above is a fast path only: the target can stop between
		// it and the open. The open itself refuses under the target's
		// lifecycle lock rather than boot.
		sess, err := s.mgr.Acquire(target.WithRunningOnly(ctx), targetID)
		if errors.Is(err, target.ErrNotRunning) {
			label := targetID
			if t, ok := s.mgr.RegisteredTarget(targetID); ok {
				label = t.Label()
			}
			err = &errScopedNoBoot{label: label}
		}
		if setupEnded(ctx) {
			// The share ended while the target opened. Whatever the open
			// came to, this stream does not start.
			if err == nil {
				s.mgr.Release(targetID)
			}
			return nil, &refusedError{label: targetID, reason: session.EndedShareEnded}
		}
		return sess, err
	}
	return s.mgr.Acquire(ctx, targetID)
}

// serveViewerFor runs a viewer for cred: as before for an unscoped one, and
// for a scoped one never as Local, registered so a revoke or the deadline
// ends it, with input and outbound messages held to its permission.
func (s *Server) serveViewerFor(cred credential, targetID string, sess *session.Session, conn Conn, opts session.ViewerOptions) {
	sc := cred.scope()
	if sc == nil {
		s.serveViewerEnd(targetID, sess, conn, opts, nil, cred)
		return
	}
	// Proxied conns come from loopback; a share's viewer is remote whatever
	// address it arrives from, so it is paced as one.
	opts.Local = false
	hc := s.shares.add(cred.session.ID, sc.Share, targetID, func() { _ = conn.Close() })
	defer s.shares.remove(hc)
	s.armShare(sc.Share, sc.NotAfter)
	// Registered first, then checked, so a revoke between the request's
	// authentication and here is not missed.
	if s.pairing == nil || !s.pairing.ScopedLive(cred.session.ID) {
		hc.end(session.EndedShareEnded)
	}
	id := cred.session.ID
	alive := func() bool { return s.pairing != nil && s.pairing.ScopedLive(id) && s.scopeMatcher(sc)(targetID) }
	s.serveViewerEnd(targetID, sess, conn, opts, &viewerScope{conn: hc, control: sc.Allows(pairing.PermControl), alive: alive}, cred)
}

// viewerScope is what serveViewerEnd needs to hold a scoped viewer.
type viewerScope struct {
	conn    *shareConn
	control bool
	// alive is the share's lifetime check, the store's ScopedLive for the
	// viewer's session.
	alive func() bool
}

// live reports whether a scoped viewer's input may still reach the device:
// its stream has not been ended, and its share holds now. The input queue
// asks before each message, so a touch queued behind a slow device is
// dropped once the share ends, whether or not the end has run yet.
func (v *viewerScope) live() bool {
	return !v.conn.gone.Load() && v.alive != nil && v.alive()
}

// admitsIn reports whether a scoped viewer may send a message of this type.
// Bookkeeping always; input only with control. Anything else is dropped.
func (v *viewerScope) admitsIn(t byte) bool {
	switch t {
	case session.MsgPing, session.MsgClientStats, session.MsgHello, session.MsgReplay, session.MsgFrameAck, session.MsgPauseVideo:
		return true
	case session.MsgTouch, session.MsgKey, session.MsgScroll, session.MsgText, session.MsgTakeOver:
		return v.control
	}
	return false
}

// admitsOut reports whether a control message may reach a scoped viewer. It
// is an allowlist, so a server-to-client type added later stays with the
// owner until someone decides a share may see it. The device clipboard
// (MsgClipboard), the gesture log (MsgEvent, which carries typed text and
// agent names) and extensions' overlays (MsgOverlay) are left out on purpose.
func (v *viewerScope) admitsOut(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	switch data[0] {
	case session.MsgInit, session.MsgFrame, session.MsgStats, session.MsgPong, session.MsgError,
		session.MsgControl, session.MsgRotate, session.MsgEnded, session.MsgCursor:
		return true
	}
	return false
}
