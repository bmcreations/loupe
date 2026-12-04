package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Agent transactions: an agent says "I am in the middle of something on this
// target" (installing a build, swapping an app in) so a watcher, such as
// liveswap's, can show it and see when it ends. A transaction is state, not
// input: the human hold and hands-off do not gate it, and only a claim held
// by another agent refuses it.
//
// The store is memory only, one per server. Each target has a seq that every
// change advances, and a GET can wait for it to pass a value it has seen. So
// that seq never goes backwards across a restart, each change sets it to
// max(prev+1, now in Unix ms), and a target with no history reports the
// store's start time.

// Transaction states.
const (
	TxnOpen      = "open"
	TxnDone      = "done"
	TxnError     = "error"
	TxnExpired   = "expired"
	TxnCancelled = "cancelled" // reserved; nothing sets it yet
)

// Transaction is one agent's transaction on a target. Times are Unix
// milliseconds. After it closes or its lease runs out it stays readable for
// txnReadable, then the target has none.
type Transaction struct {
	ID      string `json:"id"`
	Target  string `json:"target"`
	Agent   string `json:"agent"`
	Session string `json:"session"`
	// Accent is the agent's cursor colour as #RRGGBB, the one GET /api/agents
	// gives it.
	Accent string `json:"accent"`
	// State is open, done, error, expired or cancelled.
	State string `json:"state"`
	Text  string `json:"text"`
	Files int    `json:"files"`
	// Detail is what the closing DELETE's ?detail= said.
	Detail   string `json:"detail"`
	OpenedAt int64  `json:"openedAt"`
	// ExpiresAt is when the lease runs out unless the holder POSTs again.
	ExpiresAt int64 `json:"expiresAt"`
	// Seq is the target's seq when this state was set.
	Seq int64 `json:"seq"`
	// InAppPill is true when liveswap's own pill is showing on the target,
	// so a watcher with a pill of its own can hide it. It is asked of
	// liveswap each time a transaction is returned, never stored, and is
	// false whenever liveswap is absent or does not say (inapppill.go).
	InAppPill bool `json:"inAppPill"`
}

// TransactionRequest is the optional body of POST /api/transactions.
type TransactionRequest struct {
	Text  *string `json:"text,omitempty"`
	Files *int    `json:"files,omitempty"`
	// TtlMs is the lease; 0 or less means txnLeaseDefault, and it is capped
	// at txnLeaseMax.
	TtlMs *int64 `json:"ttlMs,omitempty"`
}

// TransactionsResponse is GET /api/transactions: the target's transaction,
// or null, and its seq.
type TransactionsResponse struct {
	Transaction *Transaction `json:"transaction"`
	Seq         int64        `json:"seq"`
}

// Limits. Vars so tests can shorten the durations.
var (
	txnLeaseDefault = 90 * time.Second
	txnLeaseMax     = 120 * time.Second
	// txnReadable is how long a closed or expired transaction stays
	// readable, so a waiting reader sees how it ended.
	txnReadable = 5 * time.Second
	// txnWaitDefault and txnWaitMax bound GET ?wait=; a longer wait is cut
	// to txnWaitMax rather than refused.
	txnWaitDefault = 30 * time.Second
	txnWaitMax     = 30 * time.Second
	// txnPeerWaitMax bounds the wait forwarded to a peer target's owner,
	// which must answer inside agentTimeout.
	txnPeerWaitMax = 8 * time.Second
)

const (
	txnTextMax   = 200
	txnDetailMax = 120
)

type txnSlot struct {
	cur *Transaction
	// key is the caller key of cur's holder.
	key string
	seq int64
	// gen counts changes, so a timer set for one state does nothing once
	// the state has moved on.
	gen     uint64
	changed chan struct{}
	timer   *time.Timer
	// pill is the in-app pill value a waiting reader last compared on this
	// slot, and pillFor the id of the transaction it was set for; see
	// pillSeen.
	pill    bool
	pillFor string
}

type txnStore struct {
	mu     sync.Mutex
	slots  map[string]*txnSlot
	start  int64
	now    func() time.Time
	record func(map[string]any)
	// readable is txnReadable when the store was made, so a timer firing
	// later reads no package var.
	readable time.Duration
}

func newTxnStore(record func(map[string]any)) *txnStore {
	return &txnStore{
		slots:    map[string]*txnSlot{},
		start:    time.Now().UnixMilli(),
		now:      time.Now,
		record:   record,
		readable: txnReadable,
	}
}

// slot returns id's slot, making one with the store's start as its seq.
// Called with mu held.
func (st *txnStore) slot(id string) *txnSlot {
	sl := st.slots[id]
	if sl == nil {
		sl = &txnSlot{seq: st.start, changed: make(chan struct{})}
		st.slots[id] = sl
	}
	return sl
}

// bump records a change to sl: it advances seq, stamps it on cur, wakes every
// waiter, and stops the timer set for the state before. Called with mu held.
func (st *txnStore) bump(sl *txnSlot) {
	sl.seq = max(sl.seq+1, st.now().UnixMilli())
	sl.gen++
	if sl.cur != nil {
		sl.cur.Seq = sl.seq
	}
	close(sl.changed)
	sl.changed = make(chan struct{})
	if sl.timer != nil {
		sl.timer.Stop()
		sl.timer = nil
	}
}

// arm sets the timer for sl's next change on its own: the lease running out
// or the readable window ending. Called with mu held, after bump.
func (st *txnStore) arm(id string, sl *txnSlot, in time.Duration) {
	gen := sl.gen
	sl.timer = time.AfterFunc(max(in, 0), func() { st.fire(id, gen) })
}

// fire is the timer for state gen: it expires an open transaction or drops a
// closed one. A timer whose state has since changed does nothing.
func (st *txnStore) fire(id string, gen uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slots[id]
	if sl == nil || sl.gen != gen || sl.cur == nil {
		return
	}
	if sl.cur.State == TxnOpen {
		sl.cur = copyTxn(sl.cur)
		sl.cur.State = TxnExpired
		st.bump(sl)
		st.arm(id, sl, st.readable)
		st.trace(sl.cur, "transactionExpire")
		return
	}
	sl.cur, sl.key = nil, ""
	st.bump(sl)
}

// copyTxn copies t, so a snapshot handed out is never changed under its
// reader.
func copyTxn(t *Transaction) *Transaction {
	c := *t
	return &c
}

// open opens a transaction for the caller on id, replacing any other, or
// refreshes the caller's open one: a later expiry, and text and files when
// given.
func (st *txnStore) open(id, agent, session string, text *string, files *int, ttl time.Duration) Transaction {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slot(id)
	now := st.now()
	key := callerKey(agent, session)
	action := "transactionRefresh"
	var t *Transaction
	if sl.cur != nil && sl.cur.State == TxnOpen && sl.key == key {
		t = copyTxn(sl.cur)
	} else {
		action = "transactionOpen"
		t = &Transaction{
			ID: newTxnID(), Target: id, Agent: agent, Session: session, Accent: agentAccent(agent),
			State: TxnOpen, OpenedAt: now.UnixMilli(),
		}
		if sl.cur != nil && sl.cur.State == TxnOpen {
			st.trace(sl.cur, "transactionReplaced")
		}
	}
	t.ExpiresAt = now.Add(ttl).UnixMilli()
	if text != nil {
		t.Text = *text
	}
	if files != nil {
		t.Files = *files
	}
	sl.cur, sl.key = t, key
	st.bump(sl)
	st.arm(id, sl, ttl)
	st.trace(t, action)
	return *t
}

// close ends the caller's open transaction on id with state done or error.
// ok is false when the caller has none open.
func (st *txnStore) close(id, agent, session, state, detail string) (Transaction, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slots[id]
	if sl == nil || sl.cur == nil || sl.cur.State != TxnOpen || sl.key != callerKey(agent, session) {
		return Transaction{}, false
	}
	t := copyTxn(sl.cur)
	t.State, t.Detail = state, detail
	sl.cur = t
	st.bump(sl)
	st.arm(id, sl, st.readable)
	st.trace(t, "transactionClose")
	return *t, true
}

// establishPill records v as the in-app pill value a reader of transaction
// txID has been given, unless one is recorded for it already: the
// transaction's own POST gives it, before any reader waits.
func (st *txnStore) establishPill(id, txID string, v bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slots[id]
	if sl == nil || sl.cur == nil || sl.cur.ID != txID || sl.pillFor == txID {
		return
	}
	sl.pill, sl.pillFor = v, txID
}

// pillSeen is what a waiting reader calls with the in-app pill value it just
// looked up for id. While a transaction is open and v differs from the last
// value compared for it, the change is a change like any other: seq advances
// and every waiter wakes, so a reader that already has the old seq sees the
// new value at once, and one that waits on the new seq waits for the next
// change. It reports whether it advanced seq. A transaction with no value
// recorded takes v as its first and does not advance.
func (st *txnStore) pillSeen(id string, v bool) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slots[id]
	if sl == nil || sl.cur == nil || sl.cur.State != TxnOpen {
		return false
	}
	if sl.pillFor != sl.cur.ID {
		sl.pill, sl.pillFor = v, sl.cur.ID
		return false
	}
	if sl.pill == v {
		return false
	}
	sl.pill = v
	// bump stops the lease timer, so set it again for what is left.
	st.bump(sl)
	st.arm(id, sl, time.UnixMilli(sl.cur.ExpiresAt).Sub(st.now()))
	st.trace(sl.cur, "transactionPill")
	return true
}

// read returns id's transaction (nil when none), its seq, and a channel
// closed at the next change, all from one look.
func (st *txnStore) read(id string) (*Transaction, int64, <-chan struct{}) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slot(id)
	var t *Transaction
	if sl.cur != nil {
		t = copyTxn(sl.cur)
	}
	return t, sl.seq, sl.changed
}

// drop ends id's transaction because the target is gone. Its seq stays, and
// advances, so a waiting reader sees null.
func (st *txnStore) drop(id string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	sl := st.slots[id]
	if sl == nil || sl.cur == nil {
		return
	}
	st.trace(sl.cur, "transactionDrop")
	sl.cur, sl.key = nil, ""
	st.bump(sl)
}

func (st *txnStore) trace(t *Transaction, action string) {
	if st.record == nil {
		return
	}
	rec := map[string]any{
		"kind": "agent", "action": action, "target": t.Target,
		"transaction": t.ID, "state": t.State, "seq": t.Seq,
	}
	if t.Agent != "" {
		rec["agent"] = t.Agent
	}
	if t.Session != "" {
		rec["session"] = t.Session
	}
	if t.Detail != "" {
		rec["detail"] = t.Detail
	}
	st.record(rec)
}

func newTxnID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "tx_" + hex.EncodeToString(b[:])
}

// txnWait reads GET ?wait=: absent is txnWaitDefault, and anything longer
// than txnWaitMax is cut to it.
func txnWait(v string) (time.Duration, error) {
	d, err := parseWait(v, txnWaitDefault, 24*time.Hour)
	if err != nil {
		return 0, err
	}
	return min(d, txnWaitMax), nil
}

// txnLease reads ttlMs: absent or 0 or less is txnLeaseDefault, and more
// than txnLeaseMax is cut to it.
func txnLease(ttlMs *int64) time.Duration {
	if ttlMs == nil || *ttlMs <= 0 {
		return txnLeaseDefault
	}
	if *ttlMs >= txnLeaseMax.Milliseconds() {
		return txnLeaseMax
	}
	return time.Duration(*ttlMs) * time.Millisecond
}

// otherHolder returns the claim on id when an agent other than the caller
// holds it.
func (b *claimBook) otherHolder(id, agent, session string) *ClaimInfo {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.view()
	c := b.claims[id]
	if c == nil || c.key() == callerKey(agent, session) {
		return nil
	}
	return b.info(id, c)
}

// handleTransactions serves /api/transactions?target=: POST opens or
// refreshes the caller's transaction, DELETE closes it, and GET reads the
// target's, waiting with ?after= for seq to move past a value.
func (s *Server) handleTransactions(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	agent, session := agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession))
	q := r.URL.Query()
	if r.Method == http.MethodGet {
		var after int64
		if q.Has("after") {
			var err error
			if after, err = strconv.ParseInt(q.Get("after"), 10, 64); err != nil {
				writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?after= must be a seq, not %q", q.Get("after"))})
				return
			}
		}
		wait, err := txnWait(q.Get("wait"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
			return
		}
		if pt, ok := t.(*target.PeerTarget); ok {
			if q.Has("after") {
				// The owner holds the call up to wait, which must end inside
				// agentTimeout or the forward fails.
				q.Set("wait", strconv.FormatInt(min(wait, txnPeerWaitMax).Milliseconds(), 10)+"ms")
				r.URL.RawQuery = q.Encode()
			}
			s.forwardToOwner(w, r, pt, "/api/transactions", agent, session)
			return
		}
		s.readTransaction(w, r, id, q.Has("after"), after, wait)
		return
	}
	if agent == "" && session == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: "a transaction needs a name: send X-Loupe-Agent (and X-Loupe-Session); printable ASCII, 64 bytes at most",
		})
		return
	}
	if pt, ok := t.(*target.PeerTarget); ok {
		s.forwardToOwner(w, r, pt, "/api/transactions", agent, session)
		return
	}
	if r.Method == http.MethodDelete {
		s.closeTransaction(w, r, id, agent, session)
		return
	}
	var req TransactionRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "body: " + err.Error()})
			return
		}
	}
	if req.Text != nil && len(*req.Text) > txnTextMax {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("text is %d bytes; at most %d", len(*req.Text), txnTextMax)})
		return
	}
	if req.Files != nil && *req.Files < 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "files must not be negative"})
		return
	}
	if holder := s.claims.otherHolder(id, agent, session); holder != nil {
		who := cmpOr(holder.Agent, "another agent")
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is claimed by %s%s", id, who, cmpOr(otherSessionHint(holder, agent, session), "; only the claim's holder may open a transaction on it")),
			Code:  ErrCodeClaimed,
			Claim: holder,
		})
		return
	}
	opened := s.txns.open(id, agent, session, req.Text, req.Files, txnLease(req.TtlMs))
	opened.InAppPill = s.inAppPill(r.Context(), id)
	s.txns.establishPill(id, opened.ID, opened.InAppPill)
	writeJSON(w, http.StatusOK, opened)
}

func (s *Server) closeTransaction(w http.ResponseWriter, r *http.Request, id, agent, session string) {
	q := r.URL.Query()
	outcome := cmpOr(q.Get("outcome"), TxnDone)
	if outcome != TxnDone && outcome != TxnError {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?outcome= is done or error, not %q", outcome)})
		return
	}
	detail := q.Get("detail")
	if len(detail) > txnDetailMax {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("?detail= is %d bytes; at most %d", len(detail), txnDetailMax)})
		return
	}
	t, ok := s.txns.close(id, agent, session, outcome, detail)
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("you have no open transaction on %s", id)})
		return
	}
	t.InAppPill = s.inAppPill(r.Context(), id)
	writeJSON(w, http.StatusOK, t)
}

// readTransaction answers GET: at once, unless waiting is set and after is
// the current seq, in which case it holds until seq moves or wait ends.
//
// While the transaction is open, the wait also looks up inAppPill four times
// per pillTTL, which asks liveswap once per pillTTL, and a changed value
// advances seq (txnStore.pillSeen), so the poll ends within about a pillTTL of
// liveswap's pill flipping and carries the new value. The poll that follows,
// with that seq, waits as before. With no transaction, or one that has
// closed, a wait looks nothing up.
func (s *Server) readTransaction(w http.ResponseWriter, r *http.Request, id string, waiting bool, after int64, wait time.Duration) {
	var timeout <-chan time.Time
	if waiting {
		tm := time.NewTimer(wait)
		defer tm.Stop()
		timeout = tm.C
	}
	for {
		t, seq, changed := s.txns.read(id)
		if !waiting || seq != after {
			if t != nil {
				t.InAppPill = s.inAppPill(r.Context(), id)
			}
			writeJSON(w, http.StatusOK, TransactionsResponse{Transaction: t, Seq: seq})
			return
		}
		var tick *time.Timer
		var tickC <-chan time.Time
		if t != nil && t.State == TxnOpen {
			// A lookup that timed out is not an answer: it says false whatever
			// liveswap would have said.
			if v, ok := s.lookupPill(r.Context(), id); ok && s.txns.pillSeen(id, v) {
				continue
			}
			tick = time.NewTimer(pillTTL / 4)
			tickC = tick.C
		}
		select {
		case <-changed:
		case <-tickC:
		case <-timeout:
			waiting = false
		case <-r.Context().Done():
			if tick != nil {
				tick.Stop()
			}
			return
		}
		if tick != nil {
			tick.Stop()
		}
	}
}
