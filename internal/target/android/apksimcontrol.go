package android

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// apksimRequestTimeout is each control request's deadline. The engine is
// single threaded, and a request it does not answer in this time is treated
// as a wedge, not as a slow reply.
var apksimRequestTimeout = 2 * time.Second

// apksimMaxReply caps a reply's declared length, so a corrupt length line
// cannot make loupe allocate without bound. A tablet screenshot is far below.
const apksimMaxReply = 64 << 20

// ApksimReplyError is a reply whose first line is not `OK <len>`. The format of
// a failed command's reply has not been captured from a real instance, so the
// line is kept as it came and the connection is dropped, in case a payload
// follows that loupe would otherwise read as the next reply.
type ApksimReplyError struct {
	Cmd  string
	Line string
}

func (e *ApksimReplyError) Error() string {
	return fmt.Sprintf("apksim %q: %s", e.Cmd, e.Line)
}

// ErrApksimControlDown is wrapped by every request after a missed deadline
// that a reconnect and a ping did not recover from.
var ErrApksimControlDown = errors.New("apksim control connection is down")

// ApksimControl is the one connection to an instance's control.sock. Every
// request goes through it one at a time, in arrival order, because a request
// blocked on a second connection is what wedged the engine in the first probe.
// A request is `cmd\n` and its reply `OK <len>\n<payload>`.
//
// On a missed deadline it closes the connection, reconnects once, sends
// `input cancel X Y` if a touch was down, and pings. The request that missed
// is not sent again. If that recovery fails, onFatal is called once with the
// error and every later request fails with ErrApksimControlDown.
type ApksimControl struct {
	path    string
	onFatal func(error)
	timeout time.Duration // apksimRequestTimeout when made

	// turn is a one-slot semaphore: a request holds it from write to reply.
	// Goroutines blocked sending to a channel are woken in the order they
	// blocked, which keeps requests in arrival order.
	turn chan struct{}

	// The fields below are used only while turn is held.
	conn   net.Conn
	r      *bufio.Reader
	down   bool // a touch is held
	downX  int
	downY  int
	broken error

	closeMu sync.Mutex
	closed  bool
}

// NewApksimControl returns a client for the socket at path. It connects on
// the first request. onFatal may be nil.
func NewApksimControl(path string, onFatal func(error)) *ApksimControl {
	return &ApksimControl{path: path, onFatal: onFatal, timeout: apksimRequestTimeout, turn: make(chan struct{}, 1)}
}

// Ping sends `ping`.
func (c *ApksimControl) Ping(ctx context.Context) error {
	_, err := c.Do(ctx, "ping")
	return err
}

// Hold takes the connection's turn without sending anything: until release
// is called no request goes out, and none dials the socket. A request that
// arrives meanwhile waits as it would behind another request.
func (c *ApksimControl) Hold(ctx context.Context) (release func(), err error) {
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-c.turn }) }, nil
}

// Do sends cmd and returns the reply's payload. cmd must be one line.
// `input down|move X Y` marks a touch held and `input up|cancel` clears it, so
// a reconnect can cancel the touch the engine still holds.
func (c *ApksimControl) Do(ctx context.Context, cmd string) ([]byte, error) {
	if strings.ContainsAny(cmd, "\r\n") || cmd == "" {
		return nil, fmt.Errorf("apksim: bad control command %q", cmd)
	}
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.turn }()

	if c.isClosed() {
		return nil, fmt.Errorf("apksim %q: %w", cmd, net.ErrClosed)
	}
	if c.broken != nil {
		return nil, c.broken
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, err := c.roundTrip(ctx, cmd)
	if err == nil {
		c.noteTouch(cmd)
		return payload, nil
	}
	var reply *ApksimReplyError
	if errors.As(err, &reply) {
		c.drop()
		return nil, err
	}
	if c.conn == nil {
		return nil, err // the dial failed; nothing was sent
	}
	// The engine did not answer in time, or the caller left mid-reply: the
	// connection's position in the reply stream is unknown, and so is whether
	// the engine applied cmd. A down it may have applied is held until the
	// recovery cancels it.
	c.drop()
	if f := strings.Fields(cmd); !c.down && len(f) == 4 && f[0] == "input" && f[1] == "down" {
		c.noteTouch(cmd)
	}
	if rerr := c.recover(); rerr != nil {
		c.broken = fmt.Errorf("%w: %q missed its deadline and %v", ErrApksimControlDown, cmd, rerr)
		if c.onFatal != nil {
			go c.onFatal(c.broken)
		}
		return nil, c.broken
	}
	return nil, fmt.Errorf("apksim %q: %w", cmd, err)
}

// recover reconnects once, cancels a held touch, then pings, each with its
// own deadline. The engine refusing the cancel answers it: the touch it may
// hold was never applied, so the recovery goes on.
func (c *ApksimControl) recover() error {
	ctx := context.Background()
	if c.down {
		cancel := fmt.Sprintf("input cancel %d %d", c.downX, c.downY)
		if _, err := c.roundTrip(ctx, cancel); err != nil {
			c.drop()
			var reply *ApksimReplyError
			if !errors.As(err, &reply) {
				return fmt.Errorf("cancel the held touch: %w", err)
			}
		}
		c.down = false
	}
	if _, err := c.roundTrip(ctx, "ping"); err != nil {
		c.drop()
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}

// roundTrip connects if needed, writes cmd and reads one reply, all within
// the request timeout and ctx.
func (c *ApksimControl) roundTrip(ctx context.Context, cmd string) ([]byte, error) {
	deadline := time.Now().Add(c.timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if c.conn == nil {
		var d net.Dialer
		dctx, cancel := context.WithDeadline(ctx, deadline)
		conn, err := d.DialContext(dctx, "unix", c.path)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("apksim: connect %s: %w", c.path, err)
		}
		c.conn, c.r = conn, bufio.NewReader(conn)
	}
	conn := c.conn
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	// A cancelled ctx cuts the read short by moving the deadline to the past.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if _, err := io.WriteString(conn, cmd+"\n"); err != nil {
		return nil, c.ctxErr(ctx, cmd, err)
	}
	line, err := c.statusLine()
	if err != nil {
		return nil, c.ctxErr(ctx, cmd, err)
	}
	n, ok := parseOKLine(line)
	if !ok {
		return nil, &ApksimReplyError{Cmd: cmd, Line: line}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return nil, c.ctxErr(ctx, cmd, err)
	}
	return payload, nil
}

func (c *ApksimControl) ctxErr(ctx context.Context, cmd string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("apksim %q: %w", cmd, ctx.Err())
	}
	return fmt.Errorf("apksim %q: %w", cmd, err)
}

// statusLine reads the reply's first line, skipping blank lines before it.
func (c *ApksimControl) statusLine() (string, error) {
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) != "" {
			return line, nil
		}
	}
}

// parseOKLine reads `OK <len>`.
func parseOKLine(line string) (int, bool) {
	rest, ok := strings.CutPrefix(line, "OK ")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil || n < 0 || n > apksimMaxReply {
		return 0, false
	}
	return n, true
}

// CancelHeld cancels the touch the engine may still hold, if any: one a
// down left held, or one a recovery could not settle. It does nothing when
// no touch is held, so a caller can run it on every exit after a down without
// cancelling twice.
func (c *ApksimControl) CancelHeld(ctx context.Context) error {
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	held, x, y := c.down, c.downX, c.downY
	<-c.turn
	if !held {
		return nil
	}
	_, err := c.Do(ctx, fmt.Sprintf("input cancel %d %d", x, y))
	return err
}

func (c *ApksimControl) noteTouch(cmd string) {
	f := strings.Fields(cmd)
	if len(f) < 2 || f[0] != "input" {
		return
	}
	switch f[1] {
	case "down", "move":
		if len(f) == 4 {
			x, errX := strconv.Atoi(f[2])
			y, errY := strconv.Atoi(f[3])
			if errX == nil && errY == nil {
				c.down, c.downX, c.downY = true, x, y
			}
		}
	case "up", "cancel":
		c.down = false
	}
}

func (c *ApksimControl) drop() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.conn, c.r = nil, nil
}

func (c *ApksimControl) isClosed() bool {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.closed
}

// Close ends the connection. A request in flight finishes or times out first.
func (c *ApksimControl) Close() error {
	c.closeMu.Lock()
	c.closed = true
	c.closeMu.Unlock()
	c.turn <- struct{}{}
	c.drop()
	<-c.turn
	return nil
}
