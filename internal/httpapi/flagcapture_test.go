package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// slowCaptureTarget is a flagTarget whose screenshot and tree wait until the
// test releases them, as a slow device's do.
type slowCaptureTarget struct {
	*flagTarget
	entered     chan struct{} // closed when a capture begins
	enteredOnce sync.Once
	release     chan struct{}
}

func (s *slowCaptureTarget) block(ctx context.Context) error {
	s.enteredOnce.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *slowCaptureTarget) Screenshot(ctx context.Context) ([]byte, error) {
	if err := s.block(ctx); err != nil {
		return nil, err
	}
	return s.flagTarget.Screenshot(ctx)
}

func (s *slowCaptureTarget) Inspect(ctx context.Context) (*target.UI, error) {
	if err := s.block(ctx); err != nil {
		return nil, err
	}
	return s.flagTarget.Inspect(ctx)
}

// newSlowFlagServer is newFlagServer on a target whose capture waits for
// release, which the test calls, or its cleanup does.
func newSlowFlagServer(t *testing.T) (*Server, *slowCaptureTarget, func()) {
	t.Helper()
	slow := &slowCaptureTarget{
		flagTarget: &flagTarget{
			screenshotTarget: screenshotTarget{id: "dev1", png: whitePNG(t, 100, 200)},
			ui: &target.UI{Width: 100, Height: 200, Root: &target.Node{
				Text: "Send", Clickable: true, Bounds: [4]int{10, 20, 90, 60},
			}},
		},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m := NewManager(target.Options{})
	m.Register(slow)
	s := &Server{mgr: m, token: "secret", flags: newFlagStore()}
	s.flags.saw("claude", "test", "dev1")
	var once sync.Once
	release := func() { once.Do(func() { close(slow.release) }) }
	t.Cleanup(release)
	return s, slow, release
}

func waitEntered(t *testing.T, slow *slowCaptureTarget) {
	t.Helper()
	select {
	case <-slow.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the capture never began")
	}
}

func TestAFlagReachesAWaiterBeforeItsCaptureEnds(t *testing.T) {
	s, slow, release := newSlowFlagServer(t)
	woke := make(chan FlagsResponse, 1)
	go func() {
		var list FlagsResponse
		w := serveOn(s, http.MethodGet, "/api/flags?after=0&waitMs=10000", "", nil)
		json.Unmarshal(w.Body.Bytes(), &list)
		woke <- list
	}()
	posted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		posted <- serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"now"}`, nil)
	}()

	select {
	case list := <-woke:
		if len(list.Flags) != 1 || list.Flags[0].Note != "now" {
			t.Fatalf("woke with %+v", list)
		}
		if !list.Flags[0].Start.Pending || list.Flags[0].Start.Screenshot != "" {
			t.Errorf("start = %+v, want the capture pending", list.Flags[0].Start)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the waiter did not hear of the flag while its capture ran")
	}
	select {
	case w := <-posted:
		if w.Code != http.StatusOK {
			t.Fatalf("post status = %d: %s", w.Code, w.Body)
		}
		if f := decodeFlag(t, w.Body.Bytes()); f.ID != 1 || !f.Start.Pending {
			t.Errorf("post answered %+v, want flag 1 with its capture pending", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the post waited for the capture")
	}
	waitEntered(t, slow)

	// A list does not wait for the capture either.
	listed := make(chan *httptest.ResponseRecorder, 1)
	go func() { listed <- serveOn(s, http.MethodGet, "/api/flags", "", nil) }()
	select {
	case <-listed:
	case <-time.After(time.Second):
		t.Fatal("a list waited for the capture")
	}
	release()
}

func TestReadingAFlagWaitsForItsCapture(t *testing.T) {
	s, slow, release := newSlowFlagServer(t)
	posted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		posted <- serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"region":[0.1,0.25,0.5,0.5]}`, nil)
	}()
	waitEntered(t, slow)
	var postT int64
	select {
	case w := <-posted:
		postT = decodeFlag(t, w.Body.Bytes()).Start.T
	case <-time.After(3 * time.Second):
		t.Fatal("the post did not answer while its capture ran")
	}

	read := make(chan *httptest.ResponseRecorder, 1)
	shot := make(chan *httptest.ResponseRecorder, 1)
	go func() { read <- serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil) }()
	go func() { shot <- serveOn(s, http.MethodGet, "/api/flags/shot?id=1&which=start", "", nil) }()
	select {
	case w := <-read:
		t.Fatalf("the read answered %d before the capture ended: %s", w.Code, w.Body)
	case w := <-shot:
		t.Fatalf("the screenshot answered %d before the capture ended: %s", w.Code, w.Body)
	case <-time.After(200 * time.Millisecond):
	}
	release()

	select {
	case w := <-read:
		if w.Code != http.StatusOK {
			t.Fatalf("read status = %d: %s", w.Code, w.Body)
		}
		f := decodeFlag(t, w.Body.Bytes())
		if f.Start.Pending || len(f.Start.UI) != 1 || f.Start.Screenshot != "/api/flags/shot?id=1&which=start" {
			t.Errorf("start = %+v, want the tree and the screenshot", f.Start)
		}
		if f.Start.T != postT {
			t.Errorf("start.t = %d after the capture, want the post's %d", f.Start.T, postT)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the read did not answer once the capture ended")
	}
	select {
	case w := <-shot:
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("shot status = %d, type %q: %s", w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the screenshot did not answer once the capture ended")
	}
}

func TestAFlagReadSaysItsCaptureIsPendingAfterTheWait(t *testing.T) {
	old := flagReadWait
	flagReadWait = 100 * time.Millisecond
	t.Cleanup(func() { flagReadWait = old })
	s, slow, release := newSlowFlagServer(t)
	go serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
	waitEntered(t, slow)

	start := time.Now()
	w := serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("read status = %d: %s", w.Code, w.Body)
	}
	if f := decodeFlag(t, w.Body.Bytes()); !f.Start.Pending || f.Start.Screenshot != "" {
		t.Errorf("start = %+v, want pending", f.Start)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the read took %v, past its wait", d)
	}
	w = serveOn(s, http.MethodGet, "/api/flags/shot?id=1&which=start", "", nil)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "pending") {
		t.Errorf("shot = %d %s, want a 404 that says the capture is pending", w.Code, w.Body)
	}

	// A person's app reading the delivery does not wait at all.
	old2 := flagReadWait
	flagReadWait = 10 * time.Second
	defer func() { flagReadWait = old2 }()
	start = time.Now()
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", map[string]string{HeaderViewer: "7"})
	if d := time.Since(start); d > time.Second {
		t.Errorf("a viewer's read took %v, want no wait", d)
	}

	release()
	deadline := time.Now().Add(3 * time.Second)
	for {
		f := decodeFlag(t, serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil).Body.Bytes())
		if !f.Start.Pending && f.Start.Screenshot != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the capture never landed: %+v", f.Start)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAnInterruptEndWaitsForItsStartCapture(t *testing.T) {
	s, slow, release := newSlowFlagServer(t)
	w := make(chan *httptest.ResponseRecorder, 1)
	go func() { w <- serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil) }()
	waitEntered(t, slow)
	if p := <-w; p.Code != http.StatusOK {
		t.Fatalf("post status = %d: %s", p.Code, p.Body)
	}

	ended := make(chan *httptest.ResponseRecorder, 1)
	go func() { ended <- serveOn(s, http.MethodPost, "/api/flags/end?id=1", `{"note":"wrong screen"}`, nil) }()
	select {
	case e := <-ended:
		t.Fatalf("the end answered %d before the start capture ended: %s", e.Code, e.Body)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	select {
	case e := <-ended:
		if e.Code != http.StatusOK {
			t.Fatalf("end status = %d: %s", e.Code, e.Body)
		}
		f := decodeFlag(t, e.Body.Bytes())
		if f.Watching || f.Start.Pending || f.Start.Screenshot == "" || f.End == nil || f.End.Screenshot == "" {
			t.Errorf("ended = %+v, want both screens", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the end did not answer once the start capture ended")
	}
}
