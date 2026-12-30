// Package tunneltest is a fake cloudflared for tests of internal/tunnel and
// of anything built on it. It is a Go program, not a shell stub, so it acts
// the same under every /bin/sh (the 2026-12-11 dash reflection).
//
// The fake is the test binary itself, run through a symlink named
// cloudflared. Call Main first thing in TestMain: when the binary was started
// under that name it acts as cloudflared and exits, and otherwise it returns.
// Its instructions come from a file next to the symlink, not from the
// environment, because the tunnel package hands cloudflared only PATH, HOME
// and TMPDIR and the tests assert exactly that.
package tunneltest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	binName       = "cloudflared"
	behaviorFile  = "fake.json"
	attemptsFile  = "attempts"
	forwardFile   = "forward.addr"
	grandchildArg = "--fake-grandchild"
)

// Behavior says how the fake acts. The zero value is a cloudflared that comes
// up on every attempt and forwards to its --url.
type Behavior struct {
	// RateLimit makes the first RateLimit attempts print trycloudflare's 429
	// and exit 1, as shared runner IPs see in docs/ci.md.
	RateLimit int
	// Exit makes every attempt print an error and exit 1 before a URL.
	Exit bool
	// NoURL prints the registered line but never a URL, then blocks.
	NoURL bool
	// NoRegister prints a URL but never the registered line, then blocks.
	NoRegister bool
	// IgnoreTERM ignores SIGTERM, in the fake and in its grandchild, so only
	// SIGKILL stops them.
	IgnoreTERM bool
	// Grandchild starts a child that shares the fake's process group and
	// stderr pipe and sleeps until killed.
	Grandchild bool
	// ExitAfterReady exits 3 this long after the registered line.
	ExitAfterReady time.Duration
	// Latency holds every byte from the origin this long before the fake
	// passes it on, as a real edge connection does. A fake stopped sooner
	// loses what it holds.
	Latency time.Duration
}

// Record is what one attempt saw.
type Record struct {
	Attempt       int      `json:"attempt"`
	Args          []string `json:"args"`
	Env           []string `json:"env"`
	PID           int      `json:"pid"`
	GrandchildPID int      `json:"grandchildPid,omitempty"`
}

// Fake is one installed fake cloudflared.
type Fake struct {
	// Dir holds the symlink, the behaviour file and the records.
	Dir string
	// Binary is the path to pass as tunnel.Config.Binary, or to put on PATH
	// through Dir.
	Binary string
}

// New installs a fake cloudflared in a temp dir of t's.
func New(t testing.TB, b Behavior) *Fake {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, behaviorFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, binName)
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	return &Fake{Dir: dir, Binary: bin}
}

// Records answers every attempt so far, in order.
func (f *Fake) Records() ([]Record, error) {
	paths, err := filepath.Glob(filepath.Join(f.Dir, "record-*.json"))
	if err != nil {
		return nil, err
	}
	var recs []Record
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var r Record
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		recs = append(recs, r)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Attempt < recs[j].Attempt })
	return recs, nil
}

// Client answers an HTTP client that sends every request for a
// *.trycloudflare.com URL to the forwarder of the attempt that came up, as
// the Cloudflare edge would. Use it as tunnel.Config.HTTPClient.
func (f *Fake) Client() *http.Client {
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: &edge{dir: f.Dir, next: &http.Transport{DisableKeepAlives: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type edge struct {
	dir  string
	next http.RoundTripper
}

func (e *edge) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Hostname(), ".trycloudflare.com") {
		return nil, fmt.Errorf("fake edge: %s is not a trycloudflare.com host", req.URL.Host)
	}
	addr, err := os.ReadFile(filepath.Join(e.dir, forwardFile))
	if err != nil {
		return nil, fmt.Errorf("fake edge: no tunnel is up: %w", err)
	}
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	out.URL.Host = strings.TrimSpace(string(addr))
	out.Host = req.URL.Host
	return e.next.RoundTrip(out)
}

// Main runs the fake and exits when the binary was started as cloudflared.
// Otherwise it returns at once.
func Main() {
	if filepath.Base(os.Args[0]) != binName {
		return
	}
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	dir := filepath.Dir(os.Args[0])
	var b Behavior
	data, err := os.ReadFile(filepath.Join(dir, behaviorFile))
	if err == nil {
		err = json.Unmarshal(data, &b)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake cloudflared: %v\n", err)
		return 2
	}
	if b.IgnoreTERM {
		signal.Ignore(syscall.SIGTERM)
	}
	if len(args) == 1 && args[0] == grandchildArg {
		blockForever()
	}

	attempt, err := nextAttempt(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake cloudflared: %v\n", err)
		return 2
	}
	rec := Record{Attempt: attempt, Args: args, Env: os.Environ(), PID: os.Getpid()}
	if rec.Env == nil {
		rec.Env = []string{}
	}
	if b.Grandchild {
		gc := exec.Command(os.Args[0], grandchildArg)
		gc.Stdout, gc.Stderr = os.Stderr, os.Stderr
		gc.Env = os.Environ()
		if err := gc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "fake cloudflared: grandchild: %v\n", err)
			return 2
		}
		rec.GrandchildPID = gc.Process.Pid
	}
	if err := writeJSON(filepath.Join(dir, fmt.Sprintf("record-%03d.json", attempt)), rec); err != nil {
		fmt.Fprintf(os.Stderr, "fake cloudflared: %v\n", err)
		return 2
	}

	logf := func(level, format string, a ...any) {
		fmt.Fprintf(os.Stderr, "%s %s %s\n", time.Now().UTC().Format(time.RFC3339), level, fmt.Sprintf(format, a...))
	}
	logf("INF", "Thank you for trying Cloudflare Tunnel.")
	logf("INF", "Requesting new quick Tunnel on trycloudflare.com...")
	if attempt <= b.RateLimit {
		logf("ERR", `failed to request quick Tunnel: Post "https://api.trycloudflare.com/tunnel": unexpected answer`)
		logf("ERR", `Error unmarshaling QuickTunnel response: error code: 1015 status_code="429 Too Many Requests"`)
		return 1
	}
	if b.Exit {
		logf("ERR", "failed to start quick Tunnel: fake failure")
		return 1
	}

	origin, err := originArg(args)
	if err != nil {
		logf("ERR", "%v", err)
		return 1
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		logf("ERR", "forwarder: %v", err)
		return 1
	}
	fwd := httputil.NewSingleHostReverseProxy(origin)
	if b.Latency > 0 {
		fwd.Transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return newLaggedConn(c, b.Latency), nil
		}}
	}
	go http.Serve(ln, fwd)
	if err := writeAtomic(filepath.Join(dir, forwardFile), []byte(ln.Addr().String())); err != nil {
		logf("ERR", "forwarder: %v", err)
		return 1
	}

	if !b.NoURL {
		logf("INF", "+--------------------------------------------------------------------------------------------+")
		logf("INF", "|  Your quick Tunnel has been created! Visit it at (it may take some time to be reachable):  |")
		logf("INF", "|  https://fake-%d-%d.trycloudflare.com                                                       |", attempt, os.Getpid())
		logf("INF", "+--------------------------------------------------------------------------------------------+")
	}
	if !b.NoRegister {
		logf("INF", "Registered tunnel connection connIndex=0 event=0 ip=198.41.200.13 location=fake protocol=quic")
	}
	if b.ExitAfterReady > 0 {
		time.Sleep(b.ExitAfterReady)
		logf("ERR", "fake connection lost")
		return 3
	}
	blockForever()
	return 0
}

// laggedConn delivers what its connection reads lag after it arrived, without
// slowing the rate.
type laggedConn struct {
	net.Conn
	out *io.PipeReader
}

func newLaggedConn(c net.Conn, lag time.Duration) *laggedConn {
	type chunk struct {
		data []byte
		err  error
		due  time.Time
	}
	pr, pw := io.Pipe()
	line := make(chan chunk, 4096)
	go func() {
		defer close(line)
		for {
			buf := make([]byte, 32<<10)
			n, err := c.Read(buf)
			line <- chunk{buf[:n], err, time.Now().Add(lag)}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		// After a failed write the reader is gone; the rest is drained so
		// the goroutine above ends too.
		for ch := range line {
			time.Sleep(time.Until(ch.due))
			_, _ = pw.Write(ch.data)
			if ch.err != nil {
				_ = pw.CloseWithError(ch.err)
			}
		}
	}()
	return &laggedConn{Conn: c, out: pr}
}

func (c *laggedConn) Read(p []byte) (int, error) { return c.out.Read(p) }

func (c *laggedConn) Close() error {
	_ = c.out.Close()
	return c.Conn.Close()
}

func originArg(args []string) (*url.URL, error) {
	for i, a := range args {
		if a == "--url" && i+1 < len(args) {
			return url.Parse(args[i+1])
		}
	}
	return nil, errors.New("no --url")
}

func nextAttempt(dir string) (int, error) {
	f, err := os.OpenFile(filepath.Join(dir, attemptsFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := f.Write([]byte{'x'}); err != nil {
		return 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return int(fi.Size()), nil
}

func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// blockForever sleeps until a signal ends the process. A bare select{} would
// trip the runtime's deadlock check in a process with nothing else running.
func blockForever() {
	for {
		time.Sleep(time.Hour)
	}
}
