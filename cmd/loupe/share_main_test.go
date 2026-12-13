package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/tunnel"
	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
)

// The test binary doubles as the three programs the share tests run: the
// fake cloudflared (tunneltest.Main), an isolated loupe server, and the
// `loupe share` CLI. Each helper takes its argv from LOUPE_TEST_ARGS, a JSON
// list, so no test ever builds or runs the real binary or the launchd one.
const (
	envHelper  = "LOUPE_TEST_HELPER"
	envArgs    = "LOUPE_TEST_ARGS"
	envFakeDir = "LOUPE_TEST_FAKE_DIR"
)

func TestMain(m *testing.M) {
	tunneltest.Main()
	switch os.Getenv(envHelper) {
	case "server":
		var args []string
		_ = json.Unmarshal([]byte(os.Getenv(envArgs)), &args)
		os.Args = append([]string{"loupe"}, args...)
		main()
		os.Exit(0)
	case "share":
		var args []string
		_ = json.Unmarshal([]byte(os.Getenv(envArgs)), &args)
		if dir := os.Getenv(envFakeDir); dir != "" {
			shareTunnelDefaults = func(c *tunnel.Config) {
				c.HTTPClient = (&tunneltest.Fake{Dir: dir}).Client()
			}
		}
		if len(args) > 0 && args[0] == "sessions" {
			os.Exit(runSessions(args[1:]))
		}
		if len(args) > 0 && args[0] == "mcp" {
			os.Exit(runMCP(args[1:]))
		}
		os.Exit(runShare(args))
	}
	os.Exit(m.Run())
}

// testMaster is the isolated server's master token. It is a test value,
// and the tests grep every output for it.
const testMaster = "loupe-test-master-7f3a9c1e5b2d4f60a8e1"

// testServer is an isolated loupe server: synthetic target only, its own
// HOME, config, cache and trace, on a free loopback port.
type testServer struct {
	URL    string
	Addr   string
	Home   string
	Trace  string
	stdout *lockedBuffer
	stderr *lockedBuffer
	cmd    *exec.Cmd
	exe    string
	env    []string
}

// launch starts the server process and waits for it to answer.
func (s *testServer) launch(t *testing.T) {
	t.Helper()
	s.cmd = exec.Command(s.exe)
	s.cmd.Env = s.env
	s.cmd.Stdout, s.cmd.Stderr = s.stdout, s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := insecureClient()
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := c.Get(s.URL + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come up: %v\n%s", err, tail(s.stderr.String(), 40))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pidRunning reports whether pid is a live process. On Unix, Signal(0) probes
// the pid: only ESRCH or os.ErrProcessDone mean it is gone, so any other error
// (EPERM, say) still counts as running and waitGone cannot pass early. On
// Windows, Signal(0) always fails (os/exec_windows.go), so a successful
// os.FindProcess, which fails for a missing pid, stands in. That only keeps
// `make windows-check` vetting; loupe does not run on Windows and these
// tests are not run there.
func pidRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer p.Release()
	if runtime.GOOS == "windows" {
		return true
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || !(errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone))
}

func TestPidRunningSelf(t *testing.T) {
	if !pidRunning(os.Getpid()) {
		t.Fatal("pidRunning(os.Getpid()) = false, want true")
	}
}

// killPID kills pid, ignoring a process that is already gone.
func killPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
		_ = p.Release()
	}
}

// stop ends the server process with sig and waits for it, killing it if a
// graceful stop takes more than 15s.
func (s *testServer) stop(sig syscall.Signal) {
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	done := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(done) }()
	_ = s.cmd.Process.Signal(sig)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = s.cmd.Process.Kill()
		<-done
	}
	s.cmd = nil
}

// restart stops the server with sig and starts it again on the same
// address, HOME, config and trace, as launchd's supervisor would.
func (s *testServer) restart(t *testing.T, sig syscall.Signal) {
	t.Helper()
	s.stop(sig)
	s.launch(t)
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startTestServer(t *testing.T) *testServer {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a loupe server")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	s := &testServer{Addr: freePort(t), Home: home, Trace: filepath.Join(home, "trace.jsonl"),
		stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}
	// Without a certificate in its fresh HOME the server answers plain
	// HTTP, as an -insecure-http one does.
	s.URL = "http://" + s.Addr
	args, _ := json.Marshal([]string{
		"-synthetic", "-no-adb", "-no-simulators", "-no-ios-devices",
		"-config", filepath.Join(home, "config.json"), "-addr", s.Addr, "-trace", s.Trace,
	})
	// The synthetic target encodes with ffmpeg. The server gets a bin
	// directory holding only that, so nothing else from the developer's
	// PATH (a real cloudflared included) reaches the run.
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("the synthetic target needs ffmpeg on PATH")
	}
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ff, filepath.Join(bin, "ffmpeg")); err != nil {
		t.Fatal(err)
	}
	serverPath := bin + ":/usr/bin:/bin"
	s.exe = exe
	s.env = []string{
		envHelper + "=server", envArgs + "=" + string(args),
		"HOME=" + home, "TMPDIR=" + home, "PATH=" + serverPath,
		"LOUPE_TOKEN=" + testMaster, "LOUPE_FEEDBACK=0",
	}
	t.Cleanup(func() {
		s.stop(syscall.SIGKILL)
		if t.Failed() {
			t.Logf("server stderr:\n%s", tail(s.stderr.String(), 40))
		}
	})
	s.launch(t)
	return s
}

func insecureClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
}

// master sends a request to the server with the master token, directly.
func (s *testServer) master(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	return direct(t, s.URL, method, path, "Bearer "+testMaster, body)
}

func direct(t *testing.T, base, method, path, auth string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, base+path, rd)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := insecureClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// shareCLI runs `loupe share` as a child, with the fake cloudflared first
// on PATH and the fake edge as its health client.
type shareCLI struct {
	cmd    *exec.Cmd
	stdout *lockedBuffer
	stderr *lockedBuffer
	lines  chan string
	done   chan struct{}
	code   int
}

func runShareCLI(t *testing.T, fake *tunneltest.Fake, tmp string, args ...string) *shareCLI {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(args)
	c := &shareCLI{stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, lines: make(chan string, 64), done: make(chan struct{})}
	c.cmd = exec.Command(exe)
	env := []string{envHelper + "=share", envArgs + "=" + string(a),
		"HOME=" + tmp, "TMPDIR=" + tmp, "LOUPE_TOKEN=" + testMaster}
	if fake != nil {
		env = append(env, envFakeDir+"="+fake.Dir, "PATH="+fake.Dir+":/usr/bin:/bin")
	} else {
		env = append(env, "PATH=/usr/bin:/bin")
	}
	c.cmd.Env = env
	c.cmd.Stderr = c.stderr
	pr, pw := io.Pipe()
	c.cmd.Stdout = pw
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			_, _ = c.stdout.Write([]byte(sc.Text() + "\n"))
			select {
			case c.lines <- sc.Text():
			default:
			}
		}
	}()
	go func() {
		_ = c.cmd.Wait()
		pw.Close()
		c.code = c.cmd.ProcessState.ExitCode()
		close(c.done)
	}()
	// A test that fails part way still ends the share the way Ctrl-C does,
	// so teardown revokes it and stops cloudflared; only a CLI that will
	// not exit is killed.
	t.Cleanup(func() {
		_ = c.cmd.Process.Signal(os.Interrupt)
		select {
		case <-c.done:
		case <-time.After(8 * time.Second):
			_ = c.cmd.Process.Kill()
			<-c.done
		}
	})
	return c
}

// newFake is tunneltest.New plus a cleanup that kills any fake cloudflared
// (and grandchild) still running when the test ends, whatever the test did.
// Register it before the share that starts cloudflared, so it runs after
// that share's own cleanup.
func newFake(t *testing.T, b tunneltest.Behavior) *tunneltest.Fake {
	t.Helper()
	fake := tunneltest.New(t, b)
	t.Cleanup(func() {
		recs, _ := fake.Records()
		for _, r := range recs {
			for _, pid := range []int{r.PID, r.GrandchildPID} {
				// Only a pid still running the fake (or this test binary, for
				// the grandchild), never one the OS has since reused.
				if !pidRunning(pid) {
					continue
				}
				out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
				if cmd := string(out); err != nil || !(strings.HasPrefix(cmd, fake.Binary) || strings.HasPrefix(cmd, os.Args[0])) {
					continue
				}
				t.Logf("killing fake cloudflared %d left running", pid)
				killPID(pid)
			}
		}
	})
	return fake
}

// waitLine answers the first stdout line that starts with prefix.
func (c *shareCLI) waitLine(t *testing.T, prefix string, d time.Duration) string {
	t.Helper()
	timer := time.After(d)
	for {
		select {
		case l := <-c.lines:
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-c.done:
			t.Fatalf("share exited %d before %q\nstdout:\n%s\nstderr:\n%s", c.code, prefix, c.stdout, c.stderr)
		case <-timer:
			t.Fatalf("no %q line in %v\nstdout:\n%s\nstderr:\n%s", prefix, d, c.stdout, c.stderr)
		}
	}
}

func (c *shareCLI) wait(t *testing.T, d time.Duration) int {
	t.Helper()
	select {
	case <-c.done:
		return c.code
	case <-time.After(d):
		t.Fatalf("share still running after %v\nstderr:\n%s", d, c.stderr)
		return -1
	}
}
