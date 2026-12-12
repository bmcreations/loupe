package browserstack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	defaultOrchPoll    = 500 * time.Millisecond
	defaultOrchTimeout = 60 * time.Second
	orchStopTimeout    = 15 * time.Second
)

// orchDownMarkers are phrases in `device-tunnel status` output that mean no
// orchestrator is answering. The wording is unverified (it needs a running or
// absent orchestrator), so a non-zero exit is also read as "down".
var orchDownMarkers = []string{
	"not running",
	"is not started",
	"not started",
	"stopped",
	"connection refused",
	"refused",
	"no orchestrator",
	"unreachable",
	"not reachable",
	"could not connect",
	"unable to connect",
	"offline",
}

// orchestrator is the one `device-tunnel start` process every session shares.
// The CLI runs a persistent orchestrator (default port 8080) that each
// `connect` talks to; loupe starts it on first use and stops it with a plain
// `stop` once the last session that needed it is gone. An orchestrator that
// was already running (started by a person, or by a previous loupe run) is
// adopted and never stopped.
type orchestrator struct {
	mu      sync.Mutex
	run     *orchRun // the process this driver started, nil when none or adopted
	holders map[string]struct{}
}

// orchRun is the orchestrator process this driver owns.
type orchRun struct {
	proc    Process
	done    chan struct{}
	mu      sync.Mutex
	lines   []string
	exitErr error
}

func (r *orchRun) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *orchRun) drain(rd io.Reader) {
	if rd == nil {
		return
	}
	buf := make([]byte, 4096)
	var partial string
	for {
		n, err := rd.Read(buf)
		if n > 0 {
			partial += string(buf[:n])
			for {
				i := strings.IndexByte(partial, '\n')
				if i < 0 {
					break
				}
				r.addLine(partial[:i])
				partial = partial[i+1:]
			}
			if len(partial) > 64<<10 {
				partial = ""
			}
		}
		if err != nil {
			break
		}
	}
	r.addLine(partial)
}

func (r *orchRun) addLine(l string) {
	l = strings.TrimSpace(reANSI.ReplaceAllString(l, ""))
	if l == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) >= 64 {
		copy(r.lines, r.lines[1:])
		r.lines = r.lines[:63]
	}
	r.lines = append(r.lines, l)
}

func (r *orchRun) snapshot() ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...), r.exitErr
}

// tmpHolder is a placeholder holder key for a session that has no ID yet.
func tmpHolder() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "pending-" + hex.EncodeToString(b[:])
}

func (o *orchestrator) addLocked(holder string) {
	if o.holders == nil {
		o.holders = map[string]struct{}{}
	}
	o.holders[holder] = struct{}{}
}

// renameHolder replaces holder from with to (from may be empty).
func (d *Driver) renameHolder(from, to string) {
	o := &d.orch
	o.mu.Lock()
	defer o.mu.Unlock()
	if from != "" {
		delete(o.holders, from)
	}
	o.addLocked(to)
}

// orchUp reports whether an orchestrator answers `device-tunnel status`.
func (d *Driver) orchUp(ctx context.Context, cli string, creds cloud.Credentials) bool {
	stdout, stderr, err := d.runner.Run(ctx, cli, dt("status", "--orchestrator-port", orchestratorPort), credEnv(creds))
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(stdout) + "\n" + string(stderr))
	for _, m := range orchDownMarkers {
		if strings.Contains(lower, m) {
			return false
		}
	}
	return true
}

// ensureOrch makes sure an orchestrator is running and records holder as
// needing it. On error nothing is held.
func (d *Driver) ensureOrch(ctx context.Context, creds cloud.Credentials, holder string) error {
	cli := d.findCLI()
	if cli == "" {
		return fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	o := &d.orch
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.run != nil {
		if !o.run.exited() {
			o.addLocked(holder)
			return nil
		}
		o.run = nil
	}
	if d.orchUp(ctx, cli, creds) {
		o.addLocked(holder)
		return nil
	}
	run, err := d.startOrch(ctx, cli, creds)
	if err != nil {
		return err
	}
	o.run = run
	o.addLocked(holder)
	return nil
}

// startOrch runs `device-tunnel start` and waits until `status` answers. The
// returned run is nil when the CLI exited cleanly with an orchestrator up (it
// daemonised), in which case the orchestrator is not ours to stop.
func (d *Driver) startOrch(ctx context.Context, cli string, creds cloud.Credentials) (*orchRun, error) {
	proc, err := d.runner.Start(ctx, cli, dt("start", "--orchestrator-port", orchestratorPort), credEnv(creds))
	if err != nil {
		return nil, fmt.Errorf("%w: start device-tunnel orchestrator: %s", cloud.ErrUpstream, redactCreds(err.Error(), creds))
	}
	run := &orchRun{proc: proc, done: make(chan struct{})}
	var readers sync.WaitGroup
	for _, rd := range []io.Reader{proc.Stdout(), proc.Stderr()} {
		readers.Add(1)
		go func(rd io.Reader) {
			defer readers.Done()
			run.drain(rd)
		}(rd)
	}
	go func() {
		readers.Wait()
		werr := proc.Wait()
		run.mu.Lock()
		run.exitErr = werr
		run.mu.Unlock()
		close(run.done)
	}()
	kill := func() {
		_ = proc.Stop()
		select {
		case <-run.done:
		case <-time.After(5 * time.Second):
		}
	}

	poll := d.orchPoll
	if poll <= 0 {
		poll = defaultOrchPoll
	}
	timeout := d.orchTimeout
	if timeout <= 0 {
		timeout = defaultOrchTimeout
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-run.done:
			lines, exitErr := run.snapshot()
			if exitErr == nil && d.orchUp(ctx, cli, creds) {
				return nil, nil
			}
			return nil, classifyTunnelError(lines, exitErr, creds)
		case <-ctx.Done():
			kill()
			return nil, fmt.Errorf("device-tunnel orchestrator start cancelled: %w", ctx.Err())
		case <-deadline.C:
			lines, _ := run.snapshot()
			kill()
			detail := summarizeLines(lines, creds)
			if detail == "" {
				detail = fmt.Sprintf("no answer from `status` after %s", timeout)
			}
			return nil, fmt.Errorf("%w: device-tunnel orchestrator did not come up: %s", cloud.ErrUpstream, detail)
		case <-time.After(poll):
		}
		if d.orchUp(ctx, cli, creds) {
			return run, nil
		}
	}
}

// dropHolder releases holder's claim on the orchestrator. When the last
// holder goes and the orchestrator is ours, it is stopped with a plain `stop`
// (which, unlike `stop --device-id`, ends the orchestrator itself, and with it
// every session on it). A release whose remote stop failed must therefore keep
// its holder instead of dropping it, and one that never reached ensureOrch
// must use dropHeldHolder.
func (d *Driver) dropHolder(holder string) {
	o := &d.orch
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.holders, holder)
	if len(o.holders) > 0 || o.run == nil {
		return
	}
	run := o.run
	o.run = nil
	if cli := d.findCLI(); cli != "" && !run.exited() {
		creds, _ := d.resolveCreds()
		ctx, cancel := context.WithTimeout(context.Background(), orchStopTimeout)
		_, _, _ = d.runner.Run(ctx, cli, dt("stop"), credEnv(creds))
		cancel()
	}
	_ = run.proc.Stop()
	select {
	case <-run.done:
	case <-time.After(5 * time.Second):
	}
}

// dropHeldHolder is dropHolder for a holder that may not be held. A release
// that never reached ensureOrch holds nothing, and dropHolder with no holders
// left would issue the plain `stop` that ends every session.
func (d *Driver) dropHeldHolder(holder string) {
	o := &d.orch
	o.mu.Lock()
	_, held := o.holders[holder]
	o.mu.Unlock()
	if held {
		d.dropHolder(holder)
	}
}
