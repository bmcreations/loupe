package limrun

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// kaDialer hands out a fresh mock socket per dial and remembers them.
type kaDialer struct {
	mu    sync.Mutex
	conns []*mockIOSConn
	fail  int // dials to refuse before one succeeds
	dials atomic.Int32
}

func (d *kaDialer) dial(context.Context, string, string) (IOSConn, error) {
	d.dials.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail > 0 {
		d.fail--
		return nil, errors.New("dial: connection refused")
	}
	c := newMockIOSConn()
	c.replyFn = sdkReplier(portraitInfo(393, 852))
	d.conns = append(d.conns, c)
	return c, nil
}

func (d *kaDialer) keepAlives(t *testing.T) int {
	t.Helper()
	d.mu.Lock()
	cs := append([]*mockIOSConn(nil), d.conns...)
	d.mu.Unlock()
	n := 0
	for _, c := range cs {
		for _, m := range c.writtenJSON(t) {
			if m["type"] == "keepAlive" {
				n++
			}
		}
	}
	return n
}

func (d *kaDialer) allClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if !closed {
			return false
		}
	}
	return true
}

func closedCh(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Limrun reclaims an iOS instance after three minutes without activity. A
// session driven only through /api/input, /api/ui and /api/screenshot has no
// viewer stream, so the target pings on its own, and keeps doing so when a
// viewer opens and closes.
func TestIOSHeadlessKeepAliveRunsWithoutAViewer(t *testing.T) {
	d := &kaDialer{}
	tgt := newTestIOSTarget(d.dial)
	tgt.keepAliveEvery = 15 * time.Millisecond
	tgt.startKeepAlive()
	tgt.startKeepAlive() // idempotent: still one loop
	waitFor(t, "headless keepAlives", func() bool { return d.keepAlives(t) >= 3 })
	if tgt.activeStream() != nil {
		t.Fatal("keepAlive needs no viewer stream")
	}
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("dials = %d, want one persistent control connection", n)
	}

	// A viewer comes and goes: the headless loop is independent of it.
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	before := d.keepAlives(t)
	_ = st.Close()
	waitFor(t, "keepAlives after the viewer left", func() bool { return d.keepAlives(t) >= before+3 })

	tgt.shutdown()
	if !closedCh(tgt.kaDone) {
		t.Fatal("shutdown returned with the keepAlive loop still running")
	}
	if !d.allClosed() {
		t.Fatal("a keepAlive connection stayed open after shutdown")
	}
	dials, sent := d.dials.Load(), d.keepAlives(t)
	time.Sleep(80 * time.Millisecond)
	if d.dials.Load() != dials || d.keepAlives(t) != sent {
		t.Fatal("keepAlive kept running after shutdown")
	}
	tgt.startKeepAlive() // after shutdown: no new loop
	time.Sleep(50 * time.Millisecond)
	if d.dials.Load() != dials {
		t.Fatal("startKeepAlive after shutdown dialed")
	}
	tgt.shutdown() // twice is fine
}

func TestIOSKeepAliveRedialsAfterFailuresAndTracesOnce(t *testing.T) {
	d := &kaDialer{fail: 3}
	tgt := newTestIOSTarget(d.dial)
	var mu sync.Mutex
	var traces int
	tgt.trace = func(m map[string]any) {
		if m["op"] == "ios-keepalive-error" {
			mu.Lock()
			traces++
			mu.Unlock()
		}
	}
	tgt.keepAliveEvery = 10 * time.Millisecond
	tgt.startKeepAlive()
	defer tgt.shutdown()
	waitFor(t, "keepAlive after the dial recovered", func() bool { return d.keepAlives(t) >= 1 })
	mu.Lock()
	n := traces
	mu.Unlock()
	if n != 1 {
		t.Fatalf("ios-keepalive-error traces = %d, want one for the whole streak", n)
	}

	// The socket dies under it: the next tick dials a new one.
	d.mu.Lock()
	first := d.conns[0]
	d.mu.Unlock()
	_ = first.Close()
	waitFor(t, "redial after the socket closed", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.conns) >= 2
	})
}

// A shutdown during a stuck dial must not hang: the dial's context ends.
func TestIOSShutdownDuringBlockedKeepAliveDial(t *testing.T) {
	entered := make(chan struct{})
	tgt := newTestIOSTarget(func(ctx context.Context, _, _ string) (IOSConn, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	tgt.keepAliveEvery = 5 * time.Millisecond
	tgt.startKeepAlive()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("loop never dialed")
	}
	start := time.Now()
	tgt.shutdown()
	if !closedCh(tgt.kaDone) || time.Since(start) > 2*time.Second {
		t.Fatalf("shutdown took %v with the loop done=%v", time.Since(start), closedCh(tgt.kaDone))
	}
}

// The provider starts the loop when an iOS session goes active and ends it on
// Stop and on StopAll, with no viewer ever attached.
func TestProviderRunsAndStopsHeadlessKeepAlive(t *testing.T) {
	for _, mode := range []string{"Stop", "StopAll"} {
		t.Run(mode, func(t *testing.T) {
			d := &kaDialer{}
			var mu sync.Mutex
			var registered []*IOSTarget
			var unregistered []string
			run := func(_ context.Context, _ []string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[0] == "ios" && args[1] == "create" {
					return []byte(`{"metadata":{"id":"ios_ka"},"status":{"state":"ready","token":"tok_ka","apiUrl":"https://ios-ka.limrun.app"}}`), nil
				}
				if len(args) >= 2 && args[1] == "delete" {
					return []byte(`{"deleted":true}`), nil
				}
				return nil, errors.New("unexpected cli " + args[0])
			}
			p := newLimProvider(t, Config{
				RunCLI:        run,
				DialIOSStream: d.dial,
				Register: func(tg target.Target) {
					mu.Lock()
					registered = append(registered, tg.(*IOSTarget))
					mu.Unlock()
				},
				Unregister: func(id, reason string) {
					mu.Lock()
					unregistered = append(unregistered, id+":"+reason)
					mu.Unlock()
				},
			})
			p.keepAliveEvery = 15 * time.Millisecond
			resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iphone", OSVersion: "26"})
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, "ios registered", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(registered) == 1
			})
			waitFor(t, "headless keepAlives", func() bool { return d.keepAlives(t) >= 2 })
			mu.Lock()
			tgt := registered[0]
			mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if mode == "Stop" {
				if _, err := p.Stop(ctx, resp.Key); err != nil {
					t.Fatal(err)
				}
			} else {
				p.StopAll(ctx)
			}
			waitFor(t, "keepAlive loop done", func() bool { return closedCh(tgt.kaDone) })
			if !d.allClosed() {
				t.Fatal("a keepAlive connection stayed open")
			}
			sent := d.keepAlives(t)
			time.Sleep(80 * time.Millisecond)
			if d.keepAlives(t) != sent {
				t.Fatal("keepAlive kept firing after the session stopped")
			}
		})
	}
}
