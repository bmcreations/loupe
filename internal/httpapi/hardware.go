package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/wsx"
	"github.com/coder/websocket"
)

// Each input has one writer. Serialize final cleanup with the next sample,
// including when the app disappears before it can send a stop.
type hardwareLeases struct {
	viewers  sync.Map // hardwareViewer -> ID of the pairing that opened the viewer
	pushOnce sync.Once
	push     *activityRelay
	watches  sync.Map // paired session and target -> *biometricWatch
	sources  sync.Map
}
type hardwareLease struct {
	sender           string // originating phone and viewer behind a shared peer stream
	cameraGeneration uint64
	cameraFrame      uint64
	avc              bool
	mu               sync.Mutex
	viewer           uint64
	timer            *time.Timer
	app              string
	target           string
}

func (s *Server) handleHardware(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, remote := t.(*target.PeerTarget); remote {
		if r.URL.Path == relayHardwarePath {
			writeJSON(w, 400, ErrorResponse{Error: "local owner required"})
			return
		}
		s.forwardHardware(w, r, pt)
		return
	}
	principal := ""
	if s.pairedTestViewer(r) {
		principal = credOf(r).session.ID
	}
	sender := ""
	delegated := r.URL.Path == relayHardwarePath
	if delegated {
		peer := credOf(r).session
		phone := r.Header.Get(headerHandset)
		sub, subErr := strconv.ParseUint(r.Header.Get(headerSubViewer), 10, 64)
		_, idErr := hex.DecodeString(phone)
		if peer == nil || peer.Kind != pairing.KindPeer || peer.Agent || peer.Scope != nil ||
			credOf(r).bound != "" || r.Header.Get(HeaderPeerHop) != "1" ||
			len(phone) != 16 || idErr != nil || subErr != nil || sub == 0 ||
			!s.hardwareViewerMatches(t.ID(), s.inputCaller(r, t.ID()).viewer, peer.ID) {
			writeJSON(w, 403, ErrorResponse{Error: "paired relay viewer required"})
			return
		}
		principal = peer.ID + "/" + phone
		sender = principal + "/" + strconv.FormatUint(sub, 10)
	}
	device, ok := t.(target.HardwareTarget)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: "no shared inputs for this device"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		s.cameraSocket(w, r, t.ID(), device, sender)
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		caps := device.Hardware(ctx)
		if caps.DebugBiometry && (!strings.HasPrefix(t.ID(), "ios:") || principal == "") {
			caps.DebugBiometry, caps.AutomaticBiometry, caps.App = false, false, ""
		}
		if caps.DebugBiometry && caps.TestOwner != principal {
			caps.AutomaticBiometry, caps.App = false, ""
		}
		caps.CheckoutConfirmation = caps.CheckoutConfirmation && principal != ""
		caps.AutomaticRequests = caps.CheckoutConfirmation
		caps.BiometryPush = (caps.CheckoutConfirmation || caps.AutomaticBiometry && (strings.HasPrefix(t.ID(), "sim:") || caps.DebugBiometry)) && (delegated || s.activityRelay(r) != nil)
		writeJSON(w, 200, caps)
		return
	}
	caller := s.inputCaller(r, t.ID())
	if caller.viewer == 0 {
		writeJSON(w, 409, ErrorResponse{Error: "open the live device first"})
		return
	}
	if !s.ownsHardwareViewer(r, t.ID(), caller.viewer) {
		writeJSON(w, 403, ErrorResponse{Error: "viewer belongs to another session"})
		return
	}
	var sample target.Sample
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch media {
	case "image/jpeg":
		raw, format, size, status, err := readCameraImage(http.MaxBytesReader(w, r.Body, 2<<20))
		if err != nil || format != "jpeg" || size.X > 1920 || size.Y > 1920 {
			if status < 400 {
				status = 400
			}
			writeJSON(w, status, ErrorResponse{Error: "expected a camera JPEG up to 1920 pixels"})
			return
		}
		sample = target.Sample{Action: "camera", JPEG: raw}
	case "application/json":
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&sample) != nil || dec.Decode(new(any)) != io.EOF {
			sample = target.Sample{}
		}
	}
	if !sample.Valid() {
		writeJSON(w, 400, ErrorResponse{Error: "invalid hardware sample"})
		return
	}
	action, stop := strings.CutPrefix(sample.Action, "stop.")
	// Handset Camera is a shared Mac video source. Two AVDs cannot independently own it.
	key := t.ID() + "/" + action
	if action == "camera" && strings.HasPrefix(t.ID(), "avd:") {
		key = "avd/camera"
	}
	oneShot := action == "watchBiometric" || action == "biometricStatus" || action == "confirmBiometric" || action == "launchTest" || action == "endTest" || action == "enroll" || action == "unenroll" || action == "match" || action == "nomatch"
	if oneShot {
		key = t.ID() + "/biometric"
	}
	raw, _ := s.hardware.sources.LoadOrStore(key, &hardwareLease{})
	lease := raw.(*hardwareLease)
	var streamWatch func()
	if !oneShot {
		lease.mu.Lock()
	} else if !lockWithin(ctx, &lease.mu, biometricWait) {
		// A test launch on a physical iPhone can hold this for two minutes.
		writeJSON(w, 409, ErrorResponse{Error: "another test action is still running"})
		return
	}
	defer func() {
		lease.mu.Unlock()
		// Hold the input lease only during setup. A watch can last 15 minutes.
		if streamWatch != nil {
			streamWatch()
		}
	}()
	if lease.viewer != 0 && (lease.viewer != caller.viewer || lease.sender != sender || lease.target != t.ID() || lease.app != sample.App) {
		writeJSON(w, 409, ErrorResponse{Error: "another viewer is sharing this input"})
		return
	}
	if stop && lease.viewer == 0 {
		writeJSON(w, 200, target.SampleReply{})
		return
	}
	session, connected := s.mgr.Session(t.ID())
	if !connected || !session.HasViewer(caller.viewer) || ctx.Err() != nil {
		writeJSON(w, 409, ErrorResponse{Error: "viewer disconnected"})
		return
	}
	if !stop {
		if current := session.ControlState(); current.Held && current.Holder != caller.viewer {
			writeJSON(w, 409, ErrorResponse{Error: "another viewer controls this device"})
			return
		}
		if action != "biometricStatus" && !s.arbitrate(w, r, t.ID(), "hardware", caller) {
			return
		}
	}
	phone := strings.HasPrefix(t.ID(), "ios:")
	if (phone || sample.App == target.CheckoutApp) && oneShot {
		// No caller can send system biometric events to a real device.
		if principal == "" || stop || (action != "launchTest" && action != "endTest" &&
			action != "watchBiometric" && action != "biometricStatus" && action != "confirmBiometric") {
			writeJSON(w, 403, ErrorResponse{Error: "paired test app required"})
			return
		}
		sample.TestOwner = principal
		if action == "launchTest" || action == "endTest" {
			s.stopWatch(watchKey{sample.TestOwner, t.ID()})
		}
	} else if (action == "watchBiometric" || action == "biometricStatus" || action == "confirmBiometric") && !strings.HasPrefix(t.ID(), "sim:") {
		writeJSON(w, 409, ErrorResponse{Error: "local iOS test target required"})
		return
	}
	if action == "watchBiometric" {
		if delegated {
			streamWatch = s.peerWatch(w, r, device, t.ID(), caller.viewer, principal, sample)
		} else {
			s.watchBiometric(w, r, device, t.ID(), caller.viewer, sample)
		}
		return
	}
	// Handset may upload the next JPEG before the previous reply arrives.
	// Only the active USB feed accepts numbered frames. A late upload must
	// never restart a stopped feed or overwrite a newer image.
	if sample.Action == "camera" {
		if raw := r.Header.Get("X-Loupe-Camera-Frame"); raw != "" {
			gen, seq, _ := strings.Cut(raw, ":")
			generation, errGen := strconv.ParseUint(gen, 10, 64)
			frame, errSeq := strconv.ParseUint(seq, 10, 64)
			if errGen != nil || errSeq != nil || generation == 0 || frame == 0 {
				writeJSON(w, 400, ErrorResponse{Error: "invalid camera sequence"})
				return
			}
			if lease.viewer == 0 || lease.cameraGeneration != generation {
				writeJSON(w, 200, target.SampleReply{})
				return
			}
			if frame <= lease.cameraFrame {
				writeJSON(w, 200, target.SampleReply{Applies: target.CameraLive, CameraGeneration: generation})
				return
			}
			lease.cameraFrame = frame
		} else {
			lease.cameraGeneration++
			lease.cameraFrame = 0
		}
	}
	// The first launch can compile the simulator helper before opening the
	// app. Leave one second of Handset's 15-second request budget for transit.
	if action == "launchTest" || (phone && action == "endTest") {
		budget := 14 * time.Second
		if phone {
			budget = 2 * time.Minute
		}
		launch, finish := context.WithTimeout(r.Context(), budget)
		defer finish()
		ctx = launch
	}
	reply, err := device.Sample(ctx, sample)
	if err != nil {
		// Do not log raw device errors. They may contain coordinates or sample data.
		writeJSON(w, 502, ErrorResponse{Error: "device did not accept the input"})
		return
	}
	if sample.Action == "camera" {
		lease.avc = reply.CameraUSB && reply.CameraAVC
		if reply.CameraUSB {
			reply.CameraGeneration = lease.cameraGeneration
		} else {
			// An outstanding upload must not follow a fallback into devicectl.
			lease.cameraGeneration++
		}
	}
	if !oneShot {
		lease.sender = sender
		lease.renew(device, t.ID(), caller.viewer, action, sample.App, stop)
	}
	writeJSON(w, 200, reply)
}

func (lease *hardwareLease) renew(device target.HardwareTarget, targetID string, viewer uint64, action, app string, stop bool) {
	if lease.timer != nil {
		lease.timer.Stop()
		lease.timer = nil
	}
	lease.viewer = 0
	if !stop {
		lease.viewer, lease.target, lease.app = viewer, targetID, app
		ttl := 6 * time.Second
		if action == "location" {
			ttl = 30 * time.Second
		}
		var expiry *time.Timer
		expiry = time.AfterFunc(ttl, func() {
			lease.mu.Lock()
			defer lease.mu.Unlock()
			if lease.timer != expiry {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_, _ = device.Sample(ctx, target.Sample{Action: "stop." + action, App: lease.app})
			lease.viewer, lease.timer = 0, nil
		})
		lease.timer = expiry
	}
}

// Upgrade only a negotiated USB lease. Per-frame ownership is checked again
// under the same lock as still uploads, expiration and stop.camera.
func (s *Server) cameraSocket(w http.ResponseWriter, r *http.Request, id string, device target.HardwareTarget, sender string) {
	caller := s.inputCaller(r, id)
	gen, err := strconv.ParseUint(r.Header.Get("X-Loupe-Camera-Generation"), 10, 64)
	raw, ok := s.hardware.sources.Load(id + "/camera")
	if !ok || err != nil || gen == 0 || caller.viewer == 0 || !s.ownsHardwareViewer(r, id, caller.viewer) || credOf(r).scope() != nil || r.Header.Get("Origin") != "" {
		http.Error(w, "camera not available", 409)
		return
	}
	l := raw.(*hardwareLease)
	allowed := func() bool {
		sess, live := s.mgr.Session(id)
		if pair := credOf(r).session; pair != nil && !s.liveHardwarePair(pair.ID) {
			return false
		}
		if !live || !sess.HasViewer(caller.viewer) || !l.avc || l.sender != sender || l.viewer != caller.viewer || l.cameraGeneration != gen || l.target != id {
			return false
		}
		state := sess.ControlState()
		return (!state.Held || state.Holder == caller.viewer) && s.mayAct(r, id, "hardware", caller) == nil
	}
	l.mu.Lock()
	live := allowed()
	l.mu.Unlock()
	if !live {
		http.Error(w, "camera not available", 409)
		return
	}
	conn, err := wsx.Upgrade(w, r)
	if err != nil {
		return
	}
	defer conn.Close()
	idle := time.AfterFunc(6*time.Second, func() { conn.Close() })
	defer idle.Stop()
	if conn.WriteBinary([]byte("avc1")) != nil {
		return
	}
	for {
		op, data, readErr := conn.Read()
		if readErr != nil || op != wsx.OpBinary || len(data) < 13 || !validCameraAVC(data[13:]) {
			return
		}
		seq := binary.BigEndian.Uint64(data[:8])
		l.mu.Lock()
		if !allowed() || seq <= l.cameraFrame {
			l.mu.Unlock()
			return
		}
		l.cameraFrame = seq
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		reply, err := device.Sample(ctx, target.Sample{Action: "camera", CameraAVC: data[13:]})
		cancel()
		if err != nil || !reply.CameraUSB || !reply.CameraAVC {
			l.mu.Unlock()
			return
		}
		l.renew(device, id, caller.viewer, "camera", "", false)
		l.mu.Unlock()
		idle.Reset(6 * time.Second)
		ack := data[:8:8]
		if r.Header.Get("X-Loupe-Camera-Preview") == "1" && len(reply.CameraPreview) == 8 {
			ack = append(ack, reply.CameraPreview...)
		}
		if conn.WriteBinary(ack) != nil {
			return
		}
	}
}

// Each access unit is independently decodable. Dropping the pending frame
// in Handset does not strand a chain of predictions on the receiving phone.
func validCameraAVC(buf []byte) bool {
	if len(buf) < 14 || len(buf) > 512<<10 || string(buf[:4]) != "LAV1" {
		return false
	}
	a, b := int(binary.BigEndian.Uint16(buf[4:6])), int(binary.BigEndian.Uint16(buf[6:8]))
	if a < 4 || b < 2 || a > 1024 || b > 1024 || 8+a+b >= len(buf) || buf[8]&31 != 7 || buf[8+a]&31 != 8 {
		return false
	}
	idr := false
	for buf = buf[8+a+b:]; len(buf) > 0; {
		if len(buf) < 5 {
			return false
		}
		n := int(binary.BigEndian.Uint32(buf))
		if n < 1 || n > len(buf)-4 {
			return false
		}
		switch buf[4] & 31 {
		case 5:
			idr = true
		case 6, 9, 12:
		default:
			return false
		}
		buf = buf[4+n:]
	}
	return idr
}

// A separate peer path makes older owners fail closed: they have no way to
// distinguish two phones behind the same QUIC viewer. Never forward a phone
// credential or accept caller-supplied routing headers.
const (
	relayHardwarePath = "/api/hardware/relay"
	headerHandset     = "X-Loupe-Handset-ID"
	headerSubViewer   = "X-Loupe-Handset-Viewer"
)

type hardwareViewer struct {
	session *session.Session
	viewer  uint64
}

func (s *Server) hardwareViewerMatches(id string, viewer uint64, pairingID string) bool {
	sess, ok := s.mgr.Session(id)
	if !ok || viewer == 0 || !sess.HasViewer(viewer) {
		return false
	}
	bound, ok := s.hardware.viewers.Load(hardwareViewer{sess, viewer})
	return ok && bound == pairingID
}

// ownsHardwareViewer reports whether the caller may act as this viewer. A
// paired session may only name a viewer it opened. A viewer that has already
// left is reported as disconnected later, not as someone else's. The master
// token has no session to compare.
func (s *Server) ownsHardwareViewer(r *http.Request, id string, viewer uint64) bool {
	pair := credOf(r).session
	if pair == nil {
		return true
	}
	if sess, ok := s.mgr.Session(id); !ok || !sess.HasViewer(viewer) {
		return true
	}
	return s.hardwareViewerMatches(id, viewer, pair.ID)
}

// biometricWait covers the overlap of a status poll with a reply.
const biometricWait = 2 * time.Second

func lockWithin(ctx context.Context, mu *sync.Mutex, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for !mu.TryLock() {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func (s *Server) forwardHardware(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget) {
	if !s.pairedTestViewer(r) || r.Header.Get("Origin") != "" {
		writeJSON(w, 403, ErrorResponse{Error: "paired Handset viewer required"})
		return
	}
	caller := s.inputCaller(r, pt.ID())
	owner := s.peerInputAs(pt, caller)
	if caller.viewer == 0 || owner.Viewer == 0 {
		writeJSON(w, 409, ErrorResponse{Error: "open the live device first"})
		return
	}
	phone := credOf(r).session.ID
	if !s.hardwareViewerMatches(pt.ID(), caller.viewer, phone) {
		writeJSON(w, 403, ErrorResponse{Error: "viewer belongs to another session"})
		return
	}
	hdr := peerForwardHeaders(owner)
	hdr.Set(headerHandset, phone)
	hdr.Set(headerSubViewer, strconv.FormatUint(caller.viewer, 10))
	path := relayHardwarePath + "?target=" + url.QueryEscape(pt.OwnerID())
	video := r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	var body []byte
	var input target.Sample
	if r.Method == http.MethodPost {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		limit := int64(16 << 10)
		if media == "image/jpeg" {
			limit = 2 << 20
		} else if media != "application/json" {
			writeJSON(w, 400, ErrorResponse{Error: "expected camera JPEG or JSON"})
			return
		}
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			writeJSON(w, 400, ErrorResponse{Error: "invalid hardware sample"})
			return
		}
		if media == "application/json" {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if dec.Decode(&input) != nil || !input.Valid() || dec.Decode(new(any)) != io.EOF {
				writeJSON(w, 400, ErrorResponse{Error: "invalid hardware sample"})
				return
			}
			// Use the validated sample. Activity tokens stay on the phone's own Mac.
			if input.Action == "watchBiometric" {
				body, _ = json.Marshal(target.Sample{Action: input.Action, App: input.App, Automatic: input.Automatic})
			} else {
				body, _ = json.Marshal(input)
			}
		}
		hdr.Set("Content-Type", media)
	}
	stop := strings.HasPrefix(input.Action, "stop.")
	if video || (r.Method == http.MethodPost && !stop) {
		sess, ok := s.mgr.Session(pt.ID())
		if !ok || !sess.HasViewer(caller.viewer) {
			writeJSON(w, 409, ErrorResponse{Error: "viewer disconnected"})
			return
		}
		if state := sess.ControlState(); state.Held && state.Holder != caller.viewer {
			writeJSON(w, 409, ErrorResponse{Error: "another viewer controls this device"})
			return
		}
		if input.Action != "biometricStatus" && !s.arbitrate(w, r, pt.ID(), "hardware", caller) {
			return
		}
	}
	if video {
		hdr.Set("X-Loupe-Camera-Generation", r.Header.Get("X-Loupe-Camera-Generation"))
		if r.Header.Get("X-Loupe-Camera-Preview") == "1" {
			hdr.Set("X-Loupe-Camera-Preview", "1")
		}
		s.forwardCamera(w, r, pt, path, hdr, caller, owner.Viewer)
		return
	}
	if input.Action == "watchBiometric" {
		s.forwardWatch(w, r, pt, path, hdr, caller.viewer, body, input.ActivityToken)
		return
	}
	if frame := r.Header.Get("X-Loupe-Camera-Frame"); frame != "" {
		hdr.Set("X-Loupe-Camera-Frame", frame)
	}
	timeout := 10 * time.Second
	if input.Action == "launchTest" || input.Action == "endTest" {
		timeout = 122 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	// Fetch the capabilities for HEAD too. The hub needs the owner’s JSON
	// to apply its own capability checks before net/http omits the body.
	method := r.Method
	if method == http.MethodHead {
		method = http.MethodGet
	}
	resp, err := s.peerStream(ctx, pt, method, path, hdr, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		if !writeOwnerError(w, err) {
			writeJSON(w, 502, ErrorResponse{Error: "owner unavailable"})
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		writePeerStreamError(w, pt, resp)
		return
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 2<<20))
	if method == http.MethodGet {
		var caps target.Hardware
		if dec.Decode(&caps) != nil {
			writeJSON(w, 502, ErrorResponse{Error: "invalid owner capabilities"})
			return
		}
		caps.BiometryPush = caps.BiometryPush && s.activityRelay(r) != nil
		writeJSON(w, 200, caps)
		return
	}
	var result target.SampleReply
	if dec.Decode(&result) != nil {
		writeJSON(w, 502, ErrorResponse{Error: "invalid owner reply"})
		return
	}
	if input.Action == "launchTest" || input.Action == "endTest" {
		s.stopWatch(watchKey{phone, pt.ID()})
	}
	writeJSON(w, 200, result)
}

// Pump acknowledgements independently so the phone can keep its three
// in-flight frames. The hub neither transcodes nor queues camera frames.
func (s *Server) forwardCamera(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, path string, hdr http.Header, caller inputCaller, owner uint64) {
	if s.peers == nil {
		writeOwnerError(w, target.ErrPeerDown)
		return
	}
	setup, done := context.WithTimeout(r.Context(), 2*time.Second)
	upstream, err := s.peers.Camera(setup, pt.Server(), path, hdr)
	done()
	if err != nil {
		var status *peer.StatusError
		if errors.As(err, &status) && status.Status == 409 {
			writeJSON(w, 409, ErrorResponse{Error: "camera unavailable"})
			return
		}
		if !writeOwnerError(w, err) {
			writeJSON(w, 502, ErrorResponse{Error: "camera unavailable"})
		}
		return
	}
	defer upstream.CloseNow()
	upstream.SetReadLimit(16)
	downstream, err := wsx.Upgrade(w, r)
	if err != nil {
		return
	}
	defer downstream.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		defer downstream.Close()
		for first := true; ; first = false {
			ack, stop := context.WithTimeout(ctx, 6*time.Second)
			kind, data, err := upstream.Read(ack)
			stop()
			if err != nil || kind != websocket.MessageBinary {
				return
			}
			if first && string(data) != "avc1" || !first && len(data) != 8 && len(data) != 16 {
				return
			}
			if downstream.WriteBinary(data) != nil {
				return
			}
		}
	}()
	phone := credOf(r).session.ID
	for {
		op, data, err := downstream.Read()
		if err != nil || op != wsx.OpBinary || len(data) < 13 || !validCameraAVC(data[13:]) {
			return
		}
		sess, ok := s.mgr.Session(pt.ID())
		if !ok || !s.hardwareViewerMatches(pt.ID(), caller.viewer, phone) || s.peerInputAs(pt, caller).Viewer != owner ||
			!s.liveHardwarePair(phone) || s.mayAct(r, pt.ID(), "hardware", caller) != nil {
			return
		}
		if state := sess.ControlState(); state.Held && state.Holder != caller.viewer {
			return
		}
		frame, stop := context.WithTimeout(ctx, time.Second)
		err = upstream.Write(frame, websocket.MessageBinary, data)
		stop()
		if err != nil {
			return
		}
	}
}

func (s *Server) liveHardwarePair(id string) bool {
	row, ok := s.pairing.Get(id)
	return ok && row.Live(time.Now())
}
