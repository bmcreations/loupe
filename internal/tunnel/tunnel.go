// Package tunnel starts a Cloudflare quick tunnel (trycloudflare.com) to one
// loopback origin and keeps it up until its context ends or Close is called.
//
// It is the Go port of the quick-tunnel branch of start_cloudflare_tunnel in
// action/setup/setup.sh (docs/ci.md "Live viewer links while CI runs"): run
// `cloudflared tunnel --no-autoupdate --url <origin>`, read the public URL
// from its log, wait for "Registered tunnel connection", retry up to three
// times with growing backoff, then wait for <url>/healthz to answer through
// the tunnel. On top of that it builds cloudflared's environment from scratch
// (PATH, HOME, TMPDIR only), runs it in a process group of its own so every
// exit path takes its children too, and refuses any origin that is not a
// loopback address or that is loupe's own listener.
package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// LoupePort is the port of loupe's own listener. A tunnel must never point at
// it: cloudflared reaches only the share listener, which serves an allowlist.
const LoupePort = 18456

const (
	defaultAttempts        = 3
	defaultRegisterTimeout = 45 * time.Second
	defaultHealthTimeout   = 30 * time.Second
	defaultHealthInterval  = time.Second
	defaultHealthPath      = "/healthz"
	defaultGrace           = 3 * time.Second
	healthRequestTimeout   = 5 * time.Second
	maxLogLine             = 200
)

var (
	// ErrNotFound means no cloudflared binary was found.
	ErrNotFound = errors.New("cloudflared not found on PATH; install it with: brew install cloudflared")
	// ErrBadOrigin means the origin is not a loopback http URL the tunnel may
	// point at.
	ErrBadOrigin = errors.New("tunnel origin refused")
	// ErrNoTunnel means every attempt ended before cloudflared printed a URL
	// and registered a connection.
	ErrNoTunnel = errors.New("cloudflared quick tunnel did not register")
	// ErrUnhealthy means the tunnel registered but <url>/healthz did not
	// answer 200 through it in time.
	ErrUnhealthy = errors.New("tunnel did not answer its health check")
	// ErrExited means cloudflared exited after the tunnel was up.
	ErrExited = errors.New("cloudflared exited")
)

// urlRE is setup.sh's pattern. api.trycloudflare.com is cloudflared's own
// endpoint and shows up in its error lines, so it is never taken as the URL.
var urlRE = lazyregexp.New(`https://[a-z0-9-]+\.trycloudflare\.com`)

const registeredLine = "Registered tunnel connection"

// Config says what to tunnel to and how hard to try. Only Origin is required.
type Config struct {
	// Origin is the local URL cloudflared forwards to, http://127.0.0.1:<port>
	// or http://[::1]:<port>. Names such as localhost are refused, and so is
	// LoupePort and every address in Deny.
	Origin string
	// Deny lists further host:port addresses the tunnel must not point at,
	// such as the running loupe server's -addr. A host of "", 0.0.0.0, ::
	// or localhost matches every loopback address on that port.
	Deny []string

	// Binary is the cloudflared to run. Empty looks it up on PATH.
	Binary string
	// Dir holds the 0600 log file. Empty makes a 0700 temp dir that is
	// removed when the tunnel ends; a given Dir is kept and only the log file
	// in it is removed.
	Dir string

	// Attempts is how many times cloudflared is started before giving up.
	// Default 3.
	Attempts int
	// RegisterTimeout bounds one attempt, from start to a URL and a
	// registered connection. Default 45s.
	RegisterTimeout time.Duration
	// Backoff is the wait after failed attempt n (1-based). Default n*5s.
	Backoff func(attempt int) time.Duration

	// HealthPath is fetched through the tunnel before Start returns.
	// Default /healthz.
	HealthPath string
	// HealthTimeout bounds the health wait. Default 30s.
	HealthTimeout time.Duration
	// HealthInterval is the pause between health requests. Default 1s.
	HealthInterval time.Duration
	// HTTPClient makes the health requests. The default resolves the tunnel
	// host through 1.1.1.1, as setup.sh does with dig and curl --resolve, so
	// a lookup made before Cloudflare publishes the record cannot leave a
	// negative entry in the system resolver's cache. Tests point it at a fake.
	HTTPClient *http.Client

	// Grace is how long cloudflared's process group gets after SIGTERM
	// before SIGKILL. Default 3s.
	Grace time.Duration

	// Logf, when set, receives progress notes. They never carry a credential.
	Logf func(format string, args ...any)
}

// Tunnel is a running quick tunnel. Always call Close.
type Tunnel struct {
	// URL is the public https://<host>.trycloudflare.com, no trailing slash.
	URL string
	// LogPath is cloudflared's log for the attempt that came up. It is
	// removed when the tunnel ends.
	LogPath string
	// Attempts is how many starts it took.
	Attempts int

	proc    *proc
	cleanup func() error
	closing chan struct{}
	done    chan struct{}

	closeOnce sync.Once
	mu        sync.Mutex
	err       error
	cleanErr  error
}

// Start runs cloudflared until the tunnel is registered and its health path
// answers 200 through it. ctx bounds the tunnel's whole life, not just
// Start: when it ends the tunnel is torn down, as with exec.CommandContext.
// On error nothing is left running and the temp dir is gone.
func Start(ctx context.Context, cfg Config) (*Tunnel, error) {
	c := cfg.withDefaults()
	if err := CheckOrigin(c.Origin, c.Deny); err != nil {
		return nil, err
	}
	bin, err := lookBinary(c.Binary)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	dir, cleanup, err := c.logDir()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(dir, "cloudflared.log")
	removeAll := func() error { return cleanup(logPath) }

	var (
		lastLine    string
		rateLimited bool
	)
	for n := 1; n <= c.Attempts; n++ {
		c.logf("starting Cloudflare quick tunnel to %s (attempt %d/%d)", c.Origin, n, c.Attempts)
		p, publicURL, err := c.attempt(ctx, bin, logPath)
		if err == nil {
			if herr := c.waitHealthy(ctx, publicURL, p); herr != nil {
				p.stop(c.Grace)
				removeAll()
				return nil, herr
			}
			t := &Tunnel{
				URL:      publicURL,
				LogPath:  logPath,
				Attempts: n,
				proc:     p,
				cleanup:  removeAll,
				closing:  make(chan struct{}),
				done:     make(chan struct{}),
			}
			go t.watch(ctx, c.Grace)
			c.logf("Cloudflare quick tunnel live at %s", publicURL)
			return t, nil
		}
		var ae *attemptError
		if !errors.As(err, &ae) {
			removeAll()
			return nil, err
		}
		lastLine, rateLimited = ae.last, rateLimited || ae.rateLimited
		if n < c.Attempts {
			wait := c.Backoff(n)
			c.logf("cloudflared attempt %d did not register (%s); retrying in %s", n, ae.reason(), wait)
			select {
			case <-ctx.Done():
				removeAll()
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		} else {
			c.logf("cloudflared attempt %d did not register (%s)", n, ae.reason())
		}
	}
	removeAll()
	msg := fmt.Sprintf("%v after %d attempts", ErrNoTunnel, c.Attempts)
	if lastLine != "" {
		msg += fmt.Sprintf(" (last log line: %s)", lastLine)
	}
	if rateLimited {
		msg += "; trycloudflare.com answered 429 Too Many Requests, which it does to IPs that start many quick tunnels, so wait a few minutes before trying again"
	}
	return nil, &startError{msg: msg}
}

// Done is closed once the tunnel is down and its files are removed.
func (t *Tunnel) Done() <-chan struct{} { return t.done }

// Err says why the tunnel went down: nil after Close, ctx.Err() when Start's
// context ended, or an error wrapping ErrExited when cloudflared died. It is
// nil while the tunnel is up.
func (t *Tunnel) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Close stops cloudflared and its process group, waits for them, and removes
// the log. It is safe to call more than once and after the tunnel went down.
func (t *Tunnel) Close() error {
	t.closeOnce.Do(func() { close(t.closing) })
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cleanErr
}

func (t *Tunnel) watch(ctx context.Context, grace time.Duration) {
	var err error
	select {
	case <-t.proc.exited:
		err = fmt.Errorf("%w: %v", ErrExited, t.proc.describeExit())
	case <-ctx.Done():
		err = ctx.Err()
	case <-t.closing:
	}
	t.proc.stop(grace)
	cerr := t.cleanup()
	t.mu.Lock()
	t.err, t.cleanErr = err, cerr
	t.mu.Unlock()
	close(t.done)
}

// CheckOrigin refuses an origin a tunnel must not point at: anything but an
// http URL with a loopback IP and an explicit port, LoupePort, or an address
// in deny.
func CheckOrigin(origin string, deny []string) error {
	bad := func(why string) error { return fmt.Errorf("%w: %q %s", ErrBadOrigin, origin, why) }
	u, err := url.Parse(origin)
	if err != nil {
		return bad("does not parse")
	}
	if u.Scheme != "http" {
		return bad("is not http://")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return bad("must be scheme, host and port only")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return bad("is not a loopback IP address")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port <= 0 || port > 65535 {
		return bad("has no port")
	}
	if port == LoupePort {
		return bad(fmt.Sprintf("is loupe's own listener (:%d); point the tunnel at the share listener", LoupePort))
	}
	for _, d := range deny {
		dh, dp, err := net.SplitHostPort(d)
		if err != nil || dp != strconv.Itoa(port) {
			continue
		}
		dip := net.ParseIP(dh)
		if dh == "" || dh == "localhost" || (dip != nil && (dip.IsUnspecified() || dip.Equal(ip))) {
			return bad(fmt.Sprintf("is a denied address (%s)", d))
		}
	}
	return nil
}

// childEnv is cloudflared's whole environment. It is never nil: a nil
// exec.Cmd.Env would hand cloudflared every variable loupe has.
func childEnv() []string {
	env := make([]string, 0, 3)
	for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func lookBinary(bin string) (string, error) {
	if bin == "" {
		bin = "cloudflared"
	}
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("%w (%v)", ErrNotFound, err)
	}
	return p, nil
}

func (c Config) withDefaults() Config {
	if c.Attempts <= 0 {
		c.Attempts = defaultAttempts
	}
	if c.RegisterTimeout <= 0 {
		c.RegisterTimeout = defaultRegisterTimeout
	}
	if c.Backoff == nil {
		c.Backoff = func(n int) time.Duration { return time.Duration(n) * 5 * time.Second }
	}
	if c.HealthPath == "" {
		c.HealthPath = defaultHealthPath
	}
	if !strings.HasPrefix(c.HealthPath, "/") {
		c.HealthPath = "/" + c.HealthPath
	}
	if c.HealthTimeout <= 0 {
		c.HealthTimeout = defaultHealthTimeout
	}
	if c.HealthInterval <= 0 {
		c.HealthInterval = defaultHealthInterval
	}
	if c.HTTPClient == nil {
		c.HTTPClient = defaultHTTPClient()
	}
	if c.Grace <= 0 {
		c.Grace = defaultGrace
	}
	return c
}

func (c Config) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// logDir answers the directory for the log and the cleanup for it.
func (c Config) logDir() (string, func(logPath string) error, error) {
	if c.Dir != "" {
		return c.Dir, func(logPath string) error {
			if err := os.Remove(logPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}, nil
	}
	dir, err := os.MkdirTemp("", "loupe-tunnel-")
	if err != nil {
		return "", nil, err
	}
	return dir, func(string) error { return os.RemoveAll(dir) }, nil
}

func defaultHTTPClient() *http.Client {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, "1.1.1.1:53")
		},
	}
	dialer := &net.Dialer{Timeout: healthRequestTimeout, Resolver: resolver}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: healthRequestTimeout,
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// attemptError is one failed start. Start retries on it.
type attemptError struct {
	why         string
	last        string
	rateLimited bool
}

func (e *attemptError) Error() string { return e.reason() }

func (e *attemptError) reason() string {
	if e.last != "" {
		return e.why + ": " + e.last
	}
	return e.why
}

type startError struct{ msg string }

func (e *startError) Error() string { return e.msg }
func (e *startError) Unwrap() error { return ErrNoTunnel }

// attempt starts cloudflared once and waits for a URL and a registered
// connection. On success the process is left running.
func (c Config) attempt(ctx context.Context, bin, logPath string) (*proc, string, error) {
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, "", err
	}
	sink := newLogSink(f)
	cmd := exec.Command(bin, "tunnel", "--no-autoupdate", "--url", c.Origin)
	cmd.Env = childEnv()
	cmd.Stdout = sink
	cmd.Stderr = sink
	cmd.SysProcAttr = target.ProcGroupAttr()
	// A child that outlives a killed cloudflared can hold the pipe open;
	// WaitDelay bounds Wait if the group kill somehow misses it.
	cmd.WaitDelay = c.Grace
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, "", fmt.Errorf("starting cloudflared: %w", err)
	}
	p := &proc{cmd: cmd, sink: sink, exited: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		f.Close()
		close(p.exited)
	}()

	timer := time.NewTimer(c.RegisterTimeout)
	defer timer.Stop()
	fail := func(why string) (*proc, string, error) {
		p.stop(c.Grace)
		last, limited := sink.summary()
		return nil, "", &attemptError{why: why, last: last, rateLimited: limited}
	}
	for {
		select {
		case <-sink.changed:
			if u, ok := sink.ready(); ok {
				return p, u, nil
			}
		case <-p.exited:
			// Even a URL and a registered line count for nothing once it died.
			return fail("exited: " + p.describeExit())
		case <-timer.C:
			return fail(fmt.Sprintf("no URL and registered connection within %s", c.RegisterTimeout))
		case <-ctx.Done():
			p.stop(c.Grace)
			return nil, "", ctx.Err()
		}
	}
}

// waitHealthy polls <url><HealthPath> through the tunnel until it answers 200.
func (c Config) waitHealthy(ctx context.Context, publicURL string, p *proc) error {
	hctx, cancel := context.WithTimeout(ctx, c.HealthTimeout)
	defer cancel()
	healthURL := publicURL + c.HealthPath
	last := "no answer"
	for {
		rctx, rcancel := context.WithTimeout(hctx, healthRequestTimeout)
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, healthURL, nil)
		if err != nil {
			rcancel()
			return fmt.Errorf("%w: %v", ErrUnhealthy, err)
		}
		resp, err := c.HTTPClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				rcancel()
				return nil
			}
			last = resp.Status
		} else if hctx.Err() == nil {
			// A request cut off by the overall deadline says nothing new;
			// keep the last real answer for the error.
			last = trimLine(err.Error())
		}
		rcancel()
		select {
		case <-p.exited:
			return fmt.Errorf("%w before %s answered: %v", ErrExited, healthURL, p.describeExit())
		case <-hctx.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w: %s did not answer 200 within %s (last: %s)", ErrUnhealthy, healthURL, c.HealthTimeout, last)
		case <-time.After(c.HealthInterval):
		}
	}
}

// proc is one cloudflared process, the leader of its own process group.
type proc struct {
	cmd     *exec.Cmd
	sink    *logSink
	exited  chan struct{}
	waitErr error
}

// stop sends SIGTERM to the group, SIGKILL after grace, and waits for the
// leader. SIGKILL goes to the group even when the leader left on SIGTERM, so
// a child that ignored it does not outlive the tunnel.
func (p *proc) stop(grace time.Duration) {
	pid := p.cmd.Process.Pid
	select {
	case <-p.exited:
	default:
		_ = target.SignalGroup(pid, syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(grace):
		}
	}
	_ = target.SignalGroup(pid, syscall.SIGKILL)
	<-p.exited
}

func (p *proc) describeExit() string {
	select {
	case <-p.exited:
	default:
		return "still running"
	}
	msg := "exit 0"
	if p.waitErr != nil {
		msg = p.waitErr.Error()
	}
	if last, _ := p.sink.summary(); last != "" {
		msg += " (last log line: " + last + ")"
	}
	return msg
}

// logSink writes cloudflared's output to its log file and watches each line
// for the URL, the registered connection and a 429.
type logSink struct {
	f       *os.File
	changed chan struct{}

	mu          sync.Mutex
	buf         []byte
	url         string
	registered  bool
	rateLimited bool
	last        string
}

func newLogSink(f *os.File) *logSink {
	return &logSink{f: f, changed: make(chan struct{}, 1)}
}

func (s *logSink) Write(p []byte) (int, error) {
	_, _ = s.f.Write(p)
	s.mu.Lock()
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		s.line(string(s.buf[:i]))
		s.buf = s.buf[i+1:]
	}
	if len(s.buf) > 64<<10 {
		s.line(string(s.buf))
		s.buf = s.buf[:0]
	}
	s.mu.Unlock()
	select {
	case s.changed <- struct{}{}:
	default:
	}
	return len(p), nil
}

// line runs with mu held.
func (s *logSink) line(l string) {
	l = strings.TrimRight(l, "\r")
	if strings.TrimSpace(l) == "" {
		return
	}
	s.last = trimLine(l)
	if s.url == "" {
		for _, m := range urlRE.FindAllString(l, -1) {
			if m != "https://api.trycloudflare.com" {
				s.url = m
				break
			}
		}
	}
	if strings.Contains(l, registeredLine) {
		s.registered = true
	}
	if strings.Contains(l, "429 Too Many Requests") {
		s.rateLimited = true
	}
}

func (s *logSink) ready() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url, s.url != "" && s.registered
}

func (s *logSink) summary() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.rateLimited
}

func trimLine(l string) string {
	l = strings.TrimSpace(l)
	if len(l) > maxLogLine {
		l = l[:maxLogLine] + "…"
	}
	return l
}
