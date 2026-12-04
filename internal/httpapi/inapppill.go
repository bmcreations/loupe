package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A transaction says whether liveswap's own pill is showing on its target, so
// a watcher that draws an agent pill of its own, such as Handset, can hide it
// and leave the app one pill. liveswap is the source of truth: it answers
// GET /status?target=<id> with {"ok":true,"attached":bool,"pill":bool}, and
// pill is true only when the loader on that target runs the in-app pill.
//
// loupe asks through the registry the pass-through at /api/ext/liveswap/ uses,
// so the extension is reached at the URL it registered, with its proxy
// secret, and only while it is registered. The answer is read when a
// transaction is returned and never stored on it, so an answer cannot outlive
// the app. It is cached per target for pillTTL, failures included, so a
// long-poll does not ask on every return.
//
// A flip is noticed while a long-poll waits: with a transaction open, the
// wait looks the answer up again every quarter of pillTTL, which asks
// liveswap once per pillTTL, and a changed answer advances the target's seq
// (txnStore.pillSeen) so the poll returns with the new value. Nothing asks
// when no poll is waiting or no transaction is open (readTransaction).
//
// Any failure is false: no liveswap, one that predates /status (404), a slow
// or broken one, an answer that is not the shape above. None of them fails or
// holds a transaction past pillWait. A failed /status does not drop the
// extension's registration, which the pass-through's error handler would:
// that handler means the extension is gone, and this means only that it has
// no answer.

// liveswapExtension is the name liveswap registers under.
const liveswapExtension = "liveswap"

// pillTTL is how long an answer for a target is reused. A var so tests can
// shorten it.
var pillTTL = 3 * time.Second

const (
	// pillTimeout bounds one ask. It runs on past a caller that stopped
	// waiting, so the answer is cached for the next one.
	pillTimeout = time.Second
	// pillWait is the longest a transaction response waits for an ask. A
	// healthy extension on this machine answers in a millisecond or two.
	pillWait = 150 * time.Millisecond
	// maxPillBody bounds liveswap's answer.
	maxPillBody = 4 << 10
	// pillKeep is how long an answer stays in the cache after it lapses,
	// so a target that is gone does not stay in it for good.
	pillKeep = time.Minute
)

type pillEntry struct {
	val bool
	at  time.Time
	// done is closed when the ask that makes this entry ends; nil once it
	// has.
	done chan struct{}
}

// pillCache holds liveswap's last answer per target.
type pillCache struct {
	mu  sync.Mutex
	m   map[string]*pillEntry
	now func() time.Time
}

func newPillCache() *pillCache {
	return &pillCache{m: map[string]*pillEntry{}, now: time.Now}
}

// pillStatus is liveswap's answer to GET /status.
type pillStatus struct {
	OK       bool `json:"ok"`
	Attached bool `json:"attached"`
	Pill     bool `json:"pill"`
}

// inAppPill reports whether liveswap's in-app pill is showing on target id.
// It is false without liveswap, without the cache, and on any failure.
func (s *Server) inAppPill(ctx context.Context, id string) bool {
	v, _ := s.lookupPill(ctx, id)
	return v
}

// lookupPill is inAppPill that also says whether v is an answer: false when
// the caller gave up on a cold ask, and v is then the fail-closed false, not
// what liveswap said. Without liveswap or the cache, false is the answer.
func (s *Server) lookupPill(ctx context.Context, id string) (v, answered bool) {
	if s.pills == nil || s.exts == nil {
		return false, true
	}
	e := s.exts.get(liveswapExtension)
	if e == nil {
		return false, true
	}
	return s.pills.get(ctx, id, func(ctx context.Context) bool { return askPill(ctx, e, id) })
}

// get returns id's answer: the cached one inside pillTTL, else the result of
// ask, which a caller waits for at most pillWait. One ask runs per target at
// a time, and a caller that gives up on it gets false with answered false.
func (c *pillCache) get(ctx context.Context, id string, ask func(context.Context) bool) (v, answered bool) {
	c.mu.Lock()
	now := c.now()
	e := c.m[id]
	if e != nil && e.done == nil && now.Sub(e.at) < pillTTL {
		v := e.val
		c.mu.Unlock()
		return v, true
	}
	if e == nil || e.done == nil {
		c.prune(now)
		e = &pillEntry{at: now, done: make(chan struct{})}
		c.m[id] = e
		go c.fetch(id, e, ask)
	}
	done := e.done
	c.mu.Unlock()

	t := time.NewTimer(pillWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		return false, false
	case <-ctx.Done():
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return e.val, true
}

// fetch runs ask for e, which is id's entry, and records what it said.
func (c *pillCache) fetch(id string, e *pillEntry, ask func(context.Context) bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pillTimeout)
	defer cancel()
	v := ask(ctx)
	c.mu.Lock()
	e.val, e.at = v, c.now()
	done := e.done
	e.done = nil
	c.mu.Unlock()
	close(done)
}

// prune drops entries that lapsed long ago. Called with mu held.
func (c *pillCache) prune(now time.Time) {
	for id, e := range c.m {
		if e.done == nil && now.Sub(e.at) > pillKeep {
			delete(c.m, id)
		}
	}
}

// askPill GETs /status?target=id from e and reads its pill. Like the
// pass-through it sends e's proxy secret and none of the caller's
// credentials, and like fetchLaunchSpec it follows no redirect.
func askPill(ctx context.Context, e *registeredExtension, id string) bool {
	u := *e.target
	u.Path = strings.TrimSuffix(u.Path, "/") + "/status"
	u.RawPath = ""
	u.RawQuery = url.Values{"target": {id}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	if e.secret != "" {
		req.Header.Set(proxySecretHeader, e.secret)
	}
	resp, err := launchSpecClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPillBody))
	if err != nil {
		return false
	}
	var st pillStatus
	if json.Unmarshal(b, &st) != nil {
		return false
	}
	return st.OK && st.Pill
}
