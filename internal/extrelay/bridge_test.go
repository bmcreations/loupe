package extrelay

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

type testFrame struct {
	typ byte
	id  uint32
	p   string
}

// fakeRelay stands in for loupe-relay on the far side of adb shell: the
// test writes its stdout and reads what the bridge sends to its stdin.
type fakeRelay struct {
	out    *io.PipeWriter // the relay's stdout
	frames chan testFrame // the bridge's frames, in order
	stdin  chan struct{}  // closed when the bridge closes the relay's stdin
	r      *io.PipeReader
	w      *io.PipeWriter
}

func newFakeRelay(t *testing.T) *fakeRelay {
	t.Helper()
	or, ow := io.Pipe()
	ir, iw := io.Pipe()
	f := &fakeRelay{out: ow, frames: make(chan testFrame, 64), stdin: make(chan struct{}), r: or, w: iw}
	go func() {
		defer close(f.stdin)
		h := make([]byte, headerLen)
		for {
			if _, err := io.ReadFull(ir, h); err != nil {
				return
			}
			p := make([]byte, binary.BigEndian.Uint32(h[5:]))
			if _, err := io.ReadFull(ir, p); err != nil {
				return
			}
			f.frames <- testFrame{h[0], binary.BigEndian.Uint32(h[1:]), string(p)}
		}
	}()
	t.Cleanup(func() { ow.Close(); ir.Close() })
	return f
}

func (f *fakeRelay) send(t *testing.T, typ byte, id uint32, p string) {
	t.Helper()
	var h [headerLen]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], id)
	binary.BigEndian.PutUint32(h[5:], uint32(len(p)))
	if _, err := f.out.Write(append(h[:], p...)); err != nil {
		t.Error(err) // not Fatal: start sends READY from a goroutine
	}
}

func (f *fakeRelay) next(t *testing.T) testFrame {
	t.Helper()
	select {
	case fr := <-f.frames:
		return fr
	case <-time.After(5 * time.Second):
		t.Fatal("no frame from the bridge")
		return testFrame{}
	}
}

// start runs Start against f with the relay's READY already sent.
func (f *fakeRelay) start(t *testing.T, dial func(context.Context) (net.Conn, error)) *Bridge {
	t.Helper()
	go f.send(t, frameReady, 0, "loupe-relay 1")
	b, err := Start(f.r, f.w, dial, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// extension listens on loopback and hands each accepted conn to serve.
func extension(t *testing.T, serve func(net.Conn)) func(context.Context) (net.Conn, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
}

// A stream carries the app's bytes to the extension, and its answer back,
// with each side's end passed on as CLOSE.
func TestBridgeCarriesAStreamBothWays(t *testing.T) {
	f := newFakeRelay(t)
	f.start(t, extension(t, func(c net.Conn) {
		defer c.Close()
		b, _ := io.ReadAll(c) // to the relay's CLOSE
		c.Write([]byte("got:" + string(b)))
	}))
	f.send(t, frameOpen, 7, "")
	f.send(t, frameData, 7, "hel")
	f.send(t, frameData, 7, "lo")
	f.send(t, frameClose, 7, "")
	var got strings.Builder
	for {
		fr := f.next(t)
		if fr.id != 7 {
			t.Fatalf("frame for stream %d", fr.id)
		}
		if fr.typ == frameClose {
			break
		}
		if fr.typ != frameData {
			t.Fatalf("frame type %d, want DATA then CLOSE", fr.typ)
		}
		got.WriteString(fr.p)
	}
	if got.String() != "got:hello" {
		t.Fatalf("extension answered %q", got.String())
	}
}

// An extension that is not listening resets the app's connection.
func TestBridgeResetsWhenTheExtensionIsDown(t *testing.T) {
	f := newFakeRelay(t)
	f.start(t, func(context.Context) (net.Conn, error) { return nil, errors.New("connection refused") })
	f.send(t, frameOpen, 3, "")
	if fr := f.next(t); fr.typ != frameReset || fr.id != 3 {
		t.Fatalf("got %+v, want RESET for stream 3", fr)
	}
}

// The relay's RESET, the app gone, closes the extension's connection.
func TestBridgeRelayResetClosesTheExtension(t *testing.T) {
	f := newFakeRelay(t)
	closed := make(chan struct{})
	f.start(t, extension(t, func(c net.Conn) {
		io.Copy(io.Discard, c)
		close(closed)
	}))
	f.send(t, frameOpen, 1, "")
	f.send(t, frameData, 1, "x")
	f.send(t, frameReset, 1, "")
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the extension's connection stayed open")
	}
}

// Close ends the relay by closing its stdin, and the bridge is done once
// the relay's stdout ends.
func TestBridgeCloseStopsTheRelay(t *testing.T) {
	f := newFakeRelay(t)
	b := f.start(t, extension(t, func(c net.Conn) { c.Close() }))
	b.Close()
	select {
	case <-f.stdin:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay's stdin stayed open")
	}
	f.out.Close()
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("bridge not done after the relay's stdout ended")
	}
	if err := b.Err(); err != nil {
		t.Fatalf("Err = %v, want nil for a relay that exited", err)
	}
}

// Start fails, saying why, on anything but READY.
func TestStartFailures(t *testing.T) {
	cases := []struct {
		name string
		feed func(f *fakeRelay, t *testing.T)
		want string
	}{
		{"relay error", func(f *fakeRelay, t *testing.T) {
			f.send(t, frameError, 0, "binding @ext-sock: Address already in use")
		}, "the relay failed: binding @ext-sock: Address already in use"},
		{"run-as refusal", func(f *fakeRelay, t *testing.T) {
			f.out.Write([]byte("run-as: package not debuggable: com.example.app\n"))
			f.out.Close()
		}, "the relay did not start: run-as: package not debuggable: com.example.app"},
		{"short text", func(f *fakeRelay, t *testing.T) {
			f.out.Write([]byte("denied\n"))
			f.out.Close()
		}, "the relay did not start: denied"},
		{"exit", func(f *fakeRelay, t *testing.T) { f.out.Close() }, "the relay ended before it was ready"},
		{"silence", func(*fakeRelay, *testing.T) {}, "the relay was not listening within"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeRelay(t)
			go c.feed(f, t)
			_, err := Start(f.r, f.w, nil, 200*time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// StartStream passes the relay's accept-order stream id to dial so callers can
// distinguish ordered sockets (such as scrcpy video then control) without a
// race between dial goroutines.
func TestStartStreamPassesStreamID(t *testing.T) {
	f := newFakeRelay(t)
	go f.send(t, frameReady, 0, "loupe-relay 1")
	gotVideo := make(chan string, 1)
	gotCtrl := make(chan string, 1)
	b, err := StartStream(f.r, f.w, func(_ context.Context, id uint32) (net.Conn, error) {
		a, c := net.Pipe()
		switch id {
		case 1:
			go func() {
				defer a.Close()
				buf, _ := io.ReadAll(a)
				gotVideo <- string(buf)
			}()
			return c, nil
		case 2:
			go func() {
				defer a.Close()
				buf, _ := io.ReadAll(a)
				gotCtrl <- string(buf)
			}()
			return c, nil
		default:
			a.Close()
			c.Close()
			return nil, errors.New("unexpected id")
		}
	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	f.send(t, frameOpen, 1, "")
	f.send(t, frameOpen, 2, "")
	f.send(t, frameOpen, 3, "")
	f.send(t, frameData, 2, "ctrl")
	f.send(t, frameData, 1, "vid")
	f.send(t, frameClose, 1, "")
	f.send(t, frameClose, 2, "")

	if v := <-gotVideo; v != "vid" {
		t.Fatalf("stream 1 got %q, want %q", v, "vid")
	}
	if c := <-gotCtrl; c != "ctrl" {
		t.Fatalf("stream 2 got %q, want %q", c, "ctrl")
	}
	// Stream 3 must be reset.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fr := <-f.frames:
			if fr.id == 3 && fr.typ == frameReset {
				return
			}
		case <-deadline:
			t.Fatal("expected RESET for unexpected stream id 3")
		}
	}
}
