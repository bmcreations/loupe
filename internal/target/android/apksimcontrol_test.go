//go:build !windows

package android

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ctlServer is an in-process engine socket. reply decides each command's
// answer: the bytes to write, or "" to never answer.
type ctlServer struct {
	path  string
	ln    net.Listener
	conns atomic.Int32

	mu   sync.Mutex
	cmds []string
	// overlap counts requests that arrived while one was still unanswered.
	overlap int
}

func newCtlServer(t *testing.T, reply func(n int, cmd string) string) *ctlServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "akc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s := &ctlServer{path: filepath.Join(dir, "control.sock")}
	s.ln, err = net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.ln.Close() })
	go func() {
		for {
			c, err := s.ln.Accept()
			if err != nil {
				return
			}
			s.conns.Add(1)
			go s.serve(c, reply)
		}
	}()
	return s
}

func (s *ctlServer) serve(c net.Conn, reply func(int, string) string) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		s.mu.Lock()
		s.cmds = append(s.cmds, cmd)
		n := len(s.cmds)
		s.mu.Unlock()
		out := reply(n, cmd)
		if out == "" {
			// Never answer; hold the connection until the client drops it.
			_, _ = r.ReadString(0)
			return
		}
		time.Sleep(5 * time.Millisecond)
		if r.Buffered() > 0 {
			s.mu.Lock()
			s.overlap++
			s.mu.Unlock()
		}
		if _, err := c.Write([]byte(out)); err != nil {
			return
		}
	}
}

func (s *ctlServer) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func okReply(payload string) string { return fmt.Sprintf("OK %d\n%s", len(payload), payload) }

func shortControlTimeout(t *testing.T) {
	old := apksimRequestTimeout
	apksimRequestTimeout = 200 * time.Millisecond
	t.Cleanup(func() { apksimRequestTimeout = old })
}

func TestApksimControlSerializesRequests(t *testing.T) {
	srv := newCtlServer(t, func(_ int, cmd string) string { return okReply("re:" + cmd) })
	c := NewApksimControl(srv.path, nil)
	defer c.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				cmd := fmt.Sprintf("windows %d %d", g, i)
				got, err := c.Do(context.Background(), cmd)
				if err != nil {
					errs <- err
					return
				}
				if string(got) != "re:"+cmd {
					errs <- fmt.Errorf("%s got %q", cmd, got)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if srv.overlap != 0 {
		t.Errorf("%d requests overlapped", srv.overlap)
	}
	if n := srv.conns.Load(); n != 1 {
		t.Errorf("%d connections, want 1 reused", n)
	}
}

func TestApksimControlBlankLinesAndPayloadNewlines(t *testing.T) {
	srv := newCtlServer(t, func(int, string) string { return "\n\n" + okReply("a\nb\n") })
	c := NewApksimControl(srv.path, nil)
	defer c.Close()
	got, err := c.Do(context.Background(), "ui")
	if err != nil || string(got) != "a\nb\n" {
		t.Fatalf("Do = %q, %v", got, err)
	}
}

func TestApksimControlReplyError(t *testing.T) {
	srv := newCtlServer(t, func(n int, _ string) string {
		if n == 1 {
			return "ERR no such app\n"
		}
		return okReply("")
	})
	fatal := make(chan error, 1)
	c := NewApksimControl(srv.path, func(err error) { fatal <- err })
	defer c.Close()
	_, err := c.Do(context.Background(), "launch x")
	var re *ApksimReplyError
	if !errors.As(err, &re) || re.Line != "ERR no such app" || re.Cmd != "launch x" {
		t.Fatalf("Do = %v, want an ApksimReplyError", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("ping after a reply error: %v", err)
	}
	select {
	case err := <-fatal:
		t.Errorf("onFatal(%v) after a reply error", err)
	default:
	}
}

func TestApksimControlMissedDeadlineIsFatalWhenRecoveryFails(t *testing.T) {
	shortControlTimeout(t)
	srv := newCtlServer(t, func(int, string) string { return "" })
	fatal := make(chan error, 2)
	c := NewApksimControl(srv.path, func(err error) { fatal <- err })
	defer c.Close()
	start := time.Now()
	_, err := c.Do(context.Background(), "ui")
	if !errors.Is(err, ErrApksimControlDown) {
		t.Fatalf("Do = %v, want ErrApksimControlDown", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Do took %s, want two short deadlines", d)
	}
	select {
	case <-fatal:
	case <-time.After(time.Second):
		t.Fatal("onFatal not called")
	}
	if n := srv.conns.Load(); n != 2 {
		t.Errorf("%d connections, want one reconnect", n)
	}
	if got := srv.commands(); len(got) != 2 || got[0] != "ui" || got[1] != "ping" {
		t.Errorf("commands = %q, want ui then ping, and no replay", got)
	}
	// Broken stays broken, without another round trip or callback.
	if _, err := c.Do(context.Background(), "ping"); !errors.Is(err, ErrApksimControlDown) {
		t.Errorf("Do after fatal = %v", err)
	}
	if len(srv.commands()) != 2 {
		t.Error("a broken connection sent another request")
	}
	select {
	case err := <-fatal:
		t.Errorf("second onFatal(%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestApksimControlCancelsHeldTouchOnReconnect(t *testing.T) {
	shortControlTimeout(t)
	srv := newCtlServer(t, func(_ int, cmd string) string {
		if cmd == "input move 30 40" {
			return ""
		}
		return okReply("")
	})
	fatal := make(chan error, 1)
	c := NewApksimControl(srv.path, func(err error) { fatal <- err })
	defer c.Close()
	if _, err := c.Do(context.Background(), "input down 10 20"); err != nil {
		t.Fatal(err)
	}
	_, err := c.Do(context.Background(), "input move 30 40")
	if err == nil || errors.Is(err, ErrApksimControlDown) {
		t.Fatalf("Do = %v, want the missed deadline, recovered", err)
	}
	want := []string{"input down 10 20", "input move 30 40", "input cancel 10 20", "ping"}
	if got := srv.commands(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("commands = %q, want %q", got, want)
	}
	select {
	case err := <-fatal:
		t.Errorf("onFatal(%v) after a recovery", err)
	default:
	}
	// The touch is no longer held: a second miss does not cancel again.
	if _, err := c.Do(context.Background(), "input up 10 20"); err != nil {
		t.Fatal(err)
	}
}

// A down whose acknowledgement misses the deadline may still have reached the
// engine, so the recovery cancels it as it would a held touch.
func TestApksimControlCancelsAnUnacknowledgedDown(t *testing.T) {
	shortControlTimeout(t)
	srv := newCtlServer(t, func(_ int, cmd string) string {
		if cmd == "input down 10 20" {
			return ""
		}
		return okReply("")
	})
	fatal := make(chan error, 1)
	c := NewApksimControl(srv.path, func(err error) { fatal <- err })
	defer c.Close()
	_, err := c.Do(context.Background(), "input down 10 20")
	if err == nil || errors.Is(err, ErrApksimControlDown) {
		t.Fatalf("Do = %v, want the missed deadline, recovered", err)
	}
	want := []string{"input down 10 20", "input cancel 10 20", "ping"}
	if got := srv.commands(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("commands = %q, want %q", got, want)
	}
	select {
	case err := <-fatal:
		t.Errorf("onFatal(%v) after a recovery", err)
	default:
	}
}

// The engine may refuse a cancel for a touch it never applied. That is an
// answer, not a wedge: the recovery goes on to its ping and the simulator is
// not stopped.
func TestApksimControlRefusedCancelIsNotFatal(t *testing.T) {
	shortControlTimeout(t)
	srv := newCtlServer(t, func(_ int, cmd string) string {
		switch {
		case cmd == "input down 10 20":
			return ""
		case strings.HasPrefix(cmd, "input cancel"):
			return "ERR no touch\n"
		}
		return okReply("")
	})
	fatal := make(chan error, 1)
	c := NewApksimControl(srv.path, func(err error) { fatal <- err })
	defer c.Close()
	_, err := c.Do(context.Background(), "input down 10 20")
	if err == nil || errors.Is(err, ErrApksimControlDown) {
		t.Fatalf("Do = %v, want the missed deadline, recovered", err)
	}
	want := []string{"input down 10 20", "input cancel 10 20", "ping"}
	if got := srv.commands(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("commands = %q, want %q", got, want)
	}
	select {
	case err := <-fatal:
		t.Errorf("onFatal(%v) after a refused cancel", err)
	default:
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("ping after the recovery: %v", err)
	}
}

func TestApksimControlCallerDeadline(t *testing.T) {
	srv := newCtlServer(t, func(n int, _ string) string {
		if n == 1 {
			return ""
		}
		return okReply("")
	})
	c := NewApksimControl(srv.path, nil)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Do(ctx, "ui"); err == nil {
		t.Fatal("want an error")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Do took %s past a 50ms caller deadline", d)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("ping after recovery: %v", err)
	}
}

func TestApksimControlRejectsMultiLineCommands(t *testing.T) {
	c := NewApksimControl("/nonexistent/control.sock", nil)
	for _, bad := range []string{"", "a\nb", "a\r"} {
		if _, err := c.Do(context.Background(), bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	// A dial failure is returned as is: nothing was sent, nothing is fatal.
	if _, err := c.Do(context.Background(), "ping"); err == nil || errors.Is(err, ErrApksimControlDown) {
		t.Errorf("Do on a missing socket = %v", err)
	}
}

func TestApksimControlClose(t *testing.T) {
	srv := newCtlServer(t, func(int, string) string { return okReply("") })
	c := NewApksimControl(srv.path, nil)
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), "ping"); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Do after Close = %v", err)
	}
}
