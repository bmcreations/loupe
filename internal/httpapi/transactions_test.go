package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// txnServer is claimServer with a transaction store on the real clock, so
// lease and window timers fire as they would in a running server.
func txnServer(t *testing.T) *Server {
	t.Helper()
	s, _ := claimServer(t)
	s.txns = newTxnStore(nil)
	return s
}

// shorten sets *v to d for the test.
func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	was := *v
	*v = d
	t.Cleanup(func() { *v = was })
}

func txnReq(ctx context.Context, s *Server, method, query, body string, hdr map[string]string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(ctx, method, "/api/transactions?"+query, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	s.handleTransactions(w, r)
	return w
}

func txnAsync(ctx context.Context, s *Server, method, query string, hdr map[string]string) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- txnReq(ctx, s, method, query, "", hdr) }()
	return out
}

func txnOf(t *testing.T, rec *httptest.ResponseRecorder) Transaction {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var tx Transaction
	if err := json.Unmarshal(rec.Body.Bytes(), &tx); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return tx
}

func txnRead(t *testing.T, rec *httptest.ResponseRecorder) TransactionsResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got TransactionsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return got
}

func txnGet(t *testing.T, s *Server, query string) TransactionsResponse {
	t.Helper()
	return txnRead(t, txnReq(t.Context(), s, http.MethodGet, query, "", nil))
}

func TestTransactionOpenIsReadable(t *testing.T) {
	s := txnServer(t)
	start := s.txns.start
	if got := txnGet(t, s, "target=dev1"); got.Transaction != nil || got.Seq != start {
		t.Fatalf("fresh target = %+v, want null at seq %d", got, start)
	}
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"installing","files":3}`, as("claude", "s1")))
	if tx.ID == "" || tx.Target != "dev1" || tx.Agent != "claude" || tx.Session != "s1" || tx.State != TxnOpen ||
		tx.Text != "installing" || tx.Files != 3 || tx.Detail != "" || tx.Seq <= start {
		t.Fatalf("opened = %+v", tx)
	}
	got := txnGet(t, s, "target=dev1")
	if got.Transaction == nil || *got.Transaction != tx || got.Seq != tx.Seq {
		t.Fatalf("read = %+v, want %+v", got, tx)
	}
	// Every field is on the wire, empty ones included.
	raw := txnReq(t.Context(), s, http.MethodGet, "target=dev1", "", nil).Body.String()
	for _, k := range []string{"id", "target", "agent", "session", "state", "text", "files", "detail", "openedAt", "expiresAt", "seq"} {
		if !strings.Contains(raw, `"`+k+`":`) {
			t.Errorf("GET body %s lacks %q", raw, k)
		}
	}
	if other := txnGet(t, s, "target=dev2"); other.Transaction != nil || other.Seq != start {
		t.Fatalf("dev2 = %+v", other)
	}
}

func TestTransactionRefreshKeepsItsID(t *testing.T) {
	s := txnServer(t)
	first := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"a","files":2,"ttlMs":1000}`, as("claude", "s1")))
	time.Sleep(3 * time.Millisecond)
	again := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"b"}`, as("claude", "s1")))
	if again.ID != first.ID || again.OpenedAt != first.OpenedAt || again.ExpiresAt <= first.ExpiresAt ||
		again.Seq <= first.Seq || again.Text != "b" || again.Files != 2 || again.State != TxnOpen {
		t.Fatalf("refresh = %+v after %+v", again, first)
	}
	// An empty body refreshes without changing text or files.
	third := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	if third.ID != first.ID || third.Text != "b" || third.Files != 2 || third.Seq <= again.Seq {
		t.Fatalf("bare refresh = %+v", third)
	}
}

func TestTransactionLeaseDefaultAndCap(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int64
	}{
		{``, 90000},
		{`{}`, 90000},
		{`{"ttlMs":0}`, 90000},
		{`{"ttlMs":-5}`, 90000},
		{`{"ttlMs":1500}`, 1500},
		{`{"ttlMs":120000}`, 120000},
		{`{"ttlMs":500000}`, 120000},
	} {
		s := txnServer(t)
		tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", tc.body, as("claude", "s1")))
		if got := tx.ExpiresAt - tx.OpenedAt; got != tc.want {
			t.Errorf("body %q: lease %d ms, want %d", tc.body, got, tc.want)
		}
	}
}

func TestTransactionRefusedWhileAnotherAgentHoldsTheClaim(t *testing.T) {
	s := txnServer(t)
	if rec := claimReq(s, http.MethodPost, "target=dev1", `{"link":"https://claude.ai/code/x"}`, as("holder", "h1")); rec.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", rec.Code, rec.Body.String())
	}
	rec := txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("other", "o1"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("other's POST = %d %s", rec.Code, rec.Body.String())
	}
	if e := decodeErr(t, rec); e.Code != ErrCodeClaimed || e.Claim == nil || e.Claim.Agent != "holder" || e.Claim.Target != "dev1" || e.Claim.Link != "https://claude.ai/code/x" {
		t.Fatalf("refusal = %+v (claim %+v)", e, e.Claim)
	}
	if got := txnGet(t, s, "target=dev1"); got.Transaction != nil {
		t.Fatalf("a refused POST opened %+v", got.Transaction)
	}
	// The holder opens one, and the claim does not stop others reading it.
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("holder", "h1")))
	if got := txnGet(t, s, "target=dev1"); got.Transaction == nil || got.Transaction.ID != tx.ID {
		t.Fatalf("read = %+v", got)
	}
	// An unclaimed target is open to anyone.
	txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev2", "", as("other", "o1")))
}

func TestTransactionIsNotGatedByTheHumanHoldOrHandsOff(t *testing.T) {
	s, _, _ := heldSession(t)
	s.claims = newClaimBook(nil)
	s.txns = newTxnStore(nil)
	if rec := postInputAs(s, "dev1", tap, as("claude", "s1")); rec.Code != http.StatusConflict || decodeErr(t, rec).Code != ErrCodeHumanHeld {
		t.Fatalf("input = %d %s, want humanHeld", rec.Code, rec.Body.String())
	}
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	if err := s.claims.setHandsOff("dev1", true); err != nil {
		t.Fatal(err)
	}
	if again := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1"))); again.ID != tx.ID {
		t.Fatalf("refresh under hands off = %+v", again)
	}
	txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "s1")))
}

func TestTransactionAnotherCallerReplacesIt(t *testing.T) {
	s := txnServer(t)
	a := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"a"}`, as("claude", "sa")))
	// Same agent name, different session: a different caller.
	b := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"b"}`, as("claude", "sb")))
	if b.ID == a.ID || b.Session != "sb" || b.Text != "b" || b.Seq <= a.Seq || b.OpenedAt < a.OpenedAt {
		t.Fatalf("replacement = %+v after %+v", b, a)
	}
	if rec := txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "sa")); rec.Code != http.StatusNotFound {
		t.Fatalf("first caller's DELETE = %d %s", rec.Code, rec.Body.String())
	}
	if done := txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "sb"))); done.ID != b.ID || done.State != TxnDone {
		t.Fatalf("second caller's DELETE = %+v", done)
	}
}

func TestTransactionClose(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		code        int
		state       string
		detail      string
	}{
		{"default", "", http.StatusOK, TxnDone, ""},
		{"done", "&outcome=done&detail=shown+412ms", http.StatusOK, TxnDone, "shown 412ms"},
		{"error", "&outcome=error&detail=install+failed", http.StatusOK, TxnError, "install failed"},
		{"detail 120 bytes", "&detail=" + strings.Repeat("x", 120), http.StatusOK, TxnDone, strings.Repeat("x", 120)},
		{"detail 121 bytes", "&detail=" + strings.Repeat("x", 121), http.StatusBadRequest, TxnOpen, ""},
		{"bad outcome", "&outcome=cancelled", http.StatusBadRequest, TxnOpen, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := txnServer(t)
			open := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
			rec := txnReq(t.Context(), s, http.MethodDelete, "target=dev1"+tc.query, "", as("claude", "s1"))
			if rec.Code != tc.code {
				t.Fatalf("DELETE = %d %s, want %d", rec.Code, rec.Body.String(), tc.code)
			}
			got := txnGet(t, s, "target=dev1")
			if got.Transaction == nil || got.Transaction.ID != open.ID || got.Transaction.State != tc.state || got.Transaction.Detail != tc.detail {
				t.Fatalf("after DELETE = %+v", got.Transaction)
			}
			if tc.code == http.StatusOK {
				if closed := txnOf(t, rec); closed != *got.Transaction || closed.Seq <= open.Seq {
					t.Fatalf("DELETE answered %+v, read %+v", closed, *got.Transaction)
				}
				// Closed is closed: a second DELETE finds nothing open.
				if rec := txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "s1")); rec.Code != http.StatusNotFound {
					t.Fatalf("second DELETE = %d %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestTransactionBadRequests(t *testing.T) {
	s := txnServer(t)
	for _, tc := range []struct {
		name, method, query, body string
		hdr                       map[string]string
		code                      int
	}{
		{"DELETE with none open", http.MethodDelete, "target=dev1", "", as("claude", "s1"), http.StatusNotFound},
		{"POST without a name", http.MethodPost, "target=dev1", "", nil, http.StatusBadRequest},
		{"DELETE without a name", http.MethodDelete, "target=dev1", "", nil, http.StatusBadRequest},
		{"negative files", http.MethodPost, "target=dev1", `{"files":-1}`, as("claude", "s1"), http.StatusBadRequest},
		{"text over 200 bytes", http.MethodPost, "target=dev1", `{"text":"` + strings.Repeat("x", 201) + `"}`, as("claude", "s1"), http.StatusBadRequest},
		{"bad body", http.MethodPost, "target=dev1", `{`, as("claude", "s1"), http.StatusBadRequest},
		{"bad after", http.MethodGet, "target=dev1&after=abc", "", nil, http.StatusBadRequest},
		{"bad wait", http.MethodGet, "target=dev1&after=1&wait=soon", "", nil, http.StatusBadRequest},
		{"no target", http.MethodGet, "", "", nil, http.StatusBadRequest},
		{"unknown target", http.MethodGet, "target=nope", "", nil, http.StatusNotFound},
	} {
		if rec := txnReq(t.Context(), s, tc.method, tc.query, tc.body, tc.hdr); rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.code)
		}
	}
	if got := txnGet(t, s, "target=dev1"); got.Transaction != nil || got.Seq != s.txns.start {
		t.Fatalf("refused requests changed state: %+v", got)
	}
	// 200 bytes of text is fine.
	txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"text":"`+strings.Repeat("x", 200)+`"}`, as("claude", "s1")))
}

func TestTransactionLeaseExpiryWakesAWaitingRead(t *testing.T) {
	s := txnServer(t)
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"ttlMs":40}`, as("claude", "s1")))
	got := txnRead(t, <-txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(tx.Seq, 10)+"&wait=3s", nil))
	if got.Transaction == nil || got.Transaction.ID != tx.ID || got.Transaction.State != TxnExpired || got.Seq <= tx.Seq || got.Transaction.Seq != got.Seq {
		t.Fatalf("after expiry = %+v (tx %+v)", got, got.Transaction)
	}
	if rec := txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "s1")); rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE of an expired one = %d %s", rec.Code, rec.Body.String())
	}
	// A POST from the same caller now opens a new one.
	if again := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1"))); again.ID == tx.ID || again.State != TxnOpen {
		t.Fatalf("POST after expiry = %+v", again)
	}
}

func TestTransactionStaysReadableThenGoesNull(t *testing.T) {
	shorten(t, &txnReadable, 60*time.Millisecond)
	for _, tc := range []struct {
		name  string
		close func(*Server)
		state string
	}{
		{"closed", func(s *Server) {
			txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1&outcome=error", "", as("claude", "s1")))
		}, TxnError},
		{"expired", func(s *Server) {
			txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"ttlMs":1}`, as("claude", "s1")))
			eventually(t, "expired", func() bool {
				got := txnGet(t, s, "target=dev1")
				return got.Transaction != nil && got.Transaction.State == TxnExpired
			})
		}, TxnExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := txnServer(t)
			txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
			tc.close(s)
			ended := txnGet(t, s, "target=dev1")
			if ended.Transaction == nil || ended.Transaction.State != tc.state {
				t.Fatalf("just after = %+v", ended.Transaction)
			}
			gone := txnRead(t, <-txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(ended.Seq, 10)+"&wait=3s", nil))
			if gone.Transaction != nil || gone.Seq <= ended.Seq {
				t.Fatalf("after the window = %+v, seq was %d", gone, ended.Seq)
			}
		})
	}
}

func TestTransactionReopenInsideTheWindowIsNotCleared(t *testing.T) {
	shorten(t, &txnReadable, 40*time.Millisecond)
	s := txnServer(t)
	txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "s1")))
	next := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	time.Sleep(120 * time.Millisecond)
	if got := txnGet(t, s, "target=dev1"); got.Transaction == nil || got.Transaction.ID != next.ID || got.Transaction.State != TxnOpen || got.Seq != next.Seq {
		t.Fatalf("the old window's timer touched the new one: %+v", got.Transaction)
	}
}

func TestTransactionLongPoll(t *testing.T) {
	s := txnServer(t)
	start := txnGet(t, s, "target=dev1").Seq
	waiting := txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(start, 10)+"&wait=3s", nil)
	notAnswered(t, waiting)
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	got := txnRead(t, answer(t, waiting))
	if got.Transaction == nil || got.Transaction.ID != tx.ID || got.Seq != tx.Seq {
		t.Fatalf("woken read = %+v", got)
	}
	// An after that is not the current seq answers at once, older or not.
	for _, after := range []int64{start, tx.Seq - 1, tx.Seq + 1, 0} {
		rec := answer(t, txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(after, 10)+"&wait=30s", nil))
		if got := txnRead(t, rec); got.Seq != tx.Seq {
			t.Fatalf("after=%d read = %+v", after, got)
		}
	}
	// A client that hangs up ends the wait.
	ctx, cancel := context.WithCancel(t.Context())
	hung := txnAsync(ctx, s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(tx.Seq, 10)+"&wait=30s", nil)
	notAnswered(t, hung)
	cancel()
	answer(t, hung)
}

func TestTransactionWaitIsCapped(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 30 * time.Second, "5s": 5 * time.Second, "30s": 30 * time.Second, "1h": 30 * time.Second, "90": 30 * time.Second} {
		if got, err := txnWait(v); err != nil || got != want {
			t.Errorf("txnWait(%q) = %s %v, want %s", v, got, err, want)
		}
	}
	shorten(t, &txnWaitMax, 50*time.Millisecond)
	s := txnServer(t)
	seq := txnGet(t, s, "target=dev1").Seq
	began := time.Now()
	got := txnRead(t, answer(t, txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(seq, 10)+"&wait=1h", nil)))
	if took := time.Since(began); took < 50*time.Millisecond || took > 2*time.Second {
		t.Fatalf("wait=1h with a 50ms cap took %s", took)
	}
	if got.Transaction != nil || got.Seq != seq {
		t.Fatalf("timed-out read = %+v", got)
	}
}

func TestTransactionSeqNeverBelowStoreStart(t *testing.T) {
	s := txnServer(t)
	start := s.txns.start
	// A clock behind the store's start, as after a clock step back.
	s.txns.now = func() time.Time { return time.UnixMilli(start - 60_000) }
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	if tx.Seq != start+1 {
		t.Fatalf("seq = %d, want %d", tx.Seq, start+1)
	}
	closed := txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", "", as("claude", "s1")))
	if closed.Seq != start+2 {
		t.Fatalf("seq = %d, want %d", closed.Seq, start+2)
	}
	// On a clock ahead of seq, seq jumps to now in ms.
	ahead := start + 3_600_000
	s.txns.now = func() time.Time { return time.UnixMilli(ahead) }
	if tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1"))); tx.Seq != ahead {
		t.Fatalf("seq = %d, want %d", tx.Seq, ahead)
	}
	// A new store starts at its own start time, above what this one's
	// clock-based seqs reached before it.
	if next := newTxnStore(nil); next.start < start {
		t.Fatalf("next store starts at %d, before %d", next.start, start)
	}
}

func TestTransactionDroppedWithItsTarget(t *testing.T) {
	s := txnServer(t)
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", as("claude", "s1")))
	waiting := txnAsync(t.Context(), s, http.MethodGet, "target=dev1&after="+strconv.FormatInt(tx.Seq, 10)+"&wait=3s", nil)
	notAnswered(t, waiting)
	s.txns.drop("dev1")
	if got := txnRead(t, answer(t, waiting)); got.Transaction != nil || got.Seq <= tx.Seq {
		t.Fatalf("read after drop = %+v", got)
	}
	var nilStore *txnStore
	nilStore.drop("dev1") // servers built in tests without a store
}

func TestPeerTransactionsLandOnTheOwner(t *testing.T) {
	shorten(t, &txnPeerWaitMax, 100*time.Millisecond)
	p := newPair(t, false)
	w := p.hub(http.MethodPost, "/api/transactions?target=mini/rec", `{"text":"swap"}`, HeaderAgent, "claude", HeaderSession, "s1")
	var tx Transaction
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &tx) != nil || tx.Target != "mini/rec" || tx.Text != "swap" {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	var owner TransactionsResponse
	_ = json.Unmarshal(p.owner(http.MethodGet, "/api/transactions?target=rec", "").Body.Bytes(), &owner)
	if owner.Transaction == nil || owner.Transaction.ID != tx.ID || owner.Transaction.Target != "rec" {
		t.Fatalf("owner holds %+v", owner.Transaction)
	}
	var got TransactionsResponse
	w = p.hub(http.MethodGet, "/api/transactions?target=mini/rec", "")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Transaction == nil || got.Transaction.Target != "mini/rec" || got.Seq != tx.Seq {
		t.Fatalf("hub GET = %d %s", w.Code, w.Body)
	}
	// A long wait through the hub is cut to txnPeerWaitMax, so it answers
	// instead of outlasting agentTimeout.
	// With no ?wait= the 30 s default is cut the same way.
	for _, wait := range []string{"&wait=30s", ""} {
		w = p.hub(http.MethodGet, "/api/transactions?target=mini/rec&after="+strconv.FormatInt(tx.Seq, 10)+wait, "")
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Seq != tx.Seq {
			t.Fatalf("hub long poll %q = %d %s", wait, w.Code, w.Body)
		}
	}
	w = p.hub(http.MethodDelete, "/api/transactions?target=mini/rec&outcome=done", "", HeaderAgent, "claude", HeaderSession, "s1")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &tx) != nil || tx.State != TxnDone || tx.Target != "mini/rec" {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
	if w := p.hub(http.MethodDelete, "/api/transactions?target=mini/rec", "", HeaderAgent, "claude", HeaderSession, "s1"); w.Code != http.StatusNotFound {
		t.Fatalf("second DELETE = %d %s", w.Code, w.Body)
	}
}

func TestTransactionCarriesTheAgentsAccent(t *testing.T) {
	s := txnServer(t)
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", "", map[string]string{HeaderAgent: "gemini"}))
	if tx.Accent != "#8B5CF6" {
		t.Errorf("accent = %q, want #8B5CF6 (gemini)", tx.Accent)
	}
	if got := txnGet(t, s, "target=dev1").Transaction; got == nil || got.Accent != tx.Accent {
		t.Errorf("read back = %+v", got)
	}
}
