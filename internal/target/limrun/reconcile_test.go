package limrun

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// recRig is a provider whose clock, instance listing and side effects a test
// controls. No test here reaches a real `lim`.
type recRig struct {
	p       *Provider
	t       *testing.T
	clock   atomic.Int64 // unix nanos
	listed  atomic.Int32 // list calls
	listGen atomic.Value // func(plat string) ([]byte, error)
	gate    atomic.Value // chan struct{}: list blocks until closed, when set

	mu           sync.Mutex
	unregistered []string
	events       []map[string]any
	tunnelClosed atomic.Int32
	presence     atomic.Value // string; "device" unless a test says otherwise
	tunnelFn     atomic.Value // func(context.Context) (string, func() error, error), overrides the loopback tunnel
	deleted      atomic.Int32
	registered   []*IOSTarget
	dialer       *kaDialer
}

func newRecRig(t *testing.T) *recRig {
	t.Helper()
	r := &recRig{t: t, dialer: &kaDialer{}}
	r.clock.Store(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC).UnixNano())
	r.presence.Store("device")
	r.setList(func(string) ([]byte, error) { return []byte(`[]`), nil })
	run := func(ctx context.Context, _ []string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "create" && args[0] == "android":
			return []byte(`{"metadata":{"id":"and_rec"},"status":{"state":"ready"}}`), nil
		case len(args) >= 2 && args[1] == "create" && args[0] == "ios":
			return []byte(`{"metadata":{"id":"ios_rec"},"status":{"state":"ready","token":"tok","apiUrl":"https://ios-rec.limrun.app"}}`), nil
		case len(args) >= 2 && args[1] == "list":
			r.listed.Add(1)
			if g, _ := r.gate.Load().(chan struct{}); g != nil {
				select {
				case <-g:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return r.listGen.Load().(func(string) ([]byte, error))(args[0])
		case len(args) >= 2 && args[1] == "delete":
			r.deleted.Add(1)
			return []byte(`{"deleted":true}`), nil
		}
		return nil, errors.New("unexpected cli " + strings.Join(args, " "))
	}
	r.p = newLimProvider(t, Config{
		RunCLI:   run,
		Presence: func(string) string { return r.presence.Load().(string) },
		StartTunnel: func(ctx context.Context, env []string, id string) (string, func() error, error) {
			if f, _ := r.tunnelFn.Load().(func(context.Context) (string, func() error, error)); f != nil {
				return f(ctx)
			}
			return loopbackTunnel(&r.tunnelClosed)(ctx, env, id)
		},
		DialIOSStream: r.dialer.dial,
		Now:           func() time.Time { return time.Unix(0, r.clock.Load()).UTC() },
		Unregister: func(id, reason string) {
			r.mu.Lock()
			r.unregistered = append(r.unregistered, id+":"+reason)
			r.mu.Unlock()
		},
		Register: func(tg target.Target) {
			if it, ok := tg.(*IOSTarget); ok {
				r.mu.Lock()
				r.registered = append(r.registered, it)
				r.mu.Unlock()
			}
		},
		Trace: func(ev map[string]any) {
			r.mu.Lock()
			r.events = append(r.events, ev)
			r.mu.Unlock()
		},
	})
	r.p.keepAliveEvery = 20 * time.Millisecond
	return r
}

func (r *recRig) setList(f func(plat string) ([]byte, error)) { r.listGen.Store(f) }
func (r *recRig) advance(d time.Duration)                     { r.clock.Add(int64(d)) }

func (r *recRig) start(plat string) string {
	r.t.Helper()
	req := cloud.StartRequest{Platform: plat}
	if plat == "ios" {
		req.Model, req.OSVersion = "iphone", "26"
	}
	resp, err := r.p.Start(context.Background(), req)
	if err != nil {
		r.t.Fatal(err)
	}
	waitFor(r.t, plat+" active", func() bool { return sessionState(r.p, resp.Key) == cloud.StateActive })
	return resp.Key
}

func (r *recRig) terminatedEvents() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, e := range r.events {
		if e["op"] == "terminated" {
			out = append(out, e)
		}
	}
	return out
}

// pastGrace moves the clock beyond the post-start grace period.
func (r *recRig) pastGrace() { r.advance(reconcileGrace + time.Second) }

// reconcileNow drives Watch's tick the way the 5s ticker would until a
// reconcile is due, then waits for it to finish.
func (r *recRig) reconcileNow() {
	r.t.Helper()
	r.p.tick(context.Background()) // arms the timer on the first tick
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	waitFor(r.t, "reconcile finished", func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return !r.p.reconciling
	})
}

func listing(id, state string) func(string) ([]byte, error) {
	return func(string) ([]byte, error) {
		return []byte(`[{"metadata":{"id":"` + id + `"},"status":{"state":"` + state + `"}}]`), nil
	}
}

func TestReconcileEndsAnAndroidSessionTerminatedUpstream(t *testing.T) {
	for name, list := range map[string]func(string) ([]byte, error){
		"terminated": listing("and_rec", "terminated"),
		"missing":    listing("and_other", "ready"),
		"empty":      func(string) ([]byte, error) { return []byte(`[]`), nil },
		"null":       func(string) ([]byte, error) { return []byte(`null`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecRig(t)
			key := r.start("android")
			r.pastGrace()
			r.setList(list)
			r.reconcileNow()

			if st := sessionState(r.p, key); st != "" {
				t.Fatalf("session still listed as %q after upstream termination", st)
			}
			if got := r.tunnelClosed.Load(); got != 1 {
				t.Fatalf("tunnel closed %d times, want 1", got)
			}
			r.mu.Lock()
			unreg := append([]string(nil), r.unregistered...)
			r.mu.Unlock()
			if len(unreg) != 1 || !strings.HasSuffix(unreg[0], ":shutDown") {
				t.Fatalf("unregistered = %v, want one shutDown", unreg)
			}
			if r.deleted.Load() != 0 {
				t.Fatal("deleted an instance that upstream already ended")
			}
			ev := r.terminatedEvents()
			if len(ev) != 1 || ev[0]["reason"] != "terminated" || ev[0]["key"] != key {
				t.Fatalf("trace = %v, want one terminated event for %s", ev, key)
			}
			raw, err := os.ReadFile(r.p.statePath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), key) {
				t.Fatalf("state file still holds the ended session: %s", raw)
			}
			// Nothing left to reconcile: a later due tick makes no list call.
			n := r.listed.Load()
			r.advance(reconcileInterval)
			r.p.tick(context.Background())
			time.Sleep(20 * time.Millisecond)
			if r.listed.Load() != n {
				t.Fatal("listed again with no owned session left")
			}
		})
	}
}

func TestReconcileLeavesTheSessionAloneWhenTheListingCannotBeTrusted(t *testing.T) {
	cases := map[string]func(string) ([]byte, error){
		"cli error":    func(string) ([]byte, error) { return nil, errors.New("lim: unauthorized") },
		"error object": func(string) ([]byte, error) { return []byte(`{"error":"rate limited"}`), nil },
		"not json":     func(string) ([]byte, error) { return []byte(`<html>502</html>`), nil },
		"still ready":  listing("and_rec", "ready"),
		"terminating":  listing("and_rec", "terminating"),
	}
	for name, list := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRecRig(t)
			key := r.start("android")
			r.pastGrace()
			r.setList(list)
			r.reconcileNow()
			if r.listed.Load() == 0 {
				t.Fatal("reconcile never listed")
			}
			if st := sessionState(r.p, key); st != cloud.StateActive {
				t.Fatalf("state = %q, want active", st)
			}
			if r.tunnelClosed.Load() != 0 || len(r.terminatedEvents()) != 0 {
				t.Fatal("tore down a session on an untrustworthy listing")
			}
		})
	}
}

func TestReconcileRespectsTheGracePeriodAndTheInterval(t *testing.T) {
	r := newRecRig(t)
	key := r.start("android")
	r.setList(func(string) ([]byte, error) { return []byte(`[]`), nil })

	// Ticks every 5s, as Watch runs them: no list for the first 25s.
	for i := 0; i < 5; i++ {
		r.p.tick(context.Background())
		r.advance(watchInterval)
	}
	time.Sleep(20 * time.Millisecond)
	if r.listed.Load() != 0 {
		t.Fatalf("listed %d times inside the first %s", r.listed.Load(), reconcileInterval)
	}

	// At 30s a reconcile is due, but the session is 30s old: grace holds, and
	// with no candidate there is no cloud call at all.
	r.p.tick(context.Background())
	waitFor(t, "reconcile idle", func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return !r.p.reconciling
	})
	if r.listed.Load() != 0 || sessionState(r.p, key) != cloud.StateActive {
		t.Fatalf("grace period ignored: listed=%d state=%q", r.listed.Load(), sessionState(r.p, key))
	}

	// Past the grace, one interval later, it lists once and ends the session.
	r.advance(reconcileGrace)
	r.p.tick(context.Background())
	waitFor(t, "ended after grace", func() bool { return sessionState(r.p, key) == "" })
	if r.listed.Load() != 1 {
		t.Fatalf("listed %d times, want 1", r.listed.Load())
	}
}

func TestReconcileIgnoresASessionThatBecameActiveAfterTheListWasTaken(t *testing.T) {
	r := newRecRig(t)
	key := r.start("android")
	r.pastGrace()
	// The listing is taken now but arrives late; meanwhile the session is
	// replaced by a newer one with the same table slot semantics: simulate by
	// bumping ActiveAt past the instant the list started.
	gate := make(chan struct{})
	r.gate.Store(gate)
	r.setList(func(string) ([]byte, error) { return []byte(`[]`), nil })
	r.p.tick(context.Background())
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	waitFor(t, "list started", func() bool { return r.listed.Load() == 1 })
	r.advance(time.Second)
	r.p.mu.Lock()
	r.p.findLocked(key).ActiveAt = r.p.now()
	r.p.mu.Unlock()
	close(gate)
	waitFor(t, "reconcile finished", func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return !r.p.reconciling
	})
	if sessionState(r.p, key) != cloud.StateActive {
		t.Fatal("ended a session that turned active after the listing began")
	}
}

func TestEndStaleSkipsRowsItMustNotTouch(t *testing.T) {
	r := newRecRig(t)
	now := r.p.now()
	old := now.Add(-time.Hour)
	mk := func(key string, mut func(*persistedItem)) *persistedItem {
		it := &persistedItem{Key: key, SessionID: "id_" + key, Platform: "android", State: cloud.StateActive, ActiveAt: old}
		if mut != nil {
			mut(it)
		}
		return it
	}
	r.p.mu.Lock()
	r.p.items = []*persistedItem{
		mk("adopted", func(i *persistedItem) { i.Adopted = true }),
		mk("stopping-state", func(i *persistedItem) { i.State = cloud.StateStopping }),
		mk("stopping-flag", nil),
		mk("starting", func(i *persistedItem) { i.State = cloud.StateStarting }),
		mk("fresh", func(i *persistedItem) { i.ActiveAt = now.Add(-reconcileGrace / 2) }),
		mk("no-id", func(i *persistedItem) { i.SessionID = "" }),
		mk("other-platform", func(i *persistedItem) { i.Platform = "ios" }),
		mk("victim", nil),
	}
	r.p.stopping["stopping-flag"] = true
	ended := r.p.endStaleLocked("android", nil, now)
	left := len(r.p.items)
	r.p.mu.Unlock()
	if len(ended) != 1 || ended[0].key != "victim" {
		t.Fatalf("ended %+v, want only victim", ended)
	}
	if left != 7 {
		t.Fatalf("%d rows left, want 7", left)
	}
}

func TestReconcileTearsDownAnIOSSessionIncludingItsKeepAlive(t *testing.T) {
	r := newRecRig(t)
	key := r.start("ios")
	waitFor(t, "ios registered", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.registered) == 1
	})
	waitFor(t, "headless keepAlive", func() bool { return r.dialer.keepAlives(t) >= 1 })
	r.mu.Lock()
	tgt := r.registered[0]
	r.mu.Unlock()

	r.pastGrace()
	r.setList(listing("ios_rec", "terminated"))
	r.reconcileNow()

	if st := sessionState(r.p, key); st != "" {
		t.Fatalf("state = %q after upstream termination", st)
	}
	waitFor(t, "keepAlive loop done", func() bool { return closedCh(tgt.kaDone) })
	if !r.dialer.allClosed() {
		t.Fatal("an iOS control connection stayed open")
	}
	r.mu.Lock()
	unreg := append([]string(nil), r.unregistered...)
	r.mu.Unlock()
	if len(unreg) != 1 || unreg[0] != "limrun:ios_rec:shutDown" {
		t.Fatalf("unregistered = %v", unreg)
	}
	r.p.mu.Lock()
	_, kept := r.p.iosTargets[key]
	r.p.mu.Unlock()
	if kept {
		t.Fatal("iosTargets still holds the ended target")
	}
	if r.deleted.Load() != 0 {
		t.Fatal("deleted an instance that upstream already ended")
	}
}

// Sync (Sessions with syncRemote) applies the same rule, so a refresh in the UI
// does not wait for the 30s pass.
func TestSyncEndsAnOwnedSessionTheListingNoLongerShows(t *testing.T) {
	r := newRecRig(t)
	key := r.start("android")
	r.pastGrace()
	r.setList(listing("and_other", "ready")) // someone else's instance only
	ss, err := r.p.Sessions(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		if s.Key == key {
			t.Fatalf("owned session survived a successful listing without it: %+v", s)
		}
	}
	if r.tunnelClosed.Load() != 1 || len(r.terminatedEvents()) != 1 {
		t.Fatalf("tunnelClosed=%d events=%v", r.tunnelClosed.Load(), r.terminatedEvents())
	}
	// A failing listing leaves a fresh session alone.
	key2 := r.start("android")
	r.pastGrace()
	r.setList(func(string) ([]byte, error) { return nil, errors.New("boom") })
	_, _ = r.p.Sessions(context.Background(), true)
	if sessionState(r.p, key2) != cloud.StateActive {
		t.Fatal("a failed listing ended a session")
	}
}

func TestStopAllWaitsForARunningReconcile(t *testing.T) {
	r := newRecRig(t)
	r.start("android")
	r.pastGrace()
	gate := make(chan struct{})
	r.gate.Store(gate)
	r.setList(func(string) ([]byte, error) { return []byte(`[]`), nil })
	r.p.tick(context.Background())
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	waitFor(t, "list in flight", func() bool { return r.listed.Load() == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { r.p.StopAll(ctx); close(done) }()
	select {
	case <-done:
		t.Fatal("StopAll returned while a reconcile was still running")
	case <-time.After(150 * time.Millisecond):
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopAll never finished")
	}
	// The session was released by StopAll, not by the reconcile.
	if r.deleted.Load() != 1 || len(r.terminatedEvents()) != 0 {
		t.Fatalf("deleted=%d terminated=%v", r.deleted.Load(), r.terminatedEvents())
	}
	// A tick after shutdown starts nothing.
	n := r.listed.Load()
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	time.Sleep(20 * time.Millisecond)
	if r.listed.Load() != n {
		t.Fatal("tick started a reconcile after StopAll")
	}
}

// A terminated Android instance drops its ADB tunnel, presence goes missing and
// Watch starts reconnectAndroid, which then holds the row as "reconnecting"
// for up to connectTimeout. The reconcile must still end the session, and the
// reconnect must not leak the tunnel it opens afterwards.
func TestReconcileEndsAnAndroidSessionMidReconnect(t *testing.T) {
	r := newRecRig(t)
	key := r.start("android")
	r.pastGrace()
	r.presence.Store("missing")

	entered := make(chan struct{})
	release := make(chan struct{})
	r.tunnelFn.Store(func(ctx context.Context) (string, func() error, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
		return "127.0.0.1:5702", func() error { r.tunnelClosed.Add(1); return nil }, nil
	})
	r.setList(listing("and_rec", "terminated"))

	r.p.tick(context.Background()) // arms the reconcile timer; starts the reconnect
	<-entered
	r.p.mu.Lock()
	mid := r.p.reconnecting[key]
	r.p.mu.Unlock()
	if !mid {
		t.Fatal("reconnect did not start; the test no longer covers the interplay")
	}
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	waitFor(t, "ended while reconnecting", func() bool { return sessionState(r.p, key) == "" })
	if len(r.terminatedEvents()) != 1 {
		t.Fatalf("terminated events = %v", r.terminatedEvents())
	}

	close(release)
	waitFor(t, "reconnect gave up", func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return !r.p.reconnecting[key]
	})
	// The original tunnel (closed by the reconnect when it began) and the one
	// it opened for the ended row: both closed, none left behind.
	if got := r.tunnelClosed.Load(); got != 2 {
		t.Fatalf("tunnels closed = %d, want 2", got)
	}
	r.p.mu.Lock()
	left := len(r.p.tunnels)
	r.p.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d tunnel handles still tracked", left)
	}
	r.mu.Lock()
	unreg := append([]string(nil), r.unregistered...)
	r.mu.Unlock()
	if len(unreg) != 1 {
		t.Fatalf("unregistered = %v, want exactly one", unreg)
	}
}

// A reconnect that keeps failing leaves the row active, so the reconcile still
// finds it.
func TestReconcileEndsAnAndroidSessionWhoseReconnectKeepsFailing(t *testing.T) {
	r := newRecRig(t)
	key := r.start("android")
	r.pastGrace()
	r.presence.Store("offline")
	var tries atomic.Int32
	r.tunnelFn.Store(func(context.Context) (string, func() error, error) {
		tries.Add(1)
		return "", nil, errors.New("instance not found")
	})
	r.setList(listing("and_rec", "terminated"))

	r.p.tick(context.Background())
	waitFor(t, "a failed reconnect", func() bool { return tries.Load() >= 1 })
	waitFor(t, "reconnect settled", func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		return !r.p.reconnecting[key]
	})
	if sessionState(r.p, key) != cloud.StateActive {
		t.Fatal("a failed reconnect changed the session state")
	}
	r.advance(reconcileInterval)
	r.p.tick(context.Background())
	waitFor(t, "ended", func() bool { return sessionState(r.p, key) == "" })
}
