// Package autostart starts a loupe server on this machine when none is
// running, for `loupe start`, `loupe mcp` and the editor extension.
package autostart

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultURL is the server Ensure looks for when Options.URL is empty.
	DefaultURL = "https://localhost:18456"
	// DefaultWait is how long a started server has to answer /healthz.
	DefaultWait = 20 * time.Second
	// DisableEnv set to "0" turns starting off.
	DisableEnv = "LOUPE_AUTOSTART"
)

var (
	// ErrDisabled: nothing is running and DisableEnv is "0".
	ErrDisabled = errors.New("autostart: turned off by " + DisableEnv + "=0")
	// ErrNotLoopback: nothing answers at a URL that is not this machine.
	ErrNotLoopback = errors.New("autostart: only a server on this machine can be started")
	// ErrUnavailable means a valid local endpoint could not be brought up.
	ErrUnavailable = errors.New("loupe unavailable")
	// ErrPortHeld completes "port 18456 is ...".
	ErrPortHeld = errors.New("held by something that is not loupe")

	// Keep arbitrary response bytes from a credentialed request out of errors.
	errRetryVersion = errors.New("could not read /api/version")
)

// Options says which server to look for.
type Options struct {
	// URL is the server's base URL. Empty is DefaultURL.
	URL string
	// Token reads the started server's /api/version. It is sent as a bearer
	// header, and never appears in an error or a log.
	Token string
	// ReadToken reads the token file after a first start when Token is empty.
	ReadToken func() (string, error)
	// AllowProxy also accepts a Loupe API behind a proxy without /healthz.
	AllowProxy bool
	// ProbeOnly checks for a server without trying a starter.
	ProbeOnly bool
	// Starters replaces the platform starters when testing a client.
	Starters []Starter
	// Transport, when set, carries the probes and is left open, so the caller's
	// first request can reuse their connection. Nil uses one that is closed
	// before Ensure returns. It must come from NewTransport.
	Transport *http.Transport
	// Wait is how long a started server has to answer. Zero is DefaultWait.
	Wait time.Duration
}

// Result is the server that answered.
type Result struct {
	// URL is where it answers, which is http when https did not.
	URL string
	// Started is false when it was already running.
	Started bool
	// Starter and Log are the Starter's name and log, set when Started.
	Starter string
	Log     string
}

// Starter is one way to start loupe. Ensure uses the first that applies:
// the launchd job, the Homebrew service, then a detached process.
type Starter interface {
	// Name is shown to the person, in errors too.
	Name() string
	// Applies reports whether this machine is set up for it.
	Applies(ctx context.Context) (bool, error)
	// Start asks for a start and returns without waiting for /healthz.
	Start(ctx context.Context, opts Options) error
	// Log is the file its server logs to.
	Log() string
}

// NewTransport returns a transport for a server on this machine. It does not
// verify certificates, since the service's names its ts.net host and never
// localhost, so nothing may use it for a host Loopback rejects.
func NewTransport() *http.Transport {
	return &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// Ensure returns the server at opts.URL, starting one first if nothing
// answers there and the URL is this machine's.
func Ensure(ctx context.Context, opts Options) (Result, error) {
	if opts.URL == "" {
		opts.URL = DefaultURL
	}
	u, err := url.Parse(strings.TrimRight(opts.URL, "/"))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Result{}, errors.New("invalid loupe server URL")
	}
	if !Loopback(u.Hostname()) {
		return Result{}, ErrNotLoopback
	}
	if u.Port() == "" {
		port := "443"
		if u.Scheme == "http" {
			port = "80"
		}
		u.Host = net.JoinHostPort(u.Hostname(), port)
	}
	// Keep the requested port even when probing the other scheme.
	u.Scheme = "https"
	if n, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || n == 0 {
		return Result{}, errors.New("invalid loupe server port")
	}
	if opts.Wait == 0 {
		opts.Wait = DefaultWait
	}
	if opts.Wait < 0 {
		return Result{}, errors.New("wait must be positive")
	}
	result, err := ensureLocal(ctx, u, opts)
	if err != nil && !errors.Is(err, ErrPortHeld) && ctx.Err() == nil {
		err = fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return result, err
}

func ensureLocal(ctx context.Context, u *url.URL, opts Options) (Result, error) {
	// Never follow a health redirect or send a bearer token to a redirected version endpoint.
	tr := opts.Transport
	if tr == nil {
		tr = NewTransport()
		defer tr.CloseIdleConnections()
	}
	// A single stalled connection must leave room for another attempt
	// within the default readiness deadline.
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	check := func() (bool, error) {
		probing, cancel := context.WithTimeout(ctx, opts.Wait)
		defer cancel()
		return poll(probing, client, u, opts, false)
	}
	if up, err := check(); err != nil || up {
		return Result{URL: u.String()}, err
	}
	if opts.ProbeOnly {
		return Result{}, connectionRefused
	}
	if os.Getenv(DisableEnv) == "0" {
		return Result{}, ErrDisabled
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return Result{}, err
	}
	dir := filepath.Join(cache, "loupe")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Result{}, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "start.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return Result{}, err
	}
	defer lock.Close()
	wait, stop := context.WithTimeout(ctx, 25*time.Second)
	err = lockStart(wait, lock)
	stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			if up, e := check(); e != nil || up {
				return Result{URL: u.String()}, e
			}
		}
		return Result{}, fmt.Errorf("waiting for start.lock: %w", err)
	}
	if up, err := check(); err != nil || up {
		return Result{URL: u.String()}, err
	}

	opts.URL = u.String()
	starters := opts.Starters
	if starters == nil {
		starters = platformStarters(u.Port())
	}
	for _, s := range starters {
		applicable, cancel := context.WithTimeout(ctx, 10*time.Second)
		ok, err := s.Applies(applicable)
		cancel()
		if err != nil {
			return Result{}, fmt.Errorf("%s (%s): %w", s.Name(), s.Log(), err)
		}
		if !ok {
			continue
		}
		// Service detection can take seconds. Another listener may have
		// appeared since we took the lock.
		if up, err := check(); err != nil || up {
			return Result{URL: u.String()}, err
		}
		ready, cancel := context.WithTimeout(ctx, opts.Wait)
		defer cancel()
		if err := s.Start(ready, Options{URL: opts.URL, Wait: opts.Wait}); err != nil {
			return Result{}, fmt.Errorf("%s (%s): %w", s.Name(), s.Log(), err)
		}
		if err := waitReady(ready, client, u, opts); err != nil {
			return Result{}, fmt.Errorf("%s (%s): %w", s.Name(), s.Log(), err)
		}
		return Result{URL: u.String(), Started: true, Starter: s.Name(), Log: s.Log()}, nil
	}
	return Result{}, errors.New("no loupe starter available")
}

// Loopback only accepts a literal loopback address or localhost, never a DNS alias.
func Loopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// PlainHTTPAnswered permits an HTTPS client to retry on the same loopback
// listener when it answers in plain HTTP.
func PlainHTTPAnswered(base *url.URL, err error) bool {
	return base.Scheme == "https" && Loopback(base.Hostname()) && strings.Contains(err.Error(), "server gave HTTP response to HTTPS client")
}

// Only the first connection being refused permits starting. After a listener
// answers, even a reset followed by a refusal must not launch another daemon.
func poll(ctx context.Context, client *http.Client, u *url.URL, opts Options, started bool) (bool, error) {
	var last error
	for {
		refused, err := probe(ctx, client, u, opts.AllowProxy)
		if refused && !started && last == nil {
			return false, nil
		}
		if err == nil && started {
			err = checkVersion(ctx, client, u, opts)
			if !errors.Is(err, errRetryVersion) {
				return err == nil, err
			}
		}
		if err == nil || errors.Is(err, ErrPortHeld) {
			return err == nil, err
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("%w (last probe: %w)", ctx.Err(), last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func probe(ctx context.Context, client *http.Client, u *url.URL, allowProxy bool) (refused bool, err error) {
	status, raw, err := probeGET(ctx, client, u, "/healthz")
	if err != nil {
		if !PlainHTTPAnswered(u, err) {
			return errors.Is(err, connectionRefused), err
		}
		u.Scheme = "http"
		status, raw, err = probeGET(ctx, client, u, "/healthz")
		if err != nil {
			return false, err
		}
	}
	var health struct{ OK bool }
	if status == http.StatusOK && json.Unmarshal(raw, &health) == nil && health.OK {
		return false, nil
	}
	// Some reverse proxies expose only /api/*. Require the complete public
	// auth response before giving such a listener any credentials.
	if allowProxy && (status == 404 || status == 403 || status == 401 || status == 200) {
		status, raw, err = probeGET(ctx, client, u, "/api/auth")
		if err != nil {
			return false, err
		}
		var auth struct {
			Method           string
			Pairing, CanPair *bool
		}
		if status == http.StatusOK && json.Unmarshal(raw, &auth) == nil && (auth.Method == "none" || auth.Method == "master") && auth.Pairing != nil && auth.CanPair != nil {
			return false, nil
		}
	}
	if status >= 500 {
		return false, fmt.Errorf("readiness probe returned %d", status)
	}
	return false, fmt.Errorf("port %s is %w", u.Port(), ErrPortHeld)
}

func probeGET(ctx context.Context, client *http.Client, u *url.URL, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String()+path, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, raw, err
}

func waitReady(ctx context.Context, client *http.Client, u *url.URL, opts Options) error {
	_, err := poll(ctx, client, u, opts, true)
	return err
}

func checkVersion(ctx context.Context, client *http.Client, u *url.URL, opts Options) error {
	token := opts.Token
	if token == "" && opts.ReadToken != nil {
		var err error
		token, err = opts.ReadToken()
		if err != nil {
			return err
		}
	}
	if token == "" {
		return errors.New("missing token for /api/version")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String()+"/api/version", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return errRetryVersion
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("%w: HTTP %d", errRetryVersion, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/api/version returned %d", resp.StatusCode)
	}
	var version struct {
		Version  string
		Protocol int
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&version)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) {
		return errRetryVersion
	}
	if err != nil || version.Version == "" || version.Protocol <= 0 {
		return fmt.Errorf("port %s is %w", u.Port(), ErrPortHeld)
	}
	return nil
}
