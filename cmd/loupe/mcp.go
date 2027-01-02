package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/autostart"
	"github.com/bmcreations/loupe/internal/mcpserver"
	"github.com/bmcreations/loupe/internal/pairing"
	scrcpyserver "github.com/bmcreations/loupe/internal/scrcpy/server"
)

type mcpFlags struct {
	addr    string
	token   string
	agent   string
	target  string
	edit    bool
	session string
	share   bool
}

func parseMCPFlags(args []string) (mcpFlags, error) {
	fs := flag.NewFlagSet("loupe mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var f mcpFlags
	fs.StringVar(&f.addr, "url", mcpURL(), "the loupe server to drive (default: LOUPE_URL, then https://localhost:18456)")
	fs.StringVar(&f.token, "token", "", "shared token (default: LOUPE_TOKEN, then the server's token file)")
	fs.StringVar(&f.agent, "agent", "claude", "name sent as X-Loupe-Agent, shown on the viewer's banner and in claims")
	fs.StringVar(&f.target, "target", os.Getenv("LOUPE_TARGET"), "the target a device tool drives when its call names none (default: LOUPE_TARGET, else the one running device)")
	fs.BoolVar(&f.edit, "edit", false, "add the edit_source tool, which changes files under the working directory without a Read first, and quote the lines around a flag's likely source so the model can edit from the message")
	fs.StringVar(&f.session, "session", mcpSession(), "X-Loupe-Session on every call, so the tools act under the claim the agent holds over HTTP with the same session (default: LOUPE_SESSION, then CLAUDE_CODE_SESSION_ID, else a new one per process)")
	// Off by default: a share publishes a device on a public link, so an
	// agent gets the tool only when the person who set it up says so.
	fs.BoolVar(&f.share, "share", false, "add the share tool, which starts, reports and stops one public share link (the same as `loupe share`); the share ends when this process exits")
	if err := fs.Parse(args); err != nil {
		return mcpFlags{}, err
	}
	return f, nil
}

// runMCP is `loupe mcp`: an MCP server on stdin and stdout that drives a
// running loupe server through its HTTP API. Stdout is the protocol, so
// nothing else may print there; everything else goes to stderr.
func runMCP(args []string) int {
	f, err := parseMCPFlags(args)
	if err != nil {
		return 2
	}
	logger := log.New(os.Stderr, "loupe mcp: ", 0)

	// SIGHUP too: an agent in a terminal that closes, or a tmux pane that is
	// killed or respawned, takes this process down with that hangup, and Go's
	// default for it exits without releasing a claim.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	c, err := f.client(ctx, nil, logger)
	if err != nil {
		logger.Print(err)
		return 1
	}
	c.Log = logger
	var share *mcpShare
	if sc := c.Scope(); sc != nil {
		if sc.Target != "" && f.target != "" && f.target != sc.Target {
			logger.Printf("this token is scoped to %s; -target %s is ignored", sc.Target, f.target)
		}
		if f.share {
			logger.Print("-share is ignored: a scoped token cannot start a share")
		}
	} else if f.share {
		share = newMCPShare(ctx, f.addr, f.token)
		c.AddServerTools(share.register)
	}

	err = mcpserver.Run(ctx, c, &mcp.StdioTransport{})
	// Run returns on stdin EOF without a signal, so the share is ended here
	// rather than by ctx: the tunnel and the server-side share go with this
	// process either way.
	if share != nil {
		share.Close()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Print(err)
		return 1
	}
	return 0
}

// Owners can list tools while the daemon is down, including on machines
// without a starter. A session token still needs a verified scope at startup.
func (f *mcpFlags) client(ctx context.Context, starters []autostart.Starter, logger *log.Logger) (*mcpserver.Client, error) {
	addr, token, err := clientEndpoint(ctx, f.addr, f.token, starters, nil)
	offline := errors.Is(err, autostart.ErrUnavailable)
	if offline {
		addr = f.addr
		var tokenErr error
		token, tokenErr = mcpToken(f.token)
		if tokenErr != nil || strings.HasPrefix(token, pairing.SessionPrefix) {
			return nil, err
		}
		logger.Printf("%v; serving tools offline", err)
	} else if err != nil {
		return nil, err
	}
	f.addr, f.token = addr, token
	c, err := mcpserver.NewClient(f.addr, f.token, f.agent)
	if err != nil {
		return nil, err
	}
	if f.session != "" {
		c.SetSharedSession(f.session)
	}
	c.SetDefaultTarget(f.target)
	if f.edit {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		c.SetEditRoot(wd)
	}

	if offline {
		c.RequireProbe()
		return c, nil
	}

	// A share's token carries its scope: one target, view or control, until
	// a deadline. Read it before serving, so the tool list is cut to what
	// the server would allow and the target is the shared one.
	lctx, lcancel := context.WithTimeout(ctx, 15*time.Second)
	defer lcancel()
	if err := c.LoadScope(lctx); err != nil {
		return nil, err
	}
	return c, nil
}

// mcpURL is -url's default: LOUPE_URL, as `loupe <command>` and `loupe ext`
// read it, then the local server.
func mcpURL() string {
	if u := os.Getenv("LOUPE_URL"); u != "" {
		return u
	}
	return autostart.DefaultURL
}

// mcpSession is -session's default: LOUPE_SESSION, then the session ID that
// Claude Code sets in its MCP servers' environment, which is the ID such an
// agent sends as its own X-Loupe-Session.
func mcpSession() string {
	if s := os.Getenv("LOUPE_SESSION"); s != "" {
		return s
	}
	return os.Getenv("CLAUDE_CODE_SESSION_ID")
}

// mcpToken reads the token the way the server does, except that it never
// makes one: a token this process invented would match no server.
func mcpToken(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if env := os.Getenv("LOUPE_TOKEN"); env != "" {
		return env, nil
	}
	path := filepath.Join(scrcpyserver.DefaultDir(), tokenFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("no token: pass -token, set LOUPE_TOKEN, or run the server once to write %s", path)
	}
	return strings.TrimSpace(string(b)), nil
}
