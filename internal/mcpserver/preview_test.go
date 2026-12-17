package mcpserver

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// preview_start claims, then answers the ticket alone as its first text, so
// `loupe preview-start` prints nothing else on stdout.
func TestPreviewStartClaimsAndAnswersTheTicket(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/preview/start" {
			return false
		}
		io.WriteString(w, `{"ticket":"pv_abc","start":3,"prewarm":"booting"}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "preview_start", map[string]any{"target": "apksim:demo"})
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("result %s", text(res))
	}
	if got := res.Content[0].(*mcp.TextContent); got.Text != "pv_abc" || got.Meta[MetaNote] == true {
		t.Errorf("first item %+v, want the ticket alone", got)
	}
	if note := res.Content[1].(*mcp.TextContent); note.Meta[MetaNote] != true || !strings.Contains(note.Text, "start 3") {
		t.Errorf("note %+v", note)
	}
	got := fake.requests()
	if len(got) != 2 || !strings.HasPrefix(got[0], "POST /api/claims") || got[1] != "POST /api/preview/start?target=apksim%3Ademo" {
		t.Errorf("requests %v", got)
	}
}

func TestPreviewSendsTheTicketAndOptions(t *testing.T) {
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	if res := call(t, cs, "preview", map[string]any{"target": "apksim:demo", "paths": []string{apk}}); !res.IsError {
		t.Errorf("no ticket: %s", text(res))
	}
	res := call(t, cs, "preview", map[string]any{"target": "apksim:demo", "paths": []string{apk}, "ticket": "pv_1", "expect": "Hello", "readyMs": 4000})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	got := fake.requests()
	if len(got) != 2 || !strings.HasPrefix(got[0], "POST /api/claims") {
		t.Fatalf("requests %v", got)
	}
	for _, s := range []string{"POST /api/preview?", "ticket=pv_1", "expect=Hello", "readyMs=4000", "target=apksim%3Ademo"} {
		if !strings.Contains(got[1], s) {
			t.Errorf("%s lacks %s", got[1], s)
		}
	}
}

// An explicit empty expect reaches loupe, which refuses it, rather than
// turning into no check at all.
func TestPreviewSendsAnEmptyExpect(t *testing.T) {
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	call(t, cs, "preview", map[string]any{"target": "apksim:demo", "paths": []string{apk}, "ticket": "pv_1", "expect": ""})
	call(t, cs, "preview_status", map[string]any{"target": "apksim:demo", "expect": ""})
	call(t, cs, "preview_status", map[string]any{"target": "apksim:demo"})
	got := fake.requests()
	if len(got) != 4 || !strings.Contains(got[1], "expect=&") && !strings.HasSuffix(got[1], "expect=") ||
		!strings.Contains(got[2], "expect=") || strings.Contains(got[3], "expect") {
		t.Errorf("requests %v", got)
	}
}

// A failed preview reaches the agent whole: its stage, code and signals are
// how it tells a crash from a slow first frame.
func TestAFailedPreviewReturnsItsWholeBody(t *testing.T) {
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04x"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"state":"failed","stage":"ready","code":"crashed","error":"the app crashed","start":2,"latestStart":2,"signals":{"engine":true,"answers":true,"drawn":false,"tree":false,"fatal":true}}`
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/preview" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, body)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "preview", map[string]any{"target": "apksim:demo", "paths": []string{apk}, "ticket": "pv_1"})
	if !res.IsError || text(res) != body {
		t.Errorf("result error=%v %s, want the failure body", res.IsError, text(res))
	}
}

func TestPreviewStatusDoesNotClaim(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "preview_status", map[string]any{"target": "apksim:demo", "seq": 4, "wait": "25s"})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	got := fake.requests()
	if len(got) != 1 || got[0] != "GET /api/preview?seq=4&target=apksim%3Ademo&wait=25s" {
		t.Errorf("requests %v", got)
	}
}
