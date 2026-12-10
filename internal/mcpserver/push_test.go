package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The push tool claims the target, then posts the payload to /api/push with
// the bundle in the query. &, < and > stay one byte each.
func TestPushToolPostsThePayload(t *testing.T) {
	var gotQuery, gotType, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/push" {
			w.Write([]byte(`{}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotQuery, gotType, gotBody = r.URL.RawQuery, r.Header.Get("Content-Type"), string(b)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()
	c, err := NewClient(ts.URL, "tok", "test")
	if err != nil {
		t.Fatal(err)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	addTools(s, c)
	ct, st := mcp.NewInMemoryTransports()
	if _, err := s.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "push", Arguments: map[string]any{
		"target":  "sim:ABC",
		"package": "com.example.app",
		"payload": map[string]any{"aps": map[string]any{"alert": "a&b <c>"}},
	}})
	if err != nil || res.IsError {
		t.Fatalf("push = %+v, %v; want ok", res, err)
	}
	if !strings.Contains(gotQuery, "target=sim%3AABC") || !strings.Contains(gotQuery, "package=com.example.app") {
		t.Errorf("query %q; want target and package", gotQuery)
	}
	if gotType != "application/json" {
		t.Errorf("content type %q; want application/json", gotType)
	}
	if want := `{"aps":{"alert":"a&b <c>"}}`; gotBody != want {
		t.Errorf("body %q; want %q, & < > unescaped and no trailing newline", gotBody, want)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(gotBody), &v); err != nil {
		t.Errorf("body is not JSON: %v", err)
	}

	for name, args := range map[string]map[string]any{
		"no package": {"target": "sim:ABC", "payload": map[string]any{"aps": map[string]any{}}},
		"no payload": {"target": "sim:ABC", "package": "com.example.app"},
	} {
		gotBody = ""
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "push", Arguments: args})
		if err != nil || !res.IsError || gotBody != "" {
			t.Errorf("%s: %+v, %v, body %q; want an error result and no request", name, res, err, gotBody)
		}
	}
}
