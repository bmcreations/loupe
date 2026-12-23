package limrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// allowLoopbackStreams lets a test dial a local httptest server as if it were
// an instance's host, for the length of the test.
func allowLoopbackStreams(t *testing.T) {
	t.Helper()
	saved := streamOrigins
	streamOrigins = cloud.OriginPolicy{Suffixes: saved.Suffixes, AllowLoopback: true}
	t.Cleanup(func() { streamOrigins = saved })
}

// L2, L3: every catalog entry starts with exactly the flags the real
// `lim <platform> create` takes for it, and no positional. The fake create
// fails on purpose so the test needs no tunnel or stream.
func TestEveryCatalogEntryStartsWithTheRealCreateLine(t *testing.T) {
	models := staticCatalog().Models
	if len(models) != 44 {
		t.Fatalf("catalog has %d entries, want 44 (12 android + 32 ios)", len(models))
	}
	for _, m := range models {
		t.Run(m.ID, func(t *testing.T) {
			got := make(chan []string, 1)
			p := newLimProvider(t, Config{RunCLI: func(_ context.Context, _ []string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[1] == "create" {
					got <- slices.Clone(args)
					return nil, errors.New("stop here")
				}
				return nil, errors.New("unexpected cli")
			}})
			resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: m.Platform, DeviceID: m.ID})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			// Let the failed start finish writing its state before the
			// temp dir goes.
			defer waitFor(t, "start settled", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
			want := []string{m.Platform, "create", "--json", "--no-open", "--model", m.Model, "--os-version", m.OSVersion}
			if m.Platform == "android" {
				// The CLI would otherwise start its own background tunnel.
				want = []string{m.Platform, "create", "--json", "--no-open", "--no-connect", "--model", m.Model, "--os-version", m.OSVersion}
			}
			select {
			case a := <-got:
				if !slices.Equal(a, want) {
					t.Fatalf("create argv = %v, want %v", a, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("create never ran")
			}
		})
	}
}

func TestStartRejectsValuesOutsideTheCLIEnums(t *testing.T) {
	var created atomic.Int32
	p := newLimProvider(t, Config{RunCLI: func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "create" {
			created.Add(1)
		}
		return nil, errors.New("unexpected cli")
	}})
	for name, req := range map[string]cloud.StartRequest{
		"old android model name":   {Platform: "android", Model: "Pixel 8"},
		"android os not offered":   {Platform: "android", OSVersion: "13"},
		"android api not offered":  {Platform: "android", API: 33},
		"api and os disagree":      {Platform: "android", API: 35, OSVersion: "14"},
		"ios model from android":   {Platform: "ios", Model: "phone"},
		"android model from ios":   {Platform: "android", Model: "iphone"},
		"ios os not offered":       {Platform: "ios", OSVersion: "16"},
		"unknown catalog id":       {Platform: "ios", DeviceID: "ios-99-iphone"},
		"catalog id of other plat": {Platform: "ios", DeviceID: "android-15-phone"},
	} {
		if _, err := p.Start(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("%s: err = %v, want ErrBadRequest", name, err)
		}
	}
	if n := created.Load(); n != 0 {
		t.Fatalf("%d create(s) ran for a request the enums refuse", n)
	}
}

// L2: an API level is translated to --os-version; the CLI has no --api.
func TestAndroidAPILevelBecomesOSVersion(t *testing.T) {
	for api, osv := range map[int]string{34: "14", 35: "15", 36: "16", 37: "17"} {
		got := make(chan []string, 1)
		p := newLimProvider(t, Config{RunCLI: func(_ context.Context, _ []string, args ...string) ([]byte, error) {
			got <- slices.Clone(args)
			return nil, errors.New("stop here")
		}})
		resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android", API: api, Model: "tablet"})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"android", "create", "--json", "--no-open", "--no-connect", "--model", "tablet", "--os-version", osv}
		if a := <-got; !slices.Equal(a, want) {
			t.Fatalf("API %d: argv = %v, want %v", api, a, want)
		}
		waitFor(t, "start settled", func() bool { return sessionState(p, resp.Key) == cloud.StateFailed })
	}
}

// L10: create can return before the instance is ready; Start waits on
// `get` and uses the ready reply, and refuses one that is going away.
func TestStartWaitsForReadyAndRefusesADyingInstance(t *testing.T) {
	saved := readyPollInterval
	readyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { readyPollInterval = saved })

	run := func(t *testing.T, states ...string) (*Provider, *limCLI, *atomic.Int32) {
		t.Helper()
		var gets atomic.Int32
		cli := &limCLI{}
		p := newLimProvider(t, Config{
			StartTunnel: loopbackTunnel(nil),
			RunCLI: func(ctx context.Context, env []string, args ...string) ([]byte, error) {
				switch {
				case args[1] == "create":
					return []byte(`{"metadata":{"id":"and_w1"},"status":{"state":"creating"}}`), nil
				case args[1] == "get":
					if !slices.Equal(args, []string{"android", "get", "and_w1", "--json"}) {
						t.Errorf("get argv = %v", args)
					}
					i := int(gets.Add(1)) - 1
					if i >= len(states) {
						i = len(states) - 1
					}
					return []byte(states[i]), nil
				}
				return cli.run(ctx, env, args...)
			},
		})
		return p, cli, &gets
	}

	t.Run("creating then ready", func(t *testing.T) {
		p, _, gets := run(t,
			`{"metadata":{"id":"and_w1"},"status":{"state":"creating"}}`,
			`{"metadata":{"id":"and_w1"},"status":{"state":"assigned"}}`,
			`{"metadata":{"id":"and_w1"},"status":{"state":"ready"}}`)
		resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "phone", OSVersion: "15"})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "active", func() bool { return sessionState(p, resp.Key) == cloud.StateActive })
		if gets.Load() != 3 {
			t.Fatalf("get ran %d times, want 3", gets.Load())
		}
	})
	for name, body := range map[string]string{
		"terminated":  `{"metadata":{"id":"and_w1"},"status":{"state":"terminated"}}`,
		"terminating": `{"metadata":{"id":"and_w1"},"status":{"state":"terminating"}}`,
		"error":       `{"metadata":{"id":"and_w1"},"status":{"state":"creating","errorMessage":"no capacity"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p, cli, _ := run(t, body)
			resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "phone", OSVersion: "15"})
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, "released", func() bool { return len(cli.deletes()) == 1 })
			if got := cli.deletes(); !slices.Equal(got, []string{"android:and_w1"}) {
				t.Fatalf("deletes = %v", got)
			}
			if s := sessionState(p, resp.Key); s == cloud.StateActive {
				t.Fatalf("session is %s, want it not active", s)
			}
		})
	}
}

// L7: the dial goes to <apiUrl>/signaling?token=..., with the token in the
// query and no Authorization header.
func TestSignalingDialPutsTheTokenInTheQueryOnly(t *testing.T) {
	allowLoopbackStreams(t)
	type seen struct {
		path, token, auth, cookie string
	}
	got := make(chan seen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.URL.Path, r.URL.Query().Get("token"), r.Header.Get("Authorization"), r.Header.Get("Cookie")}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		<-r.Context().Done()
	}))
	defer srv.Close()

	endpoint := signalingURLFrom(srv.URL)
	if !strings.HasSuffix(endpoint, "/signaling") || !strings.HasPrefix(endpoint, "ws://") {
		t.Fatalf("signalingURLFrom(%q) = %q", srv.URL, endpoint)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := DialWSConn(ctx, endpoint, "tok/with+odd chars&x=1")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	s := <-got
	if s.path != "/signaling" || s.token != "tok/with+odd chars&x=1" || s.auth != "" || s.cookie != "" {
		t.Fatalf("server saw %+v, want path /signaling, the token in the query, no Authorization or Cookie", s)
	}
}

func TestSignalingURLFromApiURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://ios-1.limrun.app":            "wss://ios-1.limrun.app/signaling",
		"https://ios-1.limrun.app/":           "wss://ios-1.limrun.app/signaling",
		"https://x.example.com/v1?token=leak": "wss://x.example.com/v1/signaling",
		"http://127.0.0.1:8080":               "ws://127.0.0.1:8080/signaling",
		"ftp://x.example.com":                 "",
		"":                                    "",
		"not a url":                           "",
	} {
		if got := signalingURLFrom(in); got != want {
			t.Errorf("signalingURLFrom(%q) = %q, want %q", in, got, want)
		}
	}
}

// The control token is only dialed to one public DNS name over TLS: the
// instance's own host.
func TestSignalingDialHostRules(t *testing.T) {
	for _, bad := range []string{
		"wss://10.0.0.5/signaling",
		"wss://[::1]/signaling",
		"wss://169.254.169.254/signaling",
		"wss://localhost/signaling",
		"wss://intranet/signaling",
		"wss://printer.local/signaling",
		"wss://build.internal/signaling",
		"wss://u:p@ios-1.limrun.app/signaling",
		"ws://ios-1.limrun.app/signaling",
		"wss:///signaling",
		// A foreign public host is not a Limrun host just because the API said so.
		"wss://anything.example.com/signaling",
		"wss://limrun.app.evil.example/signaling",
		"wss://evillimrun.app/signaling",
		"wss://ios-1.limrun.app.evil.example/signaling",
	} {
		if _, err := instanceOrigin(bad); err == nil {
			t.Errorf("instanceOrigin(%q) accepted", bad)
		} else if !errors.Is(err, cloud.ErrBadRequest) {
			t.Errorf("instanceOrigin(%q) = %v, want ErrBadRequest", bad, err)
		}
		if _, err := DialWSConn(context.Background(), bad, "tok_secret_value"); err == nil {
			t.Errorf("DialWSConn(%q) did not refuse", bad)
		} else if strings.Contains(err.Error(), "tok_secret_value") {
			t.Errorf("DialWSConn(%q) error leaks the token: %v", bad, err)
		}
	}
	for _, good := range []string{
		"wss://ios-1.limrun.app/signaling",
		"wss://a.b.limrun.dev/signaling",
	} {
		pol, err := instanceOrigin(good)
		if err != nil {
			t.Errorf("instanceOrigin(%q): %v", good, err)
			continue
		}
		if pol.AllowLoopback {
			t.Errorf("%q: loopback allowed outside tests", good)
		}
		u, _ := url.Parse(good)
		if !slices.Equal(pol.Suffixes, []string{u.Hostname()}) {
			t.Errorf("%q: policy %v, want exactly the instance host", good, pol.Suffixes)
		}
		// A sibling is not the instance.
		if pol.Check("wss://other.example.net/signaling") == nil {
			t.Errorf("%q: policy admits another host", good)
		}
	}
	// Loopback only when the test switch is on.
	if _, err := instanceOrigin("ws://127.0.0.1:9/signaling"); err == nil {
		t.Error("loopback accepted without the test switch")
	}
	allowLoopbackStreams(t)
	if _, err := instanceOrigin("ws://127.0.0.1:9/signaling"); err != nil {
		t.Errorf("loopback refused with the test switch: %v", err)
	}
}

// A dial that fails must not put the token, raw or percent-encoded, in the
// error: the websocket library prints the URL.
func TestFailedDialDoesNotLeakTheToken(t *testing.T) {
	allowLoopbackStreams(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	endpoint := signalingURLFrom(srv.URL)
	srv.Close() // a refused connection also prints the URL
	notWS := httptest.NewServer(http.NotFoundHandler())
	defer notWS.Close()
	for _, ep := range []string{endpoint, signalingURLFrom(notWS.URL)} {
		const tok = "tok/s3cr3t+value&x"
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := DialWSConn(ctx, ep, tok)
		cancel()
		if err == nil {
			t.Fatal("dial succeeded")
		}
		for _, form := range []string{tok, url.QueryEscape(tok), url.PathEscape(tok), "s3cr3t"} {
			if strings.Contains(err.Error(), form) {
				t.Fatalf("error leaks %q: %v", form, err)
			}
		}
	}
}

// L8: keys.
func TestIOSKeyMapping(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(portraitInfo(393, 852))
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	send := func(kc int32, a target.KeyAction) error {
		return st.Key(target.Key{Action: a, Keycode: kc})
	}
	for _, c := range []struct {
		kc   int32
		down string // action type on key-down
		up   string // on key-up, "" for none
		arg  [2]string
	}{
		{target.KeycodeHome, "buttonDown", "buttonUp", [2]string{"button", "home"}},
		{target.KeycodePower, "buttonDown", "buttonUp", [2]string{"button", "lock"}},
		{keycodeEnter, "pressKey", "", [2]string{"key", "enter"}},
		{keycodeBackspace, "pressKey", "", [2]string{"key", "backspace"}},
		{keycodeTab, "pressKey", "", [2]string{"key", "tab"}},
		{keycodeEscape, "pressKey", "", [2]string{"key", "escape"}},
	} {
		before := len(conn.actionTypes(t))
		if err := send(c.kc, target.KeyDown); err != nil {
			t.Fatalf("keycode %d down: %v", c.kc, err)
		}
		if err := send(c.kc, target.KeyUp); err != nil {
			t.Fatalf("keycode %d up: %v", c.kc, err)
		}
		waitFor(t, "frames written", func() bool { return len(conn.actionTypes(t)) >= before+1 })
		acts := actionsOf(t, conn, c.down)
		if len(acts) == 0 || acts[len(acts)-1][c.arg[0]] != c.arg[1] {
			t.Fatalf("keycode %d: %s actions = %v, want %s=%s", c.kc, c.down, acts, c.arg[0], c.arg[1])
		}
		if c.up == "" && len(conn.actionTypes(t)) != before+1 {
			t.Fatalf("keycode %d: key-up wrote a frame; a key press is one action", c.kc)
		}
		if c.up != "" && len(conn.actionTypes(t)) != before+2 {
			t.Fatalf("keycode %d: want a release frame", c.kc)
		}
	}
	// No guessed button names: these are refused, and nothing is written.
	n := len(conn.writtenJSON(t))
	for _, kc := range []int32{target.KeycodeVolumeUp, target.KeycodeVolumeDown, target.KeycodeAppSwitch, target.KeycodeBack, 9999} {
		if err := send(kc, target.KeyDown); !errors.Is(err, target.ErrNoControl) {
			t.Errorf("keycode %d: err = %v, want ErrNoControl", kc, err)
		}
	}
	if len(conn.writtenJSON(t)) != n {
		t.Fatal("an unsupported key was written to the device")
	}
}

func TestIOSTouchMapping(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(nil)
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Viewer pointer ids are not 0-based (pane.js numbers them from 1), so the
	// stream follows whichever id goes down first.
	for _, tc := range []target.Touch{
		{Action: target.TouchDown, PointerID: 7, X: 5, Y: 6},
		{Action: target.TouchMove, PointerID: 7, X: 7, Y: 8},
		{Action: target.TouchCancel, PointerID: 7, X: 7, Y: 8},
		{Action: target.TouchDown, PointerID: 8, X: 50, Y: 60}, // a new finger after the lift
		{Action: target.TouchDown, PointerID: 9, X: 51, Y: 61}, // a second finger: ignored
		{Action: target.TouchMove, PointerID: 9, X: 52, Y: 62}, // not the tracked finger
		{Action: target.TouchUp, PointerID: 9, X: 52, Y: 62},   // lifting it changes nothing
		{Action: target.TouchUp, PointerID: 8, X: 9, Y: 10},
		{Action: target.TouchMove, PointerID: 8, X: 9, Y: 10}, // nothing is down
		{Action: target.TouchUp, PointerID: 8, X: 9, Y: 10},   // nothing is down
	} {
		if err := st.Touch(tc); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "five frames", func() bool { return len(conn.actionTypes(t)) == 5 })
	want := [][]string{{"touchDown"}, {"touchMove"}, {"touchUp"}, {"touchDown"}, {"touchUp"}}
	if got := conn.actionTypes(t); !equalBatches(got, want) {
		t.Fatalf("batches = %v, want %v", got, want)
	}
}

func equalBatches(a, b [][]string) bool {
	return slices.EqualFunc(a, b, func(x, y []string) bool { return slices.Equal(x, y) })
}

// A viewer's touch must not wait for the instance: with a server that never
// answers, thousands of moves return at once and the bookkeeping stays
// bounded.
func TestViewerTouchDoesNotBlockOnAMissingReply(t *testing.T) {
	conn := newMockIOSConn() // no replyFn: never answers
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			if err := st.Touch(target.Touch{Action: target.TouchMove, X: int32(i), Y: 1}); err != nil {
				t.Errorf("touch %d: %v", i, err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Touch blocked waiting for a reply")
	}
	s := st.(*iosStream)
	s.mu.Lock()
	pending := len(s.pending)
	s.mu.Unlock()
	if pending > maxPendingPosts {
		t.Fatalf("%d replies tracked, bound is %d", pending, maxPendingPosts)
	}
}

// L8: replies are matched by id; an error in either place reaches the caller.
func TestSDKRepliesAreMatchedByIDAndErrorsSurface(t *testing.T) {
	conn := newMockIOSConn()
	var mode atomic.Value
	mode.Store("ok")
	conn.replyFn = func(req map[string]any) map[string]any {
		switch mode.Load() {
		case "top":
			return map[string]any{"type": "error", "error": "instance is shutting down"}
		case "action":
			return map[string]any{"results": []any{map[string]any{"type": "typeText", "error": "no focused field", "code": "NO_FOCUS"}}}
		}
		return sdkReplier(nil)(req)
	}
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	typer := st.(target.TextTyper)

	if err := typer.Text("fine"); err != nil {
		t.Fatalf("ok: %v", err)
	}
	mode.Store("top")
	if err := typer.Text("secret-password-123"); err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("top-level error: %v", err)
	} else if strings.Contains(err.Error(), "secret-password-123") {
		t.Fatalf("error echoes the typed text: %v", err)
	}
	mode.Store("action")
	if err := typer.Text("x"); err == nil || !strings.Contains(err.Error(), "no focused field") {
		t.Fatalf("per-action error: %v", err)
	}

	// A reply for a different id is not this call's reply.
	conn.pushText(`{"id":"unrelated","results":[{"type":"typeText","error":"not mine"}]}`)
	mode.Store("ok")
	if err := typer.Text("still fine"); err != nil {
		t.Fatalf("a stray reply failed the next call: %v", err)
	}
}

// With no stream, an unreachable instance fails the call and the one-shot
// connection waits for the reply it asks for.
func TestOneShotWaitsForTheReplyAndSurfacesItsError(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = func(req map[string]any) map[string]any {
		return map[string]any{"results": []any{map[string]any{"type": "tap", "error": "outside the screen"}}}
	}
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	err := tgt.Tap(context.Background(), 10, 10)
	if err == nil || !strings.Contains(err.Error(), "outside the screen") {
		t.Fatalf("Tap err = %v, want the instance's error", err)
	}
	if got := conn.writtenJSON(t); len(got) != 1 || got[0]["type"] != "performActions" || got[0]["id"] == "" {
		t.Fatalf("frames = %v", got)
	}
	if err := tgt.Tap(context.Background(), 1, 1); err == nil {
		t.Fatal("second tap on a closed one-shot connection passed")
	}
}

// Without a stream but with the CLI, taps go out as `ios tap X Y` in points,
// and typed text goes through a file, never argv.
func TestCLIFallbackSpeaksPointsAndKeepsTextOutOfArgv(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	var perform []byte
	tgt := newTestIOSTarget(nil)
	tgt.width, tgt.height = 1179, 2556
	tgt.ptWidth, tgt.ptHeight = 393, 852
	tgt.runCLI = strictRun(t, func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(args))
		if len(args) > 2 && args[1] == "perform" {
			i := slices.Index(args, "--file")
			b, err := os.ReadFile(args[i+1])
			if err != nil {
				return nil, err
			}
			perform = b
			if st, err := os.Stat(args[i+1]); err == nil && st.Mode().Perm()&0o077 != 0 {
				t.Errorf("perform file mode %v, want owner-only", st.Mode().Perm())
			}
		}
		return []byte(`{}`), nil
	})
	if err := tgt.Tap(context.Background(), 300, 600); err != nil {
		t.Fatal(err)
	}
	if err := tgt.TypeText(context.Background(), "-hunter2 --id evil"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"ios", "tap", "100", "200", "--id", "ios_rt", "--no-create"}; !slices.Equal(calls[0], want) {
		t.Fatalf("tap argv = %v, want %v", calls[0], want)
	}
	for _, a := range calls[1] {
		if strings.Contains(a, "hunter2") {
			t.Fatalf("typed text in argv: %v", calls[1])
		}
	}
	var acts []map[string]any
	if err := json.Unmarshal(perform, &acts); err != nil || len(acts) != 1 || acts[0]["type"] != "typeText" || acts[0]["text"] != "-hunter2 --id evil" {
		t.Fatalf("perform file = %s (%v)", perform, err)
	}
	if _, err := os.Stat(calls[1][slices.Index(calls[1], "--file")+1]); err == nil {
		t.Fatal("perform file left behind")
	}
}
