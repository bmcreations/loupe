package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/pairing"
)

// scopedTools are the tools a share's token may use, and the permission each
// needs. They mirror the server's share allowlist (httpapi scopedRoute and
// scopedInputActions): launch, terminate, open_url and answer_prompt post to
// /api/input too, but the server refuses those actions for a share, so they
// are not listed. Every other tool is removed from a scoped server.
var scopedTools = map[string]string{
	"borrow":        pairing.PermDevelop,
	"return":        pairing.PermDevelop,
	"boot":          pairing.PermDevelop,
	"boot_status":   pairing.PermDevelop,
	"shutdown":      pairing.PermDevelop,
	"install":       pairing.PermDevelop,
	"uninstall":     pairing.PermDevelop,
	"logcat":        pairing.PermDevelop,
	"settings":      pairing.PermDevelop,
	"record_start":  pairing.PermDevelop,
	"record_stop":   pairing.PermDevelop,
	"record_save":   pairing.PermDevelop,
	"recordings":    pairing.PermDevelop,
	"record_frames": pairing.PermDevelop,
	"record_delete": pairing.PermDevelop,

	"targets":    pairing.PermView,
	"ui":         pairing.PermView,
	"screenshot": pairing.PermView,
	"point":      pairing.PermControl,
	"tap":        pairing.PermControl,
	"long_press": pairing.PermControl,
	"swipe":      pairing.PermControl,
	"scroll":     pairing.PermControl,
	"type_text":  pairing.PermControl,
	"key":        pairing.PermControl,
	"button":     pairing.PermControl,
	"sequence":   pairing.PermControl,
	"claim":      pairing.PermControl,
	"release":    pairing.PermControl,
}

// ScopedToolNames lists the tools a scope with perm allows, sorted.
func ScopedToolNames(perm string) []string {
	var names []string
	for name := range scopedTools {
		if scopeAllows(&httpapi.ScopeInfo{Perm: perm}, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// scopeAllows reports whether a scoped server keeps the tool name.
func scopeAllows(sc *httpapi.ScopeInfo, name string) bool {
	need, ok := scopedTools[name]
	if sc.NoInstall && (name == "install" || name == "uninstall") {
		return false
	}
	scope := pairing.Scope(*sc)
	return ok && scope.Allows(need)
}

// Scope is the share scope LoadScope read, nil for an unscoped token.
func (c *Client) Scope() *httpapi.ScopeInfo { return c.scope }

// LoadScope reads GET /api/auth once at startup, so a share's token gets a
// server that lists only what the share allows, drives the share's target
// by default, and never polls routes the share cannot reach.
//
// A master token keeps today's behaviour when the server cannot be asked: a
// server from before pairing answers 404, and an owner's server that is not
// up yet still gets an MCP server whose calls fail until it is. A session
// token (lsn_…) may be a share's, so for one an answer that cannot be read,
// or a 401 (the share ended or was revoked), is an error rather than a full
// tool list.
func (c *Client) LoadScope(ctx context.Context) error {
	b, err := c.getJSON(ctx, "/api/auth", nil)
	session := strings.HasPrefix(c.token, pairing.SessionPrefix)
	if err != nil {
		var ae *APIError
		switch {
		case session && errors.As(err, &ae) && ae.Status == http.StatusUnauthorized:
			return fmt.Errorf("the server refused the token (401): a share's token stops working when the share ends or is revoked")
		case session:
			return fmt.Errorf("reading the token's scope from /api/auth: %w", err)
		}
		return nil
	}
	var resp httpapi.AuthResponse
	if err := json.Unmarshal(b, &resp); err != nil {
		if session {
			return fmt.Errorf("reading the token's scope from /api/auth: %w", err)
		}
		return nil
	}
	// /api/auth answers 200 to any caller and says how it was let in: a
	// session token it did not accept (a share that ended or was revoked)
	// comes back as method none.
	if session && resp.Method != "session" {
		return fmt.Errorf("the server did not accept the token: a share's token stops working when the share ends or is revoked")
	}
	if resp.Scope == nil {
		return nil
	}
	sc := *resp.Scope
	legacy := sc.Target != "" && len(sc.Targets)+len(sc.Prefixes) == 0 && (sc.Perm == pairing.PermView || sc.Perm == pairing.PermControl)
	if !legacy && (!pairing.Scope(sc).ValidSelectors() || sc.Share == "") {
		return fmt.Errorf("the server sent a scope this loupe mcp does not understand: target %q, perm %q", sc.Target, sc.Perm)
	}
	c.applyScope(&sc)
	return nil
}

// applyScope holds the client to sc: the share's target is every call's
// default, the session is the share's (the server keys a share's claims on
// it whatever was sent, so the claims list matches this process), and flags
// are not polled, since a share cannot read them.
func (c *Client) applyScope(sc *httpapi.ScopeInfo) {
	c.scope = sc
	if sc.Target != "" || c.defaultTarget == "" {
		c.defaultTarget = pairing.Scope(*sc).DefaultTarget()
	}
	c.session, c.shared = sc.Share, false
	c.noPush = true
}

// removeOutOfScope drops every tool a scoped token may not call, so the
// model is never offered one the server would refuse.
func removeOutOfScope(s *mcp.Server, c *Client, registered []string) {
	if c.scope == nil {
		return
	}
	var drop []string
	for _, name := range registered {
		if !scopeAllows(c.scope, name) {
			drop = append(drop, name)
		}
	}
	s.RemoveTools(drop...)
}

// scopedInstructions replace the usual instructions for a share's token:
// flags, recording, files and installs are outside every share.
func scopedInstructions(sc *httpapi.ScopeInfo) string {
	if sc.Target == "" {
		if sc.DisposableOnly {
			return fmt.Sprintf("This token expires at %s. Borrow with disposable: true on this server. Only devices this token creates are available. Return them when done. Never launch or terminate apps, open URLs, answer prompts, or save on shutdown.", sc.NotAfter.Local().Format(time.RFC3339))
		}
		return fmt.Sprintf("This %s token expires at %s. Use targets to list allowed devices. Only the listed tools are available. Never launch or terminate apps, open URLs, answer prompts, or save on shutdown.", sc.Perm, sc.NotAfter.Local().Format(time.RFC3339))
	}
	what := "read its screen (ui, screenshot) and drive it (tap, swipe, type_text, key, button, scroll, sequence)"
	if sc.Perm != pairing.PermControl {
		what = "read its screen (ui, screenshot); this share is view-only, so no input"
	}
	return fmt.Sprintf(`loupe here is a share of one device, %s, until %s. You may %s. Calls without a target drive it; any other target, and every other tool, is refused. Read screens with ui (interactive: true) and copy text, desc or id verbatim into tap/match. Batch predictable steps into one sequence call ending with a wait (match). When the share ends every call answers 401.`,
		sc.Target, sc.NotAfter.Local().Format(time.RFC3339), what)
}
