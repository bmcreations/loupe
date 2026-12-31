package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const readyLaunchctlList = "501\t0\tUIKitApplication:com.example.app[1a2b][rb-legacy]\n" +
	"42\t0\tcom.apple.SpringBoard\n" +
	"-\t0\tUIKitApplication:com.example.gone[3c4d][rb-legacy]\n"

// readySim is a booted simulator whose simcap is a shell script driven by
// files in dir. front is the reply to `front`. While route-hang or front-hang
// exists that line is never answered; route-slow delays its reply, and a swipe
// is not answered until release exists.
type readySim struct {
	*Simulator
	dir string
}

func newReadySim(t *testing.T) readySim {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "simcap")
	script := `#!/bin/sh
dir="` + dir + `"
while read -r line; do
  echo "$line" >> "$dir/commands"
  case "$line" in
    route)
      if [ -f "$dir/route-hang" ]; then continue; fi
      if [ -f "$dir/route-slow" ]; then sleep 0.3; fi
      echo "ok legacy" ;;
    front)
      if [ -f "$dir/front-hang" ]; then continue; fi
      cat "$dir/front" ;;
    size) echo "ok 1206 2622" ;;
    ui) echo "err no frontmost application" ;;
    swipe*) while [ ! -f "$dir/release" ]; do sleep 0.05; done; echo ok ;;
    *) echo ok ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	shrink(t, &wake, func(context.Context, string) error { return nil })
	// Past the limit nothing asks the simulator whether SpringBoard is up.
	shrink(t, &axStartupLimit, 0)
	shrink(t, &simLaunchctl, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(readyLaunchctlList), nil
	})
	s := NewSimulator(SimInfo{UDID: "ready-host-test", Name: "ready", State: "Booted"}, bin)
	s.booted.Store(true)
	t.Cleanup(func() { s.input().close() })
	r := readySim{Simulator: s, dir: dir}
	r.set(t, "front", "ok 501")
	return r
}

func (r readySim) set(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r readySim) unset(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(r.dir, name)); err != nil {
		t.Fatal(err)
	}
}

// sent is every line the helpers read, `route` probes included.
func (r readySim) sent(t *testing.T) []string {
	t.Helper()
	return commands(t, filepath.Join(r.dir, "commands"))
}

// awaitSent waits for a line the fake simcap reads after the call that wrote
// it may have returned. want is in commands' form, spaces as underscores.
func (r readySim) awaitSent(t *testing.T, want string) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); !slices.Contains(r.sent(t), want); {
		if time.Now().After(until) {
			t.Fatalf("simcap read %q, never %q", r.sent(t), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// promptly fails a read that outlived its context. The waits it could be
// stuck behind are the fake's hang and the 10s route budget.
func promptly(t *testing.T, began time.Time) {
	t.Helper()
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("returned after %s, long after its context ended", took)
	}
}

func TestSimulatorFrontApp(t *testing.T) {
	for _, tc := range []struct {
		name, front, want string
		wantErr           error
	}{
		{name: "app", front: "ok 501", want: "com.example.app"},
		{name: "home screen", front: "ok 42", want: "com.apple.springboard"},
		{name: "a process launchd does not list", front: "ok 999"},
		{name: "no pid", front: "ok"},
		{name: "nothing in front", front: "err no frontmost application", wantErr: target.ErrNoFrontmostApp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReadySim(t)
			r.set(t, "front", tc.front)
			got, err := r.FrontApp(context.Background())
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("FrontApp = %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSimulatorFrontAppReportsFailedReads(t *testing.T) {
	t.Run("helper", func(t *testing.T) {
		r := newReadySim(t)
		r.set(t, "front", "err refused")
		if got, err := r.FrontApp(context.Background()); got != "" || err == nil {
			t.Fatalf("FrontApp = %q, %v; want an error", got, err)
		}
	})
	t.Run("launchctl", func(t *testing.T) {
		r := newReadySim(t)
		failed := errors.New("launchctl failed")
		simLaunchctl = func(context.Context, string, ...string) ([]byte, error) { return nil, failed }
		if got, err := r.FrontApp(context.Background()); got != "" || !errors.Is(err, failed) {
			t.Fatalf("FrontApp = %q, %v; want %v", got, err, failed)
		}
	})
	t.Run("not booted", func(t *testing.T) {
		r := newReadySim(t)
		r.booted.Store(false)
		if got, err := r.FrontApp(context.Background()); got != "" || err == nil {
			t.Fatalf("FrontApp = %q, %v; want an error", got, err)
		}
		if sent := r.sent(t); len(sent) != 0 {
			t.Fatalf("sent %q to a simulator that is not booted", sent)
		}
	})
}

func TestSimulatorAppAlive(t *testing.T) {
	for _, tc := range []struct {
		name, bundle string
		pid          int
		want         bool
		wantErr      error
	}{
		{name: "running, launch pid unknown", bundle: "com.example.app", want: true},
		{name: "the launched process", bundle: "com.example.app", pid: 501, want: true},
		{name: "another process of the app", bundle: "com.example.app", pid: 500},
		{name: "not listed", bundle: "com.example.other", pid: 501},
		{name: "listed with no process", bundle: "com.example.gone"},
		{name: "bad bundle id", bundle: "com.example.app;reboot", wantErr: target.ErrBadLaunchName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReadySim(t)
			got, err := r.AppAlive(context.Background(), tc.bundle, tc.pid)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("AppAlive(%q, %d) = %v, %v; want %v, %v", tc.bundle, tc.pid, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// A list that could not be read says nothing about the process, so it must
// not read as the app having exited.
func TestSimulatorAppAliveReportsFailedReads(t *testing.T) {
	r := newReadySim(t)
	simLaunchctl = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	if got, err := r.AppAlive(ctx, "com.example.app", 501); got || err == nil {
		t.Fatalf("AppAlive = %v, %v; want an error", got, err)
	}
	promptly(t, began)
}

func TestSimulatorCheckReadySendsNothing(t *testing.T) {
	r := newReadySim(t)
	r.booted.Store(false)
	if err := r.CheckReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent := r.sent(t); len(sent) != 0 {
		t.Fatalf("sent %q", sent)
	}
}

func TestSimulatorReadsEndWithTheirContextDuringRoute(t *testing.T) {
	for name, read := range map[string]func(context.Context, readySim) error{
		"FrontApp": func(ctx context.Context, r readySim) error { _, err := r.FrontApp(ctx); return err },
		"Inspect":  func(ctx context.Context, r readySim) error { _, err := r.Inspect(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			r := newReadySim(t)
			r.set(t, "route-hang", "")
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			began := time.Now()
			if err := read(ctx, r); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want the deadline", err)
			}
			promptly(t, began)
			// The abandoned helper is not reused, so no late reply can
			// answer the next command.
			r.unset(t, "route-hang")
			if got, err := r.FrontApp(context.Background()); got != "com.example.app" || err != nil {
				t.Fatalf("next FrontApp = %q, %v", got, err)
			}
		})
	}
}

func TestSimulatorReadsEndWithTheirContextBehindAnotherCommand(t *testing.T) {
	r := newReadySim(t)
	// Runs before the helper is closed, which waits for the swipe.
	t.Cleanup(func() { r.set(t, "release", "") })
	swiped := make(chan error, 1)
	go func() {
		_, err := r.input().do(context.Background(), time.Minute, "swipe 1 1 2 2 100")
		swiped <- err
	}()
	r.awaitSent(t, "swipe_1_1_2_2_100")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.FrontApp(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	select {
	case err := <-swiped:
		t.Fatalf("FrontApp returned only after the swipe did (%v)", err)
	default:
	}
	r.set(t, "release", "")
	if err := <-swiped; err != nil {
		t.Fatalf("swipe = %v; a read that gave up must not disturb it", err)
	}
	// The read that gave up left the lock free and sent nothing.
	if got, err := r.FrontApp(context.Background()); got != "com.example.app" || err != nil {
		t.Fatalf("next FrontApp = %q, %v", got, err)
	}
	if want := []string{"route", "swipe_1_1_2_2_100", "front"}; !slices.Equal(r.sent(t), want) {
		t.Fatalf("sent %q, want %q", r.sent(t), want)
	}
}

func TestSimulatorReadWithAnEndedContextKeepsTheHelper(t *testing.T) {
	r := newReadySim(t)
	if _, err := r.FrontApp(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Inspect starts with `size`, which waits for nothing before the helper.
	if _, err := r.Inspect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if _, err := r.FrontApp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"route", "front", "front"}; !slices.Equal(r.sent(t), want) {
		t.Fatalf("sent %q, want %q", r.sent(t), want)
	}
}

// A release must reach the simulator even when its context ends while the
// helper is still starting, or the finger or modifier stays held.
func TestSimulatorInputIsStillSentWhenItsContextEndsDuringRoute(t *testing.T) {
	r := newReadySim(t)
	r.set(t, "route-slow", "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// The reply may be lost to the deadline; the command must not be.
	_, _ = r.input().do(ctx, 0, "touch up 10 10")
	r.awaitSent(t, "touch_up_10_10")
}

func TestSimulatorInspectEndsWithItsContextWhileNothingIsInFront(t *testing.T) {
	r := newReadySim(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := r.Inspect(ctx); err == nil {
		t.Fatal("want an error")
	}
	promptly(t, began)
}

func TestCanHitEndsWithItsContextBehindAnotherCapabilityCheck(t *testing.T) {
	r := newReadySim(t)
	r.pbImageMu.Lock()
	defer r.pbImageMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- r.canHit(ctx) }()
	select {
	case got := <-done:
		if got {
			t.Fatal("canHit = true without an answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canHit outlived its context")
	}
}
