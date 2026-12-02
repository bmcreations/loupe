package extmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxLogBytes  = 10 << 20
	firstBackoff = time.Second
	maxBackoff   = time.Minute
	// resetUptime is how long a copy has to run for the next restart to
	// wait firstBackoff again.
	resetUptime = 5 * time.Minute
	tailLines   = 40
)

// Config is what a Manager needs from the server it runs in.
type Config struct {
	Paths   Paths
	Store   Store
	Fetcher *Fetcher
	// LoupeURL is the server's URL, passed to each extension as -loupe.
	LoupeURL string
	// Token is passed to each extension as LOUPE_TOKEN, never on its
	// command line.
	Token string
	// Registered answers the registry's extensions, name to URL.
	Registered func() map[string]string
	// Deregister drops name from the registry.
	Deregister func(name string)
	Logf       func(format string, a ...any)
	// StopTimeout is how long a stopping extension gets between SIGTERM
	// and SIGKILL; 0 means 10 s.
	StopTimeout time.Duration
	// RegisterTimeout is how long Add waits for a started extension to
	// register; 0 means 60 s.
	RegisterTimeout time.Duration
	// Now and Sleep time the restart backoff; nil means the real clock.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration)
}

// AddRequest is ext add's input. Env is the CLI's environment, from
// EnvAllowlist only.
type AddRequest struct {
	Name string
	URL  string
	Ref  string
	Env  map[string]string
}

// Status is one managed extension as GET /api/extensions lists it.
type Status struct {
	Name     string `json:"name"`
	Official bool   `json:"official"`
	URL      string `json:"url,omitempty"`
	// Ref is what it tracks: "pin" for the index's ref, else the --ref
	// given, or "" for the repo's default branch.
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
	Port   int    `json:"port"`
	// State is building, starting, running, restarting or failed.
	State     string `json:"state"`
	PID       int    `json:"pid,omitempty"`
	Log       string `json:"log"`
	LastError string `json:"lastError,omitempty"`
	// Note says why it runs the commit it does rather than the one last
	// asked for: a pin move at start, or an ext add, that failed.
	Note string `json:"note,omitempty"`
}

// ErrNotManaged is Remove's answer for a name loupe doesn't manage.
var ErrNotManaged = errors.New("not a managed extension")

// RegisteredElsewhereError is Add's answer when the name is registered from
// a URL that isn't the managed copy's.
type RegisteredElsewhereError struct {
	Name, URL string
}

func (e *RegisteredElsewhereError) Error() string {
	return fmt.Sprintf("%s is already registered from %s, outside loupe; stop that copy first", e.Name, e.URL)
}

// InvalidError is Add's answer to a request it refuses before doing anything:
// a bad name, ref, repo URL or env.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

// ErrShutdown is Add's and Remove's answer once Shutdown has begun.
var ErrShutdown = errors.New("loupe is shutting down")

// Manager installs managed extensions and runs each as a child of loupe in
// a process group of its own, restarting it when it exits.
type Manager struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	// wg counts every operation and supervisor still running; Shutdown
	// waits for it.
	wg      sync.WaitGroup
	storeMu sync.Mutex

	mu     sync.Mutex
	closed bool
	exts   map[string]*ext
}

type ext struct {
	// op serializes Add, Remove and Start's work on one extension.
	op sync.Mutex

	// The rest is guarded by Manager.mu.
	entry        *Entry
	state        string
	lastErr      string
	note         string
	pid          int
	sup          *supervisor
	startPending bool
}

type supervisor struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// proc is one started copy of an extension. Its pid leads its process group.
type proc struct {
	pid      int
	done     chan struct{}
	err      error // set before done closes
	started  time.Time
	logPath  string
	logStart int64
}

// New answers a Manager for cfg. It starts nothing until Start or Add.
func New(cfg Config) *Manager {
	if cfg.Fetcher == nil {
		cfg.Fetcher = &Fetcher{}
	}
	if cfg.Registered == nil {
		cfg.Registered = func() map[string]string { return nil }
	}
	if cfg.Deregister == nil {
		cfg.Deregister = func(string) {}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = 10 * time.Second
	}
	if cfg.RegisterTimeout <= 0 {
		cfg.RegisterTimeout = 60 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, ctx: ctx, cancel: cancel, exts: map[string]*ext{}}
}

// Start starts every stored extension in the background, after stopping
// a copy an earlier loupe left running. A pinned official extension moves
// to the index's ref first: the index on loupe's main when it loads, else
// the embedded one, but only if the pin came from the embedded index, so
// an offline start never moves a pin back. When the move fails and the
// installed binary is there, that binary starts, its Status.Note says why,
// and the next Start tries the move again.
func (m *Manager) Start(ctx context.Context) {
	entries, err := m.loadStore()
	if err != nil {
		m.cfg.Logf("extensions: %v", err)
		return
	}
	fctx, cancel := m.merge(ctx)
	idx := sync.OnceValues(func() (map[string]IndexEntry, bool) { return m.fetcher(nil).Index(fctx) })
	var pending sync.WaitGroup
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return
	}
	for _, e := range entries {
		if !ValidName(e.Name) || !shaPattern.MatchString(e.Commit) || e.Port < 1 || e.Port > 65535 {
			m.cfg.Logf("extensions: skipping a stored entry with name %q, commit %q, port %d", e.Name, e.Commit, e.Port)
			continue
		}
		if m.exts[e.Name] != nil {
			continue
		}
		x := &ext{entry: &e, state: "starting", startPending: true}
		m.exts[e.Name] = x
		m.wg.Add(1)
		pending.Add(1)
		go func() {
			defer m.wg.Done()
			defer pending.Done()
			m.startOne(fctx, x, e, idx)
		}()
	}
	m.mu.Unlock()
	go func() {
		pending.Wait()
		cancel()
	}()
}

func (m *Manager) startOne(ctx context.Context, x *ext, e Entry, idx func() (map[string]IndexEntry, bool)) {
	x.op.Lock()
	defer x.op.Unlock()
	m.mu.Lock()
	ok := m.exts[e.Name] == x && x.startPending && !m.closed
	x.startPending = false
	m.mu.Unlock()
	if !ok {
		return // an Add or Remove got there first
	}
	m.killStale(e.Name)
	ne, note, err := m.prepare(ctx, x, e, idx)
	var p *proc
	if err == nil {
		m.deregisterAt(ne.Name, ne.Port)
		p, err = m.spawn(ne)
	}
	if err != nil {
		m.cfg.Logf("extensions: %s: %v", e.Name, err)
		m.mu.Lock()
		x.entry, x.state, x.lastErr, x.note, x.pid = &e, "failed", err.Error(), "", 0
		m.mu.Unlock()
		return
	}
	m.supervise(x, ne, p, "starting", note)
	if err := Prune(m.cfg.Paths, ne.Name, ne.Commit); err != nil {
		m.cfg.Logf("extensions: %s: %v", ne.Name, err)
	}
}

// prepare answers the entry to start, with its binary built: e, or e moved
// to the index's ref when its pin moved. When the move fails and e's binary
// is there, it answers e and the failure as a note.
func (m *Manager) prepare(ctx context.Context, x *ext, e Entry, idx func() (map[string]IndexEntry, bool)) (Entry, string, error) {
	fe := m.fetcher(envList(e.Env))
	if e.Official && e.Track == "pin" {
		cur, remote := idx()
		if ie, ok := cur[e.Name]; ok && ie.Ref != e.Ref && (remote || e.PinFrom == "embedded") {
			ne, err := m.movePin(ctx, x, fe, e, ie, remote)
			if err == nil {
				return ne, "", nil
			}
			err = fmt.Errorf("moving the pin to %s: %w", ie.Ref, err)
			if !isFile(m.cfg.Paths.Bin(e.Name, e.Commit)) {
				return Entry{}, "", err
			}
			m.cfg.Logf("extensions: %s: %v; starting %s, as installed", e.Name, err, sha12(e.Commit))
			return e, firstLine(err.Error()), nil
		}
	}
	src := Source{Name: e.Name, URL: e.URL, Ref: e.Ref, Official: e.Official}
	if !isFile(m.cfg.Paths.Bin(e.Name, e.Commit)) && e.Official {
		cur, _ := idx()
		ie, ok := cur[e.Name]
		if !ok {
			return Entry{}, "", fmt.Errorf("%s is not in loupe's index any more, and its binary is gone", e.Name)
		}
		src.URL = ie.URL
	}
	return e, "", m.ensureBuilt(ctx, x, fe, src, e)
}

// movePin fetches and builds e at ie's ref and records it.
func (m *Manager) movePin(ctx context.Context, x *ext, fe *Fetcher, e Entry, ie IndexEntry, remote bool) (Entry, error) {
	src := Source{Name: e.Name, URL: ie.URL, Ref: ie.Ref, Official: true, Port: ie.Port}
	sha, err := fe.Resolve(ctx, src)
	if err != nil {
		return Entry{}, err
	}
	ne := e
	ne.Ref, ne.Commit, ne.PinFrom = ie.Ref, sha, "embedded"
	if remote {
		ne.PinFrom = "remote"
	}
	if err := m.ensureBuilt(ctx, x, fe, src, ne); err != nil {
		return Entry{}, err
	}
	if err := m.updateStore(ne); err != nil {
		return Entry{}, err
	}
	m.cfg.Logf("extensions: %s moved from %s to %s", e.Name, sha12(e.Commit), sha12(sha))
	return ne, nil
}

// Add installs an extension, or reinstalls one, and answers once it has
// registered. The copy it starts outlives ctx. When a reinstall fails, the
// installed copy runs on, or runs again if Add had stopped it, and Add still
// answers the error.
func (m *Manager) Add(ctx context.Context, req AddRequest) (st Status, err error) {
	ctx, cancel := m.merge(ctx)
	defer cancel()
	idx, remote := m.fetcher(nil).Index(ctx)
	src, err := ResolveSource(idx, req.Name, req.URL, req.Ref)
	if err != nil {
		if _, ok := errors.AsType[*UnknownError](err); ok {
			return Status{}, err
		}
		return Status{}, &InvalidError{err}
	}
	env, err := FilterEnv(req.Env)
	if err != nil {
		return Status{}, &InvalidError{err}
	}
	x, release, err := m.acquire(src.Name)
	if err != nil {
		return Status{}, err
	}
	defer release()
	old, err := m.storedEntry(src.Name)
	if err != nil {
		return Status{}, err
	}
	m.mu.Lock()
	x.startPending = false
	prev := x.entry
	if prev == nil {
		prev = old
	}
	m.mu.Unlock()
	stopped := false // whether this Add stopped a running copy
	defer func() {
		if err != nil {
			m.afterFailedAdd(x, src.Name, prev, stopped, err)
		}
	}()

	if u, ok := m.cfg.Registered()[src.Name]; ok && (old == nil || urlPort(u) != old.Port) {
		return Status{}, &RegisteredElsewhereError{Name: src.Name, URL: u}
	}
	fe := m.fetcher(envList(env))
	sha, err := fe.Resolve(ctx, src)
	if err != nil {
		return Status{}, err
	}
	e := Entry{Name: src.Name, Official: src.Official, Track: req.Ref, Ref: src.Ref, Commit: sha, Env: env}
	if !src.Official {
		e.URL = src.URL
	}
	if src.Official && req.Ref == "" {
		e.Track, e.PinFrom = "pin", "embedded"
		if remote {
			e.PinFrom = "remote"
		}
	}
	if err := m.ensureBuilt(ctx, x, fe, src, e); err != nil {
		return Status{}, err
	}
	if e.Port, err = m.pickPort(e.Name, old, src.Port); err != nil {
		return Status{}, err
	}

	stopped = m.stopSupervisor(x)
	m.killStale(e.Name)
	m.mu.Lock()
	ec := e
	x.entry, x.state, x.lastErr, x.note, x.pid = &ec, "starting", "", "", 0
	m.mu.Unlock()
	// Names already at the port aren't this copy registering under another
	// name: they are what the last copy left, and expire on their own.
	ignore := map[string]bool{}
	for n, u := range m.cfg.Registered() {
		if n != e.Name && urlPort(u) == e.Port {
			ignore[n] = true
		}
	}
	m.deregisterAt(e.Name, e.Port)
	p, err := m.spawn(e)
	if err != nil {
		return Status{}, err
	}
	m.mu.Lock()
	x.pid = p.pid
	m.mu.Unlock()
	if err := m.awaitRegistration(ctx, e, p, ignore); err != nil {
		return Status{}, err
	}
	if err := m.updateStore(e); err != nil {
		m.stopProc(p)
		m.deregisterAt(e.Name, e.Port)
		return Status{}, err
	}
	if err := Prune(m.cfg.Paths, e.Name, e.Commit); err != nil {
		m.cfg.Logf("extensions: %s: %v", e.Name, err)
	}
	return m.supervise(x, e, p, "running", ""), nil
}

// afterFailedAdd settles x after Add failed with err; x's op is held. A copy
// still running runs on. If Add stopped the running copy, the stored copy
// starts again when its binary is there; else it shows as failed. A fresh
// install leaves nothing.
func (m *Manager) afterFailedAdd(x *ext, name string, prev *Entry, stopped bool, err error) {
	m.mu.Lock()
	running, closed := x.sup != nil, m.closed
	m.mu.Unlock()
	if running {
		return
	}
	if prev == nil {
		// Delete before forget: once x is forgotten, another Add can acquire
		// the name and fetch into this directory.
		if rerr := os.RemoveAll(m.cfg.Paths.Dir(name)); rerr != nil {
			m.cfg.Logf("extensions: %s: %v", name, rerr)
		}
		m.forget(name, x)
		return
	}
	note := "ext add failed: " + firstLine(err.Error())
	if stored, serr := m.storedEntry(name); stopped && serr == nil && stored != nil && !closed && isFile(m.cfg.Paths.Bin(name, stored.Commit)) {
		m.deregisterAt(name, stored.Port)
		p, perr := m.spawn(*stored)
		if perr == nil {
			m.cfg.Logf("extensions: %s: %s; starting %s again", name, note, sha12(stored.Commit))
			m.supervise(x, *stored, p, "starting", note)
			return
		}
		m.cfg.Logf("extensions: %s: %v", name, perr)
	}
	m.mu.Lock()
	x.entry, x.state, x.lastErr, x.note, x.pid = prev, "failed", err.Error(), "", 0
	m.mu.Unlock()
}

// Remove stops name, drops its registration and deletes its directory.
func (m *Manager) Remove(ctx context.Context, name string) error {
	if !ValidName(name) {
		return ErrNotManaged
	}
	x, release, err := m.acquire(name)
	if err != nil {
		return err
	}
	defer release()
	stored, err := m.storedEntry(name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	x.startPending = false
	entry := x.entry
	m.mu.Unlock()
	if entry == nil {
		entry = stored
	}
	if entry == nil {
		m.forget(name, x)
		return ErrNotManaged
	}
	m.stopSupervisor(x)
	m.killStale(name)
	m.deregisterAt(name, entry.Port)
	if err := m.dropStored(name); err != nil {
		return err
	}
	// Delete before forget, as afterFailedAdd does.
	err = os.RemoveAll(m.cfg.Paths.Dir(name))
	m.forget(name, x)
	return err
}

// List answers every managed extension, by name.
func (m *Manager) List() []Status {
	reg := m.cfg.Registered()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Status{}
	for _, x := range m.exts {
		if x.entry == nil || x.state == "" {
			continue
		}
		out = append(out, m.status(x, reg))
	}
	slices.SortFunc(out, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Shutdown stops every extension, SIGTERM then SIGKILL after StopTimeout,
// and waits for them. Add and Remove fail after it.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.cancel()
	m.wg.Wait()
}

// status answers x as List shows it; m.mu is held. A copy that is starting
// shows as running once it has registered at its port.
func (m *Manager) status(x *ext, reg map[string]string) Status {
	e := x.entry
	st := Status{Name: e.Name, Official: e.Official, URL: e.URL, Ref: e.Track, Commit: e.Commit, Port: e.Port,
		State: x.state, PID: x.pid, Log: m.cfg.Paths.Log(e.Name), LastError: x.lastErr, Note: x.note}
	if st.State == "starting" && urlPort(reg[e.Name]) == e.Port {
		st.State = "running"
	}
	return st
}

// acquire answers name's ext with its op lock held, creating it if needed,
// and a release func. Each held ext counts in m.wg.
func (m *Manager) acquire(name string) (*ext, func(), error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, ErrShutdown
		}
		x := m.exts[name]
		if x == nil {
			x = &ext{}
			m.exts[name] = x
		}
		m.wg.Add(1)
		m.mu.Unlock()

		x.op.Lock()
		m.mu.Lock()
		same, closed := m.exts[name] == x, m.closed
		m.mu.Unlock()
		if same && !closed {
			return x, func() { x.op.Unlock(); m.wg.Done() }, nil
		}
		x.op.Unlock()
		m.wg.Done()
		if closed {
			return nil, nil, ErrShutdown
		}
	}
}

func (m *Manager) forget(name string, x *ext) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.exts[name] == x {
		delete(m.exts, name)
	}
}

// merge answers ctx, also cancelled when the Manager shuts down.
func (m *Manager) merge(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// fetcher answers a copy of the configured Fetcher with env as its
// captured environment.
func (m *Manager) fetcher(env []string) *Fetcher {
	f := *m.cfg.Fetcher
	f.Env = env
	if f.Logf == nil {
		f.Logf = m.cfg.Logf
	}
	return &f
}

// ensureBuilt fetches and builds e's binary unless it is there already.
func (m *Manager) ensureBuilt(ctx context.Context, x *ext, fe *Fetcher, src Source, e Entry) error {
	bin := m.cfg.Paths.Bin(e.Name, e.Commit)
	if isFile(bin) {
		return nil
	}
	m.mu.Lock()
	if x.sup == nil {
		ec := e
		x.entry, x.state, x.lastErr, x.note, x.pid = &ec, "building", "", "", 0
	}
	m.mu.Unlock()
	dir := m.cfg.Paths.Src(e.Name, e.Commit)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		if err := fe.Fetch(ctx, src, e.Commit, dir); err != nil {
			return fmt.Errorf("fetching %s at %s: %w", e.Name, sha12(e.Commit), err)
		}
	}
	if err := Build(ctx, fe.Run, fe.Env, dir, bin); err != nil {
		return fmt.Errorf("building %s: %w", e.Name, err)
	}
	return nil
}

// pickPort keeps old's port; else takes the index's port when no other
// entry has it and it is free; else any free port.
func (m *Manager) pickPort(name string, old *Entry, indexPort int) (int, error) {
	if old != nil && old.Port > 0 {
		return old.Port, nil
	}
	entries, err := m.loadStore()
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for _, e := range entries {
		if e.Name != name {
			used[e.Port] = true
		}
	}
	if indexPort > 0 && !used[indexPort] {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", indexPort)); err == nil {
			ln.Close()
			return indexPort, nil
		}
	}
	for range 20 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		if !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("found no free port")
}

// spawn starts e's binary in a process group of its own, its output
// appended to its log, and records it in the pid file.
func (m *Manager) spawn(e Entry) (*proc, error) {
	ps := m.cfg.Paths
	if err := os.MkdirAll(ps.Data(e.Name), 0o755); err != nil {
		return nil, err
	}
	logPath := ps.Log(e.Name)
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > maxLogBytes {
		os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	logStart, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	bin := ps.Bin(e.Name, e.Commit)
	cmd := exec.Command(bin,
		"-loupe", m.cfg.LoupeURL,
		"-addr", fmt.Sprintf("127.0.0.1:%d", e.Port),
		"-src", ps.Src(e.Name, e.Commit),
		"-data-dir", ps.Data(e.Name))
	cmd.Dir = ps.Dir(e.Name)
	cmd.Env = overlayEnv(os.Environ(), envList(e.Env), []string{"LOUPE_TOKEN=" + m.cfg.Token})
	cmd.Stdout, cmd.Stderr = f, f
	if err := startProcess(cmd); err != nil {
		return nil, fmt.Errorf("starting %s: %w", e.Name, err)
	}
	p := &proc{pid: cmd.Process.Pid, done: make(chan struct{}), started: m.cfg.Now(), logPath: logPath, logStart: logStart}
	pidFile := ps.PID(e.Name)
	if err := os.WriteFile(pidFile, fmt.Appendf(nil, "%d\n%s\n", p.pid, bin), 0o644); err != nil {
		m.cfg.Logf("extensions: %s: %v", e.Name, err)
	}
	go func() {
		p.err = cmd.Wait()
		if b, err := os.ReadFile(pidFile); err == nil && strings.HasPrefix(string(b), strconv.Itoa(p.pid)+"\n") {
			os.Remove(pidFile)
		}
		close(p.done)
	}()
	return p, nil
}

// awaitRegistration waits for e to register at its port. The copy is
// stopped unless it registers.
func (m *Manager) awaitRegistration(ctx context.Context, e Entry, p *proc, ignore map[string]bool) error {
	timer := time.NewTimer(m.cfg.RegisterTimeout)
	defer timer.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		exited := false
		select {
		case <-p.done:
			exited = true
		case <-tick.C:
		case <-timer.C:
			m.stopProc(p)
			m.deregisterAt(e.Name, e.Port)
			return fmt.Errorf("%s did not register within %s\n%s", e.Name, m.cfg.RegisterTimeout, p.tail())
		case <-ctx.Done():
			m.stopProc(p)
			m.deregisterAt(e.Name, e.Port)
			return ctx.Err()
		}
		other := ""
		for n, u := range m.cfg.Registered() {
			if urlPort(u) != e.Port {
				continue
			}
			if n == e.Name {
				return nil
			}
			if !ignore[n] {
				other = n
			}
		}
		switch {
		case other != "":
			m.stopProc(p)
			m.deregisterAt(other, e.Port)
			return fmt.Errorf("%s: it registered as %q; install it as %s", e.Name, other, other)
		case exited:
			m.stopProc(p)
			return fmt.Errorf("%s exited before it registered (%s)\n%s", e.Name, exitText(p.err), p.tail())
		}
	}
}

// supervise records p as x's running copy and restarts it each time it
// exits, until the Manager shuts down or x's supervisor is stopped. It
// answers x's status as it sets it. note lasts as long as this supervisor.
func (m *Manager) supervise(x *ext, e Entry, p *proc, state, note string) Status {
	ctx, cancel := context.WithCancel(m.ctx)
	sup := &supervisor{cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	ec := e
	x.entry, x.sup, x.pid, x.state, x.lastErr, x.note = &ec, sup, p.pid, state, "", note
	st := m.status(x, nil)
	m.wg.Add(1)
	m.mu.Unlock()
	go m.run(ctx, x, sup, e, p)
	return st
}

func (m *Manager) run(ctx context.Context, x *ext, sup *supervisor, e Entry, p *proc) {
	defer m.wg.Done()
	defer close(sup.done)
	defer sup.cancel()
	backoff := firstBackoff
	for {
		select {
		case <-ctx.Done():
			m.stopProc(p)
			m.deregisterAt(e.Name, e.Port)
			return
		case <-p.done:
		}
		m.stopProc(p) // anything it left in its group
		m.deregisterAt(e.Name, e.Port)
		if ctx.Err() != nil {
			return
		}
		if m.cfg.Now().Sub(p.started) >= resetUptime {
			backoff = firstBackoff
		}
		reason := "exited: " + exitText(p.err)
		m.cfg.Logf("extensions: %s %s; restarting in %s", e.Name, reason, backoff)
		m.setState(x, sup, "restarting", reason, 0)
		m.cfg.Sleep(ctx, backoff)
		if ctx.Err() != nil {
			return
		}
		backoff = min(2*backoff, maxBackoff)
		np, err := m.spawn(e)
		if err != nil {
			m.cfg.Logf("extensions: %s: %v", e.Name, err)
			m.setState(x, sup, "failed", err.Error(), 0)
			return
		}
		p = np
		m.setState(x, sup, "starting", reason, p.pid)
	}
}

// setState applies only while sup is still x's supervisor.
func (m *Manager) setState(x *ext, sup *supervisor, state, lastErr string, pid int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if x.sup == sup {
		x.state, x.lastErr, x.pid = state, lastErr, pid
	}
}

// stopSupervisor stops x's running copy and waits for it. It reports
// whether there was one.
func (m *Manager) stopSupervisor(x *ext) bool {
	m.mu.Lock()
	sup := x.sup
	x.sup = nil
	m.mu.Unlock()
	if sup == nil {
		return false
	}
	sup.cancel()
	<-sup.done
	return true
}

// stopProc stops p's whole process group: SIGTERM, then SIGKILL after
// StopTimeout.
func (m *Manager) stopProc(p *proc) {
	stopped := func() bool {
		select {
		case <-p.done:
			return !groupAlive(p.pid)
		default:
			return false
		}
	}
	if stopped() {
		return
	}
	signalGroup(p.pid, syscall.SIGTERM)
	if waitUntil(m.cfg.StopTimeout, stopped) {
		return
	}
	signalGroup(p.pid, syscall.SIGKILL)
	<-p.done
	waitUntil(time.Second, stopped)
}

// killStale stops the copy of name an earlier loupe left running, as its pid
// file records it, but only when that pid's command is the recorded binary:
// after a reboot or a long while the pid may be something else's.
func (m *Manager) killStale(name string) {
	pidFile := m.cfg.Paths.PID(name)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	defer os.Remove(pidFile)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		return
	}
	pid, err := strconv.Atoi(lines[0])
	bin := lines[1]
	if err != nil || pid <= 1 || filepath.Dir(bin) != m.cfg.Paths.Dir(name) || !pidAlive(pid) {
		return
	}
	if cmd, err := processCommand(pid); err != nil || (cmd != bin && !strings.HasPrefix(cmd, bin+" ")) {
		m.cfg.Logf("extensions: %s: pid %d is not %s any more; leaving it", name, pid, filepath.Base(bin))
		return
	}
	m.cfg.Logf("extensions: stopping the %s (pid %d) an earlier loupe left running", name, pid)
	signal, alive := signalPID, pidAlive
	if getpgid(pid) == pid {
		signal, alive = signalGroup, groupAlive
	}
	gone := func() bool { return !alive(pid) }
	signal(pid, syscall.SIGTERM)
	if waitUntil(m.cfg.StopTimeout, gone) {
		return
	}
	signal(pid, syscall.SIGKILL)
	waitUntil(time.Second, gone)
}

// deregisterAt drops name's registration only when it is at port, so a
// copy outside loupe keeps its own.
func (m *Manager) deregisterAt(name string, port int) {
	if u, ok := m.cfg.Registered()[name]; ok && urlPort(u) == port {
		m.cfg.Deregister(name)
	}
}

func (m *Manager) loadStore() ([]Entry, error) {
	m.storeMu.Lock()
	defer m.storeMu.Unlock()
	return m.cfg.Store.Load()
}

func (m *Manager) storedEntry(name string) (*Entry, error) {
	entries, err := m.loadStore()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name == name {
			return &e, nil
		}
	}
	return nil, nil
}

func (m *Manager) updateStore(e Entry) error {
	m.storeMu.Lock()
	defer m.storeMu.Unlock()
	entries, err := m.cfg.Store.Load()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(entries, func(s Entry) bool { return s.Name == e.Name })
	if i >= 0 {
		entries[i] = e
	} else {
		entries = append(entries, e)
	}
	return m.cfg.Store.Save(entries)
}

func (m *Manager) dropStored(name string) error {
	m.storeMu.Lock()
	defer m.storeMu.Unlock()
	entries, err := m.cfg.Store.Load()
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(entries, func(s Entry) bool { return s.Name == name })
	return m.cfg.Store.Save(kept)
}

// tail answers the last lines this copy wrote to its log.
func (p *proc) tail() string {
	f, err := os.Open(p.logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	from := min(max(p.logStart, fi.Size()-256<<10), fi.Size())
	b, _ := io.ReadAll(io.NewSectionReader(f, from, fi.Size()-from))
	return lastLines(b, tailLines)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func exitText(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

func urlPort(raw string) int {
	u, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func waitUntil(d time.Duration, done func() bool) bool {
	deadline := time.Now().Add(d)
	for !done() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
