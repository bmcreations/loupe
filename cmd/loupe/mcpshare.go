package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/tunnel"
)

// mcpShare is `loupe mcp -share`'s share tool: one share at a time, owned by
// the loupe mcp process and ended when it exits. It is off unless -share is
// passed, so a prompt-injected agent cannot publish a device by default.
type mcpShare struct {
	// ctx lives as long as the process, never a tool call's: a share
	// watches its context and would end as soon as the call that started
	// it returned. Close cancels it, which also aborts a start in flight.
	ctx    context.Context
	cancel context.CancelFunc
	server string
	token  string

	mu sync.Mutex
	rs *runningShare
	// starting is set while a start is in flight, so two starts cannot
	// both open a tunnel; Close waits for it to clear.
	starting bool
	started  *sync.Cond
	closed   bool
	// cancelStart aborts the start in flight; stop sets stopStart and calls
	// it, so the start ends the share instead of publishing it.
	cancelStart context.CancelFunc
	stopStart   bool
	// cancelShare releases the running share's context once it is stopped.
	cancelShare context.CancelFunc
}

func newMCPShare(ctx context.Context, server, token string) *mcpShare {
	m := &mcpShare{server: server, token: token}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.started = sync.NewCond(&m.mu)
	return m
}

type mcpShareIn struct {
	Action   string `json:"action" jsonschema:"start, status, or stop"`
	Target   string `json:"target,omitempty" jsonschema:"start: the one target to share; omit when only one device is up"`
	For      string `json:"for,omitempty" jsonschema:"start: how long, e.g. 30m or 2h (default 1h, at most 24h)"`
	ViewOnly bool   `json:"view_only,omitempty" jsonschema:"start: screen only, no input, for the browser and the agent alike"`
	Label    string `json:"label,omitempty" jsonschema:"start: a name shown in loupe sessions"`
	NoAgent  bool   `json:"no_agent,omitempty" jsonschema:"start: mint no token for a remote agent"`
}

// mcpShareStatus is what status and stop answer: no link and no token,
// which start shows once.
type mcpShareStatus struct {
	Running   bool      `json:"running"`
	ID        string    `json:"id,omitempty"`
	Target    string    `json:"target,omitempty"`
	Perm      string    `json:"perm,omitempty"`
	Label     string    `json:"label,omitempty"`
	NotAfter  time.Time `json:"notAfter,omitzero"`
	PublicURL string    `json:"publicUrl,omitempty"`
	Streams   int64     `json:"streams"`
	Ended     string    `json:"ended,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// mcpShareStarted is start's answer: the one time the link and the agent
// token are shown.
type mcpShareStarted struct {
	ID        string    `json:"id"`
	Target    string    `json:"target"`
	Perm      string    `json:"perm"`
	Label     string    `json:"label,omitempty"`
	NotAfter  time.Time `json:"notAfter"`
	Link      string    `json:"link"`
	PublicURL string    `json:"publicUrl"`
	Agent     *struct {
		Token string `json:"token"`
		Setup string `json:"setup"`
	} `json:"agent,omitempty"`
	Note string `json:"note"`
}

// register adds the share tool to s.
func (m *mcpShare) register(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "share",
		Description: "Share one device through a public Cloudflare quick-tunnel link until a deadline. start returns a one-use browser link and, unless no_agent, a remote agent's token and setup (shown once); " +
			"status and stop take no other fields. Default 1h with input; view_only for screen only. Only start when the person asks to share: anyone with the link sees the device. It ends on stop, at its deadline, or when loupe mcp exits.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpShareIn) (*mcp.CallToolResult, any, error) {
		var v any
		var err error
		// failed marks a stop whose teardown went wrong: the answer still
		// carries the status, as an error, so it never reads as a clean stop.
		failed := false
		switch in.Action {
		case "start":
			v, err = m.start(ctx, in)
		case "status":
			v = m.status()
		case "stop":
			st := m.stop()
			v, failed = st, st.Error != ""
		default:
			err = fmt.Errorf("action %q: want start, status or stop", in.Action)
		}
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{IsError: failed, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
	})
}

func (m *mcpShare) start(callCtx context.Context, in mcpShareIn) (any, error) {
	var ttl time.Duration
	if in.For != "" {
		d, err := time.ParseDuration(in.For)
		if err != nil {
			return nil, fmt.Errorf("for %q: want a duration such as 30m or 2h", in.For)
		}
		ttl = d
	}
	ttl, err := checkShareTTL(ttl)
	if err != nil {
		return nil, fmt.Errorf("for: want whole seconds from 1s to 24h")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("loupe mcp is exiting")
	}
	if m.starting || (m.rs != nil && !isDone(m.rs)) {
		id := ""
		if m.rs != nil {
			id = m.rs.Details.ID
		}
		m.mu.Unlock()
		if id == "" {
			return nil, errors.New("a share is already starting")
		}
		return nil, fmt.Errorf("share %s is running; stop it first (one share per loupe mcp)", id)
	}
	m.starting = true
	m.stopStart = false
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.starting = false
		m.cancelStart = nil
		m.started.Broadcast()
		m.mu.Unlock()
	}()

	tcfg := tunnel.Config{Logf: func(format string, a ...any) {
		// Stdout is the protocol.
		fmt.Fprintf(os.Stderr, "loupe mcp: share: "+format+"\n", a...)
	}}
	shareTunnelDefaults(&tcfg)
	// The share watches shareCtx for its whole life, so it is the
	// process's, not the call's. But a start the client gives up on (the
	// connection closed, the call was cancelled) is aborted: the SDK waits
	// for this handler before Run returns, so Close cannot reach it.
	shareCtx, cancelShare := context.WithCancel(m.ctx)
	m.mu.Lock()
	m.cancelStart = cancelShare
	if m.stopStart {
		cancelShare() // stop came before the start could be cancelled
	}
	m.mu.Unlock()
	abort := context.AfterFunc(callCtx, cancelShare)
	rs, err := startShare(shareCtx, shareOptions{
		Server: m.server, Token: m.token, Target: in.Target, ViewOnly: in.ViewOnly,
		TTL: ttl, Label: in.Label, NoAgent: in.NoAgent, Tunnel: tcfg,
	})
	aborted := !abort()
	if err == nil && aborted {
		// The call ended as the share came up: nobody holds the link.
		rs.Stop()
		err = errors.New("share start cancelled")
	}
	if err != nil {
		cancelShare()
		m.mu.Lock()
		stopped := m.stopStart
		m.mu.Unlock()
		if stopped {
			return nil, errors.New("share stopped while it was starting")
		}
		var choice *targetChoiceError
		if errors.As(err, &choice) && len(choice.Targets) > 0 {
			return nil, fmt.Errorf("%s (pass target)", choice.Error())
		}
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		// Close ran while the tunnel came up: nothing may outlive it.
		m.mu.Unlock()
		rs.Stop()
		cancelShare()
		return nil, errors.New("loupe mcp is exiting")
	}
	if m.stopStart {
		// stop ran while the tunnel came up. Keep the ended share so status
		// reports it, but never hand out its link.
		m.mu.Unlock()
		rs.Stop()
		cancelShare()
		m.mu.Lock()
		if m.cancelShare != nil {
			m.cancelShare()
		}
		m.rs, m.cancelShare = rs, nil
		m.mu.Unlock()
		return nil, errors.New("share stopped while it was starting")
	}
	if m.cancelShare != nil {
		m.cancelShare() // the share before this one, already ended
	}
	m.rs, m.cancelShare = rs, cancelShare
	m.mu.Unlock()

	d := rs.Details
	out := mcpShareStarted{
		ID: d.ID, Target: d.Target, Perm: d.Perm, Label: d.Label, NotAfter: d.NotAfter,
		Link: d.Link, PublicURL: d.PublicURL,
		Note: "The link opens once, in one browser. Give the person the link and, for a remote agent, the agent setup; neither is shown again. stop ends it for everyone.",
	}
	if d.AgentToken != "" {
		out.Agent = &struct {
			Token string `json:"token"`
			Setup string `json:"setup"`
		}{
			Token: d.AgentToken,
			Setup: fmt.Sprintf("export LOUPE_TOKEN=%s\nloupe mcp -url %s -target %s\ncurl -H \"Authorization: Bearer $LOUPE_TOKEN\" \"%s/api/ui?target=%s\"",
				d.AgentToken, d.PublicURL, d.Target, d.PublicURL, url.QueryEscape(d.Target)),
		}
	}
	return out, nil
}

func (m *mcpShare) status() mcpShareStatus {
	m.mu.Lock()
	rs := m.rs
	m.mu.Unlock()
	if rs == nil {
		return mcpShareStatus{}
	}
	d := rs.Details
	st := mcpShareStatus{
		Running: !isDone(rs), ID: d.ID, Target: d.Target, Perm: d.Perm, Label: d.Label,
		NotAfter: d.NotAfter, PublicURL: d.PublicURL,
	}
	if st.Running {
		st.Streams = rs.Streams()
	} else {
		st.Ended = rs.Reason()
		if err := rs.Err(); err != nil {
			st.Error = err.Error()
		}
	}
	return st
}

// stop ends the running share. A start still in flight is cancelled and
// waited for first, so stop never answers before that start has given up
// and a stopped share is never published after it.
func (m *mcpShare) stop() mcpShareStatus {
	m.mu.Lock()
	pending, prev := m.starting, m.rs
	if pending {
		m.stopStart = true
		if m.cancelStart != nil {
			m.cancelStart()
		}
		for m.starting {
			m.started.Wait()
		}
	}
	rs := m.rs
	m.mu.Unlock()
	if pending && rs == prev {
		// The start gave up before it had a share to keep.
		return mcpShareStatus{Ended: "stopped"}
	}
	if rs == nil {
		return mcpShareStatus{}
	}
	rs.Stop()
	return m.status()
}

// Close ends a running share and waits for its teardown: the server revokes
// it, its streams get shareEnded, and cloudflared stops. A start still in
// flight is aborted and waited for, and no start succeeds after.
func (m *mcpShare) Close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	for m.starting {
		m.started.Wait()
	}
	rs, cancelShare := m.rs, m.cancelShare
	m.mu.Unlock()
	if rs != nil {
		rs.Stop()
	}
	if cancelShare != nil {
		cancelShare()
	}
}

func isDone(rs *runningShare) bool {
	select {
	case <-rs.Done():
		return true
	default:
		return false
	}
}
