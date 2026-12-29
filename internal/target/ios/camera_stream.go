package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/usbmux"
)

// The development app publishes its loopback port and two random, per-launch
// tokens in the existing private camera marker. Check the app before sending
// anything: a port can be reused after an app exits.
type cameraStream struct {
	avc     bool
	port    int
	connect func(context.Context, string, int) (net.Conn, error)
	tokens  [32]byte
	mu      sync.Mutex
	conn    net.Conn
	retry   time.Time
	idle    *time.Timer
}

func cameraMarker(raw []byte, expected int) (int, *cameraStream) {
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0, nil
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 || (expected != 0 && pid != expected) {
		return 0, nil
	}
	// A PID alone is the original file-only marker.
	avc := len(fields) == 4 && (fields[3] == "avc1" || fields[3] == "avc2")
	if !avc && len(fields) != 3 {
		return pid, nil
	}
	port, err := strconv.Atoi(fields[1])
	if err != nil || port < 1 || port > 65535 {
		return pid, nil
	}
	stream := &cameraStream{port: port, avc: avc}
	if len(fields[2]) != 64 {
		return pid, nil
	}
	if _, err := hex.Decode(stream.tokens[:], []byte(fields[2])); err != nil {
		return pid, nil
	}
	return pid, stream
}

func (s *cameraStream) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disconnect()
}

func (s *cameraStream) disconnect() {
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}

// One bounded frame in flight. The acknowledgement means the receiver has
// decoded and published the frame, not that it has reached the display.
func (s *cameraStream) send(ctx context.Context, udid string, frame []byte) bool {
	return s.sendPreview(ctx, udid, frame, nil)
}

func (s *cameraStream) sendPreview(ctx context.Context, udid string, frame []byte, preview *[]byte) (ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.retry) || ctx.Err() != nil || len(frame) > 32<<20 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	// The app also closes idle connections. Reconnect once if it closed
	// between frames, within the original frame budget.
	reused := s.conn != nil
	ok = s.exchange(ctx, udid, frame, preview)
	if !ok && reused && ctx.Err() == nil {
		s.disconnect()
		ok = s.exchange(ctx, udid, frame, preview)
	}
	if !ok || len(frame) == 0 {
		s.disconnect()
		if !ok {
			s.retry = time.Now().Add(2 * time.Second)
		}
		return ok
	}
	if s.idle != nil {
		s.idle.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(5*time.Second, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.idle == timer {
			s.disconnect()
		}
	})
	s.idle = timer
	return true
}

func (s *cameraStream) exchange(ctx context.Context, udid string, frame []byte, preview *[]byte) bool {
	deadline, _ := ctx.Deadline()
	if s.conn == nil {
		connect := s.connect
		if connect == nil {
			connect = usbmux.Connect
		}
		c, err := connect(ctx, udid, s.port)
		if err != nil {
			return false
		}
		s.conn = c
		var hello [16]byte
		if c.SetDeadline(deadline) != nil {
			return false
		}
		if _, err = io.ReadFull(c, hello[:]); err != nil || !bytes.Equal(hello[:], s.tokens[:16]) {
			return false
		}
		if _, err = c.Write(s.tokens[16:]); err != nil {
			return false
		}
	}
	if s.conn.SetDeadline(deadline) != nil {
		return false
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(frame)))
	packet := net.Buffers{header[:]}
	if len(frame) > 0 {
		packet = append(packet, frame)
	}
	if _, err := packet.WriteTo(s.conn); err != nil {
		return false
	}
	var ack [1]byte
	_, err := io.ReadFull(s.conn, ack[:])
	if err != nil || ack[0] != 2 {
		return err == nil && ack[0] == 1
	}
	var box [8]byte
	if _, err := io.ReadFull(s.conn, box[:]); err != nil {
		return false
	}
	if preview != nil && binary.BigEndian.Uint16(box[:]) < binary.BigEndian.Uint16(box[4:]) &&
		binary.BigEndian.Uint16(box[2:]) < binary.BigEndian.Uint16(box[6:]) {
		*preview = box[:]
	}
	return true
}

// Keep the original target-wide copy path if more than one app needs the
// camera. Never hold the device's metadata lock across USB I/O.
func (d *Device) streamCamera(ctx context.Context, frame []byte) bool {
	stream := d.cameraReceiver()
	return stream != nil && stream.send(ctx, d.Info().UDID, frame)
}

func (d *Device) cameraReceiver() *cameraStream {
	// CoreDevice can temporarily report Wi-Fi while a plugged-in phone
	// is streaming. usbmux.Connect checks the actual USB device and UDID.
	// A failed probe uses the same backoff and file fallback as a lost cable.
	d.camMu.Lock()
	var stream *cameraStream
	for _, c := range d.cams {
		if c.pid <= 0 {
			continue
		}
		if c.stream == nil || stream != nil {
			d.camMu.Unlock()
			return nil
		}
		stream = c.stream
	}
	d.camMu.Unlock()
	return stream
}
