package ios

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// simInput drives one simulator's input through `simcap <udid> -input`, which
// injects touches, buttons and keys over SimulatorKit's HID client. Every
// command gets one reply line, `ok` or `err <why>`, so a tap that failed is an
// error here rather than a silence.
//
// It is one process per simulator, apart from the video one, so the stream
// and /api/input share a single HID client, input works with no session open,
// and a video relaunch never takes input down with it. The process is started
// on first use and stopped after simInputIdle without a command; it starts in
// a few hundred milliseconds, so there is little to gain from keeping it.
type simInput struct {
	bin, udid string
	// mode is simcap's flag, -input for a simulator and -phone-input for a
	// physical iPhone, whose udid is then CoreDevice's identifier.
	mode string
	// budget replaces simInputBudget when set, for a process whose first
	// command opens something slower than a simulator's HID client.
	budget time.Duration

	mu   sync.Mutex // one command in flight
	proc *simInputProc
	// gone closes when the last stopped helper has exited. A new helper is
	// not started before then, so two never drive one device at once.
	gone <-chan struct{}
	idle *time.Timer
	// started is when proc was started, for the stale-helper restart bound.
	started time.Time
	// epoch counts invalidations. procEpoch is its value read before proc was
	// started, guarded by mu, so a queued close stops a helper that began before
	// the invalidation and spares one that began after it.
	epoch     atomic.Uint64
	procEpoch uint64

	// axLock serializes the first accessibility reads without holding mu
	// across the wait for SpringBoard. axRoot and axEpoch name the boot that
	// axReady and axSince, the time of its first read, are about.
	axLock  chan struct{}
	axRoot  int
	axEpoch uint64
	axReady bool
	axSince time.Time

	frontCapMu    sync.Mutex
	frontCap      *bool       // nil until -caps answers
	promptPending atomic.Bool // last tree had a prompt or was between screens

	// viaHub is set once simcap has opened CoreDevice's HID capabilities,
	// the path Device Hub itself uses. Input sent that way reaches the
	// simulator whether or not Device Hub holds it, so nothing needs
	// taking back. It is read from simcap's `route` reply each time the
	// process starts, and stays false when CoreDevice cannot be opened.
	viaHub atomic.Bool

	// keepWarm, when it reports true, keeps the idle close from stopping
	// the helper: a simulator that may freeze keeps its helper open across
	// the freeze, so the first input after a thaw needs no new HID client.
	keepWarm func() bool

	// booted, when set, reports whether the simulator is booted. do asks it
	// around its wake, which can wait out an idle shutdown.
	booted func() bool
}

type simInputProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr *tailBuffer
}

const simInputIdle = 2 * time.Minute

// simInputBudget covers the HID client coming up plus one command. A send
// completes in 1-3ms, so this is only reached when simcap is stuck.
const simInputBudget = 5 * time.Second

// simInputRouteBudget is how long a fresh process gets to answer `route`. On a
// simulator the answer waits for simcap's CoreDevice open (HubHID.open, 5s),
// and that clock starts only after the process has started and read the
// command, so it ends later than 5s after our write. With simInputBudget here
// Go stopped simcap just before its `ok legacy` arrived, and every command
// failed in the cases that used to fall back to the legacy client. CoreDevice
// lookups sometimes never return (CLAUDE.md, iOS simulator targets), so this
// needs room for the full open plus startup. A var so tests can shrink it.
var simInputRouteBudget = 10 * time.Second

// simStaleMinAge is how young a helper must be to be kept when it reads no
// framebuffer: a helper that new is more likely looking at a simulator still
// starting than at a dead one. It also bounds a simulator that never yields
// a framebuffer to one helper launch per 3s. A var so tests can change it.
var simStaleMinAge = 3 * time.Second

// errSimInputTimeout wraps a command that got no reply in its budget.
// errUnreachableReply is an `err unreachable: ...` reply, which a phone's
// simcap sends when CoreDevice failed before anything was sent, so the command
// is safe to send again. errUndeliveredReply is `err undelivered: ...`: a send
// went out and then something failed, so the phone may have it. A caller that
// resends on that one performs the action twice.
var (
	errSimInputTimeout  = errors.New("no reply")
	errUnreachableReply = errors.New("unreachable")
	errUndeliveredReply = errors.New("undelivered")

	// errSimInputRouteTimeout is a fresh process that did not answer `route`
	// in its budget. Nothing was sent, and the process is gone.
	errSimInputRouteTimeout = errors.New("no reply to route")

	// errSimcapExited is simcap closing its output with a command written
	// and unanswered.
	errSimcapExited = errors.New("simcap exited")

	// errSimNoFramebuffer is a simulator helper that still reads no
	// framebuffer after the restart a stale one gets. Nothing was sent.
	errSimNoFramebuffer = errors.New("simulator has no framebuffer: it may still be starting, so retry in a few seconds; if it stays, shut the simulator down and boot it again through loupe")
)

// simInputFailure is a command that failed in simInput.do rather than being
// answered with an `err` line. sent says the command line had been written to
// simcap's stdin, so its effect is unknown; without it nothing was sent. line
// and stderr are in Error() for the log but are not part of cause, because
// line is the command itself, which for a typed character names the key.
type simInputFailure struct {
	line, stderr string
	cause        error
	sent         bool
}

func (f *simInputFailure) Error() string {
	return fmt.Sprintf("simcap input %q: %v%s", f.line, f.cause, f.stderr)
}

func (f *simInputFailure) Unwrap() error { return f.cause }

// sentUnanswered reports whether err is a failure after the command was
// written, which is an action that may have happened.
func sentUnanswered(err error) bool {
	var f *simInputFailure
	return errors.As(err, &f) && f.sent
}

// failureCause is err without the command line and simcap's stderr, for a
// caller that must not carry what was typed.
func failureCause(err error) error {
	var f *simInputFailure
	if errors.As(err, &f) {
		return f.cause
	}
	return err
}

// routeResult is what a fresh process said about its route.
type routeResult int

const (
	routeLegacy    routeResult = iota // an old simcap's err, a write error, or a closed pipe
	routeHub                          // ok hub
	routeTimeout                      // no answer in the budget
	routeAbandoned                    // ctx ended before an answer
)

// base is the time a command gets before its own duration is added.
func (in *simInput) base() time.Duration {
	if in.budget > 0 {
		return in.budget
	}
	return simInputBudget
}

func (in *simInput) start() (*simInputProc, error) {
	cmd := exec.Command(in.bin, in.udid, cmp.Or(in.mode, "-input"))
	p := &simInputProc{cmd: cmd, lines: make(chan string, 4), stderr: simcapStderr(in.udid)}
	cmd.Stderr = p.stderr
	var err error
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start simcap %s: %w", in.bin, err)
	}
	raw := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(out)
		// A `ui` reply is a whole accessibility tree on one line; Settings'
		// root screen is 3KB, and a long list is far more.
		sc.Buffer(make([]byte, 64*1024), 8<<20)
		for sc.Scan() {
			raw <- sc.Text()
		}
		close(raw)
		_ = cmd.Wait()
	}()
	go assembleReplies(raw, p.lines)
	return p, nil
}

// simInputStopGrace is how long a stopped helper has to exit on its own
// before it is killed.
const simInputStopGrace = time.Second

// simInputLiftGrace is added to a command's own duration when a failed
// command's helper is stopped: the 2s capability check after a swipe's
// touch-up, and a retried lift.
const simInputLiftGrace = 3 * time.Second

// simInputContinuationGrace is how long an `err` reply waits for lines that
// continue it before it is handed on. A var so tests can widen it.
var simInputContinuationGrace = 25 * time.Millisecond

// isReplyLine reports whether line begins a reply: `ok` or `err`, alone or
// followed by a space.
func isReplyLine(line string) bool {
	for _, w := range []string{"ok", "err"} {
		if line == w || strings.HasPrefix(line, w+" ") {
			return true
		}
	}
	return false
}

// assembleReplies turns simcap's output lines into one string per reply. Real
// simcap writes each reply on one line, but a CoreDevice error can carry a
// newline from some other build, and a line that is not a reply would then be
// read as the next command's and shift every reply after it by one. So only a
// line starting `ok` or `err` begins a reply; any other line is folded, joined
// by a space, into an `err` reply that is still waiting (grace after its first
// line), and is dropped if none is: it is never counted as a reply of its own.
// A continuation that itself starts with `ok` or `err` cannot be told from a
// reply. in closing flushes what is held and closes out.
func assembleReplies(in <-chan string, out chan<- string) {
	defer close(out)
	var pending string
	holding := false
	flush := func() {
		if holding {
			out <- pending
			holding = false
		}
	}
	for {
		var grace <-chan time.Time
		if holding {
			grace = time.After(simInputContinuationGrace)
		}
		select {
		case line, ok := <-in:
			if !ok {
				flush()
				return
			}
			switch {
			case isReplyLine(line):
				flush()
				if line == "err" || strings.HasPrefix(line, "err ") {
					pending, holding = line, true
				} else {
					out <- line
				}
			case holding:
				pending += " " + line
			}
		case <-grace:
			flush()
		}
	}
}

// route asks a fresh process which client it sends buttons, keys and touch
// through: "hub" for CoreDevice, "legacy" for SimulatorKit's HID client. An
// older simcap answers `err`, and anything but "hub" is treated as legacy,
// which is what every simcap did before CoreDevice. A process that does not
// answer at all is routeTimeout, not legacy: its late `ok hub` would answer
// the next command and shift every later reply by one. The same goes for one
// still unanswered when ctx ends, which is routeAbandoned.
func (p *simInputProc) route(ctx context.Context, budget time.Duration) routeResult {
	if _, err := io.WriteString(p.stdin, "route\n"); err != nil {
		return routeLegacy
	}
	select {
	case reply, ok := <-p.lines:
		if !ok {
			return routeLegacy
		}
		f := strings.Fields(reply)
		if len(f) >= 2 && f[0] == "ok" && f[1] == "hub" {
			return routeHub
		}
		return routeLegacy
	case <-ctx.Done():
		return routeAbandoned
	case <-time.After(budget):
		return routeTimeout
	}
}

// stop ends the process by closing its stdin, which simcap exits on, and
// kills it if it is still running after grace. It returns at once with a
// channel that closes when the process's output has ended. simcap reads stdin
// between commands, so a command already playing (a slow swipe) finishes,
// lifts and replies before it sees the close.
func (p *simInputProc) stop(grace time.Duration) <-chan struct{} {
	_ = p.stdin.Close()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		t := time.AfterFunc(grace, func() { _ = p.cmd.Process.Kill() })
		for range p.lines {
		}
		t.Stop()
	}()
	return gone
}

// do sends one command and returns what followed `ok`. budget is added to
// base() (simInputBudget, or the phone's longer one) for commands that take
// time on purpose, like a slow swipe. A fresh process is first asked `route`,
// which has its own simInputRouteBudget; if that goes unanswered the process
// is stopped and nothing is sent. After the command is written, a missing
// reply, a context that ends, or simcap exiting is a *simInputFailure with
// sent set, since the action may have happened.
//
// A simulator's input is held and woken before in.mu is taken, and stays
// held through the retry below. An idle shutdown closes this helper under
// in.mu after its simctl shutdown, so a command that waited for that
// shutdown while holding in.mu would stall it until the wait gave up.
//
// Reads give up when ctx ends, even in the queue or during route.
// Input waits for in.mu and the route answer regardless: a release sent
// after its context ended still has to arrive, or the finger or modifier
// stays held.
func (in *simInput) do(ctx context.Context, budget time.Duration, format string, a ...any) (string, error) {
	line := fmt.Sprintf(format, a...)
	if in.mode != "-phone-input" {
		defer holdOn(in.udid)()
		was := in.booted != nil && in.booted()
		if err := wake(ctx, in.udid); err != nil {
			return "", err
		}
		if isAXRead(line) {
			if err := in.waitForAX(ctx); err != nil {
				return "", err
			}
		}
		// The wait above may have outlasted a shutdown.
		if was && !in.booted() {
			return "", fmt.Errorf("%s shut down while this input waited", in.udid)
		}
	}
	if in.isRead(line) {
		if err := lockContext(ctx, &in.mu); err != nil {
			return "", &simInputFailure{line: line, cause: fmt.Errorf("waiting for the command before it: %w", err)}
		}
	} else {
		in.mu.Lock()
	}
	defer in.mu.Unlock()
	reply, err := in.send(ctx, budget, line)
	if !in.staleReply(line, reply, err) {
		return reply, err
	}
	// The helper's framebuffer lookup is stale: simcap looks it up once at
	// start, so a helper that outlived its simulator's shutdown reads none
	// after the next boot. A helper that new may still be waiting for a
	// simulator that is starting, so it is kept.
	if time.Since(in.started) < simStaleMinAge {
		return "", errSimNoFramebuffer
	}
	in.gone = in.proc.stop(simInputStopGrace)
	in.proc = nil
	// A pinch normalises on every step, so its error can come mid-gesture.
	// The other touches fail before anything is sent, so they are safe to
	// send again.
	if strings.HasPrefix(line, "pinch ") {
		return "", errSimNoFramebuffer
	}
	reply, err = in.send(ctx, budget, line)
	if in.staleReply(line, reply, err) {
		return "", errSimNoFramebuffer
	}
	return reply, err
}

func isAXRead(line string) bool {
	return line == "ui" || line == "front" || line == "frontapp" || strings.HasPrefix(line, "hit ")
}

// canFrontApp caches a definite answer, including an older build. Leave time
// for the usual tree read if the capability probe stalls.
func (in *simInput) canFrontApp(ctx context.Context) bool {
	if in.bin == "" || lockContext(ctx, &in.frontCapMu) != nil {
		return false
	}
	defer in.frontCapMu.Unlock()
	if in.frontCap == nil {
		ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		has, err := simcapHas(ctx, in.bin, "frontapp")
		if err != nil {
			return false
		}
		in.frontCap = &has
	}
	return *in.frontCap
}

// ordinaryApp asks on every input. Only simcap can confirm the executable
// belongs to an app container. A basename alone cannot rule out a system sheet.
func (in *simInput) ordinaryApp(ctx context.Context) bool {
	if in.promptPending.Load() || !in.canFrontApp(ctx) {
		return false
	}
	out, err := in.do(ctx, 0, "frontapp")
	var app struct {
		PID      int32
		Name     string
		Ordinary bool
	}
	if err != nil || json.Unmarshal([]byte(out), &app) != nil || !app.Ordinary || app.PID <= 0 ||
		strings.TrimSpace(app.Name) == "" || strings.ContainsAny(app.Name, "/\x00\r\n") {
		return false
	}
	switch app.Name {
	case "SpringBoard", "LimitedAccessPromptView", "UserNotificationCenter", "CoreServicesUIAgent":
		return false
	}
	return !in.promptPending.Load()
}

// isRead reports whether dropping a command loses no input. Both phone
// and simulator helpers answer size, including during a ready wait.
func (in *simInput) isRead(line string) bool {
	if in.mode == "-phone-input" {
		return line == "size"
	}
	return line == "size" || isAXRead(line)
}

// lockContext locks mu, or returns ctx's error if it ends first. A waiter
// that gave up still queues for mu and unlocks it on its turn.
func lockContext(ctx context.Context, mu *sync.Mutex) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if mu.TryLock() {
		return nil
	}
	locked := make(chan struct{})
	go func() {
		mu.Lock()
		select {
		case locked <- struct{}{}:
		case <-ctx.Done():
			mu.Unlock()
		}
	}()
	select {
	case <-locked:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// staleReply reports whether a simulator helper's reply to line says it has no
// framebuffer: `err no framebuffer`, or a `size` of zero. A healthy helper
// never reads zero. Phone mode keeps its replies as they are.
func (in *simInput) staleReply(line, reply string, err error) bool {
	if cmp.Or(in.mode, "-input") != "-input" {
		return false
	}
	if err != nil {
		return err.Error() == "no framebuffer"
	}
	if line != "size" {
		return false
	}
	var w, h int
	n, _ := fmt.Sscanf(reply, "%d %d", &w, &h)
	return n == 2 && (w <= 0 || h <= 0)
}

// send writes line to the helper, starting it first if there is none, and
// reads the reply. in.mu is held, and do has already woken the simulator.
func (in *simInput) send(ctx context.Context, budget time.Duration, line string) (string, error) {
	if in.proc == nil {
		if in.gone != nil {
			select {
			case <-in.gone:
				in.gone = nil
			case <-ctx.Done():
				return "", &simInputFailure{
					line:  line,
					cause: fmt.Errorf("waiting for the previous helper to exit: %w", ctx.Err()),
				}
			}
		}
		// Read before the process starts: an invalidation during startup must
		// still reach this helper.
		epoch := in.epoch.Load()
		p, err := in.start()
		if err != nil {
			return "", err
		}
		routeCtx := context.Background()
		if in.isRead(line) {
			routeCtx = ctx
		}
		switch p.route(routeCtx, simInputRouteBudget) {
		case routeAbandoned:
			in.gone = p.stop(simInputStopGrace)
			return "", &simInputFailure{line: line, stderr: p.stderr.suffix(), cause: ctx.Err()}
		case routeTimeout:
			in.gone = p.stop(simInputStopGrace)
			return "", &simInputFailure{
				line:   line,
				stderr: p.stderr.suffix(),
				cause:  fmt.Errorf("%w in %s", errSimInputRouteTimeout, simInputRouteBudget),
			}
		case routeHub:
			in.viaHub.Store(true)
		default:
			in.viaHub.Store(false)
		}
		in.proc, in.started, in.procEpoch = p, time.Now(), epoch
	}
	if in.idle != nil {
		in.idle.Stop()
	}
	in.idle = time.AfterFunc(simInputIdle, in.idleClose)

	p := in.proc
	fail := func(err error, sent bool) (string, error) {
		// The command may still be playing, a swipe's lift included, so the
		// helper gets its duration and the 2s capability check plus a
		// retried lift before the kill. The next command waits for it to
		// exit before starting a fresh helper.
		in.gone = p.stop(budget + simInputLiftGrace)
		in.proc = nil
		return "", &simInputFailure{line: line, stderr: p.stderr.suffix(), cause: err, sent: sent}
	}
	if _, err := io.WriteString(p.stdin, line+"\n"); err != nil {
		return fail(err, false)
	}
	select {
	case reply, ok := <-p.lines:
		if !ok {
			return fail(errSimcapExited, true)
		}
		if rest, found := strings.CutPrefix(reply, "err "); found {
			if why, ok := strings.CutPrefix(rest, "unreachable: "); ok {
				return "", fmt.Errorf("%w: %s", errUnreachableReply, why)
			}
			if why, ok := strings.CutPrefix(rest, "undelivered: "); ok {
				return "", fmt.Errorf("%w: %s", errUndeliveredReply, why)
			}
			// simcap's own words, from ax.swift: see errAXNoFrontmost.
			if rest == errAXNoFrontmost.Error() {
				return "", errAXNoFrontmost
			}
			return "", errors.New(rest)
		}
		if reply == "ok" {
			return "", nil
		}
		if rest, found := strings.CutPrefix(reply, "ok "); found {
			return rest, nil
		}
		return fail(fmt.Errorf("unexpected reply %q", reply), true)
	case <-ctx.Done():
		// The reply is still coming and would answer the next command, so
		// the process cannot be reused.
		return fail(ctx.Err(), true)
	case <-time.After(in.base() + budget):
		return fail(fmt.Errorf("%w in %s", errSimInputTimeout, in.base()+budget), true)
	}
}

// simInputWarmCheck is how often a helper kept warm past simInputIdle asks
// again whether it still should be.
var simInputWarmCheck = 30 * time.Second

// idleClose stops a helper nothing has used for simInputIdle, unless
// keepWarm holds it open; then it asks again later, so turning the pause
// off restores the close.
func (in *simInput) idleClose() {
	if in.keepWarm != nil && in.keepWarm() {
		in.mu.Lock()
		if in.proc != nil {
			in.idle = time.AfterFunc(simInputWarmCheck, in.idleClose)
		}
		in.mu.Unlock()
		return
	}
	in.close()
}

func (in *simInput) close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.proc != nil {
		in.gone = in.proc.stop(simInputStopGrace)
		in.proc = nil
	}
}

// invalidate marks every helper started so far as stale and returns the epoch
// closeBefore takes. A caller that decides a shutdown under its own lock calls
// this there, so a helper a newer listing starts afterwards is not stale.
// The route stale helpers took goes with them: a viaHub left true from the
// last boot would skip the flag read on one where only Device Hub raised it.
func (in *simInput) invalidate() uint64 {
	in.viaHub.Store(false)
	return in.epoch.Add(1)
}

// closeBefore stops the helper running now if it began before epoch e, without
// waiting for a command in flight to give up the lock. A helper started after
// the invalidation is left alone, so a close queued behind a swipe cannot stop
// the one a boot starts next.
func (in *simInput) closeBefore(e uint64) {
	go func() {
		in.mu.Lock()
		defer in.mu.Unlock()
		if in.proc != nil && in.procEpoch < e {
			in.gone = in.proc.stop(simInputStopGrace)
			in.proc = nil
		}
	}()
}

// closeAsync invalidates and stops the helper running now.
func (in *simInput) closeAsync() { in.closeBefore(in.invalidate()) }

// CheckSimcap confirms the simcap at bin has input mode. A build from before
// it reads -input as nothing and streams video into the reply pipe, and every
// touch would then fail as a garbled reply. Such a build also fails -caps
// outright, taking it for a UDID, which is the answer this relies on.
func CheckSimcap(ctx context.Context, bin string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-caps").Output()
	if err != nil {
		return fmt.Errorf("%s predates input mode", bin)
	}
	for _, c := range strings.Fields(string(out)) {
		if c == "input" {
			return nil
		}
	}
	return fmt.Errorf("%s has no input mode", bin)
}

// iosKey is what an Android keycode or a typed character becomes on an iOS
// simulator: a named button, or a HID keyboard usage (page 7), with shift
// held for the characters that need it on a US layout.
type iosKey struct {
	button string
	usage  int
	shift  bool
}

// androidToIOS maps the Android keycodes the viewer and /api/input send onto
// iOS. Anything absent has no iOS equivalent -- back above all -- and is an
// error rather than a guess.
var androidToIOS = func() map[int32]iosKey {
	m := map[int32]iosKey{
		3:   {button: "home"},
		26:  {button: "lock"},
		187: {button: "appSwitcher"},
		7:   {usage: 39}, // KEYCODE_0; 1-9 are 30-38
		19:  {usage: 82}, // DPAD_UP
		20:  {usage: 81},
		21:  {usage: 80},
		22:  {usage: 79},
		55:  {usage: 54}, // COMMA
		56:  {usage: 55}, // PERIOD
		57:  {usage: 226},
		59:  {usage: 225}, // SHIFT_LEFT
		60:  {usage: 229},
		61:  {usage: 43}, // TAB
		62:  {usage: 44}, // SPACE
		66:  {usage: 40}, // ENTER
		67:  {usage: 42}, // DEL, which is backspace
		68:  {usage: 53}, // GRAVE
		69:  {usage: 45}, // MINUS
		70:  {usage: 46}, // EQUALS
		71:  {usage: 47},
		72:  {usage: 48},
		73:  {usage: 49}, // BACKSLASH
		74:  {usage: 51}, // SEMICOLON
		75:  {usage: 52}, // APOSTROPHE
		76:  {usage: 56}, // SLASH
		111: {usage: 41}, // ESCAPE
		112: {usage: 76}, // FORWARD_DEL
		113: {usage: 224},
		117: {usage: 227}, // META_LEFT, which is command
	}
	for i := int32(1); i <= 9; i++ {
		m[7+i] = iosKey{usage: int(29 + i)}
	}
	for i := int32(0); i < 26; i++ {
		m[29+i] = iosKey{usage: int(4 + i)} // KEYCODE_A..Z
	}
	return m
}()

// charToIOS maps a typed character to the key that produces it on a US
// layout. The simulator's hardware keyboard is a US one unless someone
// changed it, and nothing reports which layout it has.
var charToIOS = func() map[rune]iosKey {
	m := map[rune]iosKey{'\n': {usage: 40}, '\t': {usage: 43}, ' ': {usage: 44}, '0': {usage: 39}, ')': {usage: 39, shift: true}}
	for i := rune(0); i < 26; i++ {
		m['a'+i] = iosKey{usage: int(4 + i)}
		m['A'+i] = iosKey{usage: int(4 + i), shift: true}
	}
	for i, c := range "123456789" {
		m[c] = iosKey{usage: 30 + i}
	}
	for i, c := range "!@#$%^&*(" {
		m[c] = iosKey{usage: 30 + i, shift: true}
	}
	for _, p := range []struct {
		plain, shifted rune
		usage          int
	}{
		{'-', '_', 45}, {'=', '+', 46}, {'[', '{', 47}, {']', '}', 48}, {'\\', '|', 49},
		{';', ':', 51}, {'\'', '"', 52}, {'`', '~', 53}, {',', '<', 54}, {'.', '>', 55}, {'/', '?', 56},
	} {
		m[p.plain] = iosKey{usage: p.usage}
		m[p.shifted] = iosKey{usage: p.usage, shift: true}
	}
	return m
}()

// modUsages are the HID usages of the modifier keys: left control, shift,
// option and command.
var modUsages = [...]struct {
	mod   target.Mods
	usage int
}{{target.ModCtrl, 224}, {target.ModShift, 225}, {target.ModAlt, 226}, {target.ModMeta, 227}}

// inputDo is one line sent to an input process: simInput.do, Device.do and
// simStream.do all have this shape.
type inputDo func(ctx context.Context, budget time.Duration, format string, a ...any) (string, error)

// pressWithMods presses usage with mods held. Shift alone is simcap's own
// `key USAGE shift`; any other set holds each modifier with keydown around a
// plain key, which is how simcap holds shift too. The modifiers are released
// on a context of their own, so a key that failed or a caller that gave up
// does not leave one held down.
func pressWithMods(ctx context.Context, do inputDo, usage int, mods target.Mods) error {
	if mods == 0 {
		_, err := do(ctx, 0, "key %d", usage)
		return err
	}
	if mods == target.ModShift {
		_, err := do(ctx, 0, "key %d shift", usage)
		return err
	}
	var held []int
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		for i := len(held) - 1; i >= 0; i-- {
			_, _ = do(rctx, 0, "keyup %d", held[i])
		}
	}()
	for _, m := range modUsages {
		if mods&m.mod == 0 {
			continue
		}
		held = append(held, m.usage)
		if _, err := do(ctx, 0, "keydown %d", m.usage); err != nil {
			return err
		}
	}
	_, err := do(ctx, 0, "key %d", usage)
	return err
}

// errButtonMods is what a modified home or lock press is: nothing a
// simulator has.
func errButtonMods(keycode int32) error {
	return fmt.Errorf("keycode %d is a device button on iOS and takes no modifiers", keycode)
}

func (k iosKey) command() string {
	if k.shift {
		return fmt.Sprintf("key %d shift", k.usage)
	}
	return fmt.Sprintf("key %d", k.usage)
}

// input returns the simulator's input process, creating it on first use.
func (s *Simulator) input() *simInput {
	s.inputOnce.Do(func() {
		udid := s.UDID()
		s.in = &simInput{bin: s.simcap, udid: udid, booted: s.booted.Load, axLock: make(chan struct{}, 1), keepWarm: func() bool { return freezeManaged(udid) }}
	})
	return s.in
}

func (s *Simulator) requireBooted() error {
	if !s.booted.Load() {
		return fmt.Errorf("%s is not booted; open it in the viewer to boot it", s.Label())
	}
	return nil
}

// Tap implements Actuator, in framebuffer pixels -- the space Screenshot and
// the video both use.
func (s *Simulator) Tap(ctx context.Context, x, y int) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	_, err := s.input().do(ctx, 0, "tap %d %d", x, y)
	return err
}

// Swipe implements Actuator.
func (s *Simulator) Swipe(ctx context.Context, x1, y1, x2, y2, ms int) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	_, err := s.input().do(ctx, time.Duration(ms)*time.Millisecond, "swipe %d %d %d %d %d", x1, y1, x2, y2, ms)
	return err
}

// liftBudget bounds the touch-up a long press sends after its request ended,
// on a context of its own so the finger still lifts.
const liftBudget = 2 * time.Second

// LongPress implements target.LongPresser: a touch down, no moves, and a
// touch up ms later. The lift goes out even when ctx ends during the hold.
func (s *Simulator) LongPress(ctx context.Context, x, y, ms int) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	in := s.input()
	if _, err := in.do(ctx, 0, "touch down %d %d", x, y); err != nil {
		return err
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	var waitErr error
	select {
	case <-timer.C:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}
	liftCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liftBudget)
	defer cancel()
	if _, err := in.do(liftCtx, 0, "touch up %d %d", x, y); err != nil {
		return err
	}
	return waitErr
}

// pinchSpan is the wider of a pinch's two finger spreads, as a fraction of
// the screen's short side. The narrower is that divided by the scale, so
// scale 2 runs 30% to 60% and scale 0.5 the reverse; 60% keeps both fingers
// on an iPhone screen when the centre is.
const pinchSpan = 0.6

// Pinch implements Pincher. It needs the CoreDevice route; the legacy
// client carries one point, and simcap answers that with an error.
func (s *Simulator) Pinch(ctx context.Context, x, y int, scale float64, ms int) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	w, h, err := s.ScreenSize(ctx)
	if err != nil {
		return err
	}
	wide := pinchSpan * float64(min(w, h))
	narrow := wide * min(scale, 1/scale)
	from, to := narrow, wide
	if scale < 1 {
		from, to = wide, narrow
	}
	_, err = s.input().do(ctx, time.Duration(ms)*time.Millisecond, "pinch %d %d %d %d %d", x, y, int(from), int(to), ms)
	return err
}

// SetHardwareKeyboard implements HardwareKeyboarder. It is a CoreSimulator
// call rather than HID input, so Device Hub holding the simulator's keys does
// not stop it and nothing is reclaimed first. There is no getter: the
// simulator keeps it until someone changes it again.
func (s *Simulator) SetHardwareKeyboard(ctx context.Context, on bool) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	state := "off"
	if on {
		state = "on"
	}
	_, err := s.input().do(ctx, 0, "hwkeyboard %s", state)
	return err
}

// TypeText implements Actuator one keystroke per character. Every character
// is checked before any is sent, so an unsupported one fails the call rather
// than leaving half the text typed.
func (s *Simulator) TypeText(ctx context.Context, text string) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	keys := make([]iosKey, 0, len(text))
	for _, r := range text {
		k, ok := charToIOS[r]
		if !ok {
			return fmt.Errorf("cannot type %q on a simulator: only US keyboard characters are mapped", r)
		}
		keys = append(keys, k)
	}
	ctx, err := s.checkHub(ctx)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := s.input().do(ctx, 0, "%s", k.command()); err != nil {
			return err
		}
	}
	return nil
}

// Keep TV remote aliases local to the Apple TV. Back has no iPhone equivalent.
func simulatorKey(owner simcapInputOwner, code int32) (iosKey, bool) {
	if sim, ok := owner.(*Simulator); ok && sim.Info().Form == target.GroupTV {
		switch code {
		case 4:
			code = 111 // Back -> Escape
		case 23:
			code = 66 // D-pad centre -> Return
		case 85:
			return iosKey{button: "playPause"}, true
		}
	}
	k, ok := androidToIOS[code]
	return k, ok
}

// PressKey implements Actuator for the Android keycodes that have an iOS
// meaning: home, power and app switch press buttons, and keyboard keys become
// HID usages.
func (s *Simulator) PressKey(ctx context.Context, keycode int) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	k, ok := simulatorKey(s, int32(keycode))
	if !ok {
		return fmt.Errorf("keycode %d has no iOS equivalent", keycode)
	}
	if k.button != "" {
		return s.PressButton(ctx, k.button)
	}
	ctx, err := s.checkHub(ctx)
	if err != nil {
		return err
	}
	_, err = s.input().do(ctx, 0, "%s", k.command())
	return err
}

// PressKeyMods implements target.ModKeyPresser.
func (s *Simulator) PressKeyMods(ctx context.Context, keycode int, mods target.Mods) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	k, ok := simulatorKey(s, int32(keycode))
	if !ok {
		return fmt.Errorf("keycode %d has no iOS equivalent", keycode)
	}
	if k.button != "" {
		if mods != 0 {
			return errButtonMods(int32(keycode))
		}
		return s.PressButton(ctx, k.button)
	}
	ctx, err := s.checkHub(ctx)
	if err != nil {
		return err
	}
	return pressWithMods(ctx, s.input().do, k.usage, mods)
}

// iosButtons are the buttons PressButton knows. Siri is absent on purpose:
// baguette reports it crashing backboardd on every path it tried.
var iosButtons = []string{"appSwitcher", "home", "lock"}

var tvButtons = []string{"up", "down", "left", "right", "select", "menu", "playPause", "home"}
var watchButtons = []string{"crown", "crownUp", "crownDown", "home", "lock", "appSwitcher"}

// ButtonNames returns the union for the API schema. Buttons reports the
// subset a particular simulator accepts.
func ButtonNames() []string {
	return slices.Concat(iosButtons, tvButtons, watchButtons)
}

// Remote navigation uses the same HID keys as the viewer keyboard.
var remoteKeys = map[string]int{"up": 19, "down": 20, "left": 21, "right": 22, "select": 66, "menu": 111}

// PressButton implements ButtonPresser.
func (s *Simulator) PressButton(ctx context.Context, name string) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	buttons := s.Buttons()
	if !slices.Contains(buttons, name) {
		return fmt.Errorf("%w %q; want %s", target.ErrUnknownButton, name, strings.Join(buttons, ", "))
	}
	if code, ok := remoteKeys[name]; ok {
		return s.PressKey(ctx, code)
	}
	if name == "crown" {
		name = "home"
	}
	ctx, err := s.checkHub(ctx)
	if err != nil {
		return err
	}
	_, err = s.input().do(ctx, 0, "button %s", name)
	return err
}

// Buttons implements ButtonPresser.
func (s *Simulator) Buttons() []string {
	switch s.Info().Form {
	case target.GroupTV:
		return tvButtons
	case target.GroupWear:
		return watchButtons
	default:
		return iosButtons
	}
}

// litDisplay is the screen ID of the panel simcap streams, or 0 when simcap
// does not know or is too old to answer, which leaves the choice to simctl.
func (s *Simulator) litDisplay(ctx context.Context) int {
	out, err := s.input().do(ctx, 0, "display")
	if err != nil {
		return 0
	}
	var id int
	if _, err := fmt.Sscanf(out, "%d", &id); err != nil {
		return 0
	}
	return id
}

// ScreenSize implements ScreenSizer from the framebuffer simcap reads.
func (s *Simulator) ScreenSize(ctx context.Context) (int, int, error) {
	if err := s.requireBooted(); err != nil {
		return 0, 0, err
	}
	out, err := s.input().do(ctx, 0, "size")
	if err != nil {
		return 0, 0, err
	}
	var w, h int
	if _, err := fmt.Sscanf(out, "%d %d", &w, &h); err != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("simcap size %q", out)
	}
	return w, h, nil
}

// canShot is whether simcap's -caps lists screenshot. A -caps that gave no
// answer is not cached, so a slow start is asked again on the next capture.
func (s *Simulator) canShot(ctx context.Context) bool {
	if s.simcap == "" {
		return false
	}
	if lockContext(ctx, &s.pbImageMu) != nil {
		return false
	}
	defer s.pbImageMu.Unlock()
	if s.shotCap == nil {
		has, err := simcapHas(ctx, s.simcap, "screenshot")
		if err != nil {
			return false
		}
		s.shotCap = &has
	}
	return *s.shotCap
}

// Screenshot implements Screenshotter. When simcap supports `screenshot`, it
// captures the live IOSurface directly through the persistent input helper
// (~10-20ms) and falls back to `simctl io screenshot` for older simcap builds
// or unsupported surfaces (e.g. non-opaque alpha or unexpected pixel formats).
//
// On a simulator with two panels, the simctl fallback names the lit panel as
// simcap reports it: left to choose, simctl took the iPhone Duo's outer panel
// while it was unfolded and dark.
func (s *Simulator) Screenshot(ctx context.Context) ([]byte, error) {
	if err := s.requireBooted(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "loupe-simshot")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "shot.png")
	if s.canShot(ctx) {
		if raw, err := s.screenshotLive(ctx, path); err == nil {
			return raw, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_ = os.Remove(path)
	}
	return s.screenshotSimctl(ctx, path)
}

func (s *Simulator) screenshotLive(ctx context.Context, path string) ([]byte, error) {
	b64 := base64.StdEncoding.EncodeToString([]byte(path))
	if _, err := s.input().do(ctx, 0, "shot %s", b64); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(raw, target.PNGMagic) {
		return nil, fmt.Errorf("simcap shot did not write a PNG (%d bytes)", len(raw))
	}
	return raw, nil
}

// simctlScreenshot is a var so tests do not run simctl.
var simctlScreenshot = func(ctx context.Context, udid string, args ...string) ([]byte, error) {
	return simctlCmd(ctx, udid, args...).CombinedOutput()
}

func (s *Simulator) screenshotSimctl(ctx context.Context, path string) ([]byte, error) {
	args := []string{"io", s.UDID(), "screenshot", "--type=png"}
	if id := s.litDisplay(ctx); id > 0 {
		args = append(args, fmt.Sprintf("--display=%d", id))
	}
	if out, err := simctlScreenshot(ctx, s.UDID(), append(args, path)...); err != nil {
		return nil, fmt.Errorf("simctl screenshot: %v: %s", err, strings.TrimSpace(string(out)))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(raw, target.PNGMagic) {
		return nil, fmt.Errorf("simctl screenshot did not write a PNG (%d bytes)", len(raw))
	}
	return raw, nil
}

// Device Hub, which replaced Simulator.app in Xcode 27, runs dtuhidd in each
// simulator it sees and sets this flag. While it is set, backboardd takes
// buttons and keys from dtuhidd and ignores simcap's legacy HID client: Home
// was sent twice and accepted both times, and nothing happened. Touch
// survived on that boot, which baguette describes as a boot-order race.
const hubFlag = "com.apple.coredevice.dtuhidd.active"

// ErrHubHoldsInput is returned for buttons and keys while Device Hub holds
// them; Reclaim takes them back.
var ErrHubHoldsInput = errors.New("Device Hub holds this simulator's buttons and keyboard")

func (s *Simulator) hubActive(ctx context.Context) (bool, error) {
	return notifyActive(ctx, s.UDID(), hubFlag)
}

func notifyActive(ctx context.Context, udid, key string) (bool, error) {
	out, err := simctlOn(ctx, udid, "spawn", udid, "notifyutil", "-g", key)
	if err != nil {
		return false, fmt.Errorf("read %s: %v: %s", key, err, strings.TrimSpace(string(out)))
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return false, fmt.Errorf("read %s: %q", key, strings.TrimSpace(string(out)))
	}
	return f[1] != "0", nil
}

// checkHub runs before every button and key, since while Device Hub holds
// them the simulator accepts them and does nothing. On a simulator this
// server has claimed, it takes them back and lets the input through; on any
// other it fails with ErrHubHoldsInput, because taking them back closes the
// apps of whoever booted it. The flag is read at most every hubCheckEvery,
// so typing a word does not cost a simctl spawn per letter; a failed read
// lets the input through rather than blocking it.
//
// It returns the context to send the input under. A reclaim can take most of
// a request's deadline, and the press that caused it should still land.
func (s *Simulator) checkHub(ctx context.Context) (context.Context, error) {
	if s.viaHub(ctx) || !s.hubHeldNow() {
		return ctx, nil
	}
	if !s.claimed.Load() {
		return ctx, fmt.Errorf(`%w; POST /api/input {"action":"reclaim"} takes them back, restarting SpringBoard and closing its apps`, ErrHubHoldsInput)
	}
	if err := s.Reclaim(ctx); err != nil {
		return ctx, err
	}
	return context.WithoutCancel(ctx), nil
}

// viaHub reports whether this simulator's input goes through CoreDevice,
// starting the input process to find out if it is not running.
func (s *Simulator) viaHub(ctx context.Context) bool {
	in := s.input()
	if _, err := in.do(ctx, 0, "route"); err != nil {
		return false
	}
	return in.viaHub.Load()
}

func (s *Simulator) hubHeldNow() bool {
	s.hubMu.Lock()
	defer s.hubMu.Unlock()
	if time.Since(s.hubChecked) >= hubCheckEvery {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		active, err := s.hubActive(ctx)
		s.hubChecked = time.Now()
		s.hubHeld = err == nil && active
	}
	return s.hubHeld
}

const hubCheckEvery = 10 * time.Second

func (s *Simulator) LastReclaim() (target.ReclaimRecord, bool) {
	r := s.lastReclaim.Load()
	if r == nil {
		return target.ReclaimRecord{}, false
	}
	return *r, true
}

var _ target.Reclaimer = (*Simulator)(nil)

// Reclaim takes buttons and keys back from Device Hub: clear its flag, then
// restart backboardd so it picks the legacy HID client up again. Nothing
// short of the restart works: clearing the flag, posting it, and killing
// dtuhidd each left Home doing nothing, because backboardd chooses its input
// owner once, at startup. The restart takes SpringBoard and every running
// app with it, so the app that was in front is launched again once
// SpringBoard is back. What that app held in memory is still lost. It holds
// until Device Hub is relaunched.
//
// A successful reclaim claims the simulator, so later holds are taken back
// without asking.
func (s *Simulator) Reclaim(ctx context.Context) error {
	if err := s.requireBooted(); err != nil {
		return err
	}
	// Once backboardd is restarted, stopping early would leave SpringBoard
	// gone and the app unopened, so the caller's deadline does not apply.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reclaimBudget)
	defer cancel()
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	// Another press may have reclaimed while this one waited.
	s.hubMu.Lock()
	done := !s.hubHeld && time.Since(s.hubChecked) < time.Second
	s.hubMu.Unlock()
	if done {
		return nil
	}

	start := time.Now()
	udid := s.UDID()
	app := s.frontApp(ctx)
	springboard := s.springBoardPid(ctx)
	for _, args := range [][]string{
		{"spawn", udid, "notifyutil", "-s", hubFlag, "0"},
		{"spawn", udid, "launchctl", "kickstart", "-k", "system/com.apple.backboardd"},
	} {
		if out, err := simctlCmd(ctx, udid, args...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %v: %s", strings.Join(args[2:], " "), err, strings.TrimSpace(string(out)))
		}
	}
	// The input process's HID client belonged to the backboardd that just
	// went away.
	s.input().close()
	s.hubMu.Lock()
	s.hubHeld, s.hubChecked = false, time.Now()
	s.hubMu.Unlock()
	s.claimed.Store(true)

	if err := s.awaitSpringBoard(ctx, springboard); err != nil {
		return err
	}
	if app != "" {
		if out, err := simctlCmd(ctx, udid, "launch", udid, app).CombinedOutput(); err != nil {
			return fmt.Errorf("reopen %s: %v: %s", app, err, strings.TrimSpace(string(out)))
		}
	}
	s.lastReclaim.Store(&target.ReclaimRecord{At: time.Now(), Took: time.Since(start), Reopened: app})
	return nil
}

// frontApp is the bundle ID of the app in front, or "" on the Home Screen
// or when it cannot be told. simcap names the frontmost process, and the
// simulator's launchd names the app behind it.
func (s *Simulator) frontApp(ctx context.Context) string {
	pid, err := s.input().do(ctx, 0, "front")
	if err != nil {
		return ""
	}
	list, err := s.launchctlList(ctx)
	if err != nil {
		return ""
	}
	return appForPid(list, pid)
}

// appForPid reads `launchctl list` for the app running as pid. Apps are
// listed as UIKitApplication:<bundle>[<hex>][rb-legacy]; anything else,
// SpringBoard included, is not an app to reopen.
func appForPid(list, pid string) string {
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != pid {
			continue
		}
		label, ok := strings.CutPrefix(f[2], "UIKitApplication:")
		if !ok {
			return ""
		}
		if i := strings.IndexByte(label, '['); i >= 0 {
			label = label[:i]
		}
		return label
	}
	return ""
}

func (s *Simulator) springBoardPid(ctx context.Context) string {
	list, err := s.launchctlList(ctx)
	if err != nil {
		return ""
	}
	return springBoardIn(list)
}

// springBoardIn is SpringBoard's pid in a `launchctl list`, or "".
func springBoardIn(list string) string {
	for _, line := range strings.Split(list, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[2] == "com.apple.SpringBoard" && f[0] != "-" {
			return f[0]
		}
	}
	return ""
}

// awaitSpringBoard waits for a SpringBoard other than old to be running.
// Launching an app before it is back fails, and a button pressed before it
// is back reaches nothing.
func (s *Simulator) awaitSpringBoard(ctx context.Context, old string) error {
	deadline := time.Now().Add(springBoardBudget)
	for time.Now().Before(deadline) {
		if pid := s.springBoardPid(ctx); pid != "" && pid != old {
			// Running is not yet drawing the Home Screen.
			time.Sleep(springBoardSettle)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("SpringBoard did not come back within %s of restarting backboardd", springBoardBudget)
}

const (
	reclaimBudget     = 30 * time.Second
	springBoardBudget = 20 * time.Second
	springBoardSettle = time.Second
)

// reclaimAfterBoot runs Reclaim on a simulator this server just booted, if
// Device Hub has already taken it. Failing here is not failing the open: the
// video works regardless, and buttons will report the hold themselves.
func (s *Simulator) reclaimAfterBoot(ctx context.Context) {
	if s.viaHub(ctx) {
		return
	}
	if active, err := s.hubActive(ctx); err == nil && active {
		_ = s.Reclaim(ctx)
	}
}

// Touch forwards up to two of the stream's pointers. Through CoreDevice
// the digitizer takes two points per event, so a second finger turns the
// gesture into a two-point one and lifting either turns it back; that the
// digitizer accepts a one-point start continuing as two points, and the
// reverse, was run on loupe-probe with Photos zooming as a pinch does. The
// legacy client's HID call carries one point, so there a second finger is
// dropped rather than turned into a jump of the first.
func (st *simStream) Touch(t target.Touch) error {
	if st.in == nil {
		return target.ErrNoControl
	}
	st.touchMu.Lock()
	defer st.touchMu.Unlock()
	if err := st.liftWheelLocked(); err != nil {
		return err
	}
	i := slices.IndexFunc(st.fingers, func(f finger) bool { return f.id == t.PointerID })
	switch t.Action {
	case target.TouchDown:
		switch {
		case i >= 0:
			return nil
		case len(st.fingers) == 0:
			st.fingers = append(st.fingers, finger{t.PointerID, t.X, t.Y})
			return st.sendFingers("down")
		case len(st.fingers) == 1 && st.in.viaHub.Load() && !st.oneFinger:
			st.fingers = append(st.fingers, finger{t.PointerID, t.X, t.Y})
			return st.sendFingers("move")
		}
		return nil
	case target.TouchMove:
		if i < 0 {
			return nil
		}
		st.fingers[i].x, st.fingers[i].y = t.X, t.Y
		return st.sendFingers("move")
	case target.TouchUp, target.TouchCancel:
		if i < 0 {
			return nil
		}
		st.fingers[i].x, st.fingers[i].y = t.X, t.Y
		if len(st.fingers) == 2 {
			st.fingers = slices.Delete(st.fingers, i, i+1)
			return st.sendFingers("move")
		}
		err := st.sendFingers("up")
		st.fingers = st.fingers[:0]
		return err
	}
	return nil
}

// sendFingers sends the fingers that are down, one or two, as a move.
func (st *simStream) sendFingers(phase string) error {
	a, err := st.toScreen(st.fingers[0])
	if err != nil {
		return err
	}
	if len(st.fingers) == 1 {
		return st.send("touch %s %d %d", phase, a.x, a.y)
	}
	b, err := st.toScreen(st.fingers[1])
	if err != nil {
		return err
	}
	return st.send("touch2 %s %d %d %d %d", phase, a.x, a.y, b.x, b.y)
}

// toScreen maps a point in stream pixels to the framebuffer pixels simcap's
// input takes. They differ when simcap downscales for MaxSize. The
// framebuffer's size is asked for once per picture size, so a new shape
// reads it again; with no picture size known the point passes through.
// Called under touchMu.
func (st *simStream) toScreen(f finger) (finger, error) {
	m := st.Meta()
	if m.Width <= 0 || m.Height <= 0 {
		return f, nil
	}
	if st.forW != m.Width || st.forH != m.Height {
		out, err := st.do(context.Background(), 0, "size")
		if err != nil {
			return f, err
		}
		var w, h int
		if _, err := fmt.Sscanf(out, "%d %d", &w, &h); err != nil || w <= 0 || h <= 0 {
			return f, fmt.Errorf("simcap size %q", out)
		}
		st.screenW, st.screenH, st.forW, st.forH = w, h, m.Width, m.Height
	}
	if st.screenW == m.Width && st.screenH == m.Height {
		return f, nil
	}
	f.x = int32((int64(f.x)*int64(st.screenW) + int64(m.Width)/2) / int64(m.Width))
	f.y = int32((int64(f.y)*int64(st.screenH) + int64(m.Height)/2) / int64(m.Height))
	return f, nil
}

func (st *simStream) send(format string, a ...any) error {
	_, err := st.do(context.Background(), 0, format, a...)
	return err
}

// do sends one input line through route when the device set one, and
// straight to the input process otherwise.
func (st *simStream) do(ctx context.Context, budget time.Duration, format string, a ...any) (string, error) {
	if st.route != nil {
		return st.route(ctx, budget, format, a...)
	}
	return st.in.do(ctx, budget, format, a...)
}

// Key forwards a viewer's key. Keyboard keys go down and up as they arrive;
// a key that is a button presses it once, on the up.
func (st *simStream) Key(k target.Key) error {
	if st.sim == nil {
		return target.ErrNoControl
	}
	ik, ok := simulatorKey(st.sim, k.Keycode)
	if !ok {
		return fmt.Errorf("keycode %d has no iOS equivalent", k.Keycode)
	}
	if ik.button != "" {
		if k.Action != target.KeyUp {
			return nil
		}
		if k.Mods != 0 {
			return errButtonMods(k.Keycode)
		}
		return st.sim.PressButton(context.Background(), ik.button)
	}
	ctx, err := st.sim.keyContext(context.Background())
	if err != nil {
		return err
	}
	if k.Mods != 0 {
		// A modified key is pressed once, on its up, with the modifiers held
		// around it, like a button. The down alone would leave them to the up.
		if k.Action != target.KeyUp {
			return nil
		}
		return pressWithMods(ctx, st.do, ik.usage, k.Mods)
	}
	verb := "keydown"
	if k.Action == target.KeyUp {
		verb = "keyup"
	}
	_, err = st.do(ctx, 0, "%s %s", verb, strconv.Itoa(ik.usage))
	return err
}

// simcapInputOwner is what a simcap stream's keys and text go through
// beside its input process: a simulator or a physical iPhone.
type simcapInputOwner interface {
	PressButton(ctx context.Context, name string) error
	TypeText(ctx context.Context, text string) error
	// keyContext readies a key: on a simulator it checks Device Hub's hold
	// and may reclaim the simulator first.
	keyContext(ctx context.Context) (context.Context, error)
}

func (s *Simulator) keyContext(ctx context.Context) (context.Context, error) { return s.checkHub(ctx) }

// Text implements TextTyper through the device's input process, the same
// keystrokes /api/input's text action sends.
func (st *simStream) Text(text string) error {
	if st.sim == nil {
		return target.ErrNoControl
	}
	return st.sim.TypeText(context.Background(), text)
}

// AcceptsInput reports whether this stream's input opened: a simulator's
// always does, and a phone's only when simcap's -phone-input answered at Open.
func (st *simStream) AcceptsInput() bool { return st.in != nil }

var _ target.InputReporter = (*simStream)(nil)
