package saucelabs

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target/android"
)

// TunnelProcess represents a running `access-api-connect` subprocess.
type TunnelProcess struct {
	// Output streams combined stdout/stderr lines from the tunnel CLI.
	Output io.ReadCloser
	// Wait blocks until the subprocess exits and returns its exit error.
	Wait func() error
	// Close terminates the subprocess and releases its resources.
	Close func() error
}

// TunnelStarter launches `access-api-connect` for a session.
// bin is the resolved binary path, args are argv (never containing secrets),
// and env contains the subprocess environment variables (including SAUCE_*).
type TunnelStarter func(ctx context.Context, bin string, args []string, env []string) (*TunnelProcess, error)

// FindCLI locates the `access-api-connect` binary: an explicit override path
// first, then common Homebrew and user bin directories (which launchd's PATH
// does not include), PATH, and loupe's private bin directory.
// Returns "" when not found.
func FindCLI(override string) string {
	cands := []string{strings.TrimSpace(override)}
	cands = append(cands,
		"/opt/homebrew/bin/"+CLIBinaryName,
		"/usr/local/bin/"+CLIBinaryName,
	)
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands,
			filepath.Join(home, "bin", CLIBinaryName),
			filepath.Join(home, ".local", "bin", CLIBinaryName),
		)
	}
	if p, err := exec.LookPath(CLIBinaryName); err == nil {
		cands = append(cands, p)
	}
	if cfgDir, err := os.UserConfigDir(); err == nil {
		cands = append(cands, filepath.Join(cfgDir, "loupe", "bin", CLIBinaryName))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// What access-api-connect 0.2.1 does, from its --help and the vendor docs
// (see docs/cloud.md for the live-account caveats):
//
//   - It is `access-api-connect [flags] <sessionId>`. The session id is
//     positional and there is no --session-id. Credentials come from
//     SAUCE_USERNAME / SAUCE_ACCESS_KEY, the region from SAUCE_REGION
//     (US, US_EAST or EU only) or SAUCE_API_URL, which wins over the region.
//   - On Android it listens on a fixed 127.0.0.1:7001 and does not run
//     `adb connect` itself: it prints a Ready line that tells the user to run
//     `adb connect localhost:7001`. Loupe runs that command.
//   - The port has no flag, so a host can hold one Sauce tunnel at a time.
//     NewProvider caps the manager at one session and Preflight refuses a start
//     while another process holds the port.
//   - iOS needs root (it takes over /var/run/usbmuxd), so this provider is
//     Android only.
const (
	// TunnelHost and TunnelPort are where the CLI listens. The serial loupe
	// connects adb to, and returns as the target id, is TunnelHost:TunnelPort;
	// adb registers a TCP device under the exact string it was connected with.
	TunnelHost = "127.0.0.1"
	TunnelPort = 7001
)

// The CLI's progress lines, matched loosely. Only the listening line and the
// 'adb connect' hint inside the Ready line have been seen in vendor output; the
// exact wording of a live run is UNVERIFIED, so the patterns live here and are
// tolerant of prefixes and case.
var (
	// "access-api-connect: listening on 127.0.0.1:7001"
	reListening = lazyregexp.New(`(?i)\blistening on\s+(?:localhost|127\.0\.0\.1):(\d{1,5})\b`)
	// "Ready. ... Run adb connect localhost:7001": the word at the start of the
	// line or after the "access-api-connect:" prefix.
	reReady = lazyregexp.New(`(?i)(?:^|[:\]]\s*)ready\b`)
	// The adb connect hint, which may carry the port.
	reConnectHint = lazyregexp.New(`(?i)\badb connect\s+(?:localhost|127\.0\.0\.1):(\d{1,5})\b`)
	// adb prints "connected to host:port" or "already connected to host:port"
	// and exits 0 even when it failed ("failed to connect to ...").
	reADBConnected = lazyregexp.New(`(?i)\b(?:already )?connected to\b`)
)

// tunnelEvent is one thing the CLI said that matters to Connect.
type tunnelEvent struct {
	kind tunnelEventKind
	port int
	line string
	err  error
}

type tunnelEventKind int

const (
	evListening tunnelEventKind = iota
	evReady
	evExit
)

// classifyTunnelLine reports whether line is the listening line or the Ready
// line, and the port it names (0 when the line names none).
func classifyTunnelLine(line string) (tunnelEventKind, int, bool) {
	if m := reListening.FindStringSubmatch(line); m != nil {
		if port, ok := validPort(m[1]); ok {
			n, _ := strconv.Atoi(port)
			return evListening, n, true
		}
	}
	if reReady.MatchString(line) {
		port := 0
		if m := reConnectHint.FindStringSubmatch(line); m != nil {
			if p, ok := validPort(m[1]); ok {
				port, _ = strconv.Atoi(p)
			}
		}
		return evReady, port, true
	}
	return 0, 0, false
}

func validPort(s string) (string, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(n), true
}

// buildTunnelEnv returns a copy of base with any pre-existing SAUCE_USERNAME,
// SAUCE_ACCESS_KEY, SAUCE_REGION and SAUCE_API_URL replaced by the resolved
// values. cliRegion is the CLI's own spelling (US, US_EAST, EU). SAUCE_API_URL
// is dropped, not forwarded: the CLI lets it override the region, so an ambient
// value would send the tunnel and the key to a different host than the one that
// holds the session.
func buildTunnelEnv(base []string, username, accessKey, cliRegion string) []string {
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case EnvUsername, EnvAccessKey, EnvRegion, EnvAPIURL:
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		EnvUsername+"="+username,
		EnvAccessKey+"="+accessKey,
		EnvRegion+"="+cliRegion,
	)
	return out
}

// defaultStartTunnel spawns `access-api-connect` as a long-lived subprocess
// whose lifetime is controlled by TunnelProcess.Close (not the Connect call's
// handshake context).
func defaultStartTunnel(_ context.Context, bin string, args []string, env []string) (*TunnelProcess, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}

	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		_ = pw.Close()
		close(done)
	}()

	waitFn := func() error {
		<-done
		return waitErr
	}

	var closeOnce sync.Once
	closeFn := func() error {
		closeOnce.Do(func() {
			_ = pr.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-done
			}
		})
		return nil
	}

	return &TunnelProcess{
		Output: pr,
		Wait:   waitFn,
		Close:  closeFn,
	}, nil
}

// waitForTunnel reads the CLI's output until it is ready for adb and returns
// the port to connect to. It returns on the Ready line, or once the listening
// line has been seen for readyGrace without a Ready line (the wording is
// unverified; adb connect then decides whether the tunnel is up). The scanner
// goroutine keeps draining the output afterwards so the long-lived process never
// blocks on a full pipe.
func waitForTunnel(ctx context.Context, proc *TunnelProcess, readyGrace, startTimeout time.Duration) (int, string, error) {
	if proc == nil || proc.Output == nil {
		return 0, "", nil
	}
	events := make(chan tunnelEvent, 16)
	go func() {
		sc := bufio.NewScanner(proc.Output)
		sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
		signalled := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || signalled {
				continue
			}
			kind, port, ok := classifyTunnelLine(line)
			if !ok {
				select {
				case events <- tunnelEvent{kind: -1, line: line}:
				default:
				}
				continue
			}
			select {
			case events <- tunnelEvent{kind: kind, port: port, line: line}:
			default:
			}
			signalled = kind == evReady
		}
		err := sc.Err()
		if err == nil && proc.Wait != nil {
			err = proc.Wait()
		}
		select {
		case events <- tunnelEvent{kind: evExit, err: err}:
		default:
		}
	}()

	var (
		last    string
		port    int
		graceCh <-chan time.Time
		timer   *time.Timer
		// overall is wording-independent: if no line is recognised at all
		// (the real output is unverified) and the process is still alive,
		// adb connect gets its turn rather than Connect waiting on ctx.
		overallCh <-chan time.Time
	)
	if startTimeout > 0 {
		ot := time.NewTimer(startTimeout)
		defer ot.Stop()
		overallCh = ot.C
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	pick := func() int {
		if port > 0 {
			return port
		}
		return TunnelPort
	}
	for {
		select {
		case ev := <-events:
			switch ev.kind {
			case evReady:
				if ev.port > 0 {
					port = ev.port
				}
				return pick(), last, nil
			case evListening:
				port = ev.port
				last = ev.line
				if timer == nil && readyGrace > 0 {
					timer = time.NewTimer(readyGrace)
					graceCh = timer.C
				}
			case evExit:
				return 0, last, ev.err
			default:
				last = ev.line
			}
		case <-graceCh:
			return pick(), last, nil
		case <-overallCh:
			return pick(), last, nil
		case <-ctx.Done():
			if proc.Close != nil {
				_ = proc.Close()
			}
			_ = proc.Output.Close()
			return 0, last, ctx.Err()
		}
	}
}

// ADBRunner runs adb with args and returns its combined output.
type ADBRunner func(ctx context.Context, bin string, args ...string) ([]byte, error)

func defaultRunADB(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, bin, args...).CombinedOutput()
}

// FindADB locates the adb loupe itself runs (the android package's lookup:
// the override, else adb on PATH). It must be the same binary: a second adb of
// a different version would restart the shared adb server and drop every other
// attached device. Returns "" when not found.
func FindADB(override string) string {
	return android.FindADB(strings.TrimSpace(override))
}

// probeTunnelPort reports whether addr can be bound, i.e. no other process
// (a previous access-api-connect, another tool) holds it.
func probeTunnelPort(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return l.Close()
}

// adbConnect points adb at serial. It first drops a stale entry for the same
// serial (the port is fixed, so every session reuses it, and a leftover entry
// would report "already connected" to a dead tunnel), then retries `adb
// connect` for a few seconds, since the CLI may print Ready slightly before it
// accepts. adb exits 0 even when it fails, so the output decides.
func (d *Driver) adbConnect(ctx context.Context, adb, serial string) error {
	_, _ = d.runADB(ctx, adb, "disconnect", serial)
	var last string
	for attempt := 0; attempt < adbConnectAttempts; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, adbConnectTimeout)
		out, err := d.runADB(cctx, adb, "connect", serial)
		cancel()
		text := strings.Join(strings.Fields(string(out)), " ")
		if err == nil && reADBConnected.MatchString(text) {
			return nil
		}
		last = text
		if last == "" && err != nil {
			last = err.Error()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(d.adbRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if last == "" {
		last = "no output"
	}
	return fmt.Errorf("adb connect %s failed: %s", serial, last)
}

// adbDisconnect drops serial from adb's device list, best effort.
func (d *Driver) adbDisconnect(adb, serial string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = d.runADB(ctx, adb, "disconnect", serial)
}

const (
	adbConnectAttempts = 5
	adbConnectTimeout  = 10 * time.Second
	// defaultReadyGrace is how long Connect waits for the Ready line after the
	// listening line before trying adb anyway.
	defaultReadyGrace = 10 * time.Second
	// defaultStartTimeout bounds the wait for any recognisable output. The
	// manager's own deadline on Connect is minutes; this is shorter so a CLI
	// whose output wording differs from the parsers still reaches adb.
	defaultStartTimeout = 30 * time.Second
	defaultADBRetry     = time.Second
)
