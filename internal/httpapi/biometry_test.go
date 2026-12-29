package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/golang-jwt/jwt/v5"
)

func TestActivityRelayPayload(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const token = "0123456789abcdef0123456789abcdef"
	var pending bool
	now := time.Now().Truncate(time.Second)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/3/device/"+token || r.Header.Get("apns-push-type") != "liveactivity" ||
			r.Header.Get("apns-topic") != "dev.bmcreations.loupe.handset.push-type.liveactivity" || r.Header.Get("apns-expiration") != "0" {
			t.Error("wrong APNs destination or expiration")
		}
		_, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "bearer "), func(tok *jwt.Token) (any, error) {
			if tok.Header["kid"] != "key" {
				t.Error("missing key id")
			}
			return &key.PublicKey, nil
		}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer("team"))
		if err != nil {
			t.Error(err)
		}
		body, _ := io.ReadAll(r.Body)
		var envelope struct {
			APS struct {
				Event     string
				Timestamp int64
				State     map[string]bool `json:"content-state"`
				Stale     int64           `json:"stale-date"`
				Alert     map[string]string
			}
		}
		if json.Unmarshal(body, &envelope) != nil || strings.Contains(string(body), token) {
			t.Error("invalid body")
		}
		aps := envelope.APS
		if v, ok := aps.State["pending"]; !ok || v != pending || len(aps.State) != 1 || aps.Event != "update" || aps.Timestamp != now.Unix() {
			t.Error("wrong state")
		}
		if pending && (aps.Stale != now.Unix()+30 || len(aps.Alert) == 0 || r.Header.Get("apns-priority") != "10") {
			t.Error("missing alert")
		}
		if !pending && (aps.Alert != nil || r.Header.Get("apns-priority") != "5") {
			t.Error("clear should be silent")
		}
	}))
	defer server.Close()
	a := activityRelay{host: server.URL, client: server.Client(), key: key, teamID: "team", keyID: "key"}
	for _, pending = range []bool{true, false} {
		if a.send(t.Context(), token, pending, now) != pushSent {
			t.Fatal("send failed")
		}
	}
	if a.providerToken(now) != a.providerToken(now.Add(45*time.Minute)) {
		t.Error("provider token not reused")
	}
}

func TestBiometricWatchRequiresPairedViewerAndStopsOnRevocation(t *testing.T) {
	s, h := pairingServer(t)
	s.hardware.pushOnce.Do(func() { s.hardware.push = &activityRelay{} })
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "sim:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	pair := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, pair.ID)
	post := func(auth string, id uint64, token string, want int) {
		t.Helper()
		r := pdo(h, call{method: "POST", path: "/api/hardware?target=sim:test", auth: auth,
			header: map[string]string{HeaderViewer: strconv.FormatUint(id, 10), "Content-Type": "application/json"},
			body:   `{"action":"watchBiometric","app":"test","activityToken":"` + token + `"}`})
		if r.Code != want {
			t.Fatalf("got %d %s, want %d", r.Code, r.Body, want)
		}
	}
	token := strings.Repeat("ab", 32)
	user := "Bearer " + pair.Token
	post(master, viewer, token, 403)
	post(user, 0, token, 409)
	post(user, viewer, token+"/other", 400)
	post(user, viewer, token, 200)
	key := watchKey{pair.ID, dev.id}
	if _, ok := s.hardware.watches.Load(key); !ok {
		t.Fatal("not registered")
	}
	post(user, viewer, "", 200)
	if _, ok := s.hardware.watches.Load(key); ok {
		t.Fatal("not stopped")
	}
	post(user, viewer, token, 200)
	if _, _, err := s.pairing.Revoke(pair.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, ok := s.hardware.watches.Load(key); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("revoked subscription still present")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, sample := range dev.calls {
		if sample.Action != "biometricStatus" || sample.ActivityToken != "" {
			t.Fatal("sent push token or control to simulated app")
		}
	}
}

func TestBiometricWatchIgnoresDuplicatesAndClearsCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls []bool
	n := 0
	watchRequests(ctx, "unused", firstWatchPoll, func(_ context.Context, _ string, pending bool, _ time.Time) pushResult {
		calls = append(calls, pending)
		if pending {
			return pushSent
		}
		return pushGone
	}, func() (string, bool) {
		n++
		if n <= 2 {
			return "pending", true
		}
		return "", true
	})
	if len(calls) != 2 || !calls[0] || calls[1] {
		t.Fatalf("got %v", calls)
	}
}

func TestPhysicalTestRequiresPairedViewer(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "ios:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	pair := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, pair.ID)
	user := "Bearer " + pair.Token
	post := func(auth, body string, want int) {
		t.Helper()
		r := pdo(h, call{method: "POST", path: "/api/hardware?target=ios:test", auth: auth,
			header: map[string]string{HeaderViewer: strconv.FormatUint(viewer, 10), "Content-Type": "application/json"}, body: body})
		if r.Code != want {
			t.Fatalf("got %d %s, want %d", r.Code, r.Body, want)
		}
	}
	const launch = `{"action":"launchTest","app":"test"}`
	post(master, launch, 403)
	post(user, `{"action":"match"}`, 403)
	post(user, `{"action":"enroll"}`, 403)
	post(user, `{"action":"launchTest","app":"test","TestOwner":"spoofed"}`, 400)
	post(user, launch, 200)
	if len(dev.calls) != 1 || dev.calls[0].TestOwner != pair.ID {
		t.Fatal("lost pairing identity")
	}
}

type physicalTestStub struct {
	sensorStub
	owner string
}

func (d *physicalTestStub) Hardware(context.Context) target.Hardware {
	return target.Hardware{Camera: "development", DebugBiometry: true, TestOwner: d.owner, App: "test", AutomaticBiometry: true}
}

func TestPhysicalTestVisibility(t *testing.T) {
	s, h := pairingServer(t)
	s.hardware.pushOnce.Do(func() { s.hardware.push = &activityRelay{} })
	owner := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	other := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	s.mgr.Register(&physicalTestStub{sensorStub: sensorStub{fakeAgentTarget: fakeAgentTarget{id: "ios:test", screenW: 480, screenH: 720}}, owner: owner.ID})
	for _, tc := range []struct {
		auth           string
		paired, active bool
	}{
		{master, false, false},
		{"Bearer " + other.Token, true, false},
		{"Bearer " + owner.Token, true, true},
	} {
		w := pdo(h, call{method: "GET", path: "/api/hardware?target=ios:test", auth: tc.auth})
		var caps target.Hardware
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &caps) != nil || strings.Contains(w.Body.String(), owner.ID) ||
			caps.DebugBiometry != tc.paired || caps.AutomaticBiometry != tc.active || caps.BiometryPush != tc.active || (caps.App != "") != tc.active ||
			caps.Camera != "development" || caps.Biometric != "" {
			t.Fatalf("wrong physical app visibility for paired=%v, active=%v, status=%d", tc.paired, tc.active, w.Code)
		}
	}
}

func TestCheckoutNeedsAPairedViewerAndHandsBackControl(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "avd:checkout", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	pair := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, pair.ID)
	id := strconv.FormatUint(viewer, 10)
	post := func(auth, body string, want int) {
		t.Helper()
		r := pdo(h, call{method: "POST", path: "/api/hardware?target=" + dev.id, auth: auth,
			header: map[string]string{HeaderViewer: id, "Content-Type": "application/json"}, body: body})
		if r.Code != want {
			t.Fatalf("got %d %s, want %d", r.Code, r.Body, want)
		}
	}
	user := "Bearer " + pair.Token
	const launch = `{"action":"launchTest","app":"` + target.CheckoutApp + `"}`
	post(master, launch, 403)
	post(user, launch, 200)
	if !session.ControlState().Held {
		t.Fatal("launch should hold the device")
	}
	// The probe owns this viewer. Hand it back before a CLI tap, regardless of the configured hold window.
	if r := postRelease(s, dev.id, id); r.Code != 200 || session.ControlState().Held {
		t.Fatal("checkout viewer still holds the device")
	}
	post(user, `{"action":"biometricStatus","app":"`+target.CheckoutApp+`"}`, 200)
	if session.ControlState().Held {
		t.Fatal("status polling took control")
	}
	post(user, `{"action":"confirmBiometric","app":"`+target.CheckoutApp+`","requestID":"00000000-0000-4000-8000-000000000001","decision":"decline"}`, 200)
	if len(dev.calls) != 3 || dev.calls[2].TestOwner != pair.ID || dev.calls[2].Decision != "decline" {
		t.Fatal("decision or pairing identity missing")
	}
	s.hardware.pushOnce.Do(func() { s.hardware.push = &activityRelay{} })
	const watch = `{"action":"watchBiometric","app":"` + target.CheckoutApp + `","automatic":true,"activityToken":"`
	body := watch + strings.Repeat("ab", 32) + `"}`
	post(master, body, 403)
	post(user, body, 200)
	post(user, watch+`"}`, 200)
	if len(dev.calls) < 4 {
		t.Fatal("missing watch preflight")
	}
	status := dev.calls[3]
	if !status.Automatic || status.Action != "biometricStatus" || status.App != target.CheckoutApp || status.TestOwner != pair.ID || status.ActivityToken != "" {
		t.Fatal("watch lost the fixture mode or forwarded a push token")
	}
}

func TestActivityRelayRetriesOnlyTransientFailures(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	status := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	a := activityRelay{host: server.URL, client: server.Client(), key: key, teamID: "team", keyID: "key"}
	for code, want := range map[int]pushResult{200: pushSent, 400: pushGone, 403: pushGone, 410: pushGone, 429: pushRetry, 500: pushRetry, 503: pushRetry} {
		status = code
		if got := a.send(t.Context(), "ab", true, time.Now()); got != want {
			t.Errorf("status %d: got %v, want %v", code, got, want)
		}
	}
	server.Close()
	if got := a.send(t.Context(), "ab", true, time.Now()); got != pushRetry {
		t.Errorf("network failure: got %v", got)
	}
}

func TestBiometricWatchSurvivesAFailedPush(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var sent []time.Time
	watchRequests(ctx, "unused", firstWatchPoll, func(context.Context, string, bool, time.Time) pushResult {
		sent = append(sent, time.Now())
		if len(sent) == 1 {
			return pushRetry
		}
		return pushGone
	}, func() (string, bool) { return "pending", true })
	if len(sent) != 2 || sent[1].Sub(sent[0]) < pushRetryDelay-time.Second {
		t.Fatalf("got %d sends", len(sent))
	}
}

// APNs may have shown a request whose answer was lost. If the request then
// clears, the phone still has to hear about it.
func TestBiometricWatchClearsAnUncertainPush(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var sent []bool
	watchRequests(ctx, "unused", firstWatchPoll, func(_ context.Context, _ string, pending bool, _ time.Time) pushResult {
		sent = append(sent, pending)
		if pending {
			return pushRetry
		}
		return pushGone
	}, func() (string, bool) {
		if len(sent) == 0 {
			return "pending", true
		}
		return "", true
	})
	if len(sent) != 2 || !sent[0] || sent[1] {
		t.Fatalf("sent %v, want the request and then its clear", sent)
	}
}

func TestWatchIntervalSparesPhysicalDevices(t *testing.T) {
	for id, want := range map[string]time.Duration{"sim:A": 500 * time.Millisecond, "avd:Pixel": 500 * time.Millisecond, "ios:A": 2 * time.Second, "SERIAL": 2 * time.Second} {
		if got := watchInterval(id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
}

func TestHardwareRejectsAnotherSessionsViewer(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "sim:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	owner := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	other := pairBearer(t, h, mintCode(t, h, master, "{}").Code)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, owner.ID)
	for _, tc := range []struct {
		token string
		want  int
	}{{other.Token, 403}, {owner.Token, 200}} {
		r := pdo(h, call{method: "POST", path: "/api/hardware?target=sim:test", auth: "Bearer " + tc.token,
			header: map[string]string{HeaderViewer: strconv.FormatUint(viewer, 10), "Content-Type": "application/json"},
			body:   `{"action":"location","values":[42,-87]}`})
		if r.Code != tc.want {
			t.Fatalf("got %d %s, want %d", r.Code, r.Body, tc.want)
		}
	}
	if len(dev.calls) != 1 {
		t.Fatalf("device got %d samples", len(dev.calls))
	}
}

func TestAgentPairingCannotRunAPhysicalTest(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "ios:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	agent := pairBearer(t, h, mintCode(t, h, master, `{"agent":true}`).Code)
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, agent.ID)
	r := pdo(h, call{method: "POST", path: "/api/hardware?target=ios:test", auth: "Bearer " + agent.Token,
		header: map[string]string{HeaderViewer: strconv.FormatUint(viewer, 10), "Content-Type": "application/json"},
		body:   `{"action":"launchTest","app":"test"}`})
	if r.Code != 403 || len(dev.calls) != 0 {
		t.Fatalf("got %d %s", r.Code, r.Body)
	}
}

func TestBiometricActionReportsABusyDevice(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "sim:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	lease := &hardwareLease{}
	s.hardware.sources.Store(dev.id+"/biometric", lease)
	lease.mu.Lock() // a test launch in progress
	post := func() int {
		return pdo(h, call{method: "POST", path: "/api/hardware?target=sim:test", auth: master,
			header: map[string]string{HeaderViewer: strconv.FormatUint(viewer, 10), "Content-Type": "application/json"},
			body:   `{"action":"match"}`}).Code
	}
	start := time.Now()
	if code := post(); code != 409 || time.Since(start) > 6*time.Second {
		t.Fatalf("got %d after %s", code, time.Since(start))
	}
	lease.mu.Unlock()
	if code := post(); code != 200 {
		t.Fatalf("after the launch: %d", code)
	}
}

func TestPeerWatchesAreCapped(t *testing.T) {
	s, h := pairingServer(t)
	dev := &sensorStub{fakeAgentTarget: fakeAgentTarget{id: "sim:test", screenW: 480, screenH: 720}}
	s.mgr.Register(dev)
	session, err := s.mgr.Acquire(t.Context(), dev.id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	viewer, _ := session.AddViewer()
	peer, token := hardwarePair(t, s, "peer")
	s.hardware.viewers.Store(hardwareViewer{session, viewer}, peer.ID)
	for i := range maxPeerWatches {
		s.hardware.watches.Store(watchKey{peer.ID + "/" + strconv.Itoa(i), dev.id}, &biometricWatch{func() {}})
	}
	r := pdo(h, call{method: "POST", path: relayHardwarePath + "?target=sim:test", auth: "Bearer " + token,
		header: map[string]string{HeaderViewer: strconv.FormatUint(viewer, 10), "Content-Type": "application/json",
			HeaderPeerHop: "1", headerHandset: "0123456789abcdef", headerSubViewer: "1"},
		body: `{"action":"watchBiometric","app":"test"}`})
	if r.Code != 429 {
		t.Fatalf("got %d %s", r.Code, r.Body)
	}
}
