package apksim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

var (
	glosSPS = []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1f}
	glosPPS = []byte{0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80}
	glosIDR = []byte{0, 0, 0, 1, 0x65, 0x88, 0x84}
	glosP   = []byte{0, 0, 0, 1, 0x41, 0x9a, 0x02}
)

func glosWire(w, h int, us uint64, flag byte, au []byte) []byte {
	body := make([]byte, glosHeaderLen+len(au))
	binary.BigEndian.PutUint32(body[0:], uint32(w))
	binary.BigEndian.PutUint32(body[4:], uint32(h))
	binary.BigEndian.PutUint64(body[8:], us)
	binary.BigEndian.PutUint32(body[16:], 4000)
	body[20] = flag
	copy(body[glosHeaderLen:], au)
	out := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(body)))
	return append(out, body...)
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// fakeApksim serves each accepted connection: it checks the request line,
// answers reply, then writes the frames.
func fakeApksim(t *testing.T, reply string, perConn func(n int) [][]byte) (dial func(context.Context) (net.Conn, error), requests chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	requests = make(chan string, 8)
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(n int) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				requests <- strings.TrimSpace(line)
				c.Write([]byte(reply))
				for _, f := range perConn(n) {
					c.Write(f)
				}
				// Hold the connection open, as apksim does on a still screen.
				time.Sleep(2 * time.Second)
			}(n)
		}
	}()
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}, requests
}

func recv(t *testing.T, s *GlosStream) (f struct {
	Key, Config bool
	Data        []byte
	PTS         time.Duration
}) {
	t.Helper()
	select {
	case fr, ok := <-s.Frames():
		if !ok {
			t.Fatalf("frames closed early: %v", s.Err())
		}
		f.Key, f.Config, f.Data, f.PTS = fr.Key, fr.Config, fr.Data, fr.PTS
	case <-time.After(3 * time.Second):
		t.Fatal("no frame")
	}
	return
}

func TestGlosStreamSplitsConfigAndTracksSize(t *testing.T) {
	key := cat(glosSPS, glosPPS, glosIDR)
	dial, reqs := fakeApksim(t, "ok stream h264\n", func(int) [][]byte {
		return [][]byte{
			glosWire(822, 1782, 1_000_000, 1, key),
			glosWire(822, 1782, 1_008_000, 0, glosP),
			glosWire(822, 1782, 1_016_000, 2, []byte("\x89PNG")), // still: dropped
			glosWire(1782, 822, 1_024_000, 1, key),
		}
	})
	s, err := OpenGlosStream(context.Background(), GlosStreamConfig{Dial: dial, Name: "apksim"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if got := <-reqs; got != "stream 80 h264 8000 bars" {
		t.Fatalf("request %q", got)
	}
	cfg := recv(t, s)
	if !cfg.Config || !bytes.Equal(cfg.Data, cat(glosSPS, glosPPS)) {
		t.Fatalf("want SPS+PPS config frame, got %+v", cfg)
	}
	k := recv(t, s)
	if !k.Key || !bytes.Equal(k.Data, key) {
		t.Fatalf("want keyframe AU, got %+v", k)
	}
	d := recv(t, s)
	if d.Key || d.Config || !bytes.Equal(d.Data, glosP) || d.PTS != 8*time.Millisecond {
		t.Fatalf("want delta at 8ms, got %+v", d)
	}
	recv(t, s) // second config
	recv(t, s) // second key
	m := s.Meta()
	if m.Codec != "h264" || m.Width != 1782 || m.Height != 822 || m.Name != "apksim" {
		t.Fatalf("meta %+v", m)
	}
}

func TestGlosStreamRejectsFallbackCodec(t *testing.T) {
	dial, _ := fakeApksim(t, "ok stream jpeg\n", func(int) [][]byte { return nil })
	if _, err := OpenGlosStream(context.Background(), GlosStreamConfig{Dial: dial}); err == nil {
		t.Fatal("jpeg fallback must fail")
	}
}

func TestGlosStreamRequestKeyframeSendsKey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				line, _ := br.ReadString('\n')
				got <- strings.TrimSpace(line)
				if strings.HasPrefix(line, "maxfps") {
					c.Write([]byte("maxfps 60\n"))
					return
				}
				c.Write([]byte("ok stream h264\n"))
				for {
					l, err := br.ReadString('\n')
					if err != nil {
						return
					}
					got <- strings.TrimSpace(l)
				}
			}()
		}
	}()
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}
	s, err := OpenGlosStream(context.Background(), GlosStreamConfig{Dial: dial, MaxFPS: 60})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := []string{"stream 80 h264 8000 bars", "maxfps 60"}
	for range want {
		select {
		case l := <-got:
			if l != want[0] && l != want[1] {
				t.Fatalf("unexpected %q", l)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing setup lines")
		}
	}
	for i := 0; i < 3; i++ { // debounced to one
		if err := s.RequestKeyframe(); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case l := <-got:
		if l != "key" {
			t.Fatalf("got %q, want key", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no key line")
	}
	select {
	case l := <-got:
		t.Fatalf("second request was not debounced: %q", l)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestGlosStreamRejectsOversizeFrame(t *testing.T) {
	bad := make([]byte, 4)
	binary.BigEndian.PutUint32(bad, glosMaxBody+1)
	dial, _ := fakeApksim(t, "ok stream h264\n", func(int) [][]byte { return [][]byte{bad} })
	s, err := OpenGlosStream(context.Background(), GlosStreamConfig{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	select {
	case _, ok := <-s.Frames():
		if ok {
			t.Fatal("unexpected frame")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not end")
	}
	if s.Err() == nil {
		t.Fatal("want an error")
	}
}

func TestGlosControlPort(t *testing.T) {
	if p, err := glosControlPort("51234\n"); err != nil || p != 51234 {
		t.Fatalf("%d %v", p, err)
	}
	if _, err := glosControlPort("x"); err == nil {
		t.Fatal("want error")
	}
}

// TestGlosStreamLive reads real frames from a running aglose apksim. Set
// LOUPE_GLOS_PORT to the port in apksim's control.port.
func TestGlosStreamLive(t *testing.T) {
	port := os.Getenv("LOUPE_GLOS_PORT")
	if port == "" {
		t.Skip("LOUPE_GLOS_PORT not set")
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:"+port)
	}
	s, err := OpenGlosStream(context.Background(), GlosStreamConfig{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f := recv(t, s)
	if !f.Config {
		t.Fatalf("first frame should be config: %+v", f)
	}
	if k := recv(t, s); !k.Key {
		t.Fatalf("second frame should be key")
	}
	if err := s.RequestKeyframe(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fr, ok := <-s.Frames():
			if ok && fr.Key {
				t.Logf("meta %+v", s.Meta())
				return
			}
			if !ok {
				t.Fatalf("closed: %v", s.Err())
			}
		case <-deadline:
			t.Fatal("no keyframe after RequestKeyframe")
		}
	}
}
