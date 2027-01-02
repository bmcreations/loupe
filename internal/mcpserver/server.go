package mcpserver

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is reported to the MCP client in the initialize handshake.
const Version = "0.1.0"

// NewServer returns an MCP server whose tools call c.
func NewServer(c *Client) *mcp.Server {
	ins := instructions
	if c.editRoot != "" {
		ins += editInstructions
	}
	if c.scope != nil {
		ins = scopedInstructions(c.scope)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "loupe", Version: Version}, &mcp.ServerOptions{
		Instructions: ins,
		// Tools stays nil so the SDK still infers it from addTools.
		Capabilities: &mcp.ServerCapabilities{
			Logging:      &mcp.LoggingCapabilities{},
			Experimental: map[string]any{channelCapability: map[string]any{}},
		},
		// Claude Code registers no channel on a stdio server that negotiated
		// 2026-07-28, so loupe stops at the handshake-era versions.
		SupportedProtocolVersions: []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"},
	})
	addTools(s, c)
	addFlagTools(s, c)
	addEditTool(s, c)
	if c.scope != nil {
		names := []string{"edit_source"}
		for _, tr := range toolRoutes {
			names = append(names, tr.Tool)
		}
		removeOutOfScope(s, c, names)
	} else {
		// Tools the process adds for itself, such as `loupe mcp -share`'s
		// share tool: never on a scoped token.
		for _, add := range c.extraTools {
			add(s)
		}
	}
	s.AddReceivingMiddleware(defaultTargetMiddleware(c))
	return s
}

// addTool registers t, unless c is limited to another tool (SetOnlyTool). Every
// tool goes through it: deriving a tool's schemas from its Go types is most of
// what NewServer costs.
func addTool[In, Out any](s *mcp.Server, c *Client, t *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) {
	if c.onlyTool != "" && t.Name != c.onlyTool {
		return
	}
	mcp.AddTool(s, t, h)
}

// instructions reach the model on connect. They explain the channel
// messages pushFlags sends, which arrive as <channel source="loupe" ...> tags,
// or source="plugin:loupe:loupe" when the server runs from the loupe plugin.
const instructions = `loupe reads and drives Android and iOS devices. Driving tools auto-claim the target and refuse while a person is using it. Open viewUrl from targets, boot or claim in the host browser panel (T3: preview_open). Call view to sign in.

Minimize round trips:
- Read screens with ui (interactive: true), not screenshot (use screenshot only for visual checks). Format: header "WxH [rot=N] [pkg=P]", then indented lines: Role "text" d="desc" ="value" #id @x,y flags (#id omits pkg:id/; @x,y is device pixels on interactive nodes). Copy text, desc or id verbatim into tap/match.
- Batch predictable steps into one sequence call ending with a wait (match) or scroll (find) for the expected screen. sequence and scroll return the ending screen; do not call ui after them.
- Input failing with "promptBlocked" means a system permission prompt covers the app (ui shows "prompt <id> ...: choices"): answer_prompt, then retry. Unchecked phone: retry, then ask a person.
- Launching (launch, install): send ready, plus expect when you know the screen.
- To verify something works, prove it once on the shortest path and stop.

Video: use record_start + record_stop (with path) instead of adb/simctl recording; record_frames returns a contact sheet.

Flags (channels arrive as <channel source="loupe" target="..." flag_id="..." state="...">, or source="plugin:loupe:loupe"): act when to_you, for_you, or held_by_you is set, or claimed_by is absent; otherwise leave it to claimed_by. Read the boxed screenshot path and any named likely source files before searching; call flag for full tree/screenshots. state="watching" is followed by state="ended" with inputs. state="interrupt" means stop driving that target until state="ended" or state="released"; until you call flag, input fails with code "interrupted" (re-check screen before acting). Without channels, poll flags (with wait_seconds).

Loupe bugs: report once via submit_feedback after working around or giving up, with repro and proposed_fix (no secrets or screen contents).`

// Run serves MCP on t until the client hangs up or ctx ends, then releases
// every claim this process took. The release gets a context of its own,
// since ctx is usually the one that just ended.
//
// When ctx ends, Run releases and returns without waiting for the SDK's Run,
// which waits for every tool call in flight: a flags call can wait a minute,
// and whoever sent the signal may not wait that long before it kills the
// process. The caller exits right after, which ends those calls.
func Run(ctx context.Context, c *Client, t mcp.Transport) error {
	ct := &channelTransport{Transport: t}
	pctx, cancel := context.WithCancel(ctx)
	if !c.noPush {
		go pushFlags(pctx, c, ct)
	}
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	served := make(chan error, 1)
	go func() { served <- NewServer(c).Run(sctx, ct) }()
	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cancel()
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	c.ReleaseAll(rctx)
	return err
}
