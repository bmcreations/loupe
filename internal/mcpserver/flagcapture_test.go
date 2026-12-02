package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// captureTarget is a device whose screenshot and tree wait for release, as a
// slow device's do.
type captureTarget struct{ release chan struct{} }

func (captureTarget) ID() string        { return "dev1" }
func (captureTarget) Kind() target.Kind { return target.KindDevice }
func (captureTarget) Label() string     { return "dev1" }
func (captureTarget) Open(context.Context, target.Options) (target.Stream, error) {
	return nil, errors.New("no stream in this test")
}
func (captureTarget) ScreenSize(context.Context) (int, int, error) { return 100, 200, nil }

func (c captureTarget) Screenshot(ctx context.Context) ([]byte, error) {
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 100, 200))); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (c captureTarget) Inspect(ctx context.Context) (*target.UI, error) {
	select {
	case <-c.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &target.UI{Width: 100, Height: 200, Root: &target.Node{Text: "Send", Clickable: true, Bounds: [4]int{10, 20, 90, 60}}}, nil
}

func TestPushFlagsSendsAFlagOnceThoughItsCaptureLandsLater(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	mgr := httpapi.NewManager(target.Options{})
	mgr.Register(captureTarget{release: release})
	srv := httpapi.NewServer(mgr, fstest.MapFS{}, nil)
	srv.SetToken("tok")
	ts := httptest.NewServer(srv.Handler())
	// Cleanups run last first: release the capture, then close the server,
	// which waits for its handlers.
	t.Cleanup(ts.Close)
	t.Cleanup(func() { once.Do(func() { close(release) }) })

	c, err := NewClient(ts.URL, "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	ctx, conn := startPush(t, c)
	// A flag raised before pushFlags first lists is not new to it, so wait
	// until it long-polls.
	for deadline := time.Now().Add(5 * time.Second); ; {
		b, err := c.getJSON(ctx, "/api/flags/listeners", nil)
		var lr httpapi.FlagListenersResponse
		if err == nil && json.Unmarshal(b, &lr) == nil &&
			slices.ContainsFunc(lr.Listeners, func(l httpapi.FlagListener) bool { return l.Session == c.session }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pushFlags never long-polled")
		}
		time.Sleep(20 * time.Millisecond)
	}
	post := func(note string) {
		body := fmt.Sprintf(`{"note":%q,"to":{"agent":"claude","session":%q}}`, note, c.session)
		go c.do(ctx, http.MethodPost, "/api/flags", url.Values{"target": {"dev1"}}, "application/json", strings.NewReader(body))
	}

	post("clipped")
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	got := readPushes(t, rctx, conn, 1)
	cancel()
	if got[0].Meta["flag_id"] != "1" || !strings.Contains(got[0].Content, `"clipped"`) {
		t.Fatalf("first push = %+v, want flag 1 while its capture runs", got[0])
	}

	once.Do(func() { close(release) })
	for deadline := time.Now().Add(5 * time.Second); ; {
		b, err := c.getJSON(ctx, "/api/flags", url.Values{"id": {"1"}})
		var f httpapi.Flag
		if err == nil && json.Unmarshal(b, &f) == nil && f.Start.Screenshot != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flag 1's capture never landed: %s %v", b, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The capture landing revised flag 1. Had that been pushed, it would come
	// before flag 2.
	post("second")
	got = readPushes(t, ctx, conn, 1)
	if got[0].Meta["flag_id"] != "2" {
		t.Fatalf("next push = %+v, want flag 2: flag 1 was pushed again when its capture landed", got[0])
	}
}
