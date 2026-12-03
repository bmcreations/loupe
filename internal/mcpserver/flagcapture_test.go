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
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// capturePush starts pushFlags against a server whose device captures only
// when release closes, and returns a post func for raised flags.
func capturePush(t *testing.T, release chan struct{}, once *sync.Once) (context.Context, *Client, mcp.Connection, func(string)) {
	t.Helper()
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
		body := fmt.Sprintf(`{"note":%q,"region":[0,0,1,0.5],"to":{"agent":"claude","session":%q}}`, note, c.session)
		go c.do(ctx, http.MethodPost, "/api/flags", url.Values{"target": {"dev1"}}, "application/json", strings.NewReader(body))
	}
	return ctx, c, conn, post
}

func TestPushFlagsWaitsForTheCaptureToNameTheBoxedNodes(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	ctx, _, conn, post := capturePush(t, release, &once)

	post("clipped")
	rctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, err := conn.Read(rctx)
	cancel()
	if err == nil {
		t.Fatal("flag 1 was pushed before its capture landed")
	}

	once.Do(func() { close(release) })
	rctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	got := readPushes(t, rctx, conn, 1)
	cancel()
	if got[0].Meta["flag_id"] != "1" || !strings.Contains(got[0].Content, `"clipped"`) || !strings.Contains(got[0].Content, `"Send"`) {
		t.Fatalf("first push = %+v, want flag 1 naming Send", got[0])
	}

	// Had flag 1 been pushed twice, that would come before flag 2.
	post("second")
	got = readPushes(t, ctx, conn, 1)
	if got[0].Meta["flag_id"] != "2" {
		t.Fatalf("next push = %+v, want flag 2: flag 1 was pushed again", got[0])
	}
}

func TestPushFlagsSendsAFlagWhoseCaptureNeverLands(t *testing.T) {
	old := flagHold
	flagHold = 300 * time.Millisecond
	t.Cleanup(func() { flagHold = old })
	release := make(chan struct{})
	var once sync.Once
	ctx, _, conn, post := capturePush(t, release, &once)

	post("stuck")
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	got := readPushes(t, rctx, conn, 1)
	cancel()
	if got[0].Meta["flag_id"] != "1" || !strings.Contains(got[0].Content, `"stuck"`) {
		t.Fatalf("push = %+v, want flag 1 after the hold", got[0])
	}
}
