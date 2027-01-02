package browserstack

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// ErrPlanUnsupported is returned when the BrowserStack account plan lacks
// device-tunnel or dedicated device access.
var ErrPlanUnsupported = errors.New("BrowserStack plan does not include device-tunnel access")

// Process represents a running device-tunnel subprocess.
type Process interface {
	Stdout() io.Reader
	Stderr() io.Reader
	Wait() error
	Stop() error
}

// CLIRunner executes BrowserStack device-tunnel commands.
// Tests can inject a fake implementation to avoid spawning real processes.
type CLIRunner interface {
	Start(ctx context.Context, bin string, args []string, extraEnv []string) (Process, error)
	Run(ctx context.Context, bin string, args []string, extraEnv []string) (stdout, stderr []byte, err error)
}

type execRunner struct {
	stopWait time.Duration
}

func (r execRunner) Start(_ context.Context, bin string, args []string, extraEnv []string) (Process, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = mergeEnv(cloud.ChildEnv([]string{"BROWSERSTACK_"}), extraEnv)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	wait := r.stopWait
	if wait <= 0 {
		wait = 5 * time.Second
	}
	return &execProcess{
		cmd:      cmd,
		stdout:   stdout,
		stderr:   stderr,
		done:     make(chan struct{}),
		stopWait: wait,
	}, nil
}

func (r execRunner) Run(ctx context.Context, bin string, args []string, extraEnv []string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = mergeEnv(cloud.ChildEnv([]string{"BROWSERSTACK_"}), extraEnv)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

type execProcess struct {
	cmd      *exec.Cmd
	stdout   io.Reader
	stderr   io.Reader
	done     chan struct{}
	waitOnce sync.Once
	waitErr  error
	stopWait time.Duration
}

func (p *execProcess) Stdout() io.Reader { return p.stdout }
func (p *execProcess) Stderr() io.Reader { return p.stderr }

func (p *execProcess) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		close(p.done)
	})
	return p.waitErr
}

func (p *execProcess) Stop() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		return nil
	case <-time.After(p.stopWait):
		_ = p.cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(p.stopWait):
		}
		return nil
	}
}

// mergeEnv returns a copy of base with any keys present in extra replaced by
// the values in extra.
func mergeEnv(base, extra []string) []string {
	override := make(map[string]struct{}, len(extra))
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			override[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, skip := override[k]; skip {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// ParsedTunnel holds what a `device-tunnel connect` banner names: the ADB
// serial (localhost:<port>), the session ID and the device ID (UDID).
type ParsedTunnel struct {
	Serial    string
	SessionID string
	DeviceID  string
}

var (
	reANSI          = lazyregexp.New(`\x1b\[[0-9;]*[A-Za-z]`)
	reLocalSerial   = lazyregexp.New(`\b(?:localhost|127\.0\.0\.1):(\d{1,5})\b`)
	rePortFallback  = lazyregexp.New(`(?i)\b(?:adb\s+|local\s+)?port\s*(?:is|on|:|=)?\s*(\d{2,5})\b`)
	reSessionID     = lazyregexp.New(`(?i)\b(?:session|tunnel)[\s_-]*id\s*[:=]\s*["']?([A-Za-z0-9][A-Za-z0-9._:-]{1,127})["']?`)
	reDeviceID      = lazyregexp.New(`(?i)\bdevice[\s_-]*id\s*[:=]\s*["']?([A-Za-z0-9][A-Za-z0-9._:-]{1,127})["']?`)
	reStartedTunnel = lazyregexp.New(`(?i)\b(?:started|created)\s+(?:tunnel|session)\s+["']?([A-Za-z0-9][A-Za-z0-9._-]{2,127})["']?`)
)

// ParseTunnelLine extracts an ADB localhost:<port> serial, a session/tunnel ID
// and a device ID from a single line of device-tunnel output.
func ParseTunnelLine(line string) ParsedTunnel {
	clean := strings.TrimSpace(reANSI.ReplaceAllString(line, ""))
	if clean == "" {
		return ParsedTunnel{}
	}
	var out ParsedTunnel
	if strings.HasPrefix(clean, "{") && strings.HasSuffix(clean, "}") {
		var obj struct {
			Serial         string `json:"serial"`
			ADBSerial      string `json:"adb_serial"`
			Port           int    `json:"port"`
			ADBPort        int    `json:"adb_port"`
			LocalPort      int    `json:"local_port"`
			SessionID      string `json:"session_id"`
			SessionIDCamel string `json:"sessionId"`
			DeviceID       string `json:"device_id"`
			DeviceIDCamel  string `json:"deviceId"`
			UDID           string `json:"udid"`
			TunnelID       string `json:"tunnel_id"`
			TunnelIDCamel  string `json:"tunnelId"`
			ID             string `json:"id"`
		}
		if err := json.Unmarshal([]byte(clean), &obj); err == nil {
			for _, cand := range []string{obj.Serial, obj.ADBSerial} {
				if s := normalizeLocalSerial(cand); s != "" {
					out.Serial = s
					break
				}
			}
			if out.Serial == "" {
				for _, p := range []int{obj.ADBPort, obj.LocalPort, obj.Port} {
					if p >= 1 && p <= 65535 {
						out.Serial = "localhost:" + strconv.Itoa(p)
						break
					}
				}
			}
			for _, id := range []string{obj.SessionID, obj.SessionIDCamel, obj.TunnelID, obj.TunnelIDCamel, obj.ID} {
				if id = strings.TrimSpace(id); id != "" {
					out.SessionID = id
					break
				}
			}
			for _, id := range []string{obj.DeviceID, obj.DeviceIDCamel, obj.UDID} {
				if id = strings.TrimSpace(id); id != "" {
					out.DeviceID = id
					break
				}
			}
			if out.Serial != "" || out.SessionID != "" || out.DeviceID != "" {
				return out
			}
		}
	}

	if m := reLocalSerial.FindStringSubmatch(clean); m != nil {
		if p, err := strconv.Atoi(m[1]); err == nil && p >= 1 && p <= 65535 {
			out.Serial = "localhost:" + strconv.Itoa(p)
		}
	} else if m := rePortFallback.FindStringSubmatch(clean); m != nil {
		if p, err := strconv.Atoi(m[1]); err == nil && p >= 1 && p <= 65535 {
			out.Serial = "localhost:" + strconv.Itoa(p)
		}
	}

	if m := reDeviceID.FindStringSubmatch(clean); m != nil {
		out.DeviceID = strings.TrimRight(m[1], ".,;)")
	}
	if m := reSessionID.FindStringSubmatch(clean); m != nil {
		out.SessionID = strings.TrimRight(m[1], ".,;)")
	} else if m := reStartedTunnel.FindStringSubmatch(clean); m != nil {
		out.SessionID = strings.TrimRight(m[1], ".,;)")
	}
	return out
}

// ParseTunnelOutput parses multi-line device-tunnel stdout/stderr output.
func ParseTunnelOutput(text string) ParsedTunnel {
	var out ParsedTunnel
	for _, line := range strings.Split(text, "\n") {
		p := ParseTunnelLine(line)
		if out.Serial == "" && p.Serial != "" {
			out.Serial = p.Serial
		}
		if out.SessionID == "" && p.SessionID != "" {
			out.SessionID = p.SessionID
		}
		if out.DeviceID == "" && p.DeviceID != "" {
			out.DeviceID = p.DeviceID
		}
	}
	return out
}

func normalizeLocalSerial(s string) string {
	s = strings.TrimSpace(s)
	if m := reLocalSerial.FindStringSubmatch(s); m != nil {
		if p, err := strconv.Atoi(m[1]); err == nil && p >= 1 && p <= 65535 {
			return "localhost:" + strconv.Itoa(p)
		}
	}
	return ""
}

// activeTunnel wraps a started `device-tunnel connect` subprocess and its
// parsed state.
type activeTunnel struct {
	proc      Process
	done      chan struct{}
	hasSerial chan struct{}
	hasBoth   chan struct{}

	// onSession is called once, the moment the CLI prints a session ID, until
	// the start is sealed. recMu serialises it with seal so no call begins
	// after startTunnel has returned.
	onSession func(ParsedTunnel) error
	recMu     sync.Mutex
	sealed    bool
	recordErr error

	mu        sync.Mutex
	serial    string
	sessionID string
	deviceID  string
	lines     []string
	exitErr   error
	claimed   bool
	closed    bool
	stopOnce  sync.Once
}

// seal stops onSession from firing again. A session ID the CLI prints after
// the start returned is not recorded.
func (t *activeTunnel) seal() {
	t.recMu.Lock()
	t.sealed = true
	t.recMu.Unlock()
}

// recordSession hands a newly parsed session to onSession, once.
func (t *activeTunnel) recordSession(p ParsedTunnel) {
	if t.onSession == nil {
		return
	}
	t.recMu.Lock()
	defer t.recMu.Unlock()
	if t.sealed {
		return
	}
	if err := t.onSession(p); err != nil && t.recordErr == nil {
		t.recordErr = err
	}
}

func (t *activeTunnel) recordFailure() error {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	return t.recordErr
}

func (t *activeTunnel) scan(r io.Reader, serialOnce, bothOnce *sync.Once) {
	if r == nil {
		return
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		raw := strings.TrimSpace(reANSI.ReplaceAllString(sc.Text(), ""))
		if raw == "" {
			continue
		}
		parsed := ParseTunnelLine(raw)
		t.mu.Lock()
		if len(t.lines) < 64 {
			t.lines = append(t.lines, raw)
		} else {
			copy(t.lines, t.lines[1:])
			t.lines[len(t.lines)-1] = raw
		}
		if t.serial == "" && parsed.Serial != "" {
			t.serial = parsed.Serial
		}
		if t.deviceID == "" && parsed.DeviceID != "" {
			t.deviceID = parsed.DeviceID
		}
		var newSession *ParsedTunnel
		if t.sessionID == "" && parsed.SessionID != "" {
			t.sessionID = parsed.SessionID
			newSession = &ParsedTunnel{SessionID: t.sessionID, DeviceID: t.deviceID, Serial: t.serial}
		}
		gotSerial := t.serial != ""
		gotBoth := t.serial != "" && t.sessionID != ""
		t.mu.Unlock()
		// Record before signalling, so startTunnel never returns ahead of it.
		if newSession != nil {
			t.recordSession(*newSession)
		}
		if gotSerial {
			serialOnce.Do(func() { close(t.hasSerial) })
		}
		if gotBoth {
			bothOnce.Do(func() { close(t.hasBoth) })
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

func (t *activeTunnel) stop() error {
	var err error
	t.stopOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		if t.proc != nil {
			err = t.proc.Stop()
		}
		select {
		case <-t.done:
		case <-time.After(5 * time.Second):
		}
	})
	return err
}

// snapshot returns the output lines, what was parsed from them and the
// process's exit error.
func (t *activeTunnel) snapshot() ([]string, ParsedTunnel, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := make([]string, len(t.lines))
	copy(cp, t.lines)
	return cp, ParsedTunnel{Serial: t.serial, SessionID: t.sessionID, DeviceID: t.deviceID}, t.exitErr
}

const (
	defaultTunnelStartTimeout = 90 * time.Second
	defaultSessionIDGrace     = 100 * time.Millisecond
)

// startTunnel runs `<bin> device-tunnel connect ...` (args) and waits for the
// forwarded ADB serial. onSession, when set, is called as soon as the CLI
// prints a session ID, so the caller can record it before the start finishes.
// fallbackSerial, when set, is asked for the serial of a connect that exited
// cleanly without printing one.
//
// Whether `connect` returns after its banner or stays attached is not known:
// both are handled, a process that is still running is kept as the tunnel.
//
// The returned ParsedTunnel carries whatever the CLI printed, also on error:
// a connect that fails or times out after the session ID appeared still names
// a remote session the caller must release.
func (d *Driver) startTunnel(ctx context.Context, creds cloud.Credentials, args []string, onSession func(ParsedTunnel) error, fallbackSerial func(ParsedTunnel) string) (*activeTunnel, ParsedTunnel, error) {
	cliPath := d.findCLI()
	if cliPath == "" {
		return nil, ParsedTunnel{}, fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	// Credentials MUST only be passed via subprocess environment, never CLI args.
	proc, err := d.runner.Start(ctx, cliPath, args, credEnv(creds))
	if err != nil {
		return nil, ParsedTunnel{}, fmt.Errorf("%w: start device-tunnel: %s", cloud.ErrUpstream, redactCreds(err.Error(), creds))
	}

	at := &activeTunnel{
		proc:      proc,
		done:      make(chan struct{}),
		hasSerial: make(chan struct{}),
		hasBoth:   make(chan struct{}),
		onSession: onSession,
	}

	var serialOnce, bothOnce sync.Once
	var readers sync.WaitGroup
	for _, r := range []io.Reader{proc.Stdout(), proc.Stderr()} {
		if r == nil {
			continue
		}
		readers.Add(1)
		go func(r io.Reader) {
			defer readers.Done()
			at.scan(r, &serialOnce, &bothOnce)
		}(r)
	}
	go func() {
		readers.Wait()
		werr := proc.Wait()
		at.mu.Lock()
		at.exitErr = werr
		at.mu.Unlock()
		close(at.done)
	}()

	// fail ends the start: no more recording, the process stopped, and what the
	// CLI printed (if any) handed back with the error.
	fail := func(err error) (*activeTunnel, ParsedTunnel, error) {
		at.seal()
		_ = at.stop()
		_, parsed, _ := at.snapshot()
		return nil, parsed, err
	}

	startTimeout := d.tunnelStartTimeout
	if startTimeout <= 0 {
		startTimeout = defaultTunnelStartTimeout
	}
	timer := time.NewTimer(startTimeout)
	defer timer.Stop()

	select {
	case <-at.hasBoth:
		// Both serial and session ID captured immediately.
	case <-at.hasSerial:
		// Serial captured; wait briefly in case the session ID arrives on the
		// next line or the CLI exits cleanly after its banner.
		grace := d.sessionIDGrace
		if grace <= 0 {
			grace = defaultSessionIDGrace
		}
		gTimer := time.NewTimer(grace)
		select {
		case <-at.hasBoth:
		case <-at.done:
		case <-gTimer.C:
		case <-ctx.Done():
			gTimer.Stop()
			return fail(fmt.Errorf("device-tunnel connect cancelled: %w", ctx.Err()))
		}
		gTimer.Stop()
	case <-at.done:
		// Process exited before signalling serial; inspect output below.
	case <-timer.C:
		lines, _, _ := at.snapshot()
		detail := summarizeLines(lines, creds)
		if detail != "" {
			return fail(fmt.Errorf("%w: device-tunnel timed out waiting for ADB serial: %s", cloud.ErrUpstream, detail))
		}
		return fail(fmt.Errorf("%w: device-tunnel timed out waiting for ADB serial after %s", cloud.ErrUpstream, startTimeout))
	case <-ctx.Done():
		return fail(fmt.Errorf("device-tunnel connect cancelled: %w", ctx.Err()))
	}

	// No session ID printed after this point is recorded.
	at.seal()
	lines, parsed, exitErr := at.snapshot()
	if rerr := at.recordFailure(); rerr != nil {
		return fail(rerr)
	}
	if parsed.Serial == "" && exitErr == nil && fallbackSerial != nil && (parsed.SessionID != "" || parsed.DeviceID != "") {
		select {
		case <-at.done:
			// A connect that ended cleanly without a port: ask the CLI which
			// tunnels are up.
			parsed.Serial = fallbackSerial(parsed)
		default:
		}
	}
	if parsed.Serial == "" {
		_ = at.stop()
		_, parsed, _ = at.snapshot()
		return nil, ParsedTunnel{SessionID: parsed.SessionID, DeviceID: parsed.DeviceID}, classifyTunnelError(lines, exitErr, creds)
	}
	// If the process already exited with an error even after printing a serial,
	// fail rather than returning a dead tunnel.
	select {
	case <-at.done:
		if exitErr != nil {
			return nil, parsed, classifyTunnelError(lines, exitErr, creds)
		}
	default:
	}

	at.mu.Lock()
	at.serial = parsed.Serial
	at.mu.Unlock()
	return at, parsed, nil
}

const syntheticPrefix = "bs-tunnel-"

func syntheticSessionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return syntheticPrefix + hex.EncodeToString(b[:])
}

func isPlanGatedText(lower string) bool {
	if strings.Contains(lower, "dedicated device") &&
		(strings.Contains(lower, "not") || strings.Contains(lower, "require") || strings.Contains(lower, "upgrade") || strings.Contains(lower, "plan") || strings.Contains(lower, "denied") || strings.Contains(lower, "access") || strings.Contains(lower, "unavailable")) {
		return true
	}
	if strings.Contains(lower, "private device") &&
		(strings.Contains(lower, "not") || strings.Contains(lower, "require") || strings.Contains(lower, "upgrade") || strings.Contains(lower, "plan") || strings.Contains(lower, "access")) {
		return true
	}
	if (strings.Contains(lower, "device-tunnel") || strings.Contains(lower, "device tunnel") || strings.Contains(lower, "adb tunnel")) &&
		(strings.Contains(lower, "not enabled") || strings.Contains(lower, "not available") || strings.Contains(lower, "not included") || strings.Contains(lower, "not supported") || strings.Contains(lower, "upgrade") || strings.Contains(lower, "entitle") || strings.Contains(lower, "plan") || strings.Contains(lower, "denied") || strings.Contains(lower, "enterprise")) {
		return true
	}
	if strings.Contains(lower, "plan") &&
		(strings.Contains(lower, "does not") || strings.Contains(lower, "doesn't") || strings.Contains(lower, "not include") || strings.Contains(lower, "not support") || strings.Contains(lower, "upgrade") || strings.Contains(lower, "ineligible") || strings.Contains(lower, "enterprise")) {
		return true
	}
	if strings.Contains(lower, "feature not enabled") || strings.Contains(lower, "not entitled") || strings.Contains(lower, "subscription does not") {
		return true
	}
	return false
}

func isAuthFailureText(lower string) bool {
	return strings.Contains(lower, "invalid credentials") ||
		strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "401") ||
		strings.Contains(lower, "invalid username or access key")
}

// isUsageErrorText reports CLI output that rejects the arguments, which
// isAlreadyStoppedText could otherwise read as "not found".
func isUsageErrorText(lower string) bool {
	return strings.Contains(lower, "unknown flag") ||
		strings.Contains(lower, "unknown option") ||
		strings.Contains(lower, "unknown shorthand flag") ||
		strings.Contains(lower, "flag provided but not defined") ||
		strings.Contains(lower, "invalid option") ||
		strings.Contains(lower, "option '--") ||
		strings.Contains(lower, "option \"--") ||
		strings.Contains(lower, "usage:")
}

// reAlreadyStopped matches only a CLI saying the session or tunnel it was
// asked to stop is not there or is already over. Anything else, such as
// "configuration file not found" or "device-tunnel: command not found", has
// stopped nothing and must stay a retryable failure.
var reAlreadyStopped = []*lazyregexp.Regexp{
	// "session not found", "tunnel <id> not found", "session id <id> was not found".
	// The only token allowed between the noun and "not found" is the ID being
	// stopped (rewritten to idPlaceholder), so "session token not found" and
	// "tunnel binary not found" do not match. The leading class keeps
	// "device-tunnel not found" (a missing binary) out.
	lazyregexp.New(`(?:^|[^\w-])(?:session|tunnel)(?:\s+id)?(?:\s+["']?` + idPlaceholder + `["']?)?\s+(?:was\s+|is\s+)?not\s+found`),
	lazyregexp.New(`\bno\s+such\s+(?:session|tunnel)\b`),
	lazyregexp.New(`\bno\s+(?:active|running|open)\s+(?:session|tunnel)\b`),
	lazyregexp.New(`\bno\s+(?:session|tunnel)s?\s+found\b`),
	// "session has ended", "tunnel is already closed", "session already stopped".
	lazyregexp.New(`(?:^|[^\w-])(?:session|tunnel)(?:\s+id)?(?:\s+["']?` + idPlaceholder + `["']?)?\s+(?:(?:has|was|is)\s+(?:already\s+)?|already\s+)(?:ended|stopped|closed|terminated|expired)\b`),
}

// idPlaceholder stands in for the session ID being stopped in output being
// matched; it cannot occur in CLI text.
const idPlaceholder = "\x01id\x01"

// isAlreadyStoppedText reports whether the CLI output (lower-cased) says the
// session or tunnel identified by id is gone. id is the session ID passed to
// `stop --session-id`, or "" for a stop by device. Authentication failures and
// usage errors never count, whatever else the text says.
func isAlreadyStoppedText(lower, id string) bool {
	if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
		lower = strings.ReplaceAll(lower, id, idPlaceholder)
	}
	// After the rewrite, so an ID that happens to contain "401" is not read
	// as an auth failure.
	if isAuthFailureText(lower) {
		return false
	}
	for _, re := range reAlreadyStopped {
		if re.MatchString(lower) {
			return true
		}
	}
	return false
}

func classifyTunnelError(lines []string, runErr error, creds cloud.Credentials) error {
	joined := redactCreds(strings.Join(lines, "\n"), creds)
	lower := strings.ToLower(joined)
	detail := summarizeLines(lines, creds)
	if detail == "" && runErr != nil {
		detail = redactCreds(runErr.Error(), creds)
	}
	if detail == "" {
		detail = "device-tunnel exited without reporting a forwarded ADB port"
	}

	if isPlanGatedText(lower) {
		return &cloud.StatusError{
			Code: http.StatusForbidden,
			Err: fmt.Errorf("%w: your BrowserStack account lacks device-tunnel or dedicated device access — upgrade your BrowserStack plan or contact BrowserStack support to enable device-tunnel (%s)",
				ErrPlanUnsupported, detail),
		}
	}
	if isAuthFailureText(lower) {
		return cloud.Errorf(http.StatusUnauthorized, "BrowserStack authentication failed: check your username and access key (%s)", detail)
	}
	if strings.Contains(lower, "403") || strings.Contains(lower, "forbidden") {
		return &cloud.StatusError{
			Code: http.StatusForbidden,
			Err: fmt.Errorf("%w: BrowserStack denied device-tunnel access — verify your plan includes device-tunnel / dedicated devices (%s)",
				ErrPlanUnsupported, detail),
		}
	}
	return fmt.Errorf("%w: device-tunnel failed: %s", cloud.ErrUpstream, detail)
}

func summarizeLines(lines []string, creds cloud.Credentials) string {
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		lower := strings.ToLower(l)
		if strings.HasPrefix(lower, "error:") || strings.HasPrefix(lower, "fatal:") {
			return clip(redactCreds(l, creds), 240)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return clip(redactCreds(l, creds), 240)
		}
	}
	return ""
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
