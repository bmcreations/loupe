// Package mcpserver is `loupe mcp`: a Model Context Protocol server over
// stdio that turns a running loupe server's HTTP API into tools. It holds no
// device logic of its own. Every tool is one or two requests to /api/*, so an
// agent gets schemas and discovery over what curl already reaches, and
// nothing from simcap or internal/target is reachable through it that the
// HTTP API does not already serve.
package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/autostart"
	"github.com/bmcreations/loupe/internal/httpapi"
)

// Client is the HTTP side: one loupe server, one token, and the claims this
// process holds.
type Client struct {
	base  *url.URL
	token string
	agent string
	// defaultTarget is -target: what a device tool drives when the call names none.
	defaultTarget string
	session       string
	// cwd, when set, goes to extensions as X-Loupe-Cwd (SetCwd).
	cwd  string
	http *http.Client
	// noFollow is http that hands back a redirect instead of following it,
	// for call_extension: an extension's Location that starts with / names a
	// path on loupe, outside /api/ext/{name}/.
	noFollow *http.Client
	// editRoot, when set, turns on edit_source for files under it (SetEditRoot).
	editRoot string
	// noPush keeps Run from pushing flags, for tests that count requests,
	// and for a share's token, which cannot read flags.
	noPush bool
	// scope is the share scope LoadScope read; nil for an unscoped token.
	scope *httpapi.ScopeInfo
	// extraTools are registered by NewServer on an unscoped server
	// (AddServerTools).
	extraTools []func(*mcp.Server)

	// onlyTool, when set, is the one tool NewServer registers (SetOnlyTool).
	onlyTool string
	// imageSink, when set, takes an image's bytes instead of the tool result
	// (SetImageSink).
	imageSink func([]byte)

	// shared is set by SetSharedSession: the session is the agent's own, so it
	// may already hold a claim this process did not take.
	shared bool
	// claimWaitMax caps the claim tool's wait (SetClaimWaitMax).
	claimWaitMax time.Duration
	// Log, when set, takes what a tool records about its own timing. `loupe
	// mcp` sets it to stderr; stdout is the protocol.
	Log *log.Logger

	probeMu    sync.Mutex
	needsProbe bool

	viewMu   sync.Mutex
	viewCode httpapi.PairingResponse

	mu       sync.Mutex
	viewHost string // certificate name for a TLS listener reached over loopback
	// claims has every target this process holds a claim on, and whether it
	// took that claim, which is what ReleaseAll gives back.
	claims map[string]bool
	// closing is set by ReleaseAll, after which no claim is taken.
	closing bool
}

// NewClient builds a client for the server at rawURL. TLS is verified unless
// the host is loopback: the launchd server's certificate names its ts.net
// host only, so https://localhost would never verify, and skipping the check
// anywhere else would hand the bearer token to whatever answered.
func NewClient(rawURL, token, agent string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(rawURL, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("server url: want https:// or http:// without credentials")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	hc := &http.Client{Transport: tr}
	noFollow := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if autostart.Loopback(u.Hostname()) {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		hc = noFollow
	}
	return &Client{
		base:         u,
		token:        token,
		agent:        agent,
		session:      newSessionID(),
		http:         hc,
		noFollow:     noFollow,
		claims:       map[string]bool{},
		claimWaitMax: time.Minute,
	}, nil
}

// AddServerTools has NewServer call add with the server it builds, so the
// process can register tools of its own, such as `loupe mcp -share`'s share
// tool. A scoped token's server never gets them.
func (c *Client) AddServerTools(add func(*mcp.Server)) {
	c.extraTools = append(c.extraTools, add)
}

// SetOnlyTool has NewServer register the named tool and no other. The CLI sets
// it, since it runs one tool and exits.
func (c *Client) SetOnlyTool(name string) { c.onlyTool = name }

// SetImageSink has a tool that answers with an image pass the bytes to sink,
// in result order, and leave the result's ImageContent empty. The CLI sets it
// so a screenshot is not base64-encoded into JSON and back inside one process.
func (c *Client) SetImageSink(sink func([]byte)) { c.imageSink = sink }

// image is a tool result's image, without its bytes when imageSink takes them.
func (c *Client) image(b []byte, mimeType string) *mcp.ImageContent {
	if c.imageSink != nil {
		c.imageSink(b)
		b = nil
	}
	return &mcp.ImageContent{Data: b, MIMEType: mimeType}
}

// UseLoopbackTransport sends requests over tr, the transport autostart.Ensure
// probed the server with, so the first one reuses the probe's connection. tr
// verifies no certificate, so a server that is not on loopback keeps the
// transport NewClient gave it.
func (c *Client) UseLoopbackTransport(tr *http.Transport) {
	if autostart.Loopback(c.base.Hostname()) {
		c.http.Transport, c.noFollow.Transport = tr, tr
	}
}

// SetClaimWaitMax sets the longest the claim tool waits in line. It is a
// minute by default, for an MCP client that gives up on a slow tool call; the
// CLI, which has no such limit, raises it to the server's hour.
func (c *Client) SetClaimWaitMax(d time.Duration) { c.claimWaitMax = d }

// PlainHTTPAnswered reports whether err is a plain-HTTP server answering an
// https:// request to a loopback host. The clients default to
// https://localhost:18456, the launchd service's TLS listener; a server run
// without a certificate answers the same port in plain HTTP, and on loopback
// nothing is lost by following it. Off loopback the error stands, since
// dropping TLS there would send the token in the clear.
func PlainHTTPAnswered(base *url.URL, err error) bool {
	return autostart.PlainHTTPAnswered(base, err)
}

// SetSession replaces the random session NewClient picks. The CLI sends a
// fixed one, or none, so that its claim outlives the process that took it:
// the next command, a new process, still holds it. With none the server keys
// claims by agent name alone.
func (c *Client) SetSession(s string) { c.session = s }

// SetCwd sends dir as X-Loupe-Cwd on every request to an extension, so one
// that works on files can resolve a relative path the way the caller's
// shell would. `loupe ext call` sets it; `loupe mcp` never does, since its
// working directory is whatever started it, not the agent's.
func (c *Client) SetCwd(dir string) { c.cwd = dir }

// SetSharedSession sends s, a session the agent also uses outside this
// process, such as its own X-Loupe-Session over HTTP. The tools then act
// under a claim the agent already holds, and ReleaseAll leaves such a claim
// for the agent to release.
func (c *Client) SetSharedSession(s string) {
	c.session, c.shared = s, s != ""
}

// newSessionID tells this process's claims apart from another session of the
// same agent on the same server.
func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// APIError is a non-2xx answer, with the server's JSON error when it sent one.
type APIError struct {
	Status int
	Body   httpapi.ErrorResponse
	Raw    string
}

func (e *APIError) Error() string {
	msg := e.Body.Error
	if msg == "" {
		msg = strings.TrimSpace(e.Raw)
	}
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d: %s", e.Status, msg)
	if e.Body.Code != "" {
		fmt.Fprintf(&b, " (code %s", e.Body.Code)
		if e.Body.RetryAfterMs > 0 {
			fmt.Fprintf(&b, ", retry after %dms", e.Body.RetryAfterMs)
		}
		if c := e.Body.Claim; c != nil {
			fmt.Fprintf(&b, ", held by %s", c.Agent)
			if n := len(c.Waiters); n > 0 {
				fmt.Fprintf(&b, ", %d waiting", n)
			}
		}
		b.WriteString(")")
	}
	// A wait that failed did not undo the launch: say so, or the retry
	// reinstalls or relaunches an app that is already running.
	if wait := failedWait([]byte(e.Raw)); wait.Stage == "ready" && wait.Launched {
		b.WriteString("\nthe app was launched and left as it is")
		if wait.Front != "" {
			fmt.Fprintf(&b, "; in front: %s", wait.Front)
		}
	}
	if e.Body.Prompt != nil {
		b.WriteString("\n" + compactPrompt(e.Body.Prompt))
	}
	return b.String()
}

// readyWait is what a launch's failed wait says about the app.
type readyWait struct {
	Stage    string `json:"stage"`
	Launched bool   `json:"launched"`
	Front    string `json:"front"`
}

// failedWait reads raw's failed wait: the body itself, or for a sequence the
// body of the step that stopped it.
func failedWait(raw []byte) readyWait {
	var seq struct {
		Failed *int                   `json:"failed"`
		Steps  []httpapi.SequenceStep `json:"steps"`
	}
	if json.Unmarshal(raw, &seq) == nil && seq.Failed != nil && *seq.Failed >= 0 && *seq.Failed < len(seq.Steps) {
		raw = seq.Steps[*seq.Failed].Body
	}
	var w readyWait
	if json.Unmarshal(raw, &w) != nil {
		return readyWait{}
	}
	return w
}

// do sends one request and returns the body of a 2xx answer, and its headers.
// Never X-Loupe-Viewer: that header makes a request the person's, which would
// walk past the human hold this process is meant to respect.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, contentType string, body io.Reader) ([]byte, http.Header, error) {
	status, h, b, err := c.send(ctx, c.http, method, path, q, contentType, body, 0)
	if err != nil {
		return nil, nil, err
	}
	if status/100 != 2 {
		e := &APIError{Status: status, Raw: string(b)}
		_ = json.Unmarshal(b, &e.Body)
		return nil, h, e
	}
	return b, h, nil
}

// send is do without the status check, through hc (c.http or c.noFollow): it
// returns whatever the server answered, so a caller that wants a 4xx's body
// and content type can have them (call_extension). A limit above 0 stops the
// read after that many bytes and closes the body, so a large or endless one
// costs no more than the limit.
func (c *Client) send(ctx context.Context, hc *http.Client, method, path string, q url.Values, contentType string, body io.Reader, limit int64) (int, http.Header, []byte, error) {
	req, err := c.request(ctx, method, path, q, contentType, body)
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		if PlainHTTPAnswered(c.base, err) {
			// A loopback server without TLS, as `brew services` runs it.
			// Every later request goes to http:// too.
			c.base.Scheme = "http"
			if body == nil {
				return c.send(ctx, hc, method, path, q, contentType, nil, limit)
			}
			if sk, ok := body.(io.Seeker); ok {
				if _, serr := sk.Seek(0, io.SeekStart); serr == nil {
					return c.send(ctx, hc, method, path, q, contentType, body, limit)
				}
			}
		}
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 && autostart.Loopback(c.base.Hostname()) {
		c.rememberViewHost(resp.TLS.PeerCertificates[0])
	}
	var r io.Reader = resp.Body
	if limit > 0 {
		r = io.LimitReader(resp.Body, limit)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, resp.Header, b, nil
}

// RequireProbe is set before serving an offline MCP client. Until a
// credential-free probe succeeds, neither flags nor tools may send the token.
func (c *Client) RequireProbe() { c.needsProbe = true }

func (c *Client) verifyEndpoint(ctx context.Context) error {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	if !c.needsProbe {
		return nil
	}
	r, err := autostart.Ensure(ctx, autostart.Options{URL: c.base.String(), ProbeOnly: true, AllowProxy: true})
	if err != nil {
		return err
	}
	base, err := url.Parse(r.URL)
	if err != nil {
		return err
	}
	c.base = base
	c.needsProbe = false
	return nil
}

// request builds a request to path on the server with this client's token,
// agent and session.
func (c *Client) request(ctx context.Context, method, path string, q url.Values, contentType string, body io.Reader) (*http.Request, error) {
	if err := c.verifyEndpoint(ctx); err != nil {
		return nil, err
	}
	u := *c.base
	u.Path = c.base.Path + path
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if sr, ok := body.(*io.SectionReader); ok {
		// A file's bytes (add_media): sent with its length, not chunked.
		// The retry in send seeks back to 0 first, so this is the whole size.
		req.ContentLength = sr.Size()
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set(httpapi.HeaderAgent, c.agent)
	if c.session != "" {
		req.Header.Set(httpapi.HeaderSession, c.session)
	}
	if c.cwd != "" && strings.HasPrefix(path, "/api/ext/") {
		req.Header.Set(httpapi.HeaderCwd, c.cwd)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	b, _, err := c.do(ctx, http.MethodGet, path, q, "", nil)
	return b, err
}

func (c *Client) postJSON(ctx context.Context, path string, q url.Values, v any) (json.RawMessage, error) {
	var body io.Reader
	ct := ""
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	b, _, err := c.do(ctx, http.MethodPost, path, q, ct, body)
	return b, err
}

// holds reports whether this process has claimed target.
// is reports whether to names this process, the way the server keys
// callers: by session when there is one, else by agent.
func (c *Client) is(to httpapi.FlagRecipient) bool {
	if to.Session != "" || c.session != "" {
		return to.Session == c.session
	}
	return to.Agent == c.agent
}

func (c *Client) holds(target string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, held := c.claims[target]
	return held
}

// sessionHolds reports whether this session holds target's claim, and ok is
// false when the claims list could not be read.
func (c *Client) sessionHolds(ctx context.Context, target string) (held, ok bool) {
	b, err := c.getJSON(ctx, "/api/claims", nil)
	if err != nil {
		return false, false
	}
	var claims []httpapi.ClaimInfo
	if json.Unmarshal(b, &claims) != nil {
		return false, false
	}
	for _, ci := range claims {
		if ci.Target == target && ci.Session == c.session {
			return true, true
		}
	}
	return false, true
}

// claim takes the target for this process before anything drives it. A claim
// already held is renewed by every call the server sees from this session, so
// it is posted once per target, and again only after the server says it has
// lapsed. A claim another agent holds, or a hands-off target, comes back as
// the server's 409 and nothing is sent to the device.
//
// With a shared session the agent can claim and release over HTTP too, so
// every driving call reads the claims list first. A claim the agent already
// held is renewed and kept as the agent's. One that is gone, released by the
// agent or by a person at a viewer, is taken again as this process's. A list
// that cannot be read keeps what was remembered; with nothing remembered the
// claim counts as this process's and goes back on exit.
func (c *Client) claim(ctx context.Context, target string) error {
	_, err := c.takeClaim(ctx, target, 0, false)
	return err
}

// takeClaim claims target, waiting up to wait in line while another agent
// holds it. asked is a claim the agent asked for with the claim tool: it is
// sent even when this process holds the claim, which renews it, and it
// answers with the claim. Otherwise a claim this process holds is not sent
// again, and the answer is nil.
func (c *Client) takeClaim(ctx context.Context, target string, wait time.Duration, asked bool) (json.RawMessage, error) {
	if wait > 0 && c.session == "" {
		return nil, errors.New("waiting for a claim needs a session, which keeps your place in line: set LOUPE_SESSION or -session")
	}
	if wait > c.claimWaitMax {
		return nil, fmt.Errorf("wait is at most %s here", c.claimWaitMax)
	}
	c.mu.Lock()
	_, held := c.claims[target]
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return nil, errClosing
	}
	// renewing is a claim this process already took and still holds, sent
	// again because the agent asked for it: it stays as it was taken.
	agents, renewing := false, held
	if c.shared {
		holds, ok := c.sessionHolds(ctx, target)
		renewing = held && (holds || !ok)
		agents = holds
	}
	if renewing && !asked {
		return nil, nil
	}
	q := url.Values{"target": {target}}
	if wait > 0 {
		q.Set("wait", wait.String())
	}
	b, err := c.postJSON(ctx, "/api/claims", q, nil)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	closing = c.closing
	if !closing && !renewing {
		c.claims[target] = !agents
	}
	c.mu.Unlock()
	if closing && agents {
		return nil, errClosing
	}
	if closing {
		// ReleaseAll ran while the claim was in flight and could not see it.
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.release(rctx, target)
		return nil, errClosing
	}
	return b, nil
}

// errClosing is a driving call that came in after ReleaseAll.
var errClosing = errors.New("loupe mcp is exiting and has given back its claims")

// drive runs fn under this process's claim on target. A claim that lapsed
// after ten idle minutes answers claimLapsed, or claimedBy once another agent
// took the target, and the server repeats claimLapsed until the holder claims
// again. Either refusal drops the remembered claim, so the next call claims.
func (c *Client) drive(ctx context.Context, target string, fn func() (json.RawMessage, error)) (json.RawMessage, error) {
	if err := c.claim(ctx, target); err != nil {
		return nil, err
	}
	b, err := fn()
	if e, ok := err.(*APIError); ok && e.Status == http.StatusConflict && (e.Body.Code == "claimedBy" || e.Body.Code == httpapi.ErrCodeClaimLapsed) {
		c.forget(target)
	}
	return b, err
}

func (c *Client) forget(target string) {
	c.mu.Lock()
	delete(c.claims, target)
	c.mu.Unlock()
}

// release gives back one claim this process holds. Never ?force=1: that is
// the person's Release in the picker, not an agent's.
func (c *Client) release(ctx context.Context, target string) error {
	_, _, err := c.do(ctx, http.MethodDelete, "/api/claims", url.Values{"target": {target}}, "", nil)
	c.forget(target)
	return err
}

// ReleaseAll gives back every claim this process took, so a device is free
// for the next agent as soon as this one exits rather than ten minutes later.
// A claim the agent held before this process drove the target stays with the
// agent. No claim is taken after it, so a driving call still in flight cannot
// leave one behind.
func (c *Client) ReleaseAll(ctx context.Context) {
	c.mu.Lock()
	c.closing = true
	var ts []string
	for t, took := range c.claims {
		if took {
			ts = append(ts, t)
		}
	}
	c.mu.Unlock()
	for _, t := range ts {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = c.release(ctx, t)
		cancel()
	}
}
