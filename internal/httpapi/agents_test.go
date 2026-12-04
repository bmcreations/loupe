package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/web"
)

// agentVectors are what web/cursor.js's agentColor and agentLabel return, as
// printed by running that file. web/cursor.test.mjs reads the same file, so
// the Go port and the viewer are checked against one list.
func agentVectors(t *testing.T) []AgentInfo {
	t.Helper()
	b, err := os.ReadFile("testdata/agent-accents.json")
	if err != nil {
		t.Fatal(err)
	}
	var v []AgentInfo
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v) == 0 {
		t.Fatal("no vectors")
	}
	return v
}

func TestAgentInfoMatchesTheViewersCursor(t *testing.T) {
	for _, want := range agentVectors(t) {
		if got := agentInfo(want.ID); got != want {
			t.Errorf("agentInfo(%q) = %+v, want %+v", want.ID, got, want)
		}
	}
}

// TestCursorPaletteIsTheViewers fails when web/cursor.js's PALETTE is edited
// and cursorPalette is not, which would serve a colour the viewer does not draw.
func TestCursorPaletteIsTheViewers(t *testing.T) {
	src, err := web.FS.ReadFile("cursor.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export const PALETTE = \[(.*)\];`).FindSubmatch(src)
	if m == nil {
		t.Fatal("PALETTE not found in web/cursor.js")
	}
	var got []string
	for _, rgb := range regexp.MustCompile(`'(\d+), (\d+), (\d+)'`).FindAllSubmatch(m[1], -1) {
		hex := "#"
		for _, c := range rgb[1:] {
			n, _ := strconv.Atoi(string(c))
			hex += strings.ToUpper(strconv.FormatInt(int64(n)+256, 16)[1:])
		}
		got = append(got, hex)
	}
	if !slices.Equal(got, cursorPalette[:]) {
		t.Errorf("web/cursor.js PALETTE = %v, cursorPalette = %v", got, cursorPalette)
	}
}

func agentsGet(t *testing.T, s *Server, query string) AgentsResponse {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleAgents(w, httptest.NewRequest(http.MethodGet, "/api/agents"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var got AgentsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return got
}

func TestAgentsAnswersEachNameAskedFor(t *testing.T) {
	s, _ := claimServer(t)
	got := agentsGet(t, s, "?agent=gemini&agent=claude&agent=gemini")
	want := []AgentInfo{agentInfo("gemini"), agentInfo("claude"), agentInfo("gemini")}
	if !slices.Equal(got.Agents, want) {
		t.Errorf("agents = %+v, want %+v", got.Agents, want)
	}
	if got.Fallback != (AgentInfo{ID: "", Name: "agent", Accent: "#FFB020"}) {
		t.Errorf("fallback = %+v", got.Fallback)
	}
	if !slices.Equal(got.Palette, cursorPalette[:]) {
		t.Errorf("palette = %v", got.Palette)
	}
}

func TestAgentsWithNoNameListsClaimHolders(t *testing.T) {
	s, _ := claimServer(t)
	if got := agentsGet(t, s, ""); got.Agents == nil || len(got.Agents) != 0 {
		t.Errorf("no claims: agents = %#v, want an empty list", got.Agents)
	}
	s.claims.take("dev1", "codex", "s1", "")
	s.claims.take("dev2", "claude", "s2", "")
	s.claims.take("dev2", "codex", "s3", "")
	got := agentsGet(t, s, "")
	want := []AgentInfo{agentInfo("claude"), agentInfo("codex")}
	if !slices.Equal(got.Agents, want) {
		t.Errorf("agents = %+v, want %+v", got.Agents, want)
	}
}

func TestAgentsRefusesANameLoupeWouldNotAccept(t *testing.T) {
	s, _ := claimServer(t)
	for _, q := range []string{"?agent=", "?agent=%20claude", "?agent=caf%C3%A9", "?agent=" + strings.Repeat("x", 65)} {
		w := httptest.NewRecorder()
		s.handleAgents(w, httptest.NewRequest(http.MethodGet, "/api/agents"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, w.Code)
		}
	}
}

func TestAgentsNeedsTheToken(t *testing.T) {
	s, _ := claimServer(t)
	s.token = "secret"
	if w := serveOn(s, http.MethodGet, "/api/agents?agent=claude", "", map[string]string{"Authorization": ""}); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", w.Code)
	}
	if w := serveOn(s, http.MethodGet, "/api/agents?agent=claude", "", nil); w.Code != http.StatusOK {
		t.Errorf("token: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := serveOn(s, http.MethodPost, "/api/agents", "", nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status = %d, want 405", w.Code)
	}
}
