package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/tunnel"
	qrcode "github.com/skip2/go-qrcode"
)

const (
	shareDefaultTTL = time.Hour
	shareMaxTTL     = 24 * time.Hour
	// sharePollEvery is how often a running share asks the server whether it
	// is still live, so `loupe sessions revoke` or the web UI ends it here.
	sharePollEvery = 2 * time.Second
	// shareCloseBy bounds how long teardown leaves streams open, from the
	// moment it starts, whatever the server does: long enough for a prompt
	// revoke's shareEnded (the server writes it at once and cuts a stream
	// that stops reading after 1s), short enough to keep the 2s promise.
	shareCloseBy = 1500 * time.Millisecond
	// shareTunnelFlush is how long cloudflared runs on after the listener's
	// last stream closed. The listener counts a stream gone once it has
	// handed the last bytes to cloudflared, which may not have sent them on
	// to the viewer yet; stopping it then loses shareEnded. It never runs
	// past shareCloseBy.
	shareTunnelFlush = 250 * time.Millisecond
	// shareRevokeWait bounds the revoke itself. Past it the listener and
	// tunnel are already gone, and the person is told how to revoke.
	shareRevokeWait = 5 * time.Second
)

// shareOptions is what startShare needs. The MCP lane fills it the same way
// runShare does.
type shareOptions struct {
	// Server is the loupe server, a loopback URL; Token is the master token
	// flag value (empty: LOUPE_TOKEN, then the token file).
	Server string
	Token  string
	// Target is the one target to share; empty picks the only local one.
	Target string
	// ViewOnly shares the screen without input.
	ViewOnly bool
	// TTL is how long the share lasts, 1s to 24h; 0 is an hour.
	TTL   time.Duration
	Label string
	// NoAgent skips minting the remote agent's bearer token.
	NoAgent bool
	// Tunnel is the template for the tunnel; Origin and Deny are set here.
	Tunnel tunnel.Config
	// PollEvery overrides sharePollEvery, for tests.
	PollEvery time.Duration
}

// shareDetails is what a started share hands back: everything a caller
// prints or returns to a person. AgentToken is the share's own scoped
// session token, never the master token.
type shareDetails struct {
	ID           string    `json:"id"`
	Target       string    `json:"target"`
	Perm         string    `json:"perm"`
	Label        string    `json:"label,omitempty"`
	NotAfter     time.Time `json:"notAfter"`
	PublicURL    string    `json:"publicUrl"`
	Link         string    `json:"link"`
	AgentSession string    `json:"agentSession,omitempty"`
	AgentToken   string    `json:"agentToken,omitempty"`
}

// runningShare is a share that is live: its owner connection, its
// listener, its tunnel, and the watcher that ends it. Stop, the deadline, a
// revoke seen by the poll or the owner connection, losing the server, the
// tunnel dying and the listener failing all end it through one teardown,
// which revokes the share on the server first.
type runningShare struct {
	Details shareDetails

	admin *adminClient
	hold  *shareHold
	ln    *shareListener
	tun   *tunnel.Tunnel
	// cancelTun ends the tunnel's context once teardown has closed it.
	cancelTun context.CancelFunc
	// pollCtx carries the status polls; teardown cancels it first, so a
	// slow server never holds up Ctrl-C.
	pollCtx    context.Context
	pollCancel context.CancelFunc

	once   sync.Once
	done   chan struct{}
	mu     sync.Mutex
	reason string
	err    error
	// teardownErr is a revoke teardown could not confirm.
	teardownErr error
}

// targetChoiceError carries the targets a caller may pick from: none was
// named and zero or several are up, or the named one is not among them.
type targetChoiceError struct {
	Named   string
	Targets []string
}

func (e *targetChoiceError) Error() string {
	if e.Named != "" {
		if len(e.Targets) == 0 {
			return fmt.Sprintf("%q is not an available target on this server, and none is up", e.Named)
		}
		return fmt.Sprintf("%q is not an available target on this server; pick one: %s", e.Named, strings.Join(e.Targets, ", "))
	}
	if len(e.Targets) == 0 {
		return "no target to share; start a device or simulator first"
	}
	return "more than one target; name one: " + strings.Join(e.Targets, ", ")
}

// shareableTargets are the rows a share may name: this server's own,
// available ones. A peer's row belongs to another server, which a tunnel
// here must not reach.
func shareableTargets(rows []httpapi.TargetInfo) []string {
	var ids []string
	for _, t := range rows {
		// A stopped AVD (BootsOnOpen) would boot for whoever opens the
		// link; sharing one is a deliberate boot first, not a side effect.
		if t.Server != "" || !t.Available || t.BootsOnOpen || t.ID == "" {
			continue
		}
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	return ids
}

// pickShareTarget is the target selection: the named one when it is among
// this server's available targets, or else the only shareable one. A typo,
// a peer's target or one that is down is a *targetChoiceError, before any
// tunnel starts.
func pickShareTarget(named string, rows []httpapi.TargetInfo) (string, error) {
	ids := shareableTargets(rows)
	if named != "" {
		for _, id := range ids {
			if id == named {
				return named, nil
			}
		}
		return "", &targetChoiceError{Named: named, Targets: ids}
	}
	if len(ids) != 1 {
		return "", &targetChoiceError{Targets: ids}
	}
	return ids[0], nil
}

// checkShareTTL holds -for to 1s..24h in whole seconds; 0 is the default.
func checkShareTTL(d time.Duration) (time.Duration, error) {
	if d == 0 {
		return shareDefaultTTL, nil
	}
	if d < time.Second || d > shareMaxTTL || d%time.Second != 0 {
		return 0, fmt.Errorf("-for %s: want whole seconds from 1s to 24h", d)
	}
	return d, nil
}

// shareLink is the link a person opens: the public host, /share, and the
// one-use code in the fragment, which no server or tunnel log ever sees.
func shareLink(publicURL, code string) string {
	return publicURL + "/share#code=" + url.QueryEscape(code)
}

// startShare starts a share and returns once it is reachable: the listener
// is up, the tunnel answers through Cloudflare, and the server has minted
// the share. On error nothing is left running and no share stays live.
// ctx bounds the share's whole life.
func startShare(ctx context.Context, opts shareOptions) (*runningShare, error) {
	ttl, err := checkShareTTL(opts.TTL)
	if err != nil {
		return nil, err
	}
	admin, err := newAdminClient(opts.Server, opts.Token)
	if err != nil {
		return nil, err
	}
	if !admin.loopback() {
		return nil, fmt.Errorf("server url %q: share from the Mac the server runs on", opts.Server)
	}
	var rows []httpapi.TargetInfo
	if err := admin.do(http.MethodGet, "/api/targets?local=1", nil, &rows); err != nil {
		return nil, err
	}
	target, err := pickShareTarget(opts.Target, rows)
	if err != nil {
		return nil, err
	}

	// The upstream is the base the first answer settled on (https, or http
	// for an -insecure-http server).
	ln, err := newShareListener(admin.base)
	if err != nil {
		return nil, err
	}
	tcfg := opts.Tunnel
	tcfg.Origin = ln.Origin()
	tcfg.Deny = append(append([]string(nil), tcfg.Deny...), admin.base.Host)
	if tcfg.HealthPath == "" {
		tcfg.HealthPath = "/healthz"
	}
	// ctx aborts the start, but the running tunnel must outlive it: Ctrl-C
	// cancels ctx, and teardown has to revoke and let streams receive
	// shareEnded before cloudflared stops, not after.
	tunCtx, cancelTun := context.WithCancel(context.Background())
	stopAbort := context.AfterFunc(ctx, cancelTun)
	tun, err := tunnel.Start(tunCtx, tcfg)
	stopAbort()
	if err != nil {
		cancelTun()
		_ = ln.Close()
		return nil, err
	}

	perm := pairing.PermControl
	if opts.ViewOnly {
		perm = pairing.PermView
	}
	created, hold, err := openShareHold(ctx, admin, httpapi.ShareRequest{
		Target: target, Perm: perm, TTLSeconds: int(ttl / time.Second), Label: opts.Label, Agent: !opts.NoAgent,
	})
	if err != nil {
		_ = tun.Close()
		cancelTun()
		_ = ln.Close()
		return nil, err
	}
	ln.Bind(created.ID, created.Target)

	pollCtx, pollCancel := context.WithCancel(ctx)
	rs := &runningShare{
		admin: admin, hold: hold, ln: ln, tun: tun, cancelTun: cancelTun, done: make(chan struct{}),
		pollCtx: pollCtx, pollCancel: pollCancel,
		Details: shareDetails{
			ID: created.ID, Target: created.Target, Perm: created.Perm, Label: created.Label,
			NotAfter: created.NotAfter, PublicURL: tun.URL, Link: shareLink(tun.URL, created.Code),
			AgentSession: created.AgentSession, AgentToken: created.AgentToken,
		},
	}
	poll := opts.PollEvery
	if poll <= 0 {
		poll = sharePollEvery
	}
	go rs.watch(ctx, poll)
	return rs, nil
}

// Done is closed once the share has ended and everything is torn down.
func (rs *runningShare) Done() <-chan struct{} { return rs.done }

// Reason says why it ended: stopped, expired, revoked, server (the owner
// connection was lost), tunnel or listener.
func (rs *runningShare) Reason() string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.reason
}

// Err is the failure that ended the share, and a revoke teardown could not
// confirm; nil for a deliberate end that the server confirmed.
func (rs *runningShare) Err() error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return errors.Join(rs.err, rs.teardownErr)
}

// Streams is how many /ws streams the listener holds open now.
func (rs *runningShare) Streams() int64 { return rs.ln.Streams() }

// Stop ends the share and waits for the teardown.
func (rs *runningShare) Stop() {
	rs.end("stopped", nil)
	<-rs.done
}

func (rs *runningShare) watch(ctx context.Context, poll time.Duration) {
	deadline := time.NewTimer(time.Until(rs.Details.NotAfter))
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	// The poll runs beside the loop, one at a time, so Ctrl-C, the deadline
	// and the tunnel are seen at once even while the server is slow.
	polled := make(chan bool, 1)
	inFlight := false
	for {
		select {
		case <-rs.done:
			return
		case <-ctx.Done():
			rs.end("stopped", nil)
			return
		case <-deadline.C:
			rs.end("expired", nil)
			return
		case <-rs.tun.Done():
			rs.end("tunnel", fmt.Errorf("the tunnel ended: %v", rs.tun.Err()))
			return
		case err := <-rs.ln.Served():
			rs.end("listener", fmt.Errorf("the share listener stopped: %v", err))
			return
		case <-rs.hold.Done():
			rs.end(holdEnd(rs.hold))
			return
		case <-tick.C:
			if !inFlight {
				inFlight = true
				go func() {
					live, known := rs.live(rs.pollCtx)
					polled <- known && !live
				}()
			}
		case gone := <-polled:
			inFlight = false
			if gone {
				rs.end("revoked", nil)
				return
			}
		}
	}
}

// live asks the server whether the share is still live. known is false when
// the server did not answer, which is not taken as a revoke.
func (rs *runningShare) live(ctx context.Context) (live, known bool) {
	var shares []httpapi.ShareInfo
	if err := rs.admin.doCtx(ctx, http.MethodGet, "/api/shares", nil, &shares); err != nil {
		return false, false
	}
	for _, s := range shares {
		if s.ID == rs.Details.ID {
			return s.Live, true
		}
	}
	return false, true
}

// end is the one teardown: revoke on the server, so every browser and agent
// session of the share ends and its streams get MsgEnded; then close the
// listener and every connection through it; then stop cloudflared, up to
// shareTunnelFlush later when the streams closed by themselves. The revoke is the DELETE and closing the owner connection, either of which
// ends the share on the server, so a DELETE that stalls still ends it. The
// streams are closed within shareCloseBy however slow the server is; the
// DELETE goes on beside that, up to shareRevokeWait. A revoke neither the
// DELETE nor a status read confirms is teardownErr.
func (rs *runningShare) end(reason string, err error) {
	rs.once.Do(func() {
		rs.mu.Lock()
		rs.reason, rs.err = reason, err
		rs.mu.Unlock()
		rs.pollCancel()
		closeBy := time.NewTimer(shareCloseBy)
		defer closeBy.Stop()

		rctx, rcancel := context.WithTimeout(context.Background(), shareRevokeWait)
		defer rcancel()
		revoked := make(chan error, 1)
		go func() {
			var out httpapi.RevokeResponse
			revoked <- rs.admin.doCtx(rctx, http.MethodDelete, "/api/shares/"+url.PathEscape(rs.Details.ID), nil, &out)
		}()
		rs.hold.close()

		// The server already ended a revoked or expired share's streams;
		// otherwise they get shareEnded once the revoke lands. Give them
		// until closeBy to receive it, and cut them off at once when the
		// revoke failed and the server may still hold the share live.
		serverEnded := reason == "revoked" || reason == "expired"
		var rerr error
		answered, drained := false, false
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
	drain:
		for {
			if (serverEnded || (answered && rerr == nil)) && rs.ln.Streams() == 0 {
				drained = true
				break
			}
			if answered && rerr != nil && !serverEnded {
				// Closing the owner connection may have ended the streams
				// anyway.
				drained = rs.ln.Streams() == 0
				break
			}
			select {
			case rerr = <-revoked:
				answered = true
			case <-tick.C:
			case <-closeBy.C:
				break drain
			}
		}
		_ = rs.ln.Close()
		if drained {
			select {
			case <-time.After(shareTunnelFlush):
			case <-closeBy.C:
			}
		}
		_ = rs.tun.Close()
		rs.cancelTun()
		if !answered {
			rerr = <-revoked
		}
		if rerr != nil && !serverEnded && !rs.confirmRevoked(rerr) {
			rs.mu.Lock()
			rs.teardownErr = fmt.Errorf("could not confirm share %s was revoked (%v); run `loupe sessions revoke %s`", rs.Details.ID, rerr, rs.Details.ID)
			rs.mu.Unlock()
		}
		close(rs.done)
	})
}

// shareTunnelDefaults lets a test point the tunnel at a fake edge; it does
// nothing in a release build.
var shareTunnelDefaults = func(*tunnel.Config) {}

// runShare is `loupe share`: share one target through a Cloudflare quick
// tunnel until Ctrl-C, the deadline, or a revoke.
func runShare(args []string) int {
	if len(args) > 0 && args[0] == "stop" {
		return runShareStop(args[1:])
	}
	fs := flag.NewFlagSet("loupe share", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		addr     = fs.String("url", "https://localhost:18456", "the loupe server")
		token    = fs.String("token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
		forF     = fs.Duration("for", shareDefaultTTL, "how long the share lasts, up to 24h")
		viewOnly = fs.Bool("view-only", false, "share the screen without input")
		label    = fs.String("label", "", "a name for the share, shown in `loupe sessions`")
		pngF     = fs.String("png", "", "also write the link's QR code to this PNG file")
		noAgent  = fs.Bool("no-agent", false, "do not mint a token for a remote agent")
	)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: loupe share [target] [-for 1h] [-view-only] [-label name] [-png file] [-no-agent]\n       loupe share stop [shr_id]")
		fs.PrintDefaults()
	}
	// Flags may come before or after the target: flag stops at the first
	// word, so parse, take the target, and parse what follows.
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var target string
	if rest := fs.Args(); len(rest) > 0 {
		target = rest[0]
		if err := fs.Parse(rest[1:]); err != nil {
			return 2
		}
		if len(fs.Args()) > 0 {
			fs.Usage()
			return 2
		}
	}
	ttl, err := checkShareTTL(*forF)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe share:", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	tcfg := tunnel.Config{Logf: func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "loupe share: "+format+"\n", a...)
	}}
	shareTunnelDefaults(&tcfg)
	rs, err := startShare(ctx, shareOptions{
		Server: *addr, Token: *token, Target: target, ViewOnly: *viewOnly,
		TTL: ttl, Label: *label, NoAgent: *noAgent, Tunnel: tcfg,
	})
	var choice *targetChoiceError
	switch {
	case errors.As(err, &choice):
		fmt.Fprintln(os.Stderr, "loupe share:", choice.Error())
		for _, id := range choice.Targets {
			fmt.Fprintf(os.Stderr, "  loupe share %s\n", id)
		}
		return 2
	case err != nil:
		fmt.Fprintln(os.Stderr, "loupe share:", err)
		return 1
	}
	if err := printShare(os.Stdout, rs.Details, *pngF); err != nil {
		fmt.Fprintln(os.Stderr, "loupe share:", err)
	}
	<-rs.Done()
	err = rs.Err()
	switch rs.Reason() {
	case "expired":
		fmt.Fprintf(os.Stderr, "share %s ended: its time is up\n", rs.Details.ID)
	case "revoked":
		fmt.Fprintf(os.Stderr, "share %s ended: revoked\n", rs.Details.ID)
	case "stopped":
		fmt.Fprintf(os.Stderr, "share %s ended\n", rs.Details.ID)
	default:
		fmt.Fprintf(os.Stderr, "share %s ended: %v\n", rs.Details.ID, err)
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe share:", err)
		return 1
	}
	return 0
}

// printShare prints the share for the person running it: the link and its
// QR, the remote agent's setup when there is a token, and how to end it.
func printShare(w io.Writer, d shareDetails, png string) error {
	label := ""
	if d.Label != "" {
		label = fmt.Sprintf("  %q", d.Label)
	}
	left := time.Until(d.NotAfter).Round(time.Minute)
	if left < time.Minute {
		left = time.Until(d.NotAfter).Round(time.Second)
	}
	fmt.Fprintf(w, "sharing  %s%s  %s  %s  until %s (%s)\n", d.ID, label, d.Target, d.Perm, d.NotAfter.Local().Format("15:04"), left)
	fmt.Fprintf(w, "link:    %s\n", d.Link)
	if qr, err := bannerQR(d.Link); err == nil {
		fmt.Fprint(w, qr)
	}
	var perr error
	if png != "" {
		if err := qrcode.WriteFile(d.Link, qrcode.Medium, 512, png); err != nil {
			perr = fmt.Errorf("writing the QR: %w", err)
		} else {
			fmt.Fprintf(w, "qr:      %s\n", png)
		}
	}
	if d.AgentToken != "" {
		fmt.Fprintf(w, "agent:   export LOUPE_TOKEN=%s        # shown once\n", d.AgentToken)
		fmt.Fprintf(w, "         loupe mcp -url %s -target %s\n", d.PublicURL, d.Target)
		fmt.Fprintf(w, "         curl -H \"Authorization: Bearer $LOUPE_TOKEN\" \"%s/api/ui?target=%s\"\n", d.PublicURL, url.QueryEscape(d.Target))
	}
	fmt.Fprintf(w, "revoke:  Ctrl-C, or loupe share stop %s\n", d.ID)
	return perr
}

// runShareStop is `loupe share stop [shr_id]`: revoke the named share, or
// the only live one.
func runShareStop(args []string) int {
	fs := flag.NewFlagSet("loupe share stop", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		addr  = fs.String("url", "https://localhost:18456", "the loupe server")
		token = fs.String("token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "usage: loupe share stop [shr_id]")
		return 2
	}
	c, err := newAdminClient(*addr, *token)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe share stop:", err)
		return 1
	}
	id := fs.Arg(0)
	if id == "" {
		var shares []httpapi.ShareInfo
		if err := c.do(http.MethodGet, "/api/shares", nil, &shares); err != nil {
			fmt.Fprintln(os.Stderr, "loupe share stop:", err)
			return 1
		}
		var live []httpapi.ShareInfo
		for _, s := range shares {
			if s.Live {
				live = append(live, s)
			}
		}
		switch len(live) {
		case 0:
			fmt.Println("no live shares")
			return 0
		case 1:
			id = live[0].ID
		default:
			fmt.Fprintln(os.Stderr, "loupe share stop: more than one live share; name one:")
			tw := tabwriter.NewWriter(os.Stderr, 0, 0, 2, ' ', 0)
			for _, s := range live {
				fmt.Fprintf(tw, "  loupe share stop %s\t%s\t%s\t%s\n", s.ID, s.Target, s.Perm, dash(s.Label))
			}
			_ = tw.Flush()
			return 2
		}
	}
	if !strings.HasPrefix(id, pairing.SharePrefix) {
		fmt.Fprintf(os.Stderr, "loupe share stop: %q is not a share id (%s…)\n", id, pairing.SharePrefix)
		return 2
	}
	var out httpapi.RevokeResponse
	if err := c.do(http.MethodDelete, "/api/shares/"+url.PathEscape(id), nil, &out); err != nil {
		fmt.Fprintln(os.Stderr, "loupe share stop:", err)
		return 1
	}
	if len(out.Revoked) == 0 {
		fmt.Printf("%s was already ended\n", id)
		return 0
	}
	fmt.Printf("revoked %s\n", strings.Join(out.Revoked, ", "))
	return 0
}
