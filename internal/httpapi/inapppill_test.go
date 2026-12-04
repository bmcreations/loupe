package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLiveswap serves GET /status the way liveswap does and counts the
// calls, by target. status answers with that code and body; a nil handler
// answers pill.
type fakeLiveswap struct {
	*httptest.Server
	mu      sync.Mutex
	hits    map[string]int
	secrets []string
}

func newFakeLiveswap(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *fakeLiveswap {
	t.Helper()
	f := &fakeLiveswap{hits: map[string]int{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.hits[r.URL.Query().Get("target")]++
		f.secrets = append(f.secrets, r.Header.Get(proxySecretHeader))
		f.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(f.Server.Close)
	return f
}

func (f *fakeLiveswap) count(target string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[target]
}

func pillBody(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

// pillServer is txnServer with the pill cache and, when f is not nil,
// liveswap registered at f.
func pillServer(t *testing.T, f *fakeLiveswap) *Server {
	t.Helper()
	s := txnServer(t)
	s.pills = newPillCache()
	s.exts = newExtensionRegistry()
	if f != nil {
		if _, err := s.exts.register(ExtensionRequest{
			Name: liveswapExtension, URL: f.URL, ProxySecret: strings.Repeat("s", 32),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func openTxn(t *testing.T, s *Server, target string) {
	t.Helper()
	txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target="+target, `{"text":"installing"}`, as("claude", "s1")))
}

func readPill(t *testing.T, s *Server, target string) bool {
	t.Helper()
	got := txnGet(t, s, "target="+target)
	if got.Transaction == nil {
		t.Fatalf("no transaction on %s", target)
	}
	return got.Transaction.InAppPill
}

func TestInAppPillFalseWithoutTheExtension(t *testing.T) {
	// No registry at all, as in a Server built without one, and an empty one.
	for name, mk := range map[string]func(*Server){
		"nil registry":   func(s *Server) { s.exts = nil },
		"empty registry": func(s *Server) {},
	} {
		t.Run(name, func(t *testing.T) {
			s := pillServer(t, nil)
			mk(s)
			openTxn(t, s, "dev1")
			if readPill(t, s, "dev1") {
				t.Fatal("inAppPill = true with liveswap absent")
			}
		})
	}
}

func TestInAppPillFalseWithoutTheCache(t *testing.T) {
	s := txnServer(t)
	openTxn(t, s, "dev1")
	if readPill(t, s, "dev1") {
		t.Fatal("inAppPill = true on a server with no pill cache")
	}
}

func TestInAppPillFollowsLiveswapsPill(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"pill true", `{"ok":true,"attached":true,"pill":true}`, true},
		{"pill false", `{"ok":true,"attached":true,"pill":false}`, false},
		{"not attached", `{"ok":true,"attached":false,"pill":false}`, false},
		{"older liveswap, no pill field", `{"ok":true,"attached":true}`, false},
		{"not ok", `{"ok":false,"pill":true}`, false},
		{"not json", `pill`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLiveswap(t, pillBody(tc.body))
			s := pillServer(t, f)
			openTxn(t, s, "dev1")
			if got := readPill(t, s, "dev1"); got != tc.want {
				t.Fatalf("inAppPill = %v, want %v", got, tc.want)
			}
			if n := f.count("dev1"); n != 1 {
				t.Fatalf("liveswap asked %d times for dev1, want 1", n)
			}
		})
	}
}

func TestInAppPillAsksWithTheProxySecret(t *testing.T) {
	f := newFakeLiveswap(t, pillBody(`{"ok":true,"attached":true,"pill":true}`))
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	readPill(t, s, "dev1")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.secrets) == 0 || f.secrets[0] != strings.Repeat("s", 32) {
		t.Fatalf("secrets = %q, want the registered proxy secret", f.secrets)
	}
}

func TestInAppPillIsOnEveryTransactionResponse(t *testing.T) {
	f := newFakeLiveswap(t, pillBody(`{"ok":true,"attached":true,"pill":true}`))
	s := pillServer(t, f)
	if tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", ``, as("claude", "s1"))); !tx.InAppPill {
		t.Fatalf("POST = %+v, want inAppPill", tx)
	}
	if !readPill(t, s, "dev1") {
		t.Fatal("GET: want inAppPill")
	}
	if tx := txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", ``, as("claude", "s1"))); !tx.InAppPill {
		t.Fatalf("DELETE = %+v, want inAppPill", tx)
	}
}

func TestInAppPillIsAlwaysInTheJSON(t *testing.T) {
	s := pillServer(t, nil)
	openTxn(t, s, "dev1")
	rec := txnReq(t.Context(), s, http.MethodGet, "target=dev1", "", nil)
	if !strings.Contains(rec.Body.String(), `"inAppPill":false`) {
		t.Fatalf("body = %s, want inAppPill:false present", rec.Body.String())
	}
}

func TestInAppPillIsNotStored(t *testing.T) {
	// The answer is read when the transaction is returned, so it changes with
	// liveswap, not with the transaction.
	var pill atomic.Bool
	f := newFakeLiveswap(t, func(w http.ResponseWriter, _ *http.Request) {
		if pill.Load() {
			pillBody(`{"ok":true,"attached":true,"pill":true}`)(w, nil)
			return
		}
		pillBody(`{"ok":true,"attached":true,"pill":false}`)(w, nil)
	})
	s := pillServer(t, f)
	now := time.Now()
	s.pills.now = func() time.Time { return now }
	openTxn(t, s, "dev1")
	if readPill(t, s, "dev1") {
		t.Fatal("pill off: want false")
	}
	pill.Store(true)
	now = now.Add(pillTTL + time.Millisecond)
	if !readPill(t, s, "dev1") {
		t.Fatal("pill on, cache lapsed: want true")
	}
	// The app goes away and liveswap leaves with it.
	s.exts = newExtensionRegistry()
	if readPill(t, s, "dev1") {
		t.Fatal("extension gone: a cached true must not outlive it")
	}
}

func TestInAppPillFalseOnFailureAndNeverDelaysTheTransaction(t *testing.T) {
	for name, h := range map[string]func(http.ResponseWriter, *http.Request){
		"404":  func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"500":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) },
		"hang": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLiveswap(t, h)
			s := pillServer(t, f)
			openTxn(t, s, "dev1")
			start := time.Now()
			got := readPill(t, s, "dev1")
			if took := time.Since(start); took > 500*time.Millisecond {
				t.Fatalf("read took %v, want it not held for a slow extension", took)
			}
			if got {
				t.Fatal("inAppPill = true on a failed status")
			}
			// The extension stays registered: a failed /status is not a dead
			// extension, so it must not drop the registration the way the
			// pass-through's error handler does.
			if s.exts.get(liveswapExtension) == nil {
				t.Fatal("a failed /status dropped the liveswap registration")
			}
		})
	}
}

func TestInAppPillIsCachedPerTarget(t *testing.T) {
	f := newFakeLiveswap(t, func(w http.ResponseWriter, r *http.Request) {
		pillBody(`{"ok":true,"attached":true,"pill":`+map[bool]string{true: "true", false: "false"}[r.URL.Query().Get("target") == "dev1"]+`}`)(w, r)
	})
	s := pillServer(t, f)
	now := time.Now()
	s.pills.now = func() time.Time { return now }
	openTxn(t, s, "dev1")
	openTxn(t, s, "dev2")
	for range 3 {
		if !readPill(t, s, "dev1") {
			t.Fatal("dev1: want true")
		}
		if readPill(t, s, "dev2") {
			t.Fatal("dev2: want false")
		}
	}
	if a, b := f.count("dev1"), f.count("dev2"); a != 1 || b != 1 {
		t.Fatalf("asked dev1 %d and dev2 %d times, want once each inside the TTL", a, b)
	}
	now = now.Add(pillTTL + time.Millisecond)
	readPill(t, s, "dev1")
	if a, b := f.count("dev1"), f.count("dev2"); a != 2 || b != 1 {
		t.Fatalf("after the TTL: dev1 %d, dev2 %d; want 2 and 1 (dev2 not read yet)", a, b)
	}
}

func TestInAppPillFailureIsCachedToo(t *testing.T) {
	// A hung or broken liveswap costs one ask per TTL, not one per read.
	f := newFakeLiveswap(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	for range 4 {
		readPill(t, s, "dev1")
	}
	if n := f.count("dev1"); n != 1 {
		t.Fatalf("asked %d times, want 1", n)
	}
}

// flipLiveswap answers pill from a switch the test flips, and delay from
// another, so a test can change liveswap's answer under a waiting poll.
func flipLiveswap(t *testing.T, pill *atomic.Bool, delay *atomic.Int64) *fakeLiveswap {
	t.Helper()
	return newFakeLiveswap(t, func(w http.ResponseWriter, r *http.Request) {
		if d := time.Duration(delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		if pill.Load() {
			pillBody(`{"ok":true,"attached":true,"pill":true}`)(w, r)
			return
		}
		pillBody(`{"ok":true,"attached":true,"pill":false}`)(w, r)
	})
}

// shortTTL makes the pill cache, and with it the wait's re-look, run in
// milliseconds.
func shortTTL(t *testing.T) {
	t.Helper()
	was := pillTTL
	pillTTL = 40 * time.Millisecond
	t.Cleanup(func() { pillTTL = was })
}

// pollFor starts GET ?after=seq&wait= and returns its answer and how long it
// took.
func pollFor(t *testing.T, s *Server, target string, after int64, wait time.Duration) func() (TransactionsResponse, time.Duration) {
	t.Helper()
	start := time.Now()
	q := "target=" + target + "&after=" + strconv.FormatInt(after, 10) + "&wait=" + wait.String()
	ch := txnAsync(t.Context(), s, http.MethodGet, q, nil)
	return func() (TransactionsResponse, time.Duration) {
		t.Helper()
		select {
		case rec := <-ch:
			return txnRead(t, rec), time.Since(start)
		case <-time.After(wait + 5*time.Second):
			t.Fatal("poll never returned")
			return TransactionsResponse{}, 0
		}
	}
}

func TestInAppPillFlipWakesAWaitingPoll(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to bool
	}{
		{"off to on", false, true},
		{"on to off", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortTTL(t)
			var pill atomic.Bool
			var delay atomic.Int64
			pill.Store(tc.from)
			f := flipLiveswap(t, &pill, &delay)
			s := pillServer(t, f)
			openTxn(t, s, "dev1")
			first := txnGet(t, s, "target=dev1")
			if first.Transaction.InAppPill != tc.from {
				t.Fatalf("before the flip: inAppPill = %v, want %v", first.Transaction.InAppPill, tc.from)
			}
			wait := pollFor(t, s, "dev1", first.Seq, 20*time.Second)
			time.Sleep(100 * time.Millisecond) // the poll is waiting
			pill.Store(tc.to)

			got, took := wait()
			if took > 3*time.Second {
				t.Fatalf("poll took %v after the flip, want it to end within about a TTL", took)
			}
			if got.Transaction == nil || got.Transaction.InAppPill != tc.to {
				t.Fatalf("poll = %+v, want inAppPill %v", got.Transaction, tc.to)
			}
			if got.Seq <= first.Seq || got.Transaction.Seq != got.Seq {
				t.Fatalf("seq %d (transaction %d) did not move past %d", got.Seq, got.Transaction.Seq, first.Seq)
			}
			if got.Transaction.State != TxnOpen || got.Transaction.ID != first.Transaction.ID {
				t.Fatalf("flip changed the transaction: %+v, was %+v", got.Transaction, first.Transaction)
			}
		})
	}
}

func TestInAppPillFlipBetweenPollsIsDeliveredByTheNext(t *testing.T) {
	// The flip lands while no poll waits. The next poll, which holds the seq it
	// last saw, learns of it inside a TTL rather than a full wait.
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")
	pill.Store(true)
	time.Sleep(3 * pillTTL)
	got, took := pollFor(t, s, "dev1", first.Seq, 20*time.Second)()
	if took > 3*time.Second || !got.Transaction.InAppPill || got.Seq <= first.Seq {
		t.Fatalf("poll = %+v seq %d after %v, want inAppPill true past seq %d promptly", got.Transaction, got.Seq, took, first.Seq)
	}
}

func TestInAppPillNoFlipLeavesAPollWaitingItsWindow(t *testing.T) {
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	pill.Store(true)
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")
	const window = 400 * time.Millisecond
	got, took := pollFor(t, s, "dev1", first.Seq, window)()
	if took < window {
		t.Fatalf("poll returned after %v, before its %v window, with nothing changed", took, window)
	}
	if got.Seq != first.Seq || !got.Transaction.InAppPill {
		t.Fatalf("poll = seq %d inAppPill %v, want seq %d true unchanged", got.Seq, got.Transaction.InAppPill, first.Seq)
	}
}

func TestInAppPillFlipIsDeliveredOnceNotLooped(t *testing.T) {
	// After the flip, a poll holding the new seq waits its whole window, and
	// the seq stays where the flip left it.
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")
	wait := pollFor(t, s, "dev1", first.Seq, 20*time.Second)
	time.Sleep(100 * time.Millisecond)
	pill.Store(true)
	flipped, _ := wait()

	const window = 400 * time.Millisecond
	got, took := pollFor(t, s, "dev1", flipped.Seq, window)()
	if took < window {
		t.Fatalf("poll on the flipped seq returned after %v, want its %v window", took, window)
	}
	if got.Seq != flipped.Seq || !got.Transaction.InAppPill {
		t.Fatalf("poll = seq %d inAppPill %v, want seq %d true", got.Seq, got.Transaction.InAppPill, flipped.Seq)
	}
}

func TestInAppPillSlowAnswerIsNotAFlip(t *testing.T) {
	// An ask that outlasts pillWait gives the caller false without liveswap
	// having said so. A pill that is on and answers slowly stays on: the wait
	// must not read that false as a change.
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	pill.Store(true)
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")
	if !first.Transaction.InAppPill {
		t.Fatal("setup: want inAppPill true")
	}
	delay.Store(int64(2 * pillWait))
	const window = 1200 * time.Millisecond
	got, took := pollFor(t, s, "dev1", first.Seq, window)()
	if took < window || got.Seq != first.Seq {
		t.Fatalf("poll ended after %v at seq %d, want its %v window at seq %d", took, got.Seq, window, first.Seq)
	}
}

func TestInAppPillFailureIsFalseAndWakesAPoll(t *testing.T) {
	// Failures are false, so liveswap going away under a pill that was on is a
	// flip to false: the watcher must stop hiding its own pill.
	shortTTL(t)
	var down atomic.Bool
	f := newFakeLiveswap(t, func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		pillBody(`{"ok":true,"attached":true,"pill":true}`)(w, r)
	})
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")
	wait := pollFor(t, s, "dev1", first.Seq, 20*time.Second)
	time.Sleep(100 * time.Millisecond)
	down.Store(true)
	got, took := wait()
	if took > 3*time.Second || got.Transaction.InAppPill {
		t.Fatalf("poll = inAppPill %v after %v, want false promptly", got.Transaction.InAppPill, took)
	}
}

func TestInAppPillOnlyAsksWhileAPollWaitsOnAnOpenTransaction(t *testing.T) {
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	openTxn(t, s, "dev1")
	first := txnGet(t, s, "target=dev1")

	// Open, but nobody waiting.
	before := f.count("dev1")
	time.Sleep(300 * time.Millisecond)
	if n := f.count("dev1"); n != before {
		t.Fatalf("asked %d times with no poll waiting, want none", n-before)
	}

	// Open, and a poll waiting: it re-asks about once per TTL.
	pollFor(t, s, "dev1", first.Seq, 400*time.Millisecond)()
	if n := f.count("dev1"); n-before < 3 {
		t.Fatalf("asked %d times in a 400 ms wait on an open transaction, want a re-ask each %v", n-before, pillTTL)
	}

	// Closed: the wait asks at most for the answer that rides its own response.
	txnOf(t, txnReq(t.Context(), s, http.MethodDelete, "target=dev1", ``, as("claude", "s1")))
	closed := txnGet(t, s, "target=dev1")
	before = f.count("dev1")
	pollFor(t, s, "dev1", closed.Seq, 400*time.Millisecond)()
	if n := f.count("dev1"); n-before > 1 {
		t.Fatalf("asked %d times in a wait on a closed transaction, want at most 1", n-before)
	}

	// No transaction on the target at all.
	before = f.count("dev2")
	pollFor(t, s, "dev2", txnGet(t, s, "target=dev2").Seq, 300*time.Millisecond)()
	if n := f.count("dev2"); n != before {
		t.Fatalf("asked %d times for a target with no transaction, want none", n-before)
	}
}

func TestInAppPillFlipKeepsTheLease(t *testing.T) {
	// A flip advances seq like any change, and a change stops the timer set
	// for the state before. The lease must still run out.
	shortTTL(t)
	var pill atomic.Bool
	var delay atomic.Int64
	f := flipLiveswap(t, &pill, &delay)
	s := pillServer(t, f)
	tx := txnOf(t, txnReq(t.Context(), s, http.MethodPost, "target=dev1", `{"ttlMs":600}`, as("claude", "s1")))
	wait := pollFor(t, s, "dev1", tx.Seq, 20*time.Second)
	time.Sleep(100 * time.Millisecond)
	pill.Store(true)
	flipped, _ := wait()
	if flipped.Transaction.State != TxnOpen || !flipped.Transaction.InAppPill {
		t.Fatalf("after the flip: %+v, want open with the pill", flipped.Transaction)
	}
	got, _ := pollFor(t, s, "dev1", flipped.Seq, 10*time.Second)()
	if got.Transaction == nil || got.Transaction.State != TxnExpired {
		t.Fatalf("after the lease: %+v, want expired", got.Transaction)
	}
}
