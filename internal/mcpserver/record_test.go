package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A recording is a read on the server, so starting and stopping one claims
// nothing, and stop with path saves the MP4 after the stop answers.
func TestRecordStartAndStopClaimNothingAndSave(t *testing.T) {
	mp4 := bytes.Repeat([]byte("ftyp"), 4096)
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/record":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"r1"}`)
		case "/api/record/r1/stop":
			io.WriteString(w, `{"id":"r1","reason":"stopped","frames":12}`)
		case "/api/record/r1.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(mp4)
		default:
			return false
		}
		return true
	}}
	dir := t.TempDir()
	cs, stop := connect(t, fake)
	start := call(t, cs, "record_start", map[string]any{"target": "avd:P"})
	res := call(t, cs, "record_stop", map[string]any{"id": "r1", "path": dir})
	stop()
	if start.IsError || !strings.Contains(text(start), `"id":"r1"`) {
		t.Fatalf("start %+v", start)
	}
	if res.IsError {
		t.Fatalf("stop %s", text(res))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text(res)), &got); err != nil {
		t.Fatalf("stop answer %q: %v", text(res), err)
	}
	want := filepath.Join(dir, "r1.mp4")
	if got["reason"] != "stopped" || got["savedTo"] != want || got["savedBytes"] != float64(len(mp4)) {
		t.Errorf("stop answer %v", got)
	}
	if b, err := os.ReadFile(want); err != nil || !bytes.Equal(b, mp4) {
		t.Errorf("saved file: %d bytes, %v", len(b), err)
	}
	if _, err := os.Stat(want + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part left behind: %v", err)
	}
	reqs := []string{"POST /api/record?target=avd%3AP", "POST /api/record/r1/stop", "GET /api/record/r1.mp4"}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(reqs, "\n") {
		t.Errorf("requests %v, want %v", g, reqs)
	}
}

// A refused download is a tool error with the server's answer, and leaves
// no file behind.
func TestRecordSaveRefusedLeavesNoFile(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":"recording in progress","code":"recording"}`)
		return true
	}}
	dst := filepath.Join(t.TempDir(), "out.mp4")
	cs, stop := connect(t, fake)
	res := call(t, cs, "record_save", map[string]any{"id": "r1", "path": dst})
	stop()
	if !res.IsError || !strings.Contains(text(res), "recording") {
		t.Fatalf("result %s", text(res))
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("file written: %v", err)
	}
	if _, err := os.Stat(dst + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part written: %v", err)
	}
}

// The contact sheet comes back as an image, with the tiles' PTS beside it.
func TestRecordFramesIsAnImageWithItsTimes(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Loupe-Frames", "0,33,66")
		w.Write([]byte("\xff\xd8jpeg"))
		return true
	}}
	cs, stop := connect(t, fake)
	res := call(t, cs, "record_frames", map[string]any{"id": "r1", "from": "1s", "to": "3s", "fps": 2})
	stop()
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("result %+v", res)
	}
	img, ok := res.Content[0].(*mcp.ImageContent)
	if !ok || img.MIMEType != "image/jpeg" || string(img.Data) != "\xff\xd8jpeg" {
		t.Errorf("image %+v", res.Content[0])
	}
	if !strings.Contains(text(res), "0,33,66") {
		t.Errorf("text %q", text(res))
	}
	want := "GET /api/record/r1/frames?fps=2&from=1s&to=3s"
	if g := fake.requests(); len(g) != 1 || g[0] != want {
		t.Errorf("requests %v, want %s", g, want)
	}
}

func TestRecordingsListsOrReadsOne(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	call(t, cs, "recordings", nil)
	call(t, cs, "recordings", map[string]any{"id": "r1"})
	call(t, cs, "record_delete", map[string]any{"id": "r1"})
	stop()
	want := []string{"GET /api/record", "GET /api/record/r1", "DELETE /api/record/r1"}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests %v, want %v", g, want)
	}
}

// The default-target middleware writes a target into the call's arguments,
// which a tool whose schema has no target field would refuse. Every such
// tool has to be left alone.
func TestEveryToolWithoutATargetGetsNoDefault(t *testing.T) {
	cs, stop := connect(t, &fakeLoupe{})
	defer stop()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		b, _ := json.Marshal(tl.InputSchema)
		var s struct {
			Properties map[string]any `json:"properties"`
		}
		_ = json.Unmarshal(b, &s)
		if _, has := s.Properties["target"]; !has && !noDefaultTarget[tl.Name] {
			t.Errorf("tool %s takes no target but is not in noDefaultTarget", tl.Name)
		}
	}
}

// A call that names no target still works for an id-only tool when a
// default is set.
func TestRecordStopIgnoresTheDefaultTarget(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "record_stop", map[string]any{"id": "r1"})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	if g := fake.requests(); len(g) != 1 || g[0] != "POST /api/record/r1/stop" {
		t.Errorf("requests %v", g)
	}
}

func TestSettingsReadsFreeAndWritesUnderAClaim(t *testing.T) {
	var body string
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		return false
	}}
	cs, stop := connect(t, fake)
	call(t, cs, "settings", map[string]any{"target": "avd:P"})
	call(t, cs, "settings", map[string]any{"target": "avd:P", "changes": map[string]any{"darkMode": true}})
	stop()
	want := []string{
		"GET /api/settings?target=avd%3AP",
		"POST /api/claims?target=avd%3AP",
		"PUT /api/settings?target=avd%3AP",
		"DELETE /api/claims?target=avd%3AP",
	}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	if body != `{"changes":{"darkMode":true}}` {
		t.Errorf("body %s", body)
	}
}

// Without a target the policy is the one for all devices, so neither the
// -target default nor a lone running device may fill it in.
func TestPromptPolicyReadsAndMakesOneChange(t *testing.T) {
	var bodies []string
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if strings.Contains(string(b), "full") {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":"to loosen the policy, edit /x/prompt-policy.json","code":"promptPolicyLoosening"}`)
			return true
		}
		return false
	}}
	_, cs, stop := connectWith(t, fake, "tok", "avd:Default", nil)
	defer stop()
	before := len(fake.requests())
	call(t, cs, "prompt_policy", nil)
	call(t, cs, "prompt_policy", map[string]any{"target": "avd:P"})
	call(t, cs, "prompt_policy", map[string]any{"mode": "ask"})
	call(t, cs, "prompt_policy", map[string]any{"target": "avd:P", "permission": "contacts", "rule": "deny"})
	call(t, cs, "prompt_policy", map[string]any{"clear": "contacts"})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "prompt_policy", Arguments: map[string]any{"mode": "full"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := text(res); !res.IsError || !strings.Contains(got, "promptPolicyLoosening") || !strings.Contains(got, "/x/prompt-policy.json") {
		t.Errorf("loosening: isError %v, %q", res.IsError, got)
	}
	// An unset shell variable must not turn one device's change into every
	// device's, or a change into a read.
	for _, args := range []map[string]any{
		{"target": "", "mode": "ask"},
		{"target": ""},
		{"target": "avd:P", "mode": ""},
		{"target": "avd:P", "permission": "contacts", "rule": ""},
		{"clear": ""},
		{"target": "avd:P", "mode": "auto", "reason": ""},
	} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "prompt_policy", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(text(res), "is empty") {
			t.Errorf("%v: isError %v, %q", args, res.IsError, text(res))
		}
	}
	want := []string{
		"GET /api/prompts/policy",
		"GET /api/prompts/policy?target=avd%3AP",
		"PUT /api/prompts/policy",
		"PUT /api/prompts/policy?target=avd%3AP",
		"PUT /api/prompts/policy",
		"PUT /api/prompts/policy",
	}
	if g := fake.requests()[before:]; strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	wantBodies := `{"mode":"ask"} {"permission":"contacts","rule":"deny"} {"clear":"contacts"} {"mode":"full"}`
	if got := strings.Join(bodies, " "); got != wantBodies {
		t.Errorf("bodies %s, want %s", got, wantBodies)
	}
}

// A request is worth nothing without the claim it belongs to.
func TestPromptPolicyClaimsBeforeAskingAPerson(t *testing.T) {
	var body string
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"mode":"ask","rules":{},"request":{"id":"r_1","state":"waiting"}}`)
		return true
	}}
	cs, stop := connect(t, fake)
	if got := text(call(t, cs, "prompt_policy", map[string]any{"target": "avd:P", "mode": "auto", "reason": "40 prompts to clear"})); !strings.Contains(got, `"waiting"`) {
		t.Errorf("answer %q does not say the request is waiting", got)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "prompt_policy", Arguments: map[string]any{"target": "avd:P", "reason": "why not"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(text(res), "reason needs a change") {
		t.Errorf("reason alone: isError %v, %q", res.IsError, text(res))
	}
	stop()
	want := []string{
		"POST /api/claims?target=avd%3AP",
		"PUT /api/prompts/policy?target=avd%3AP",
		"DELETE /api/claims?target=avd%3AP",
	}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests %v, want %v", g, want)
	}
	if want := `{"mode":"auto","reason":"40 prompts to clear"}`; body != want {
		t.Errorf("body %s, want %s", body, want)
	}
}

func TestShutdownClaimsAndSendsSave(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	call(t, cs, "shutdown", map[string]any{"target": "avd:P", "save": true})
	stop()
	want := []string{
		"POST /api/claims?target=avd%3AP",
		"POST /api/devices/shutdown?save=1&target=avd%3AP",
		"DELETE /api/claims?target=avd%3AP",
	}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests %v, want %v", g, want)
	}
}

// clipboard reads without text, sets with it (an empty string included),
// and claims nothing either way.
func TestClipboardReadsAndSets(t *testing.T) {
	var bodies []string
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
		}
		return false
	}}
	cs, stop := connect(t, fake)
	call(t, cs, "clipboard", map[string]any{"target": "avd:P"})
	call(t, cs, "clipboard", map[string]any{"target": "avd:P", "text": "hi", "paste": true})
	call(t, cs, "clipboard", map[string]any{"target": "avd:P", "text": ""})
	stop()
	want := []string{
		"GET /api/clipboard?target=avd%3AP",
		"POST /api/clipboard?target=avd%3AP",
		"POST /api/clipboard?target=avd%3AP",
	}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests %v", g)
	}
	if len(bodies) != 2 || bodies[0] != `{"text":"hi","paste":true}` || bodies[1] != `{"text":""}` {
		t.Errorf("bodies %q", bodies)
	}
}

func TestAddMediaSendsTheFileBytes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(p, []byte("\x89PNGdata"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []byte
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		got, _ = io.ReadAll(r.Body)
		return false
	}}
	cs, stop := connect(t, fake)
	res := call(t, cs, "add_media", map[string]any{"target": "avd:P", "path": p})
	stop()
	if res.IsError || string(got) != "\x89PNGdata" {
		t.Errorf("result %s, body %q", text(res), got)
	}
	if g := fake.requests(); len(g) != 1 || g[0] != "POST /api/media?target=avd%3AP" {
		t.Errorf("requests %v", g)
	}
}

// add_media sends the file with its length, and sends it again when a
// loopback server without TLS answers the https request: Do closes a body
// that is a Closer, so an *os.File could not be sent twice.
func TestAddMediaFollowsPlainHTTPWithTheWholeFile(t *testing.T) {
	data := bytes.Repeat([]byte("\x89PNG"), 1000)
	p := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	var got []byte
	var length int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		length = r.ContentLength
		got, _ = io.ReadAll(r.Body)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer ts.Close()
	c, err := NewClient(strings.Replace(ts.URL, "http://", "https://", 1), "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.noPush = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	go Run(ctx, c, st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res := call(t, cs, "add_media", map[string]any{"target": "avd:P", "path": p})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	if !bytes.Equal(got, data) || length != int64(len(data)) {
		t.Errorf("server got %d bytes with Content-Length %d, want %d", len(got), length, len(data))
	}
}

// record_start with duration records for that long, then stops and saves in
// the same call, as record_stop with path does.
func TestRecordStartWithDurationStopsAndSaves(t *testing.T) {
	mp4 := []byte("ftypisom")
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/record":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"r1"}`)
		case "/api/record/r1/stop":
			io.WriteString(w, `{"id":"r1","reason":"stopped","frames":3}`)
		case "/api/record/r1.mp4":
			w.Write(mp4)
		default:
			return false
		}
		return true
	}}
	dir := t.TempDir()
	cs, stop := connect(t, fake)
	res := call(t, cs, "record_start", map[string]any{"target": "avd:P", "duration": "0.05", "path": dir})
	stop()
	if res.IsError {
		t.Fatalf("start %s", text(res))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(text(res)), &got); err != nil {
		t.Fatalf("answer %q: %v", text(res), err)
	}
	want := filepath.Join(dir, "r1.mp4")
	if got["reason"] != "stopped" || got["savedTo"] != want {
		t.Errorf("answer %v", got)
	}
	reqs := []string{"POST /api/record?target=avd%3AP", "POST /api/record/r1/stop", "GET /api/record/r1.mp4"}
	if g := fake.requests(); strings.Join(g, "\n") != strings.Join(reqs, "\n") {
		t.Errorf("requests %v, want %v", g, reqs)
	}
}

// A duration loupe cannot use, or a path with nothing to stop, fails before
// a recording starts.
func TestRecordStartRefusesBadDurationBeforeStarting(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	for _, args := range []map[string]any{
		{"target": "avd:P", "duration": "soon"},
		{"target": "avd:P", "duration": "0"},
		{"target": "avd:P", "duration": "-3s"},
		{"target": "avd:P", "duration": "11m"},
		{"target": "avd:P", "path": t.TempDir()},
	} {
		if res := call(t, cs, "record_start", args); !res.IsError {
			t.Errorf("%v: answered %s", args, text(res))
		}
	}
	if g := fake.requests(); len(g) != 0 {
		t.Errorf("requests %v, want none", g)
	}
}

// A call cancelled while its start is being answered, during the wait after
// it, or while it is stopping still stops the recording, so Ctrl-C on
// `loupe record start` leaves nothing running that nobody holds the id of.
// It calls recordStart rather than the tool, so that cancel has reached the
// call by the time it returns.
func TestRecordStartCancelledStops(t *testing.T) {
	// dropped reports whether the client abandoned r on being cancelled.
	dropped := func(r *http.Request) bool {
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}
	for _, tc := range []struct{ name, duration, cancelIn string }{
		{"starting", "", "start"},
		{"starting with a duration", "5m", "start"},
		{"waiting", "5m", "wait"},
		{"stopping", "10ms", "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stopped atomic.Bool
			fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/record":
					if tc.cancelIn == "start" {
						cancel()
						if dropped(r) {
							return true
						}
					}
					w.WriteHeader(http.StatusCreated)
					io.WriteString(w, `{"id":"r1"}`)
					if tc.cancelIn == "wait" {
						time.AfterFunc(100*time.Millisecond, cancel)
					}
				case "/api/record/r1/stop":
					if tc.cancelIn == "stop" {
						cancel()
						if dropped(r) {
							return true
						}
					}
					stopped.Store(true)
					io.WriteString(w, `{"id":"r1","reason":"stopped"}`)
				default:
					return false
				}
				return true
			}}
			ts := httptest.NewServer(fake)
			defer ts.Close()
			c, err := NewClient(ts.URL, "tok", "claude")
			if err != nil {
				t.Fatal(err)
			}
			in := recordStartIn{Duration: tc.duration}
			in.Target = "avd:P"
			res := c.recordStart(ctx, in)
			if !stopped.Load() {
				t.Fatalf("not stopped; requests %v", fake.requests())
			}
			if !res.IsError {
				t.Error("a cancelled call answered as if it finished")
			}
		})
	}
}

// A start the server is slow to answer, as one booting an emulator is, is
// given up on after recordStartGrace rather than holding a cancelled call.
func TestRecordStartCancelledGivesUpOnASlowStart(t *testing.T) {
	defer func(d time.Duration) { recordStartGrace = d }(recordStartGrace)
	recordStartGrace = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone := make(chan struct{})
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/record" {
			return false
		}
		cancel()
		select {
		case <-r.Context().Done():
			close(gone)
		case <-time.After(5 * time.Second):
		}
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	cs.CallTool(ctx, &mcp.CallToolParams{Name: "record_start", Arguments: map[string]any{"target": "avd:P"}})
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the start request outlived its cancelled call")
	}
}
