package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/pairing"
)

// authFake answers /api/auth with resp (or status when it is not 200) and
// every other route as fakeLoupe does.
func authFake(status int, resp *httpapi.AuthResponse) *fakeLoupe {
	return &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/auth" {
			return false
		}
		if status != http.StatusOK {
			http.Error(w, "nope", status)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return true
	}}
}

func shareAuth(perm string) *httpapi.AuthResponse {
	return &httpapi.AuthResponse{Method: "session", Pairing: true, Scope: &httpapi.ScopeInfo{
		Target: "emulator-5554", Perm: perm, NotAfter: time.Now().Add(time.Hour), Share: "shr_test",
	}}
}

// connectWith is connect with the token, -target and push left as `loupe
// mcp` sets them, and the scope loaded first as runMCP does.
func connectWith(t *testing.T, fake *fakeLoupe, token, target string, setup func(*Client)) (*Client, *mcp.ClientSession, func()) {
	t.Helper()
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	c, err := NewClient(ts.URL, token, "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.SetDefaultTarget(target)
	if err := c.LoadScope(context.Background()); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	st, ct := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, cs, func() {
		cs.Close()
		cancel()
		<-done
	}
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func TestScopedToolListsAreExact(t *testing.T) {
	view := []string{"screenshot", "targets", "ui"}
	control := []string{"button", "claim", "key", "long_press", "point", "release", "screenshot", "scroll", "sequence", "swipe", "tap", "targets", "type_text", "ui"}
	for _, tc := range []struct {
		perm string
		want []string
	}{{pairing.PermView, view}, {pairing.PermControl, control}} {
		t.Run(tc.perm, func(t *testing.T) {
			if got := ScopedToolNames(tc.perm); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ScopedToolNames(%s) = %v, want %v", tc.perm, got, tc.want)
			}
			// With -edit, so edit_source is registered and must go too.
			_, cs, stop := connectWith(t, authFake(200, shareAuth(tc.perm)), pairing.SessionPrefix+"x", "", func(c *Client) { c.SetEditRoot(t.TempDir()) })
			defer stop()
			if got := toolNames(t, cs); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("tools/list = %v, want %v", got, tc.want)
			}
			// A removed tool is unknown, not merely hidden.
			if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "launch", Arguments: map[string]any{"pkg": "x"}}); err == nil {
				t.Error("launch answered on a scoped server")
			}
		})
	}
}

// Every scoped tool is in the route table, so the list cannot name a tool
// that has since been renamed.
func TestScopedToolsAreRegisteredTools(t *testing.T) {
	known := map[string]bool{}
	for _, tr := range toolRoutes {
		known[tr.Tool] = true
	}
	for name := range scopedTools {
		if !known[name] {
			t.Errorf("scopedTools names %s, which no tool route has", name)
		}
	}
}

func TestScopedClientPinsTargetAndSession(t *testing.T) {
	fake := authFake(200, shareAuth(pairing.PermControl))
	// -target names another device: the scope wins.
	c, cs, stop := connectWith(t, fake, pairing.SessionPrefix+"x", "other-device", nil)
	defer stop()
	if c.Scope() == nil || c.Scope().Target != "emulator-5554" {
		t.Fatalf("scope = %+v", c.Scope())
	}
	call(t, cs, "ui", map[string]any{})
	call(t, cs, "tap", map[string]any{"x": 1, "y": 2})
	var hits int
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for i, req := range fake.seen {
		if strings.Contains(req, "/api/auth") {
			continue
		}
		hits++
		if !strings.Contains(req, "target=emulator-5554") {
			t.Errorf("%s: want the scoped target", req)
		}
		if got := fake.heads[i].Get("X-Loupe-Session"); got != "shr_test" {
			t.Errorf("%s: X-Loupe-Session %q, want the share's", req, got)
		}
	}
	// ui, the auto-claim, and tap's input posts.
	if hits < 3 {
		t.Errorf("saw %d device requests, want ui, a claim and input: %v", hits, fake.seen)
	}
}

// A share cannot read /api/flags (the share listener answers 404), so a
// scoped client must not poll it: pushFlags retries forever on any error.
func TestScopedClientNeverPollsFlags(t *testing.T) {
	old := flagRetry
	flagRetry = 10 * time.Millisecond
	t.Cleanup(func() { flagRetry = old })
	fake := authFake(200, shareAuth(pairing.PermView))
	inner := fake.handle
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/api/flags") {
			http.NotFound(w, r)
			return true
		}
		return inner(w, r)
	}
	_, cs, stop := connectWith(t, fake, pairing.SessionPrefix+"x", "", nil)
	call(t, cs, "targets", map[string]any{})
	time.Sleep(200 * time.Millisecond)
	stop()
	for _, req := range fake.requests() {
		if strings.Contains(req, "/api/flags") {
			t.Fatalf("scoped client polled flags: %v", fake.requests())
		}
	}
}

// The owner's master token sees no scope: every tool, -target kept, flags
// pushed, and an extra server tool (the share tool) registered.
func TestUnscopedClientKeepsEverything(t *testing.T) {
	resp := &httpapi.AuthResponse{Method: "master", Pairing: true, CanPair: true}
	fake := authFake(200, resp)
	var added bool
	c, cs, stop := connectWith(t, fake, "master-token", "dev-1", func(c *Client) {
		c.noPush = true
		c.AddServerTools(func(s *mcp.Server) {
			added = true
			mcp.AddTool(s, &mcp.Tool{Name: "share"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{}, nil, nil
			})
		})
	})
	defer stop()
	if c.Scope() != nil {
		t.Fatalf("scope = %+v", c.Scope())
	}
	if c.defaultTarget != "dev-1" {
		t.Errorf("default target %q, want -target kept", c.defaultTarget)
	}
	names := toolNames(t, cs)
	want := map[string]bool{"share": true}
	for _, tr := range toolRoutes {
		want[tr.Tool] = true
	}
	if !added || len(names) != len(want) {
		t.Errorf("tools/list has %d tools, want %d (every route tool and share)", len(names), len(want))
	}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected tool %s", n)
		}
	}
}

func TestScopedServerDropsExtraTools(t *testing.T) {
	var added bool
	_, cs, stop := connectWith(t, authFake(200, shareAuth(pairing.PermControl)), pairing.SessionPrefix+"x", "", func(c *Client) {
		c.AddServerTools(func(*mcp.Server) { added = true })
	})
	defer stop()
	if added {
		t.Error("a scoped server registered an extra tool")
	}
	if slices.Contains(toolNames(t, cs), "share") {
		t.Error("share listed on a scoped server")
	}
}

func TestLoadScopeErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		token   string
		status  int
		body    string
		wantErr string
	}{
		{"session 401", pairing.SessionPrefix + "x", 401, "", "refused the token (401)"},
		{"session 500", pairing.SessionPrefix + "x", 500, "", "/api/auth"},
		{"session bad json", pairing.SessionPrefix + "x", 200, "not json", "/api/auth"},
		{"master 401", "master", 401, "", ""},
		{"master 404", "master", 404, "", ""},
		{"master bad json", "master", 200, "not json", ""},
		{"bad perm", pairing.SessionPrefix + "x", 200, `{"method":"session","scope":{"target":"t","perm":"admin"}}`, "does not understand"},
		{"no target", pairing.SessionPrefix + "x", 200, `{"method":"session","scope":{"perm":"view"}}`, "does not understand"},
		{"session not accepted", pairing.SessionPrefix + "x", 200, `{"method":"none","pairing":true}`, "did not accept the token"},
		{"master unscoped", "master", 200, `{"method":"master","pairing":true}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 200 {
					http.Error(w, "x", tc.status)
					return
				}
				io.WriteString(w, tc.body)
			}))
			defer ts.Close()
			c, err := NewClient(ts.URL, tc.token, "claude")
			if err != nil {
				t.Fatal(err)
			}
			err = c.LoadScope(context.Background())
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("err = %v, want nil", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if c.Scope() != nil {
				t.Errorf("scope set: %+v", c.Scope())
			}
		})
	}
}

// The token never reaches the error text a model or log sees.
func TestLoadScopeErrorHasNoToken(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 500) }))
	defer ts.Close()
	tok := pairing.SessionPrefix + "secretsecret"
	c, _ := NewClient(ts.URL, tok, "claude")
	if err := c.LoadScope(context.Background()); err == nil || strings.Contains(err.Error(), "secretsecret") {
		t.Fatalf("err = %v", err)
	}
}

func TestScopedDevelopTools(t *testing.T) {
	for _, deny := range []bool{false, true} {
		resp := shareAuth("develop")
		resp.Scope.Target = ""
		b := `{"targets":["dev"],"perm":"develop","share":"scp_test"}`
		if deny {
			b = `{"targets":["dev"],"perm":"develop","share":"scp_test","noInstall":true}`
		}
		if err := json.Unmarshal([]byte(b), resp.Scope); err != nil {
			t.Fatal(err)
		}
		c, cs, stop := connectWith(t, authFake(200, resp), "lsn_test", "", nil)
		defer stop()
		names := toolNames(t, cs)
		if c.defaultTarget != "dev" {
			t.Fatal(c.defaultTarget)
		}
		for _, name := range []string{"targets", "screenshot", "tap", "settings", "logcat", "record_start", "borrow", "return", "boot", "shutdown", "install", "uninstall", "launch", "terminate", "answer_prompt", "open_url", "files", "share"} {
			want := true
			switch name {
			case "install", "uninstall":
				want = !deny
			case "launch", "terminate", "answer_prompt", "open_url", "files", "share":
				want = false
			}
			if slices.Contains(names, name) != want {
				t.Errorf("noInstall %v, %s: %v", deny, name, names)
			}
		}
	}
}
