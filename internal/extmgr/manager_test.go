//go:build !windows

package extmgr

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The fake extension is this test binary run again with
// LOUPE_EXTMGR_HELPER=1. It takes the flags loupe starts an extension with
// and registers with the fakeRegistry at -loupe, as a real one registers
// with loupe. LOUPE_EXTMGR_HELPER_* variables pick what it does.
func TestMain(m *testing.M) {
	if os.Getenv("LOUPE_EXTMGR_HELPER") == "1" {
		helperMain()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// helperReport is the fake extension's registration body.
type helperReport struct {
	Name       string   `json:"name"`
	URL        string   `json:"url"`
	Argv       []string `json:"argv"`
	Token      string   `json:"token"`
	PID        int      `json:"pid"`
	Grandchild int      `json:"grandchild"`
	Auth       string   `json:"-"`
}

var helperBinName = regexp.MustCompile(`^(.+)-[0-9a-f]{12}$`)

func helperMain() {
	fl := flag.NewFlagSet("helper", flag.ContinueOnError)
	loupe := fl.String("loupe", "", "")
	addr := fl.String("addr", "", "")
	fl.String("src", "", "")
	fl.String("data-dir", "", "")
	if err := fl.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if p := os.Getenv("LOUPE_EXTMGR_HELPER_STARTS"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(f, os.Getpid())
			f.Close()
		}
	}
	mode := os.Getenv("LOUPE_EXTMGR_HELPER_MODE")
	switch mode {
	case "exit1":
		fmt.Fprintln(os.Stderr, "no JDK")
		os.Exit(1)
	case "ignoreterm":
		signal.Ignore(syscall.SIGTERM)
	}
	grandchild := 0
	if os.Getenv("LOUPE_EXTMGR_HELPER_GRANDCHILD") == "1" {
		cmd := exec.Command("/bin/sleep", "30")
		if mode == "ignoreterm" {
			cmd = exec.Command("/bin/sh", "-c", `trap "" TERM; exec /bin/sleep 30`)
		}
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "grandchild:", err)
			os.Exit(3)
		}
		grandchild = cmd.Process.Pid
		if f := os.Getenv("LOUPE_EXTMGR_HELPER_GRANDCHILD_FILE"); f != "" {
			os.WriteFile(f+".tmp", []byte(strconv.Itoa(grandchild)), 0o644)
			os.Rename(f+".tmp", f)
		}
	}
	if d, err := time.ParseDuration(os.Getenv("LOUPE_EXTMGR_HELPER_DELAY")); err == nil {
		time.Sleep(d)
	}
	if *loupe != "" && mode != "noreg" {
		name := os.Getenv("LOUPE_EXTMGR_HELPER_NAME")
		if name == "" {
			if m := helperBinName.FindStringSubmatch(filepath.Base(os.Args[0])); m != nil {
				name = m[1]
			}
		}
		body, _ := json.Marshal(helperReport{
			Name: name, URL: "http://" + *addr, Argv: os.Args,
			Token: os.Getenv("LOUPE_TOKEN"), PID: os.Getpid(), Grandchild: grandchild,
		})
		req, _ := http.NewRequest(http.MethodPost, *loupe+"/api/extensions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+os.Getenv("LOUPE_TOKEN"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, "register:", err)
			os.Exit(4)
		}
		resp.Body.Close()
		fmt.Println("registered as", name)
	}
	if mode == "regexit" {
		os.Exit(1)
	}
	time.Sleep(time.Hour)
}

// fakeRegistry is loupe's extension registry as the Manager sees it.
type fakeRegistry struct {
	srv     *httptest.Server
	mu      sync.Mutex
	regs    map[string]string
	reports map[string]helperReport
	deregs  []string
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{regs: map[string]string{}, reports: map[string]helperReport{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/api/extensions" {
			http.NotFound(w, req)
			return
		}
		var rep helperReport
		if err := json.NewDecoder(req.Body).Decode(&rep); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rep.Auth = req.Header.Get("Authorization")
		r.mu.Lock()
		r.regs[rep.Name] = rep.URL
		r.reports[rep.Name] = rep
		r.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRegistry) Registered() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.regs)
}

func (r *fakeRegistry) Deregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.regs, name)
	r.deregs = append(r.deregs, name)
}

func (r *fakeRegistry) set(name, url string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.regs[name] = url
}

func (r *fakeRegistry) report(name string) (helperReport, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rep, ok := r.reports[name]
	return rep, ok
}

func (r *fakeRegistry) deregistered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.deregs)
}

// fakeGitHub serves the remote index at /index.json (a 500 while index is
// nil) and a tarball for every other path, recording those paths.
type fakeGitHub struct {
	srv     *httptest.Server
	mu      sync.Mutex
	index   []byte
	tarball []byte
	reqs    []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.URL.Path == "/index.json" {
			if g.index == nil {
				http.Error(w, "index unavailable", http.StatusInternalServerError)
				return
			}
			w.Write(g.index)
			return
		}
		g.reqs = append(g.reqs, r.URL.Path)
		if g.tarball == nil {
			http.Error(w, "no fetch expected", http.StatusInternalServerError)
			return
		}
		w.Write(g.tarball)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) serveIndex(ref string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.index = []byte(`{"liveswap": {"url": "https://github.com/bmcreations/liveswap", "ref": "` + ref + `"}}`)
}

func (g *fakeGitHub) serveTarball(b []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tarball = b
}

func (g *fakeGitHub) fetches() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.reqs)
}

const testToken = "test-token-0123456789"

const (
	oldSHA = "1111111111111111111111111111111111111111"
	newSHA = "2222222222222222222222222222222222222222"
)

var liveswapRef = EmbeddedIndex()["liveswap"].Ref

type harness struct {
	t      *testing.T
	cfg    Config
	paths  Paths
	store  Store
	reg    *fakeRegistry
	gh     *fakeGitHub
	starts string
	m      *Manager

	mu   sync.Mutex
	runs [][]string
	// build, when set, replaces copySelf as the fake go build.
	build func(bin string) error
}

// newHarness sets env, as K=V, for the fake extension and builds a Config
// against a fake registry and a fake GitHub. A test may change h.cfg before
// it calls h.manager. Set env here, not with t.Setenv after: the Manager's
// Shutdown has to run before the environment is restored.
func newHarness(t *testing.T, env ...string) *harness {
	t.Helper()
	var logMu sync.Mutex
	ended := false
	t.Cleanup(func() {
		logMu.Lock()
		ended = true
		logMu.Unlock()
	})
	dir := t.TempDir()
	h := &harness{t: t, starts: filepath.Join(dir, "starts")}
	t.Setenv("LOUPE_EXTMGR_HELPER", "1")
	t.Setenv("LOUPE_EXTMGR_HELPER_STARTS", h.starts)
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	h.reg = newFakeRegistry(t)
	h.gh = newFakeGitHub(t)
	h.paths = Paths{Root: filepath.Join(dir, "ext")}
	h.store = Store{Path: filepath.Join(dir, "managed-extensions.json")}
	h.cfg = Config{
		Paths: h.paths,
		Store: h.store,
		Fetcher: &Fetcher{
			HTTP:     h.gh.srv.Client(),
			APIBase:  h.gh.srv.URL,
			IndexURL: h.gh.srv.URL + "/index.json",
			LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
			Run:      h.run,
		},
		LoupeURL:   h.reg.srv.URL,
		Token:      testToken,
		Registered: h.reg.Registered,
		Deregister: h.reg.Deregister,
		Logf: func(format string, a ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			if !ended {
				t.Logf(format, a...)
			}
		},
		StopTimeout:     5 * time.Second,
		RegisterTimeout: 30 * time.Second,
		Sleep:           func(ctx context.Context, d time.Duration) { sleepCtx(ctx, 10*time.Millisecond) },
	}
	return h
}

func (h *harness) manager() *Manager {
	h.m = New(h.cfg)
	h.t.Cleanup(h.m.Shutdown)
	return h.m
}

// run fakes go build by copying this test binary to its -o path. Any other
// command fails.
func (h *harness) run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	h.runs = append(h.runs, append([]string{filepath.Base(name)}, args...))
	build := h.build
	h.mu.Unlock()
	if filepath.Base(name) == "go" && len(args) == 4 && args[0] == "build" && args[1] == "-o" {
		if build != nil {
			return nil, build(args[2])
		}
		return nil, copySelf(args[2])
	}
	return nil, fmt.Errorf("unexpected command %s %q", name, args)
}

func (h *harness) ran() [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.runs)
}

// startPIDs answers the pid of every fake extension started so far.
func (h *harness) startPIDs() []int {
	b, _ := os.ReadFile(h.starts)
	var pids []int
	for _, l := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(l); err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

func (h *harness) waitRegistered(name string) helperReport {
	h.t.Helper()
	var rep helperReport
	waitFor(h.t, name+" to register", 20*time.Second, func() bool {
		var ok bool
		rep, ok = h.reg.report(name)
		_, reg := h.reg.Registered()[name]
		return ok && reg
	})
	return rep
}

func (h *harness) stored(name string) Entry {
	h.t.Helper()
	entries, err := h.store.Load()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name == name {
			return e
		}
	}
	h.t.Fatalf("no stored entry for %s in %+v", name, entries)
	return Entry{}
}

// copySelf puts this test binary at dst: a hard link when it can, else a copy.
func copySelf(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Link(self, dst); err == nil {
		return nil
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func installHelper(t *testing.T, bin string) {
	t.Helper()
	if err := copySelf(bin); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func gone(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }

func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	if pid <= 1 {
		t.Fatalf("%s: no pid", what)
	}
	waitFor(t, what+fmt.Sprintf(" (pid %d) to be gone", pid), 5*time.Second, func() bool { return gone(pid) })
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestAddWaitsForRegistration(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_DELAY=300ms")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()

	st, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	if u := h.reg.Registered()["liveswap"]; u != fmt.Sprintf("http://127.0.0.1:%d", st.Port) {
		t.Fatalf("registered at %q when Add returned, want port %d", u, st.Port)
	}
	want := Status{Name: "liveswap", Official: true, Ref: "pin", Commit: liveswapRef, Port: st.Port,
		State: "running", PID: st.PID, Log: h.paths.Log("liveswap")}
	if st != want || st.PID <= 0 || st.Port <= 0 {
		t.Fatalf("Add = %+v, want %+v", st, want)
	}
	if l := m.List(); len(l) != 1 || l[0] != st {
		t.Fatalf("List() = %+v, want [%+v]", l, st)
	}
	e := h.stored("liveswap")
	if e.Track != "pin" || e.Ref != liveswapRef || e.PinFrom != "embedded" || e.Commit != liveswapRef || e.Port != st.Port || e.URL != "" {
		t.Fatalf("stored %+v", e)
	}
}

func TestAddUsesTheRemoteIndex(t *testing.T) {
	h := newHarness(t)
	h.gh.serveIndex(liveswapRef)
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	if _, err := h.manager().Add(context.Background(), AddRequest{Name: "liveswap"}); err != nil {
		t.Fatal(err)
	}
	if e := h.stored("liveswap"); e.PinFrom != "remote" {
		t.Fatalf("PinFrom = %q, want remote", e.PinFrom)
	}
}

func TestAddNameMismatchStopsIt(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_NAME=other", "LOUPE_EXTMGR_HELPER_GRANDCHILD=1")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()

	_, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err == nil || !strings.Contains(err.Error(), `it registered as "other"; install it as other`) {
		t.Fatalf("Add err = %v", err)
	}
	rep, ok := h.reg.report("other")
	if !ok {
		t.Fatal("the helper never registered")
	}
	waitGone(t, "helper", rep.PID)
	waitGone(t, "grandchild", rep.Grandchild)
	if _, ok := h.reg.Registered()["other"]; ok {
		t.Error(`"other" is still registered`)
	}
	if entries, _ := h.store.Load(); len(entries) != 0 {
		t.Errorf("stored %+v after a failed add", entries)
	}
	if l := m.List(); len(l) != 0 {
		t.Errorf("List() = %+v after a failed first add", l)
	}
}

func TestAddExitBeforeRegisterReturnsLogTail(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=exit1")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()

	start := time.Now()
	_, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err == nil {
		t.Fatal("Add succeeded")
	}
	for _, want := range []string{"liveswap exited before it registered", "exit status 1", "no JDK"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "did not register") {
		t.Errorf("err = %q, waited out the timeout", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Add took %s", d)
	}
}

// A first install that fails leaves no directory behind: with no entry,
// Remove can't reach it.
func TestFailedFirstAddLeavesNothing(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=exit1")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()

	if _, err := m.Add(context.Background(), AddRequest{Name: "liveswap"}); err == nil {
		t.Fatal("Add succeeded")
	}
	if _, err := os.Stat(h.paths.Dir("liveswap")); !os.IsNotExist(err) {
		t.Errorf("Stat(%s) = %v, want it gone", h.paths.Dir("liveswap"), err)
	}
	if l := m.List(); len(l) != 0 {
		t.Errorf("List = %+v, want none", l)
	}
}

func TestAddTimesOutWaitingForRegistration(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=noreg")
	h.cfg.RegisterTimeout = 300 * time.Millisecond
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))

	_, err := h.manager().Add(context.Background(), AddRequest{Name: "liveswap"})
	if err == nil || !strings.Contains(err.Error(), "liveswap did not register within 300ms") {
		t.Fatalf("Add err = %v", err)
	}
	pids := h.startPIDs()
	if len(pids) != 1 {
		t.Fatalf("started %v", pids)
	}
	waitGone(t, "helper", pids[0])
}

// TestAddSortsRefusals checks the error types the routes map to status codes:
// a request Add refuses up front is an InvalidError, and a name the index
// doesn't list is an UnknownError, not an InvalidError.
func TestAddSortsRefusals(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	for _, req := range []AddRequest{
		{Name: "liveswap", Env: map[string]string{"HOME": "/x"}},
		{Name: "Bad Name"},
		{Name: "stub", URL: "file:///tmp/stub"},
		{Name: "liveswap", Ref: "-bad"},
	} {
		_, err := m.Add(context.Background(), req)
		if _, ok := errors.AsType[*InvalidError](err); !ok {
			t.Errorf("Add(%+v) err = %v, want an InvalidError", req, err)
		}
	}
	_, err := m.Add(context.Background(), AddRequest{Name: "nosuch"})
	if _, ok := errors.AsType[*UnknownError](err); !ok {
		t.Errorf("unknown name err = %v, want an UnknownError", err)
	}
	if _, ok := errors.AsType[*InvalidError](err); ok {
		t.Errorf("unknown name err = %v is also an InvalidError", err)
	}
	if pids := h.startPIDs(); len(pids) != 0 {
		t.Errorf("started %v", pids)
	}
}

func TestAddRefusesNameRegisteredElsewhere(t *testing.T) {
	h := newHarness(t)
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	h.reg.set("liveswap", "http://127.0.0.1:9")

	_, err := h.manager().Add(context.Background(), AddRequest{Name: "liveswap"})
	var re *RegisteredElsewhereError
	if !errors.As(err, &re) || re.Name != "liveswap" || re.URL != "http://127.0.0.1:9" {
		t.Fatalf("Add err = %v, want a RegisteredElsewhereError", err)
	}
	if pids := h.startPIDs(); len(pids) != 0 {
		t.Errorf("started %v", pids)
	}
	if u := h.reg.Registered()["liveswap"]; u != "http://127.0.0.1:9" {
		t.Errorf("the other copy's registration became %q", u)
	}
}

func TestAddPortFallsBackWhenTaken(t *testing.T) {
	indexPort := EmbeddedIndex()["liveswap"].Port
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", indexPort))
	if err == nil {
		defer ln.Close()
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatal(err)
	}
	h := newHarness(t)
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()

	first, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Port == indexPort {
		t.Fatalf("got the index port %d, which is taken", indexPort)
	}
	second, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Port != first.Port {
		t.Fatalf("second add moved from port %d to %d", first.Port, second.Port)
	}
	if second.PID == first.PID {
		t.Fatalf("second add kept pid %d; it should restart", first.PID)
	}
	waitGone(t, "first copy", first.PID)
}

func TestRestartBackoff(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=regexit")
	sleeps := make(chan time.Duration)
	release := make(chan struct{})
	h.cfg.Sleep = func(ctx context.Context, d time.Duration) {
		select {
		case sleeps <- d:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	var nowMu sync.Mutex
	now := time.Unix(1_700_000_000, 0)
	step := time.Millisecond
	h.cfg.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = now.Add(step)
		return now
	}
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()
	if _, err := m.Add(context.Background(), AddRequest{Name: "liveswap"}); err != nil {
		t.Fatal(err)
	}

	next := func() time.Duration {
		t.Helper()
		select {
		case d := <-sleeps:
			return d
		case <-time.After(20 * time.Second):
			t.Fatal("no restart")
			return 0
		}
	}
	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if d := next(); d != w {
			t.Fatalf("backoff %d = %s, want %s", i, d, w)
		}
		if i == 0 {
			if l := m.List(); len(l) != 1 || l[0].State != "restarting" || !strings.Contains(l[0].LastError, "exit status 1") {
				t.Fatalf("List() while backing off = %+v", l)
			}
		}
		if i == len(want)-1 {
			// The next copy runs 5 minutes before it exits.
			nowMu.Lock()
			step = 5 * time.Minute
			nowMu.Unlock()
		}
		release <- struct{}{}
	}
	if d := next(); d != time.Second {
		t.Fatalf("backoff after 5 minutes up = %s, want 1s", d)
	}
}

func TestShutdownTermThenKill(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=ignoreterm", "LOUPE_EXTMGR_HELPER_GRANDCHILD=1")
	h.cfg.StopTimeout = 200 * time.Millisecond
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()
	if _, err := m.Add(context.Background(), AddRequest{Name: "liveswap"}); err != nil {
		t.Fatal(err)
	}
	rep, _ := h.reg.report("liveswap")

	start := time.Now()
	m.Shutdown()
	d := time.Since(start)
	if d < 200*time.Millisecond {
		t.Errorf("Shutdown took %s; it should give SIGTERM StopTimeout first", d)
	}
	if d > 5*time.Second {
		t.Errorf("Shutdown took %s", d)
	}
	waitGone(t, "helper", rep.PID)
	waitGone(t, "grandchild", rep.Grandchild)
	if _, err := m.Add(context.Background(), AddRequest{Name: "liveswap"}); err == nil {
		t.Error("Add after Shutdown succeeded")
	}
}

func TestStaleCopyKilledOnlyWhenCommandMatches(t *testing.T) {
	h := newHarness(t)
	liveBin := h.paths.Bin("liveswap", oldSHA)
	otherBin := h.paths.Bin("other", oldSHA)
	installHelper(t, liveBin)
	installHelper(t, otherBin)
	if err := h.store.Save([]Entry{
		{Name: "liveswap", Official: true, Track: "main", Ref: "main", Commit: oldSHA, Port: freePort(t)},
		{Name: "other", URL: "https://github.com/owner/other", Track: "main", Ref: "main", Commit: oldSHA, Port: freePort(t)},
	}); err != nil {
		t.Fatal(err)
	}

	start := func(env []string, name string, args ...string) (*exec.Cmd, chan struct{}) {
		cmd := exec.Command(name, args...)
		cmd.Env = append(os.Environ(), env...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		t.Cleanup(func() { cmd.Process.Kill(); <-done })
		return cmd, done
	}
	// A copy of liveswap left by a loupe that died, with a child of its own:
	// no -loupe, so it doesn't register.
	gcFile := filepath.Join(t.TempDir(), "grandchild")
	stale, staleDone := start([]string{"LOUPE_EXTMGR_HELPER_GRANDCHILD=1", "LOUPE_EXTMGR_HELPER_GRANDCHILD_FILE=" + gcFile},
		liveBin, "-addr", "127.0.0.1:1")
	grandchild := 0
	waitFor(t, "the stale copy's child", 10*time.Second, func() bool {
		b, err := os.ReadFile(gcFile)
		grandchild, _ = strconv.Atoi(string(b))
		return err == nil && grandchild > 0
	})
	// A pid file whose pid now belongs to something else.
	unrelated, unrelatedDone := start(nil, "/bin/sleep", "30")
	write := func(name string, pid int, bin string) {
		if err := os.WriteFile(h.paths.PID(name), fmt.Appendf(nil, "%d\n%s\n", pid, bin), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("liveswap", stale.Process.Pid, liveBin)
	write("other", unrelated.Process.Pid, otherBin)

	h.manager().Start(context.Background())
	select {
	case <-staleDone:
	case <-time.After(15 * time.Second):
		t.Fatal("the stale copy is still running")
	}
	waitGone(t, "the stale copy's child", grandchild)
	h.waitRegistered("liveswap")
	h.waitRegistered("other")
	select {
	case <-unrelatedDone:
		t.Fatal("killed a process whose command isn't the recorded binary")
	default:
	}
}

// pinHarness stores e, installs its binary, and serves a tarball and a go
// that builds one.
func pinHarness(t *testing.T, e Entry) *harness {
	t.Helper()
	goDir, _ := fakeGo(t)
	h := newHarness(t)
	e.Env = map[string]string{"PATH": goDir}
	e.Port = freePort(t)
	installHelper(t, h.paths.Bin(e.Name, e.Commit))
	if err := h.store.Save([]Entry{e}); err != nil {
		t.Fatal(err)
	}
	h.gh.serveTarball(liveswapTarball(t))
	return h
}

func liveswapTarball(t *testing.T) []byte {
	return makeTarball(t, paxGlobal,
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "bmcreations-liveswap-x/main.go", Mode: 0o644}, body: "package main\n"})
}

// listed waits for List to hold just name in state, and answers its Status.
func listed(t *testing.T, m *Manager, name, state string) Status {
	t.Helper()
	var st Status
	waitFor(t, name+" to be "+state, 20*time.Second, func() bool {
		l := m.List()
		if len(l) == 1 {
			st = l[0]
		}
		return len(l) == 1 && st.Name == name && st.State == state
	})
	return st
}

func TestStartMovesPinFromRemote(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "pin", Ref: oldSHA, PinFrom: "remote", Commit: oldSHA})
	h.gh.serveIndex(newSHA)
	m := h.manager()
	m.Start(context.Background())

	rep := h.waitRegistered("liveswap")
	if got, want := h.gh.fetches(), []string{"/repos/bmcreations/liveswap/tarball/" + newSHA}; !slices.Equal(got, want) {
		t.Fatalf("fetched %q, want %q", got, want)
	}
	if rep.Argv[0] != h.paths.Bin("liveswap", newSHA) {
		t.Fatalf("started %s", rep.Argv[0])
	}
	e := h.stored("liveswap")
	if e.Track != "pin" || e.Ref != newSHA || e.Commit != newSHA || e.PinFrom != "remote" {
		t.Fatalf("stored %+v", e)
	}
	if l := m.List(); len(l) != 1 || l[0].Commit != newSHA {
		t.Fatalf("List() = %+v", l)
	}
}

func TestStartOfflineKeepsRemotePin(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "pin", Ref: oldSHA, PinFrom: "remote", Commit: oldSHA})
	h.manager().Start(context.Background())

	rep := h.waitRegistered("liveswap")
	if got := h.gh.fetches(); len(got) != 0 {
		t.Fatalf("fetched %q", got)
	}
	if got := h.ran(); len(got) != 0 {
		t.Fatalf("ran %q", got)
	}
	if rep.Argv[0] != h.paths.Bin("liveswap", oldSHA) {
		t.Fatalf("started %s", rep.Argv[0])
	}
	if e := h.stored("liveswap"); e.Ref != oldSHA || e.Commit != oldSHA || e.PinFrom != "remote" {
		t.Fatalf("stored %+v", e)
	}
}

func TestStartOfflineMovesEmbeddedPin(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "pin", Ref: oldSHA, PinFrom: "embedded", Commit: oldSHA})
	h.manager().Start(context.Background())

	rep := h.waitRegistered("liveswap")
	if got, want := h.gh.fetches(), []string{"/repos/bmcreations/liveswap/tarball/" + liveswapRef}; !slices.Equal(got, want) {
		t.Fatalf("fetched %q, want %q", got, want)
	}
	if rep.Argv[0] != h.paths.Bin("liveswap", liveswapRef) {
		t.Fatalf("started %s", rep.Argv[0])
	}
	if e := h.stored("liveswap"); e.Ref != liveswapRef || e.Commit != liveswapRef || e.PinFrom != "embedded" {
		t.Fatalf("stored %+v", e)
	}
}

func TestStartNeverMovesTrackMain(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "main", Ref: "main", Commit: oldSHA})
	h.gh.serveIndex(newSHA)
	h.manager().Start(context.Background())

	rep := h.waitRegistered("liveswap")
	if got := h.gh.fetches(); len(got) != 0 {
		t.Fatalf("fetched %q", got)
	}
	if rep.Argv[0] != h.paths.Bin("liveswap", oldSHA) {
		t.Fatalf("started %s", rep.Argv[0])
	}
}

func TestStartPinMoveFailureRunsInstalledBinary(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "pin", Ref: oldSHA, PinFrom: "embedded", Commit: oldSHA})
	h.gh.serveTarball(nil)
	m := h.manager()
	m.Start(context.Background())

	rep := h.waitRegistered("liveswap")
	if rep.Argv[0] != h.paths.Bin("liveswap", oldSHA) {
		t.Fatalf("started %s", rep.Argv[0])
	}
	st := listed(t, m, "liveswap", "running")
	if st.Commit != oldSHA || !strings.Contains(st.Note, "moving the pin to "+liveswapRef) || st.LastError != "" {
		t.Fatalf("List() = %+v", st)
	}
	if e := h.stored("liveswap"); e.Ref != oldSHA || e.Commit != oldSHA || e.PinFrom != "embedded" {
		t.Fatalf("stored %+v", e)
	}

	// The next start tries the move again, and this time it fetches.
	m.Shutdown()
	h.gh.serveTarball(liveswapTarball(t))
	m = h.manager()
	m.Start(context.Background())
	waitFor(t, "liveswap to start at the new pin", 20*time.Second, func() bool {
		rep, ok := h.reg.report("liveswap")
		_, reg := h.reg.Registered()["liveswap"]
		return ok && reg && rep.Argv[0] == h.paths.Bin("liveswap", liveswapRef)
	})
	if e := h.stored("liveswap"); e.Ref != liveswapRef || e.Commit != liveswapRef {
		t.Fatalf("stored %+v after the second start", e)
	}
	if st := listed(t, m, "liveswap", "running"); st.Commit != liveswapRef || st.Note != "" {
		t.Fatalf("List() = %+v after the second start", st)
	}
}

func TestStartPinMoveFailureWithoutBinaryFails(t *testing.T) {
	h := pinHarness(t, Entry{Name: "liveswap", Official: true, Track: "pin", Ref: oldSHA, PinFrom: "embedded", Commit: oldSHA})
	h.gh.serveTarball(nil)
	if err := os.Remove(h.paths.Bin("liveswap", oldSHA)); err != nil {
		t.Fatal(err)
	}
	m := h.manager()
	m.Start(context.Background())

	st := listed(t, m, "liveswap", "failed")
	if !strings.Contains(st.LastError, "moving the pin to "+liveswapRef) || st.PID != 0 || st.Commit != oldSHA {
		t.Fatalf("List() = %+v", st)
	}
	if pids := h.startPIDs(); len(pids) != 0 {
		t.Fatalf("started %v", pids)
	}
	if e := h.stored("liveswap"); e.Ref != oldSHA || e.Commit != oldSHA {
		t.Fatalf("stored %+v", e)
	}
}

// reAdd installs liveswap at the index's pin, then asks for it at newSHA
// with build as the fake go build, and answers the first copy's Status and
// the second Add's error.
func reAdd(t *testing.T, h *harness, build func(bin string) error) (*Manager, Status, error) {
	t.Helper()
	goDir, _ := fakeGo(t)
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()
	first, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	h.gh.serveTarball(liveswapTarball(t))
	h.mu.Lock()
	h.build = build
	h.mu.Unlock()
	_, err = m.Add(context.Background(), AddRequest{Name: "liveswap", Ref: newSHA, Env: map[string]string{"PATH": goDir}})
	return m, first, err
}

func TestReAddBuildFailureKeepsOldCopy(t *testing.T) {
	h := newHarness(t)
	m, first, err := reAdd(t, h, func(string) error { return errors.New("no JDK") })
	if err == nil || !strings.Contains(err.Error(), "no JDK") {
		t.Fatalf("Add = %v, want the build's error", err)
	}
	if gone(first.PID) {
		t.Fatal("the installed copy stopped")
	}
	if st := listed(t, m, "liveswap", "running"); st.PID != first.PID || st.Commit != liveswapRef || st.Ref != "pin" {
		t.Fatalf("List() = %+v, want the first copy %+v", st, first)
	}
	if e := h.stored("liveswap"); e.Track != "pin" || e.Commit != liveswapRef {
		t.Fatalf("stored %+v", e)
	}
}

func TestReAddStartFailureRestartsOldCopy(t *testing.T) {
	h := newHarness(t)
	m, first, err := reAdd(t, h, func(bin string) error {
		return os.WriteFile(bin, []byte("#!/bin/sh\necho no JDK >&2\nexit 1\n"), 0o755)
	})
	if err == nil || !strings.Contains(err.Error(), "exited before it registered") || !strings.Contains(err.Error(), "no JDK") {
		t.Fatalf("Add = %v, want the new copy's exit", err)
	}
	waitGone(t, "the first copy", first.PID)
	waitFor(t, "the installed copy to run again", 20*time.Second, func() bool {
		rep, ok := h.reg.report("liveswap")
		u, reg := h.reg.Registered()["liveswap"]
		return ok && reg && rep.PID != first.PID && rep.Argv[0] == h.paths.Bin("liveswap", liveswapRef) && urlPort(u) == first.Port
	})
	st := listed(t, m, "liveswap", "running")
	if st.Commit != liveswapRef || st.Ref != "pin" || st.Port != first.Port || !strings.Contains(st.Note, "ext add failed") {
		t.Fatalf("List() = %+v", st)
	}
	if e := h.stored("liveswap"); e.Track != "pin" || e.Commit != liveswapRef {
		t.Fatalf("stored %+v", e)
	}
}

func TestRemoveDeletesDirAndDeregisters(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_GRANDCHILD=1")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	m := h.manager()
	if _, err := m.Add(context.Background(), AddRequest{Name: "liveswap"}); err != nil {
		t.Fatal(err)
	}
	rep, _ := h.reg.report("liveswap")

	if err := m.Remove(context.Background(), "liveswap"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.paths.Dir("liveswap")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("dir: %v", err)
	}
	if _, ok := h.reg.Registered()["liveswap"]; ok || !slices.Contains(h.reg.deregistered(), "liveswap") {
		t.Error("liveswap was not deregistered")
	}
	waitGone(t, "helper", rep.PID)
	waitGone(t, "grandchild", rep.Grandchild)
	if entries, _ := h.store.Load(); len(entries) != 0 {
		t.Errorf("stored %+v", entries)
	}
	if l := m.List(); len(l) != 0 {
		t.Errorf("List() = %+v", l)
	}
	for _, name := range []string{"liveswap", "../x", "none"} {
		if err := m.Remove(context.Background(), name); !errors.Is(err, ErrNotManaged) {
			t.Errorf("Remove(%q) = %v, want ErrNotManaged", name, err)
		}
	}
}

func TestChildGetsTokenInEnvNotArgs(t *testing.T) {
	h := newHarness(t)
	bin := h.paths.Bin("liveswap", liveswapRef)
	installHelper(t, bin)
	st, err := h.manager().Add(context.Background(), AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	rep, _ := h.reg.report("liveswap")
	want := []string{bin, "-loupe", h.reg.srv.URL, "-addr", fmt.Sprintf("127.0.0.1:%d", st.Port),
		"-src", h.paths.Src("liveswap", liveswapRef), "-data-dir", h.paths.Data("liveswap")}
	if !slices.Equal(rep.Argv, want) {
		t.Fatalf("argv = %q, want %q", rep.Argv, want)
	}
	if rep.Token != testToken || rep.Auth != "Bearer "+testToken {
		t.Fatalf("LOUPE_TOKEN = %q, Authorization %q", rep.Token, rep.Auth)
	}
	for _, a := range rep.Argv {
		if strings.Contains(a, testToken) {
			t.Fatalf("token in argv %q", rep.Argv)
		}
	}
}

func TestChildOutlivesAddContext(t *testing.T) {
	h := newHarness(t)
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	ctx, cancel := context.WithCancel(context.Background())
	st, err := h.manager().Add(ctx, AddRequest{Name: "liveswap"})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(500 * time.Millisecond)
	if gone(st.PID) {
		t.Fatal("the extension stopped with Add's context")
	}
	if pids := h.startPIDs(); len(pids) != 1 {
		t.Fatalf("started %v", pids)
	}
}

func TestAddIgnoresStaleRegistration(t *testing.T) {
	h := newHarness(t, "LOUPE_EXTMGR_HELPER_MODE=exit1")
	installHelper(t, h.paths.Bin("liveswap", liveswapRef))
	port := freePort(t)
	if err := h.store.Save([]Entry{{Name: "liveswap", Official: true, Track: "pin", Ref: liveswapRef,
		PinFrom: "embedded", Commit: liveswapRef, Port: port}}); err != nil {
		t.Fatal(err)
	}
	// A registration left by the last copy, which hasn't expired yet.
	h.reg.set("liveswap", fmt.Sprintf("http://127.0.0.1:%d", port))
	m := h.manager()

	_, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
	if err == nil || !strings.Contains(err.Error(), "exited before it registered") {
		t.Fatalf("Add err = %v, want the exit error", err)
	}
	if l := m.List(); len(l) != 1 || l[0].State != "failed" || !strings.Contains(l[0].LastError, "no JDK") {
		t.Fatalf("List() = %+v", l)
	}
}

func TestNoRestartAfterShutdownOrRemove(t *testing.T) {
	for _, stop := range []string{"shutdown", "remove"} {
		t.Run(stop, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Sleep = func(ctx context.Context, d time.Duration) {}
			installHelper(t, h.paths.Bin("liveswap", liveswapRef))
			m := h.manager()
			st, err := m.Add(context.Background(), AddRequest{Name: "liveswap"})
			if err != nil {
				t.Fatal(err)
			}
			// The control: a copy that dies is restarted.
			syscall.Kill(st.PID, syscall.SIGKILL)
			waitFor(t, "a restart", 15*time.Second, func() bool { return len(h.startPIDs()) == 2 })
			pids := h.startPIDs()
			waitFor(t, "the restarted copy to register", 15*time.Second, func() bool {
				rep, _ := h.reg.report("liveswap")
				_, ok := h.reg.Registered()["liveswap"]
				return ok && rep.PID == pids[1]
			})

			switch stop {
			case "shutdown":
				m.Shutdown()
			case "remove":
				if err := m.Remove(context.Background(), "liveswap"); err != nil {
					t.Fatal(err)
				}
			}
			waitGone(t, "restarted copy", pids[1])
			time.Sleep(time.Second)
			if got := h.startPIDs(); len(got) != 2 {
				t.Fatalf("started %v after %s", got, stop)
			}
		})
	}
}
