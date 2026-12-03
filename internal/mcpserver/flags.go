package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// flagRetry is how long pushFlags waits after the server fails to answer.
var flagRetry = 2 * time.Second

// pushFlags long-polls the server for flags and sends each new one, and each
// watch that ends, to the client as a channel message. Flags already on the
// server when it starts are not sent: they were raised for whoever was
// connected then. It returns when ctx ends.
func pushFlags(ctx context.Context, c *Client, ct *channelTransport) {
	var rev uint64
	started := false
	watching := map[uint64]bool{}
	// pushed holds the open interrupts whose start was sent here, so only
	// those sessions hear they are released.
	pushed := map[uint64]bool{}
	// shots is where flag screenshots are saved for the model to read:
	// channel content is text, so the message names a file.
	shots := &shotDir{}
	// root is the session's project, searched for where a boxed node comes
	// from.
	root, _ := os.Getwd()
	// held holds raised flags whose start screen is still being captured:
	// their message names what was boxed, so it waits for the capture, up to
	// flagHold, rather than going out bare.
	held := map[uint64]heldFlag{}
	first := func(f httpapi.Flag) {
		interrupt := f.Kind == httpapi.FlagInterrupt
		// A watch can end while its start is held.
		endedNow := !f.Watching && (interrupt || f.End != nil)
		var src []sourceHit
		if !interrupt {
			src = findSource(root, f.RegionNodes)
			if c.editRoot != "" && len(src) > 0 {
				src[0].Around = sourceAround(root, src[0], 3)
			}
		}
		ct.notify(ctx, flagMessage(f, endedNow, shots.save(ctx, c, f, endedNow), src), flagMeta(f, c.holds(f.Target)))
		if interrupt && f.Watching {
			pushed[f.ID] = true
		}
	}
	defer func() {
		// The screens are the person's; don't leave them behind.
		if shots.path != "" {
			os.RemoveAll(shots.path)
		}
	}()
	for ctx.Err() == nil {
		q := url.Values{}
		if started {
			q.Set("after", strconv.FormatUint(rev, 10))
			wait := 25 * time.Second
			for _, h := range held {
				wait = min(wait, max(time.Until(h.until), 0))
			}
			q.Set("waitMs", strconv.FormatInt(wait.Milliseconds(), 10))
		}
		polled := time.Now()
		b, err := c.getJSON(ctx, "/api/flags", q)
		var resp httpapi.FlagsResponse
		if err == nil {
			err = json.Unmarshal(b, &resp)
		}
		if err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(flagRetry):
			}
			continue
		}
		if started && len(resp.Flags) == 0 && time.Since(polled) < time.Second {
			// A server that answers a long-poll at once with nothing, an
			// older one or a proxy, must not turn this into a busy loop.
			select {
			case <-ctx.Done():
			case <-time.After(flagRetry):
			}
		}
		if !started {
			for _, f := range resp.Flags {
				watching[f.ID] = f.Watching
			}
			rev, started = resp.Rev, true
			continue
		}
		for _, f := range resp.Flags {
			if h, ok := held[f.ID]; ok {
				if f.Start.Pending && time.Now().Before(h.until) {
					held[f.ID] = heldFlag{f, h.until}
					continue
				}
				delete(held, f.ID)
				watching[f.ID] = f.Watching
				first(f)
				continue
			}
			was, seen := watching[f.ID]
			watching[f.ID] = f.Watching
			interrupt := f.Kind == httpapi.FlagInterrupt
			ended := seen && was && !f.Watching
			if f.To.IsExternal() && !interrupt {
				// Sent to a T3 thread, program or webhook, which the server
				// delivers itself.
				continue
			}
			mine := true
			switch {
			case f.To != nil && !f.To.IsExternal():
				mine = c.is(*f.To)
			case resp.PicksFor:
				// Sent to nobody in particular, or an interrupt whose note
				// goes elsewhere: the server picked one session, or none.
				// An older server picks nobody, and every session hears it.
				mine = f.For != nil && c.is(*f.For)
			}
			switch {
			case !mine:
				// An interrupt pushed here before the person picked another
				// session for it: say it no longer stops this one.
				if ended && pushed[f.ID] {
					m := flagMeta(f, c.holds(f.Target))
					delete(m, "to_you")
					delete(m, "for_you")
					m["state"] = "released"
					ct.notify(ctx, flagReleased(f), m)
				}
			case !seen && !interrupt && f.Start.Pending:
				held[f.ID] = heldFlag{f, time.Now().Add(flagHold)}
			case !seen:
				first(f)
			case ended:
				ct.notify(ctx, flagMessage(f, true, shots.save(ctx, c, f, true), nil), flagMeta(f, c.holds(f.Target)))
			}
			if ended {
				delete(pushed, f.ID)
			}
		}
		for id, h := range held {
			if !time.Now().Before(h.until) {
				// The capture is slow: send what there is.
				delete(held, id)
				first(h.f)
			}
		}
		if resp.Rev > rev {
			rev = resp.Rev
		}
	}
}

// flagHold is how long a raised flag's message waits for its start screen.
var flagHold = 5 * time.Second

type heldFlag struct {
	f     httpapi.Flag
	until time.Time
}

// shotDir saves flag screenshots to a directory made on first use.
type shotDir struct{ path string }

// save writes f's start screenshot, or its end one when ended, and returns
// the file's path; "" when f has none, the interrupt's start, or the
// fetch or write fails: the message then leaves the screenshot to the
// flag tool.
func (d *shotDir) save(ctx context.Context, c *Client, f httpapi.Flag, ended bool) string {
	which := "start"
	have := f.Start.Screenshot != ""
	if ended {
		which, have = "end", f.End != nil && f.End.Screenshot != ""
	} else if f.Kind == httpapi.FlagInterrupt {
		return ""
	}
	if !have {
		return ""
	}
	png, _, err := c.do(ctx, http.MethodGet, "/api/flags/shot", url.Values{"id": {strconv.FormatUint(f.ID, 10)}, "which": {which}}, "", nil)
	if err != nil {
		return ""
	}
	if d.path == "" {
		if d.path, err = os.MkdirTemp("", "loupe-flags-"); err != nil {
			d.path = ""
			return ""
		}
	}
	p := filepath.Join(d.path, fmt.Sprintf("flag-%d-%s.png", f.ID, which))
	if os.WriteFile(p, png, 0o600) != nil {
		return ""
	}
	return p
}

// writeRegion says what f's box covers and where its screenshot is.
func writeRegion(b *strings.Builder, f httpapi.Flag, shot string) {
	if len(f.RegionNodes) > 0 {
		b.WriteString(" The box covers:")
		for i, n := range f.RegionNodes {
			if i > 0 {
				b.WriteString(";")
			}
			switch {
			case n.Text != "":
				fmt.Fprintf(b, " text %q", n.Text)
			case n.Desc != "":
				fmt.Fprintf(b, " desc %q", n.Desc)
			default:
				fmt.Fprintf(b, " value %q", n.Value)
			}
			if n.Class != "" {
				fmt.Fprintf(b, " (%s", n.Class)
				if n.ID != "" {
					fmt.Fprintf(b, ", id %s", n.ID)
				}
				b.WriteString(")")
			}
			fmt.Fprintf(b, " at %d,%d-%d,%d", n.Bounds[0], n.Bounds[1], n.Bounds[2], n.Bounds[3])
		}
		b.WriteString(".")
	}
	if shot != "" {
		fmt.Fprintf(b, " Screenshot, the box outlined in red: %s", shot)
	}
}

// flagMessage is the text the model reads for f: raised, or its watch ended.
// shot is the path of the screenshot saved for it, or "". src is where the
// boxed nodes likely come from in the session's project.
func flagMessage(f httpapi.Flag, ended bool, shot string, src []sourceHit) string {
	var b strings.Builder
	if f.Kind == httpapi.FlagInterrupt {
		if ended {
			fmt.Fprintf(&b, "The person finished interrupting you on %s (flag %d).", f.Target, f.ID)
			if f.Note != "" {
				fmt.Fprintf(&b, " Their note: %q.", f.Note)
			}
			if r := f.Region; r != nil {
				fmt.Fprintf(&b, " They boxed the area at %d,%d, %dx%d device pixels.", r.X, r.Y, r.Width, r.Height)
			}
			writeRegion(&b, f, shot)
			if f.To.IsExternal() {
				fmt.Fprintf(&b, " They sent it to %s to deal with, not to you.", f.To.External())
			}
			fmt.Fprintf(&b, " Read it with the flag tool, id %d, before acting on %s again: input there is refused until you do. Compare its end screen with what you expected, and decide whether your plan still applies.", f.ID, f.Target)
		} else {
			fmt.Fprintf(&b, "The person interrupted you on %s (flag %d) and holds the device while they write what is wrong. Stop driving it; another message comes when they finish.", f.Target, f.ID)
		}
		return b.String()
	}
	if ended {
		fmt.Fprintf(&b, "The person stopped reproducing flag %d on %s: %d inputs recorded", f.ID, f.Target, len(f.Events))
		if f.EventsTruncated {
			b.WriteString(" (the earliest were lost)")
		}
		b.WriteString(".")
		writeRegion(&b, f, shot)
	} else {
		fmt.Fprintf(&b, "The person flagged something off on %s's screen (flag %d).", f.Target, f.ID)
		if f.Note != "" {
			fmt.Fprintf(&b, " Their note: %q.", f.Note)
		}
		if r := f.Region; r != nil {
			fmt.Fprintf(&b, " They boxed the area at %d,%d, %dx%d device pixels.", r.X, r.Y, r.Width, r.Height)
		}
		writeRegion(&b, f, shot)
		writeSource(&b, src)
		if f.Watching {
			b.WriteString(" They are reproducing it now; another message comes when they stop.")
		}
	}
	switch {
	case ended:
		// The inputs themselves are only in the record.
		fmt.Fprintf(&b, " Read their inputs with the flag tool, id %d.", f.ID)
	case len(f.RegionNodes) > 0 || shot != "":
		fmt.Fprintf(&b, " The flag tool, id %d, has the full UI tree and both screenshots if you need more.", f.ID)
	default:
		fmt.Fprintf(&b, " Read it with the flag tool, id %d.", f.ID)
	}
	return b.String()
}

// flagReleased is the text for an interrupt this session was told to stop
// for, once the person sent it to another session.
func flagReleased(f httpapi.Flag) string {
	return fmt.Sprintf("The person sent interrupt %d on %s to another session. It does not stop you: you may go on.", f.ID, f.Target)
}

// flagMeta becomes the <channel> tag's attributes. Keys are letters, digits
// and underscores only; Claude Code drops any other. claimed_by is an agent
// name, and every Claude Code session is "claude", so held_by_you says
// whether the claim is this process's own.
func flagMeta(f httpapi.Flag, mine bool) map[string]string {
	m := map[string]string{
		"target":  f.Target,
		"flag_id": strconv.FormatUint(f.ID, 10),
		"state":   "open",
	}
	switch {
	case f.Watching && f.Kind == httpapi.FlagInterrupt:
		m["state"] = "interrupt"
	case f.Watching:
		m["state"] = "watching"
	case f.End != nil:
		m["state"] = "ended"
	}
	if f.Kind != "" {
		m["kind"] = f.Kind
	}
	if f.ClaimedBy != "" {
		m["claimed_by"] = f.ClaimedBy
	}
	if mine {
		m["held_by_you"] = "true"
	}
	if f.To != nil && !f.To.IsExternal() {
		// Only the session it was sent to is pushed one, but for an
		// interrupt's release, which pushFlags marks after.
		m["to_you"] = "true"
	}
	if f.For != nil && (f.To == nil || f.To.IsExternal()) {
		// pushFlags sends such a flag only to the session the server
		// picked, so a pushed one is for this session.
		m["for_you"] = "true"
	}
	return m
}

type flagsIn struct {
	Target      string `json:"target,omitempty" jsonschema:"only this target's flags"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (at most 60) for a new flag or a change to one, instead of answering at once"`
	After       uint64 `json:"after,omitempty" jsonschema:"only flags changed after this rev, from an earlier answer"`
}

type flagIn struct {
	ID uint64 `json:"id" jsonschema:"the flag's id"`
}

func addFlagTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "flags",
		Description: "List what people flagged as off on a device's screen, newest last, with their notes and boxed regions. Pass wait_seconds to wait for the next one. Read one in full with the flag tool.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in flagsIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{}
		if in.Target != "" {
			q.Set("target", in.Target)
		}
		if in.After > 0 {
			q.Set("after", strconv.FormatUint(in.After, 10))
		}
		if in.WaitSeconds > 0 {
			q.Set("waitMs", strconv.Itoa(min(in.WaitSeconds, 60)*1000))
		}
		return jsonResult(c.getJSON(ctx, "/api/flags", q))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "flag",
		Description: "Read one flag in full: the person's note, the boxed region in device pixels, the interactive UI tree and a screenshot as the screen was when they flagged it (region outlined in red), and, if they reproduced it, their inputs since and the screen when they stopped. Reading claims nothing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in flagIn) (*mcp.CallToolResult, any, error) {
		id := strconv.FormatUint(in.ID, 10)
		b, err := c.getJSON(ctx, "/api/flags", url.Values{"id": {id}})
		if err != nil {
			return errResult(err), nil, nil
		}
		var f httpapi.Flag
		if err := json.Unmarshal(b, &f); err != nil {
			return errResult(err), nil, nil
		}
		res := textResult(string(b))
		if f.Start.Pending {
			// The server waited a while for the screen and gave up.
			res.Content = append(res.Content, &mcp.TextContent{Text: "The screen at the flag is still being captured; read the flag again shortly for its screenshot and UI tree."})
		}
		for _, shot := range []struct {
			which string
			have  bool
		}{{"start", f.Start.Screenshot != ""}, {"end", f.End != nil && f.End.Screenshot != ""}} {
			if !shot.have {
				continue
			}
			png, _, err := c.do(ctx, http.MethodGet, "/api/flags/shot", url.Values{"id": {id}, "which": {shot.which}}, "", nil)
			if err != nil {
				continue
			}
			res.Content = append(res.Content,
				&mcp.TextContent{Text: "Screenshot at " + shot.which + ":"},
				&mcp.ImageContent{Data: png, MIMEType: "image/png"})
		}
		return res, nil, nil
	})
}
