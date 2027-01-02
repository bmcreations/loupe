package revyl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// Tunnels runs `revyl device tunnel`, which makes localhost:PORT inside a
// session reach localhost:PORT on this Mac. An extension that registered a
// tunnelUrl asks for one at launch, so the app it injects into can reach
// the extension's server.
//
// A session holds one tunnel at a time: a second `revyl device tunnel` on
// the same session replaces the first, which then exits with "another
// tunnel replaced this one" (cmd/revyl/tunnel.go, v0.2.116). So Tunnels
// keeps one process per session carrying every port asked of it, and
// restarts it with the new set when a port is added or removed.
type Tunnels struct {
	// Trace gets a record when a tunnel starts, comes up, fails or stops.
	// Nil drops them.
	Trace func(map[string]any)

	activeWait time.Duration // tests: how long a tunnel has to come up
	stopWait   time.Duration // tests: how long SIGTERM has before SIGKILL

	mu       sync.Mutex
	sessions map[string]*tunnelSession
	closed   bool
}

// tunnelSession is one session's tunnel. Its mutex is held across a start
// and the wait for "Tunnel active", so concurrent launches on one session
// share one start instead of replacing each other's tunnel.
type tunnelSession struct {
	mu  sync.Mutex
	cur *tunnelProc
}

// tunnelProc is one `revyl device tunnel` process.
type tunnelProc struct {
	cli     CLI
	session string
	ports   []int // sorted
	cmd     *exec.Cmd
	active  chan struct{} // closed on the "Tunnel active" line
	done    chan struct{} // closed when the process has exited
	mu      sync.Mutex
	last    string // the last line the CLI printed, for an error
	exitErr error
}

// NewTunnels returns a Tunnels with no tunnel running.
func NewTunnels(trace func(map[string]any)) *Tunnels {
	return &Tunnels{Trace: trace, sessions: map[string]*tunnelSession{}}
}

// tunnelActive is the CLI's line once the relay is up: "✓ Tunnel active:
// session S reaches localhost:PORT on this machine." on stderr
// (printTunnelActive, cmd/revyl/tunnel.go). It is matched without the
// check mark, which a terminal-less run may print differently.
const tunnelActive = "Tunnel active"

var ansiEscape = lazyregexp.New(`\x1b\[[0-9;]*[A-Za-z]`)

var errTunnelsClosed = errors.New("revyl: loupe is shutting down")

// Ensure makes sure session has a tunnel carrying port, starting or
// restarting one when it does not, and returns once the CLI has said the
// tunnel is active. A tunnel that died since the last launch is started
// again.
func (ts *Tunnels) Ensure(ctx context.Context, cli CLI, session string, port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("revyl: tunnel port %d out of range", port)
	}
	s, err := ts.session(session)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ports := []int{port}
	if p := s.cur; p != nil {
		if p.alive() {
			if slices.Contains(p.ports, port) {
				return p.waitActive(ctx, ts.wait())
			}
			ports = union(p.ports, port)
		}
		ts.stop(p, "replaced")
		s.cur = nil
	}
	if ts.isClosed() {
		return errTunnelsClosed
	}
	p, err := ts.start(cli, session, ports)
	if err != nil {
		return err
	}
	s.cur = p
	if err := p.waitActive(ctx, ts.wait()); err != nil {
		ts.stop(p, "failed")
		s.cur = nil
		return err
	}
	return nil
}

// Ports reports the ports session's tunnel carries while it runs, for
// tests and the trace.
func (ts *Tunnels) Ports(session string) []int {
	ts.mu.Lock()
	s := ts.sessions[session]
	ts.mu.Unlock()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil || !s.cur.alive() {
		return nil
	}
	return slices.Clone(s.cur.ports)
}

// StopSession stops session's tunnel: the device stopped or ended.
func (ts *Tunnels) StopSession(session string) {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	s := ts.sessions[session]
	delete(ts.sessions, session)
	ts.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		ts.stop(s.cur, "session stopped")
		s.cur = nil
	}
}

// StopPort takes port out of every session's tunnel: the extension that
// asked for it deregistered, or registered again with another tunnelUrl.
// A tunnel left with no port stops; one with others left is started again
// with those, in the background, since the caller is an HTTP request.
func (ts *Tunnels) StopPort(port int) {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	all := make(map[string]*tunnelSession, len(ts.sessions))
	for id, s := range ts.sessions {
		all[id] = s
	}
	ts.mu.Unlock()
	for id, s := range all {
		s.mu.Lock()
		p := s.cur
		if p == nil || !slices.Contains(p.ports, port) {
			s.mu.Unlock()
			continue
		}
		ts.stop(p, "port removed")
		s.cur = nil
		rest := slices.DeleteFunc(slices.Clone(p.ports), func(q int) bool { return q == port })
		s.mu.Unlock()
		if len(rest) == 0 {
			continue
		}
		go func(cli CLI, id string, rest []int) {
			ctx, cancel := context.WithTimeout(context.Background(), ts.wait())
			defer cancel()
			for _, q := range rest {
				if err := ts.Ensure(ctx, cli, id, q); err != nil {
					ts.trace(map[string]any{"event": "revyl_tunnel", "session": id, "port": q, "state": "restart failed", "err": err.Error()})
					return
				}
			}
		}(p.cli, id, rest)
	}
}

// StopAll stops every tunnel and refuses new ones: loupe is shutting down.
func (ts *Tunnels) StopAll() {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	ts.closed = true
	all := ts.sessions
	ts.sessions = map[string]*tunnelSession{}
	ts.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Add(1)
		go func(s *tunnelSession) {
			defer wg.Done()
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.cur != nil {
				ts.stop(s.cur, "shutdown")
				s.cur = nil
			}
		}(s)
	}
	wg.Wait()
}

func (ts *Tunnels) session(id string) (*tunnelSession, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.closed {
		return nil, errTunnelsClosed
	}
	if ts.sessions == nil {
		ts.sessions = map[string]*tunnelSession{}
	}
	s := ts.sessions[id]
	if s == nil {
		s = &tunnelSession{}
		ts.sessions[id] = s
	}
	return s, nil
}

func (ts *Tunnels) isClosed() bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.closed
}

func (ts *Tunnels) wait() time.Duration {
	if ts.activeWait > 0 {
		return ts.activeWait
	}
	return 60 * time.Second
}

func (ts *Tunnels) trace(rec map[string]any) {
	if ts.Trace != nil {
		ts.Trace(rec)
	}
}

// start runs `revyl device tunnel <ports...> --session-id <session>`. It
// is not tied to a request's context: the tunnel outlives the launch that
// asked for it.
func (ts *Tunnels) start(cli CLI, session string, ports []int) (*tunnelProc, error) {
	if cli.Path == "" {
		return nil, errors.New("revyl: CLI not installed")
	}
	args := []string{"device", "tunnel"}
	for _, p := range ports {
		args = append(args, strconv.Itoa(p))
	}
	args = append(args, "--session-id", session)
	cmd := cli.Command(context.Background(), nil, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	p := &tunnelProc{
		cli: cli, session: session, ports: ports, cmd: cmd,
		active: make(chan struct{}), done: make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("revyl device tunnel: %w", err)
	}
	ts.trace(map[string]any{"event": "revyl_tunnel", "session": session, "ports": ports, "state": "starting"})
	var once sync.Once
	var readers sync.WaitGroup
	for _, r := range []io.Reader{stdout, stderr} {
		readers.Add(1)
		go func(r io.Reader) {
			defer readers.Done()
			p.scan(r, &once)
		}(r)
	}
	go func() {
		// Wait closes the pipes, so the readers finish first.
		readers.Wait()
		err := cmd.Wait()
		p.mu.Lock()
		p.exitErr = err
		p.mu.Unlock()
		close(p.done)
		rec := map[string]any{"event": "revyl_tunnel", "session": session, "ports": ports, "state": "exited"}
		if err != nil {
			rec["err"] = err.Error()
		}
		ts.trace(rec)
	}()
	return p, nil
}

// scan reads one of the CLI's streams to its end, watching for the active
// line. It keeps reading after that so the CLI never blocks on a full pipe.
func (p *tunnelProc) scan(r io.Reader, once *sync.Once) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		line := strings.TrimSpace(ansiEscape.ReplaceAllString(sc.Text(), ""))
		if line == "" {
			continue
		}
		p.mu.Lock()
		p.last = line
		p.mu.Unlock()
		if strings.Contains(line, tunnelActive) {
			once.Do(func() { close(p.active) })
		}
	}
	// Drain what a too-long line left, so the process can exit.
	io.Copy(io.Discard, r)
}

func (p *tunnelProc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// waitActive returns once the tunnel is active, or the error that kept it
// from coming up: the process exited first, the wait ran out, or ctx ended.
func (p *tunnelProc) waitActive(ctx context.Context, limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.active:
		select {
		case <-p.done:
			return p.exitError()
		default:
			return nil
		}
	case <-p.done:
		return p.exitError()
	case <-timer.C:
		return fmt.Errorf("revyl device tunnel: not active after %s", limit)
	case <-ctx.Done():
		return fmt.Errorf("revyl device tunnel: %w", ctx.Err())
	}
}

func (p *tunnelProc) exitError() error {
	p.mu.Lock()
	last, err := p.last, p.exitErr
	p.mu.Unlock()
	if err == nil {
		err = errors.New("exited")
	}
	return revylError([]string{"device", "tunnel"}, last, err)
}

// stop ends p and waits for it to exit, so a tunnel started after it is
// not the one its /tunnel_stop takes down.
//
// SIGTERM lets the CLI tell the worker the tunnel stopped (/tunnel_stop)
// and exit 0; SIGKILL follows if it has not exited in stopWait.
func (ts *Tunnels) stop(p *tunnelProc, why string) {
	if p.alive() {
		wait := ts.stopWait
		if wait <= 0 {
			wait = 5 * time.Second
		}
		p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(wait):
			p.cmd.Process.Kill()
			select {
			case <-p.done:
			case <-time.After(wait):
			}
		}
	}
	ts.trace(map[string]any{"event": "revyl_tunnel", "session": p.session, "ports": p.ports, "state": "stopped", "why": why})
}

func union(ports []int, port int) []int {
	out := append(slices.Clone(ports), port)
	slices.Sort(out)
	return slices.Compact(out)
}
