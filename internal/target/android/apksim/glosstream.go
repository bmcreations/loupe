package apksim

// Proof of concept: a video source for aglose's apksim (https://apksim.dev),
// the independent runner, not Google's droidsim that the rest of this package
// drives. It reads the H.264 stream apksim serves on its control port, so no
// SDL hook and no helper process are needed.
//
// Wire format, as measured against apksim 0.101.0 (docs/serve.md "Stream"):
//
//	client: "stream 80 h264 8000 bars\n"   (quality, codec, kbps, "bars")
//	server: "ok stream h264\n"             ("ok stream jpeg" means h264 was refused)
//	then repeated: u32 N, body[N]
//	body:   u32 width, u32 height, u64 present µs, u32 encode µs, u8 flag, Annex B AU
//	flag:   1 key, 0 delta, 2 still PNG
//
// Frames come only when the screen changes, so a still screen is silent. A new
// connection starts with a keyframe. A "key" line on the stream connection
// asks for another (docs/serve.md, "What a viewer may send"; measured: one
// keyframe follows). "maxfps N" on any control connection caps the instance's
// frame rate; it is global to the instance, and an instance runs at about 118
// fps otherwise, so a 60 fps viewer sets it to 60 (measured 68 fps, 16.2 ms
// median gap).

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	glosHeaderLen = 4 + 4 + 8 + 4 + 1 // width, height, present, encode, flag
	// glosMaxBody bounds one frame so a corrupt length cannot allocate without limit.
	glosMaxBody = 32 << 20

	glosFlagDelta = 0
	glosFlagKey   = 1
)

// GlosStreamConfig opens a GlosStream.
type GlosStreamConfig struct {
	// Dial connects to the instance's control port. Required.
	Dial func(ctx context.Context) (net.Conn, error)
	// Name labels the device in Meta.
	Name string
	// Quality is apksim's 1-100 quality number; 0 means 80.
	Quality int
	// BitRate is the target in bits per second; 0 means 8 Mbps.
	BitRate int
	// MaxFPS caps the instance's frame rate when above 0. It applies to every
	// viewer of the instance.
	MaxFPS int
}

// GlosStream is a target.Stream-shaped video source over apksim's control
// port. It carries video only; input goes through the control client.
type GlosStream struct {
	cfg    GlosStreamConfig
	frames chan target.Frame

	metaMu sync.RWMutex
	meta   target.Meta

	errMu sync.Mutex
	err   error

	connMu sync.Mutex
	conn   net.Conn

	lastKey   atomic.Int64 // unix nanos of the last keyframe request
	quit      chan struct{}
	closeOnce sync.Once
	closing   atomic.Bool
	done      chan struct{}
}

// OpenGlosStream connects, negotiates h264 and starts reading frames.
func OpenGlosStream(ctx context.Context, cfg GlosStreamConfig) (*GlosStream, error) {
	if cfg.Dial == nil {
		return nil, errors.New("apksim: glos stream needs a Dial func")
	}
	s := &GlosStream{
		cfg:    cfg,
		frames: make(chan target.Frame, 8),
		meta:   target.Meta{Codec: "h264", Name: cfg.Name},
		quit:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	br, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.MaxFPS > 0 {
		if err := s.control(ctx, fmt.Sprintf("maxfps %d", cfg.MaxFPS)); err != nil {
			s.Close()
			return nil, err
		}
	}
	go s.pump(br)
	return s, nil
}

// connect dials, sends the stream request and checks the reply.
func (s *GlosStream) connect(ctx context.Context) (*bufio.Reader, error) {
	c, err := s.cfg.Dial(ctx)
	if err != nil {
		return nil, err
	}
	q, kbps := s.cfg.Quality, s.cfg.BitRate/1000
	if q <= 0 {
		q = 80
	}
	if kbps <= 0 {
		kbps = 8000
	}
	// The quality number must come first: without it apksim answers
	// "ok stream" and sends nothing.
	if _, err := fmt.Fprintf(c, "stream %d h264 %d bars\n", q, kbps); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(c, 256<<10)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := br.ReadString('\n')
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("apksim: stream reply: %w", err)
	}
	if got := strings.TrimSpace(line); got != "ok stream h264" {
		c.Close()
		return nil, fmt.Errorf("apksim: stream reply %q, want \"ok stream h264\"", got)
	}
	s.connMu.Lock()
	if s.closing.Load() {
		s.connMu.Unlock()
		c.Close()
		return nil, net.ErrClosed
	}
	s.conn = c
	s.connMu.Unlock()
	return br, nil
}

// glosFrame is one decoded wire frame.
type glosFrame struct {
	width, height int
	present       time.Time
	key           bool
	still         bool
	au            []byte
}

// readGlosFrame reads one length-prefixed frame.
func readGlosFrame(r io.Reader) (glosFrame, error) {
	var lb [4]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return glosFrame{}, err
	}
	n := binary.BigEndian.Uint32(lb[:])
	if n < glosHeaderLen || n > glosMaxBody {
		return glosFrame{}, fmt.Errorf("apksim: frame length %d out of range", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return glosFrame{}, err
	}
	us := binary.BigEndian.Uint64(body[8:16])
	flag := body[20]
	return glosFrame{
		width:   int(binary.BigEndian.Uint32(body[0:4])),
		height:  int(binary.BigEndian.Uint32(body[4:8])),
		present: time.UnixMicro(int64(us)),
		key:     flag == glosFlagKey,
		still:   flag > glosFlagKey,
		au:      body[glosHeaderLen:],
	}, nil
}

// splitParams returns the bytes of a keyframe access unit ahead of its first
// picture NAL (the SPS and PPS), or nil when there are none.
func splitParams(au []byte) []byte {
	for i := 0; i+4 < len(au); i++ {
		if au[i] != 0 || au[i+1] != 0 {
			continue
		}
		sc := 0
		switch {
		case au[i+2] == 1:
			sc = 3
		case au[i+2] == 0 && au[i+3] == 1:
			sc = 4
		default:
			continue
		}
		if h264.IsVCL(au[i+sc:]) {
			if i == 0 {
				return nil
			}
			return au[:i]
		}
		i += sc - 1
	}
	return nil
}

func (s *GlosStream) pump(br *bufio.Reader) {
	defer close(s.done)
	defer close(s.frames)
	var first time.Time
	for {
		gf, err := readGlosFrame(br)
		if err != nil {
			if s.closing.Load() {
				return
			}
			s.setErr(fmt.Errorf("apksim: stream ended: %w", err))
			return
		}
		if gf.still {
			continue // a still PNG is not decodable as video
		}
		if first.IsZero() {
			first = gf.present
		}
		if gf.width > 0 && gf.height > 0 {
			s.metaMu.Lock()
			s.meta.Width, s.meta.Height = gf.width, gf.height
			s.metaMu.Unlock()
		}
		pts := gf.present.Sub(first)
		now := time.Now()
		if gf.key {
			if params := splitParams(gf.au); params != nil {
				if !s.send(target.Frame{PTS: pts, Config: true, Data: params, Captured: now}) {
					return
				}
			}
		}
		if !s.send(target.Frame{PTS: pts, Key: gf.key, Data: gf.au, Captured: now}) {
			return
		}
	}
}

func (s *GlosStream) send(f target.Frame) bool {
	select {
	case s.frames <- f:
		return true
	case <-s.quit:
		return false
	}
}

// Meta is the stream's codec and current picture size.
func (s *GlosStream) Meta() target.Meta {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.meta
}

// Frames is closed when the stream ends; Err then says why.
func (s *GlosStream) Frames() <-chan target.Frame { return s.frames }

// Err is why the stream ended, or nil.
func (s *GlosStream) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *GlosStream) setErr(err error) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

// glosKeyInterval is the least time between keyframe requests. A keyframe
// costs every viewer its size, and a viewer that sheds frames asks again at
// once, so without a floor a slow viewer loops.
const glosKeyInterval = time.Second

// RequestKeyframe sends "key" on the stream connection, at most once a second.
func (s *GlosStream) RequestKeyframe() error {
	if s.closing.Load() {
		return net.ErrClosed
	}
	now := time.Now().UnixNano()
	last := s.lastKey.Load()
	if now-last < int64(glosKeyInterval) || !s.lastKey.CompareAndSwap(last, now) {
		return nil
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.conn == nil {
		return net.ErrClosed
	}
	_, err := s.conn.Write([]byte("key\n"))
	return err
}

// control sends one line on a fresh control connection and checks for a reply
// that is not an error.
func (s *GlosStream) control(ctx context.Context, line string) error {
	c, err := s.cfg.Dial(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := fmt.Fprintf(c, "%s\n", line); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	reply, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fmt.Errorf("apksim: %q: %w", line, err)
	}
	if strings.HasPrefix(reply, "unknown command") || strings.HasPrefix(reply, "err") {
		return fmt.Errorf("apksim: %q: %s", line, strings.TrimSpace(reply))
	}
	return nil
}

// Close ends the stream and waits for the reader to stop.
func (s *GlosStream) Close() error {
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		close(s.quit)
		s.connMu.Lock()
		if s.conn != nil {
			s.conn.Close()
		}
		s.connMu.Unlock()
	})
	<-s.done
	return nil
}

// glosControlPort reads the loopback port apksim wrote to control.port.
func glosControlPort(content string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(content))
	if err != nil || p <= 0 || p > 65535 {
		return 0, fmt.Errorf("apksim: bad control.port %q", strings.TrimSpace(content))
	}
	return p, nil
}
