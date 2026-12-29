package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func TestPhoneCameraMarker(t *testing.T) {
	token := strings.Repeat("ab", 32)
	for _, tt := range []struct {
		raw  string
		pid  int
		live bool
	}{
		{"", 0, false}, {"23\n", 23, false}, {"24 2345 " + token, 0, false},
		{"23 0 " + token, 23, false}, {"23 65536 " + token, 23, false},
		{"23 101 " + token + "00", 23, false}, {"23 101 " + strings.Repeat("z", 64), 23, false},
		{"23 101 " + token, 23, true},
		{"23 101 " + token + " avc1", 23, true},
		{"23 101 " + token + " bogus", 23, false},
	} {
		pid, s := cameraMarker([]byte(tt.raw), 23)
		if pid != tt.pid || (s != nil) != tt.live || s != nil && s.avc != strings.HasSuffix(tt.raw, " avc1") {
			t.Errorf("unexpected camera marker result for %q", tt.raw)
		}
	}
}

func TestPhoneCameraReuseReconnectAndClear(t *testing.T) {
	_, s := cameraMarker([]byte("23 1234 "+strings.Repeat("ab", 16)+strings.Repeat("ef", 16)), 23)
	defer s.close()
	calls := 0
	s.connect = func(ctx context.Context, id string, port int) (net.Conn, error) {
		if id != "test" || port != 1234 {
			t.Fatal("wrong device or port")
		}
		calls++
		client, server := net.Pipe()
		go func(first bool) {
			defer server.Close()
			server.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := server.Write(s.tokens[:16]); err != nil {
				return
			}
			key := make([]byte, 16)
			if _, err := io.ReadFull(server, key); err != nil || !bytes.Equal(key, s.tokens[16:]) {
				return
			}
			frames := []string{"three", ""}
			if first {
				frames = []string{"one", "two"}
			}
			for _, want := range frames {
				var size uint32
				if err := binary.Read(server, binary.BigEndian, &size); err != nil || int(size) != len(want) {
					return
				}
				data := make([]byte, size)
				if _, err := io.ReadFull(server, data); err != nil || string(data) != want {
					return
				}
				if _, err := server.Write([]byte{1}); err != nil {
					return
				}
			}
		}(calls == 1)
		return client, nil
	}
	for _, frame := range []string{"one", "two", "three", ""} {
		if !s.send(t.Context(), "test", []byte(frame)) {
			t.Fatalf("failed to publish %q", frame)
		}
	}
	if calls != 2 || s.conn != nil || s.idle != nil {
		t.Fatal("expected two connections, both closed")
	}
}

func TestPhoneCameraWrongReceiverGetsNoData(t *testing.T) {
	_, s := cameraMarker([]byte("23 1234 "+strings.Repeat("ab", 32)), 23)
	client, server := net.Pipe()
	defer server.Close()
	s.connect = func(context.Context, string, int) (net.Conn, error) { return client, nil }
	go server.Write(make([]byte, 16))
	if s.send(t.Context(), "test", []byte("private")) {
		t.Fatal("accepted wrong receiver")
	}
	if n, err := server.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("data sent to wrong receiver")
	}
}

// A missing cable or an unreachable receiver must still update and clear
// the original image in the running development app.
func TestPhoneCameraFileFallback(t *testing.T) {
	for _, transport := range []string{"wired", "network"} {
		t.Run(transport, func(t *testing.T) {
			d, f := newFakePhone(t)
			info := d.Info()
			info.Transport = transport
			d.Update(info)
			f.running = true
			c := d.cam(bundle)
			c.pid = f.pid
			calls := 0
			c.stream = &cameraStream{connect: func(context.Context, string, int) (net.Conn, error) {
				calls++
				return nil, io.ErrClosedPipe
			}}
			got, err := d.SetCamera(t.Context(), []byte("replacement"))
			if err != nil || got != "live" || string(f.files[phoneCameraFile]) != "replacement" {
				t.Fatalf("fallback update: %s %v", got, err)
			}
			if calls != 1 {
				t.Fatalf("unexpected USB calls: %d", calls)
			}
			got, err = d.ClearCamera(t.Context())
			if err != nil || got != "live" || len(f.files[phoneCameraFile]) != 0 || d.stagedCamera() != "" {
				t.Fatalf("fallback clear: %s %v", got, err)
			}
		})
	}
}

// After launch the receiver must see the exact JPEG, with no signing,
// process enumeration or file copy while it accepts frames.
func TestPhoneCameraLiveJPEG(t *testing.T) {
	d, f := newFakePhone(t)
	info := d.Info()
	info.Transport = "wired"
	d.Update(info)
	if _, err := d.SetCamera(t.Context(), []byte("launch")); err != nil {
		t.Fatal(err)
	}
	f.running = true
	c := d.cam(bundle)
	c.pid = f.pid
	client, server := net.Pipe()
	c.stream = &cameraStream{conn: client}
	defer c.stream.close()
	defer server.Close()
	phoneShimsFor = func(context.Context) (phoneShims, error) {
		t.Fatal("queried signing identities during streaming")
		return phoneShims{}, io.EOF
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer server.Close()
		server.SetDeadline(time.Now().Add(time.Second))
		var n uint32
		if binary.Read(server, binary.BigEndian, &n) != nil || int(n) != encoded.Len() {
			return
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(server, data); err != nil || !bytes.Equal(data, encoded.Bytes()) {
			return
		}
		server.Write([]byte{1})
	}()
	res, err := d.Sample(t.Context(), target.Sample{Action: "camera", JPEG: encoded.Bytes()})
	if err != nil || res.Applies != target.CameraLive || f.procList != 0 || len(f.copies) != 0 {
		t.Fatalf("reply %v, error %v, process checks %d, copies %v", res, err, f.procList, f.copies)
	}
}

// CoreDevice can report localNetwork for a cabled phone during discovery.
// The authenticated USB socket is authoritative even on the first image.
func TestPhoneCameraBootstrapWithStaleTransport(t *testing.T) {
	d, f := newFakePhone(t)
	info := d.Info()
	info.Transport = "localNetwork"
	d.Update(info)
	c := d.cam(bundle)
	c.pid = f.pid
	f.running = true
	client, server := net.Pipe()
	c.stream = &cameraStream{conn: client, avc: true}
	defer c.stream.close()
	defer server.Close()
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer server.Close()
		_ = server.SetDeadline(time.Now().Add(time.Second))
		var n uint32
		if binary.Read(server, binary.BigEndian, &n) != nil || n == 0 {
			return
		}
		if _, err := io.CopyN(io.Discard, server, int64(n)); err == nil {
			server.Write([]byte{1})
		}
	}()
	res, err := d.Sample(t.Context(), target.Sample{Action: "camera", JPEG: encoded.Bytes()})
	if err != nil || !res.CameraUSB || !res.CameraAVC || d.stagedCamera() == "" || f.procList != 0 || len(f.copies) != 0 {
		t.Fatalf("first sample: %+v %v, process checks %d, copies %d", res, err, f.procList, len(f.copies))
	}
}

func TestCameraPreviewACK(t *testing.T) {
	_, s := cameraMarker([]byte("23 1234 "+strings.Repeat("ab", 32)+" avc2"), 23)
	if s == nil || !s.avc {
		t.Fatal("preview helper did not negotiate video")
	}
	client, server := net.Pipe()
	s.conn = client
	defer s.close()
	box := []byte{0, 1, 0, 2, 255, 255, 255, 254}
	go func() {
		defer server.Close()
		for _, ack := range [][]byte{append([]byte{2}, box...), {1}, {2, 0, 2, 0, 1, 0, 1, 0, 2}, {2, 0}} {
			if _, err := io.CopyN(io.Discard, server, 5); err != nil {
				return
			}
			if _, err := server.Write(ack); err != nil {
				return
			}
		}
	}()
	for i := 0; i < 4; i++ {
		var preview []byte
		ok := s.sendPreview(t.Context(), "test", []byte{1}, &preview)
		if ok != (i < 3) || i == 0 && !bytes.Equal(preview, box) || i != 0 && preview != nil {
			t.Fatalf("ACK %d: %t %v", i, ok, preview)
		}
	}
}
