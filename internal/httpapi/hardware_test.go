package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/coder/websocket"
)

type sensorStub struct {
	fakeAgentTarget
	calls []target.Sample
	usb   bool
	avc   bool
}

func (s *sensorStub) Hardware(context.Context) target.Hardware {
	return target.Hardware{Location: true}
}
func (s *sensorStub) Sample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	s.calls = append(s.calls, v)
	if v.Action == "camera" && s.usb {
		return target.SampleReply{Applies: target.CameraLive, CameraUSB: true, CameraAVC: s.avc}, nil
	}
	return target.SampleReply{}, nil
}

func TestHardwareRejectsDisconnectedViewerAndCompetingStops(t *testing.T) {
	m := NewManager(target.Options{})
	device := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "dev1", screenW: 1080, screenH: 1920}}
	m.Register(device)
	session, err := m.Acquire(t.Context(), "dev1")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	id, _ := session.AddViewer()
	other, _ := session.AddViewer()
	s := &Server{mgr: m}
	post := func(id uint64, body string, expected int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/hardware?target=dev1", strings.NewReader(body))
		r.Header.Set(HeaderViewer, strconv.FormatUint(id, 10))
		r.Header.Set("Content-Type", "application/json")
		s.handleHardware(w, r)
		if w.Code != expected {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	const fix = `{"action":"location","values":[42,-87]}`
	const stop = `{"action":"stop.location"}`
	post(0, fix, 409)
	post(id, `{"action":"location","values":[999,0]}`, 400)
	post(id, `{"action":"motion","values":[1,2]}`, 400)
	post(id, `{"action":"microphone","pcm":"YQ=="}`, 400)
	post(id, `{"action":"match","extra":"bad"}`, 400)
	post(id, fix, 200)
	post(other, stop, 409)
	post(other, fix, 409)
	post(id, stop, 200)
	post(id, stop, 200)
	session.RemoveViewer(id)
	post(id, fix, 409)
	if len(device.calls) != 2 || device.calls[1].Action != "stop.location" {
		t.Fatalf("received %d calls", len(device.calls))
	}
}

func TestHardwareCapabilitiesUseDeviceAdapter(t *testing.T) {
	w := serveAgent(t, &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "stub"}}, http.MethodGet, "/api/hardware?target=stub", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"location":true}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestHardwareHeadOnlyReadsCapabilities(t *testing.T) {
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "stub"}}
	w := serveAgent(t, dev, http.MethodHead, "/api/hardware?target=stub", nil)
	if w.Code != http.StatusOK || len(dev.calls) != 0 {
		t.Fatalf("HEAD status %d, samples %d", w.Code, len(dev.calls))
	}
}

func TestHardwareCameraOrderingAndStop(t *testing.T) {
	m := NewManager(target.Options{})
	d := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "cam", screenW: 1080, screenH: 1920}, usb: true}
	m.Register(d)
	session, err := m.Acquire(t.Context(), "cam")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	id, _ := session.AddViewer()
	s := &Server{mgr: m}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	send := func(frame string, wantCalls int) uint64 {
		t.Helper()
		var body io.Reader = bytes.NewReader(buf.Bytes())
		media := "image/jpeg"
		if frame == "stop" {
			media = "application/json"
			body = strings.NewReader(`{"action":"stop.camera"}`)
			frame = ""
		}
		r := httptest.NewRequest("POST", "/api/hardware?target=cam", body)
		r.Header.Set(HeaderViewer, strconv.FormatUint(id, 10))
		r.Header.Set("Content-Type", media)
		r.Header.Set("X-Loupe-Camera-Frame", frame)
		w := httptest.NewRecorder()
		s.handleHardware(w, r)
		var reply target.SampleReply
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(d.calls) != wantCalls {
			t.Fatalf("%s: %d %s calls %d", frame, w.Code, w.Body.String(), len(d.calls))
		}
		return reply.CameraGeneration
	}
	gen := send("", 1)
	if gen == 0 {
		t.Fatal("USB was not negotiated")
	}
	prefix := strconv.FormatUint(gen, 10) + ":"
	send(prefix+"2", 2)
	if send(prefix+"1", 2) != gen {
		t.Fatal("reordered upload disabled the live feed")
	}
	send(prefix+"2", 2)
	send("stop", 3)
	send(prefix+"3", 3)
	next := send("", 4)
	if next == gen || next == 0 {
		t.Fatal("stop did not retire prior uploads")
	}
	send(prefix+"4", 4)
	d.usb = false
	prefix = strconv.FormatUint(next, 10) + ":"
	if send(prefix+"1", 5) != 0 {
		t.Fatal("file fallback still pipelined")
	}
	send(prefix+"2", 5)
	send("stop", 6)
}

func TestCameraAVCPacket(t *testing.T) {
	valid := []byte("LAV1\x00\x04\x00\x02\x67abc\x68d\x00\x00\x00\x02\x65x")
	if !validCameraAVC(valid) {
		t.Fatal("rejected IDR")
	}
	for i := 0; i < len(valid); i++ {
		if validCameraAVC(valid[:i]) {
			t.Fatalf("accepted truncated packet %d", i)
		}
	}
	for _, i := range []int{0, 4, 6, 8, 12, 14, 18} {
		packet := bytes.Clone(valid)
		packet[i] = 0xff
		if validCameraAVC(packet) {
			t.Fatalf("accepted corruption at %d", i)
		}
	}
}

func TestHardwareVideoLease(t *testing.T) {
	m := NewManager(target.Options{})
	d := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "cam", screenW: 1080, screenH: 1920}, usb: true, avc: true}
	m.Register(d)
	session, err := m.Acquire(t.Context(), "cam")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	other, _ := session.AddViewer()
	s := &Server{mgr: m, token: "local-test"}
	pair, token := hardwarePair(t, s, pairing.KindBearer)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, pair.ID)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	const path = "/api/hardware?target=cam"
	post := func(stop bool) target.SampleReply {
		var body bytes.Buffer
		media := "image/jpeg"
		if stop {
			media = "application/json"
			body.WriteString(`{"action":"stop.camera"}`)
		} else if err := jpeg.Encode(&body, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, &body)
		r.Header.Set(HeaderViewer, strconv.FormatUint(viewer, 10))
		r.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		s.handleHardware(w, r)
		var reply target.SampleReply
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return reply
	}
	open := func(id, gen uint64, want int) (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n%s: %d\r\nX-Loupe-Camera-Generation: %d\r\n\r\n", path, token, HeaderViewer, id, gen)
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("upgrade: %s", resp.Status)
		}
		if want != 101 {
			resp.Body.Close()
			c.Close()
		}
		return c, br
	}
	first := post(false)
	if !first.CameraAVC {
		t.Fatal("missing AVC capability")
	}
	gen := first.CameraGeneration
	open(other, gen, 409)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, "another pairing")
	open(viewer, gen, 409)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, pair.ID)
	open(viewer, gen+1, 409)
	c, br := open(viewer, gen, 101)
	if op, data, err := wsFrame(br); err != nil || op != 2 || string(data) != "avc1" {
		t.Fatal("hello", op, data, err)
	}
	packet := append(make([]byte, 13), []byte("LAV1\x00\x04\x00\x02\x67abc\x68d\x00\x00\x00\x02\x65x")...)
	send := func(n uint64) {
		binary.BigEndian.PutUint64(packet, n)
		if _, err := c.Write(append([]byte{0x82, 0x80 | byte(len(packet)), 0, 0, 0, 0}, packet...)); err != nil {
			t.Fatal(err)
		}
	}
	send(1)
	if op, data, err := wsFrame(br); err != nil || op != 2 || !bytes.Equal(data, packet[:8]) {
		t.Fatal("ACK", op, data, err)
	}
	post(true)
	send(2)
	if op, _, err := wsFrame(br); err == nil && op == 2 {
		t.Fatal("accepted frame after stop")
	}
	if len(d.calls) != 3 || !bytes.Equal(d.calls[1].CameraAVC, packet[13:]) {
		t.Fatal("unexpected receiver calls")
	}
	open(viewer, gen, 409)

	next := post(false)
	c, br = open(viewer, next.CameraGeneration, 101)
	if _, data, err := wsFrame(br); err != nil || string(data) != "avc1" {
		t.Fatal("missing hello on second lease", err)
	}
	if _, _, err := s.pairing.Revoke(pair.ID); err != nil {
		t.Fatal(err)
	}
	send(1)
	if op, _, err := wsFrame(br); err == nil && op == 2 {
		t.Fatal("accepted frame after pairing revocation")
	}
	post(true)
	d.avc = false
	if r := post(false); r.CameraAVC || r.CameraGeneration == 0 {
		t.Fatal("legacy receiver lost JPEG")
	}
	post(true)
}

// Use the real hub, pinned HTTPS and a QUIC screen stream. The fake device
// records exactly which samples got past both servers.
type relayHardwareDevice struct {
	*recTarget
	samples chan target.Sample
}

func (d *relayHardwareDevice) ID() string        { return "ios:relay-test" }
func (d *relayHardwareDevice) Kind() target.Kind { return target.KindIOSDevice }
func (d *relayHardwareDevice) Hardware(context.Context) target.Hardware {
	return target.Hardware{Camera: "development", DebugBiometry: true, CheckoutConfirmation: true}
}
func (d *relayHardwareDevice) Sample(_ context.Context, s target.Sample) (target.SampleReply, error) {
	d.samples <- s
	if s.Action == "camera" {
		return target.SampleReply{CameraUSB: true, CameraAVC: true, CameraPreview: []byte("preview!")}, nil
	}
	if s.Action == "biometricStatus" {
		return target.SampleReply{RequestID: "00000000-0000-4000-8000-000000000001"}, nil
	}
	return target.SampleReply{}, nil
}

func hardwarePair(t *testing.T, s *Server, kind string) (pairing.Session, string) {
	t.Helper()
	if s.pairing == nil {
		if err := s.SetSessionsPath(""); err != nil {
			t.Fatal(err)
		}
	}
	_, code, err := s.pairing.Mint(pairing.MintRequest{})
	if err != nil {
		t.Fatal(err)
	}
	row, tok, _, err := s.pairing.Redeem(code, pairing.RedeemRequest{Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return row, tok
}

func TestPeerHardware(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	o := startQUICOwner(t, serveReal)
	d := &relayHardwareDevice{recTarget: &recTarget{}, samples: make(chan target.Sample, 64)}
	o.mgr.Register(d)
	peerRow, peerToken := hardwarePair(t, o.Server, pairing.KindPeer)
	h := quicHub(t)
	if w := h.add(t, "mini", o.url, peerToken); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	const path = "/api/hardware?target=mini/ios:relay-test"
	eventually(t, "listed", func() bool { return find(h.targets(t, ""), "mini/ios:relay-test") != nil })
	h.token = "local-test"
	phoneRow, phone := hardwarePair(t, h.Server, pairing.KindBearer)
	_, second := hardwarePair(t, h.Server, pairing.KindBearer)
	ts := httptest.NewServer(h.h)
	defer ts.Close()
	open := func(token string) (string, *websocket.Conn) {
		t.Helper()
		c, _, err := websocket.Dial(ctx, ts.URL+"/ws?target=mini/ios:relay-test", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadLimit(2 << 20)
		t.Cleanup(func() { c.CloseNow() })
		_, data, err := c.Read(ctx)
		var init session.InitPayload
		if err != nil || len(data) < 2 || data[0] != session.MsgInit || json.Unmarshal(data[1:], &init) != nil || init.Viewer == 0 {
			t.Fatal("missing viewer", err)
		}
		go func() {
			for {
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
			}
		}()
		return strconv.FormatUint(init.Viewer, 10), c
	}
	sample := func() target.Sample {
		t.Helper()
		select {
		case got := <-d.samples:
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("missing hardware sample")
			return target.Sample{}
		}
	}
	id, screen := open(phone)
	call := func(tok, viewer, body string, want int) []byte {
		t.Helper()
		method, media := "POST", "application/json"
		if body == "" {
			method = "GET"
		} else if body[0] != '{' {
			media = "image/jpeg"
		}
		w := (&pair{o, h}).hub(method, path, body, HeaderViewer, viewer, "Authorization", "Bearer "+tok, "Content-Type", media)
		if w.Code != want {
			t.Fatalf("%s: got %d %s, want %d", method, w.Code, w.Body, want)
		}
		return w.Body.Bytes()
	}
	// Only the hub has push credentials. The owner sees a test app and
	// returns pending state, even if the screen viewer has since left.
	push := make(chan bool, 4)
	pushToken := strings.Repeat("ab", 32)
	apns := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		push <- r.URL.Path == "/3/device/"+pushToken && bytes.Contains(b, []byte(`"pending":true`))
	}))
	defer apns.Close()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h.hardware.pushOnce.Do(func() {
		h.hardware.push = &activityRelay{host: apns.URL, client: apns.Client(), key: key, teamID: "test", keyID: "test"}
	})
	var caps target.Hardware
	if json.Unmarshal(call(phone, id, "", 200), &caps) != nil || !caps.BiometryPush || !caps.DebugBiometry || !caps.CheckoutConfirmation || caps.Camera != "development" {
		t.Fatal(caps)
	}
	if w := (&pair{o, h}).hub(http.MethodHead, path, "", HeaderViewer, id, "Authorization", "Bearer "+phone); w.Code != http.StatusOK {
		t.Fatalf("peer HEAD status %d", w.Code)
	}
	call(h.token, id, "", 403) // A local admin credential isn't a paired Handset.
	call(second, id, "", 403)
	call(phone, "0", "", 409)
	call(phone, id, "{\"action\":\"match\"}", 403)
	call(phone, id, "{\"action\":\"launchTest\",\"app\":\"example\"}", 200)
	if got := sample(); got.TestOwner != peerRow.ID+"/"+phoneRow.ID || got.App != "example" {
		t.Fatal("lost test owner")
	}
	var pic bytes.Buffer
	if err := jpeg.Encode(&pic, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	var start target.SampleReply
	if json.Unmarshal(call(phone, id, pic.String(), 200), &start) != nil || !start.CameraAVC || start.CameraGeneration == 0 {
		t.Fatal("no AVC")
	}
	if !bytes.Equal(sample().JPEG, pic.Bytes()) {
		t.Fatal("camera changed")
	}
	other, _ := open(second)
	stop := "{\"action\":\"stop.camera\"}"
	call(second, other, stop, 409)
	hdr := http.Header{"Authorization": {"Bearer " + phone}, HeaderViewer: {id}, "X-Loupe-Camera-Generation": {strconv.FormatUint(start.CameraGeneration, 10)}, "X-Loupe-Camera-Preview": {"1"}}
	c, _, err := websocket.Dial(ctx, ts.URL+path, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_, hello, err := c.Read(ctx)
	if err != nil || string(hello) != "avc1" {
		t.Fatal("hello", err)
	}
	packet := append(make([]byte, 13), []byte("LAV1\x00\x04\x00\x02\x67abc\x68d\x00\x00\x00\x02\x65x")...)
	for n := uint64(1); n <= 3; n++ {
		binary.BigEndian.PutUint64(packet, n)
		if err := c.Write(ctx, websocket.MessageBinary, packet); err != nil {
			t.Fatal(err)
		}
	}
	for n := uint64(1); n <= 3; n++ {
		_, ack, err := c.Read(ctx)
		if err != nil || len(ack) != 16 || binary.BigEndian.Uint64(ack) != n || string(ack[8:]) != "preview!" {
			t.Fatal("preview ack", err)
		}
		if !bytes.Equal(sample().CameraAVC, packet[13:]) {
			t.Fatal("changed video")
		}
	}
	call(phone, id, stop, 200)
	if sample().Action != "stop.camera" {
		t.Fatal("missing stop")
	}
	binary.BigEndian.PutUint64(packet, 4)
	_ = c.Write(ctx, websocket.MessageBinary, packet)
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("accepted frame after stop")
	}

	call(phone, id, `{"action":"confirmBiometric","app":"`+target.CheckoutApp+`","automatic":true,"requestID":"00000000-0000-4000-8000-000000000001","decision":"login"}`, 200)
	if got := sample(); got.TestOwner != peerRow.ID+"/"+phoneRow.ID || !got.Automatic || got.Decision != "login" {
		t.Fatal("wrong login request")
	}
	defer h.stopWatch(watchKey{phoneRow.ID, "mini/" + d.ID()})
	watch := `{"action":"watchBiometric","app":"` + target.CheckoutApp + `","automatic":true,"activityToken":"` + pushToken + `"}`
	call(phone, id, watch, 200)
	select {
	case ok := <-push:
		if !ok {
			t.Fatal("wrong pending signal")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing background alert")
	}
	if got := sample(); got.ActivityToken != "" || got.Action != "biometricStatus" || !got.Automatic || got.TestOwner != peerRow.ID+"/"+phoneRow.ID {
		t.Fatal("wrong watch scope")
	}
	call(phone, id, `{"action":"watchBiometric","app":"`+target.CheckoutApp+`","automatic":true}`, 200)
	ownerWatch := watchKey{peerRow.ID + "/" + phoneRow.ID, d.ID()}
	stopped := func() bool {
		_, local := h.hardware.watches.Load(watchKey{phoneRow.ID, "mini/" + d.ID()})
		_, remote := o.hardware.watches.Load(ownerWatch)
		return !local && !remote
	}
	eventually(t, "both watches canceled", stopped)
	call(phone, id, watch, 200)
	// The phone backgrounds. Only its video disconnects. Pending state
	// must still reach the phone until the pairing is revoked.
	screen.CloseNow()
	viewer, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "viewer detached", func() bool {
		return !h.hardwareViewerMatches("mini/"+d.ID(), viewer, phoneRow.ID)
	})
	select {
	case ok := <-push:
		if !ok {
			t.Fatal("wrong background alert after detach")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch ended when the screen closed")
	}
	if _, _, err := h.pairing.Revoke(phoneRow.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both watches revoked", stopped)
}
