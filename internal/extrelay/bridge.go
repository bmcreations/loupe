// Package extrelay serves an extension's reverse socket on a device where
// adb reverse cannot: Firebase Device Streaming, whose adb proxy listens in
// the shell SELinux domain, which an app may not connect to.
//
// The device side is loupe-relay (tools/extrelay), run under run-as so it
// listens in the app's own runas_app domain. It carries each connection the
// app makes over its stdin and stdout, and Bridge, here, dials the
// extension on this Mac for each one. See docs/extensions.md, "Reverse on
// Firebase devices".
package extrelay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Frame types. Every frame is the type, a stream id and a payload length,
// then the payload; ids and lengths are big-endian uint32.
const (
	// frameReady is the relay's first frame: it is listening.
	frameReady byte = 1
	// frameOpen is a new connection from the app (relay to loupe).
	frameOpen byte = 2
	// frameData carries bytes of a stream, either way.
	frameData byte = 3
	// frameClose is the sender's end of a stream's bytes, a half close.
	frameClose byte = 4
	// frameReset abandons a stream at once, either way.
	frameReset byte = 5
	// frameError is the relay giving up, with why, before it exits.
	frameError byte = 6
)

const (
	headerLen = 9
	// maxFrame bounds a payload. The relay reads 64 KiB at a time and
	// refuses more than 1 MiB.
	maxFrame = 1 << 20
	// chunk is the most of one stream a DATA frame to the relay carries.
	chunk = 64 << 10
	// dialTimeout bounds each dial of the extension.
	dialTimeout = 5 * time.Second
)

// Bridge is one running relay: the app's connections to the socket, each
// joined to its own connection to the extension.
type Bridge struct {
	r    io.Reader
	w    io.WriteCloser
	dial func(context.Context, uint32) (net.Conn, error)

	wmu sync.Mutex // one frame at a time to the relay

	mu      sync.Mutex
	streams map[uint32]*stream
	closed  bool

	done chan struct{}
	err  error
}

type stream struct {
	in   chan []byte // bytes for the extension; nil marks the relay's CLOSE
	stop chan struct{}

	mu    sync.Mutex
	conn  net.Conn // set once the dial succeeds
	ended bool
}

// Start reads the relay's first frame from r, its stdout, within wait, and
// on READY carries its streams until r ends. w is its stdin: closing it
// stops the relay. dial connects to the extension, once per stream.
//
// Anything but READY is an error saying why: the relay's own ERROR, or the
// text run-as printed in place of starting it. The caller owns the process
// and kills it when Start fails.
func Start(r io.Reader, w io.WriteCloser, dial func(context.Context) (net.Conn, error), wait time.Duration) (*Bridge, error) {
	return StartStream(r, w, func(ctx context.Context, _ uint32) (net.Conn, error) {
		return dial(ctx)
	}, wait)
}

// StartStream is like Start, except dial also receives the relay's monotonic
// 1-based stream id assigned in accept order. Callers whose protocol attaches
// meaning to connection order (such as scrcpy's video-then-control sockets)
// use id to match each connection without racing across dial goroutines.
func StartStream(r io.Reader, w io.WriteCloser, dial func(context.Context, uint32) (net.Conn, error), wait time.Duration) (*Bridge, error) {
	type first struct {
		typ     byte
		payload []byte
		err     error
	}
	got := make(chan first, 1)
	go func() {
		h := make([]byte, headerLen)
		n, err := io.ReadFull(r, h)
		if err != nil || h[0] != frameReady && h[0] != frameError {
			// Not a frame: run-as, or a shell, printed this instead.
			rest, _ := io.ReadAll(io.LimitReader(r, 4096))
			text := strings.TrimSpace(string(append(h[:n], rest...)))
			if text == "" && err != nil {
				got <- first{err: fmt.Errorf("the relay ended before it was ready: %w", err)}
				return
			}
			got <- first{err: fmt.Errorf("the relay did not start: %s", oneLine(text))}
			return
		}
		size := binary.BigEndian.Uint32(h[5:])
		if size > maxFrame {
			got <- first{err: fmt.Errorf("the relay sent a %d-byte first frame", size)}
			return
		}
		p := make([]byte, size)
		if _, err := io.ReadFull(r, p); err != nil {
			got <- first{err: fmt.Errorf("reading the relay's first frame: %w", err)}
			return
		}
		got <- first{typ: h[0], payload: p}
	}()
	var f first
	select {
	case f = <-got:
	case <-time.After(wait):
		return nil, fmt.Errorf("the relay was not listening within %s", wait)
	}
	switch {
	case f.err != nil:
		return nil, f.err
	case f.typ == frameError:
		return nil, fmt.Errorf("the relay failed: %s", oneLine(string(f.payload)))
	}
	b := &Bridge{r: r, w: w, dial: dial, streams: map[uint32]*stream{}, done: make(chan struct{})}
	go b.run()
	return b, nil
}

// Done is closed when the relay's output ends: it exited, adb lost the
// device, or Close stopped it.
func (b *Bridge) Done() <-chan struct{} { return b.done }

// Err is why the bridge ended, once Done is closed. nil is a relay that
// exited at the end of its stdin.
func (b *Bridge) Err() error {
	<-b.done
	return b.err
}

// Close stops the relay by closing its stdin, and drops every stream.
func (b *Bridge) Close() error {
	err := b.w.Close()
	b.mu.Lock()
	b.closed = true
	for id, s := range b.streams {
		s.end()
		delete(b.streams, id)
	}
	b.mu.Unlock()
	return err
}

func (b *Bridge) run() {
	defer close(b.done)
	defer b.Close()
	h := make([]byte, headerLen)
	for {
		if _, err := io.ReadFull(b.r, h); err != nil {
			if !errors.Is(err, io.EOF) {
				b.err = err
			}
			return
		}
		typ, id, size := h[0], binary.BigEndian.Uint32(h[1:]), binary.BigEndian.Uint32(h[5:])
		if size > maxFrame {
			b.err = fmt.Errorf("relay frame of %d bytes", size)
			return
		}
		var p []byte
		if size > 0 {
			p = make([]byte, size)
			if _, err := io.ReadFull(b.r, p); err != nil {
				b.err = err
				return
			}
		}
		switch typ {
		case frameOpen:
			b.open(id)
		case frameData:
			if s := b.stream(id); s != nil {
				s.send(p)
			}
		case frameClose:
			if s := b.stream(id); s != nil {
				s.send(nil)
			}
		case frameReset:
			b.forget(id)
		case frameError:
			b.err = fmt.Errorf("the relay failed: %s", oneLine(string(p)))
			return
		default:
			b.err = fmt.Errorf("relay frame of unknown type %d", typ)
			return
		}
	}
}

func (b *Bridge) stream(id uint32) *stream {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.streams[id]
}

func (b *Bridge) forget(id uint32) {
	b.mu.Lock()
	s := b.streams[id]
	delete(b.streams, id)
	b.mu.Unlock()
	if s != nil {
		s.end()
	}
}

// open dials the extension for the app's new connection id, and joins the
// two once it answers. Bytes the app sends meanwhile wait in s.in.
func (b *Bridge) open(id uint32) {
	s := &stream{in: make(chan []byte, 64), stop: make(chan struct{})}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.streams[id] = s
	b.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
		conn, err := b.dial(ctx, id)
		cancel()
		if err != nil {
			b.forget(id)
			b.frame(frameReset, id, nil)
			return
		}
		if !s.setConn(conn) {
			return
		}
		go b.toRelay(id, s, conn)
		// To the extension: until the relay's CLOSE, or the stream ends.
		for {
			select {
			case p := <-s.in:
				if p == nil {
					if cw, ok := conn.(interface{ CloseWrite() error }); ok {
						cw.CloseWrite()
					} else {
						// Without half-close support, drop the stream cleanly so
						// toRelay stops without emitting a spurious RESET.
						b.forget(id)
					}
					return
				}
				if _, err := conn.Write(p); err != nil {
					b.forget(id)
					b.frame(frameReset, id, nil)
					return
				}
			case <-s.stop:
				return
			}
		}
	}()
}

// toRelay copies the extension's side of stream id to the relay, ending it
// with CLOSE at EOF.
func (b *Bridge) toRelay(id uint32, s *stream, conn net.Conn) {
	buf := make([]byte, chunk)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if b.frame(frameData, id, buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			select {
			case <-s.stop:
				return // Close or the relay's RESET: nothing to tell it
			default:
			}
			if errors.Is(err, io.EOF) {
				b.frame(frameClose, id, nil)
			} else {
				b.forget(id)
				b.frame(frameReset, id, nil)
			}
			return
		}
	}
}

// send hands p to the stream's writer, or drops it when the stream has
// ended.
func (s *stream) send(p []byte) {
	select {
	case s.in <- p:
	case <-s.stop:
	}
}

// setConn records the dialed conn, or closes it when the stream has
// already ended.
func (s *stream) setConn(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		conn.Close()
		return false
	}
	s.conn = conn
	return true
}

func (s *stream) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.ended = true
	close(s.stop)
	if s.conn != nil {
		s.conn.Close()
	}
}

func (b *Bridge) frame(typ byte, id uint32, p []byte) error {
	var h [headerLen]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], id)
	binary.BigEndian.PutUint32(h[5:], uint32(len(p)))
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if _, err := b.w.Write(h[:]); err != nil {
		return err
	}
	if len(p) == 0 {
		return nil
	}
	_, err := b.w.Write(p)
	return err
}

// oneLine is s with control characters as spaces, cut to 300 bytes.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(string(bytes.Join(bytes.Fields([]byte(s)), []byte(" "))))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
