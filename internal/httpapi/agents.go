package httpapi

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// How an agent looks, served at GET /api/agents.
//
// Loupe has no table of agents. X-Loupe-Agent is a free-form name, and the
// viewer's cursor (web/cursor.js) draws it as the pill's text and colours it
// by hashing the name into a four-colour palette. This file is that same
// function in Go, so a process that draws an agent, such as an extension's
// on-device pill, asks loupe instead of keeping its own copy of the palette
// and the hash. agents_test.go parses web/cursor.js's PALETTE and compares, so
// the two cannot drift.

// cursorPalette is web/cursor.js's PALETTE, in the same order, as #RRGGBB.
// The order is the hash's output, so reordering it recolours every agent.
var cursorPalette = [...]string{"#FFB020", "#8B5CF6", "#EC4899", "#3B82F6"}

// agentLabelMax matches web/cursor.js's agentLabel: a name longer than this
// shows as its first agentLabelMax-1 characters and an ellipsis.
const agentLabelMax = 24

// agentAccent is the cursor colour the viewer gives an agent: web/cursor.js's
// agentColor, h = h*31 + code point over the name, mod 2^32, indexing the
// palette. The empty name gets the first entry. Names loupe accepts are
// printable ASCII (agentName), so bytes and code points agree.
func agentAccent(name string) string {
	var h uint32
	for _, r := range name {
		h = h*31 + uint32(r)
	}
	return cursorPalette[h%uint32(len(cursorPalette))]
}

// agentLabel is web/cursor.js's agentLabel: the name as the pill shows it.
func agentLabel(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return "agent"
	}
	if len(s) > agentLabelMax {
		return s[:agentLabelMax-1] + "…"
	}
	return s
}

// AgentInfo is one agent as loupe draws it.
type AgentInfo struct {
	// ID is the X-Loupe-Agent value. It is empty for a caller that sent none.
	ID string `json:"id"`
	// Name is what the cursor's pill says: ID, cut to 24 characters with an
	// ellipsis, or "agent" for no ID.
	Name string `json:"name"`
	// Accent is the cursor colour as #RRGGBB.
	Accent string `json:"accent"`
}

func agentInfo(id string) AgentInfo {
	return AgentInfo{ID: id, Name: agentLabel(id), Accent: agentAccent(id)}
}

// AgentsResponse is GET /api/agents's body.
type AgentsResponse struct {
	// Agents are the ?agent= names asked for, in the order asked. With none,
	// the agents that hold or wait for a claim on this server now, sorted by
	// ID.
	Agents []AgentInfo `json:"agents"`
	// Fallback is the entry for a caller that named no agent: what the viewer
	// draws for input with no X-Loupe-Agent.
	Fallback AgentInfo `json:"fallback"`
	// Palette is every accent the hash can give, in its order. Any name lands
	// on one of them, so two names can share a colour.
	Palette []string `json:"palette"`
}

// handleAgents answers GET /api/agents[?agent=<id>...].
func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	ids := r.URL.Query()["agent"]
	if len(ids) == 0 {
		ids = s.knownAgents()
	}
	out := AgentsResponse{
		Agents:   make([]AgentInfo, 0, len(ids)),
		Fallback: agentInfo(""),
		Palette:  slices.Clone(cursorPalette[:]),
	}
	for _, id := range ids {
		if agentName(id) != id || id == "" {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf(
				"?agent= must be an X-Loupe-Agent value: 1 to %d printable ASCII bytes, not %s", agentNameMax, strconv.Quote(id))})
			return
		}
		out.Agents = append(out.Agents, agentInfo(id))
	}
	writeJSON(w, http.StatusOK, out)
}

// knownAgents is every agent that holds a claim or waits for one, sorted and
// without repeats. Claims taken through another server on the Mac count.
func (s *Server) knownAgents() []string {
	seen := map[string]bool{}
	for _, c := range s.claims.list() {
		seen[c.Agent] = true
		for _, w := range c.Waiters {
			seen[w.Agent] = true
		}
	}
	delete(seen, "")
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
