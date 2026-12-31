package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The install result keeps the server's answer and adds what this process
// spent: zipping, claiming and sending.
func TestInstallResultCarriesClientSpans(t *testing.T) {
	const answer = `{"ok":true,"output":"<done>","spans":{"stage":7,"install":9}}`
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		io.Copy(io.Discard, r.Body)
		switch {
		case r.URL.Path == "/api/claims":
			time.Sleep(30 * time.Millisecond)
			return false
		case r.URL.Path == "/api/install":
			if r.URL.Query().Get("timings") != "1" {
				io.WriteString(w, `{"ok":true}`)
				return true
			}
			time.Sleep(50 * time.Millisecond)
			io.WriteString(w, answer+"\n")
			return true
		}
		return false
	}}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	c, err := NewClient(ts.URL, "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.noPush = true
	var logged bytes.Buffer
	c.Log = log.New(&logged, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain := call(t, cs, "install", map[string]any{"target": "sim:ABC", "paths": []string{demoApp(t)}})
	if plain.IsError || strings.TrimSpace(text(plain)) != `{"ok":true}` {
		t.Errorf("unexpected default response %s", text(plain))
	}
	res := call(t, cs, "install", map[string]any{"target": "sim:ABC", "paths": []string{demoApp(t)}, "launch": true, "timings": true})
	cs.Close()
	cancel()
	<-done
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	if !strings.HasPrefix(text(res), strings.TrimSuffix(answer, "}")) {
		t.Errorf("result %s does not keep the server's answer", text(res))
	}
	var got struct {
		ClientMs installClientMs `json:"clientMs"`
	}
	if err := json.Unmarshal([]byte(text(res)), &got); err != nil {
		t.Fatalf("result %s: %v", text(res), err)
	}
	ms := got.ClientMs
	if ms.Claim < 30 || ms.Request < 50 || ms.Total < ms.Zip+ms.Claim+ms.Request {
		t.Errorf("clientMs = %+v", ms)
	}
	for _, want := range []string{`install sim:ABC: {"clientMs":{"zip":`, `"spans":{"stage":7,"unpack":0,"install":9,`} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log %q lacks %q", logged.String(), want)
		}
	}
}

func TestLogInstallNamesSlowSpans(t *testing.T) {
	var logged bytes.Buffer
	c := &Client{Log: log.New(&logged, "", 0)}
	c.logInstall("sim:x", installClientMs{Zip: 2001, Claim: 2000, Request: 12, Total: 4013}, nil, nil)
	if s := logged.String(); !strings.Contains(s, "install sim:x: zip took 2001 ms") || strings.Contains(s, "claim took") || strings.Contains(s, "request took") {
		t.Errorf("log %q", s)
	}
}

func TestWithClientMsLeavesAnAnswerThatIsNotAnObject(t *testing.T) {
	ms := installClientMs{Total: 1}
	for in, want := range map[string]string{
		"not json": "not json",
		`["a"]`:    `["a"]`,
		"{}":       `{"clientMs":{"zip":0,"claim":0,"request":0,"total":1}}`,
	} {
		if got := string(withClientMs(json.RawMessage(in), ms)); got != want {
			t.Errorf("withClientMs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefusedInstallLogsOnlyTimingFields(t *testing.T) {
	var logged bytes.Buffer
	c := &Client{Log: log.New(&logged, "", 0)}
	c.logInstall("sim:x", installClientMs{}, nil, &APIError{Status: 422, Raw: `{"error":"sensitive","spans":{"install":3050}}`})
	if s := logged.String(); !strings.Contains(s, `"install":3050`) || strings.Contains(s, "sensitive") {
		t.Fatalf("log %q", s)
	}
}
