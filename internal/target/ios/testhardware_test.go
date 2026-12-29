package ios

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func TestSimulatorHardwareRefusesOtherApps(t *testing.T) {
	s := &Simulator{}
	s.hardware.bundle = "com.example.a"
	if _, err := s.testSample(t.Context(), target.Sample{Action: "audio", App: "com.example.b"}); err == nil {
		t.Fatal("accepted audio for the wrong app")
	}
	if _, err := (&Device{}).Sample(t.Context(), target.Sample{Action: "match"}); err == nil {
		t.Fatal("simulated a match on a physical phone")
	}
}

func TestSimulatorTestAppConnection(t *testing.T) {
	dir := os.Getenv("LOUPE_TEST_APP_DIR")
	if dir == "" {
		t.Skip("requires an opt-in simulator test app launched through Loupe")
	}
	pid, err := strconv.Atoi(os.Getenv("LOUPE_TEST_APP_PID"))
	if err != nil {
		t.Fatal(err)
	}
	c := testConnection{pid: pid, dir: dir}
	for _, sample := range []target.Sample{
		{Action: "ready"}, {Action: "motion", Values: []float64{2, 3, 9}}, {Action: "stop.motion"},
		{Action: "microphone", PCM: make([]byte, 1920)}, {Action: "stop.microphone"},
		{Action: "audio"}, {Action: "audio"}, {Action: "audio"}, {Action: "audio"}, {Action: "stop.audio"},
	} {
		result, err := c.exchange(t.Context(), sample)
		if err != nil {
			t.Fatalf("%s: %v", sample.Action, err)
		}
		t.Logf("%s accepted, %d PCM bytes", sample.Action, len(result.PCM))
	}
	c.pid++
	if _, err := c.exchange(t.Context(), target.Sample{Action: "ready"}); err == nil {
		t.Fatal("accepted a different process")
	}
}

func TestCameraApps(t *testing.T) {
	raw := []byte(`{"result":{"apps":[
		{"bundleIdentifier":"dev.example.z"},
		{"bundleIdentifier":"dev.example.runner.xctrunner"},
		{"bundleIdentifier":"dev.example.a"},
		{"bundleIdentifier":"dev.example.a"},
		{"bundleIdentifier":"bad name"},{}
	]}}`)
	if got := cameraApps(raw); !slices.Equal(got, []string{"dev.example.a", "dev.example.z"}) {
		t.Fatalf("unexpected camera choices: %v", got)
	}
	if len(cameraApps([]byte("{"))) != 0 {
		t.Fatal("invalid listing yielded apps")
	}
}

func TestAutomaticBiometryOnlyOnSelectedSimulatorApp(t *testing.T) {
	s := &Simulator{}
	s.hardware.bundle = "com.example.selected"
	s.hardware.pid = os.Getpid()
	for _, sample := range []target.Sample{
		{Action: "biometricStatus", App: "com.example.other"},
		{Action: "confirmBiometric", App: "com.example.other", RequestID: "00000000-0000-4000-8000-000000000001"},
		{Action: "watchBiometric", App: "com.example.other"},
	} {
		if !sample.Valid() {
			t.Fatalf("bad fixture %q", sample.Action)
		}
		if _, err := s.testSample(t.Context(), sample); err != target.ErrInputUnavailable {
			t.Errorf("other app %s: %v", sample.Action, err)
		}
		if _, err := (&Device{}).Sample(t.Context(), sample); err != target.ErrInputUnavailable {
			t.Errorf("physical %s: %v", sample.Action, err)
		}
	}
}

func TestPhysicalDebugTestLifecycle(t *testing.T) {
	d, f := newFakePhone(t)
	ctx := t.Context()
	var state phoneTestState
	publish := func() {
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		f.files[phoneTestStatus] = raw
	}
	f.onLaunch = func(f *fakePhone, n int) {
		for _, e := range f.launches[n-1] {
			if run, ok := strings.CutPrefix(e, "DEVICECTL_CHILD_LOUPE_DEBUG_TEST_RUN="); ok {
				if n != 1 || len(run) != 32 {
					t.Fatal("unexpected test run")
				}
				state = phoneTestState{Run: run, PID: f.pid}
				publish()
			}
		}
	}
	v := target.Sample{App: bundle, Action: "launchTest"}
	if _, err := d.Sample(ctx, v); err == nil || len(f.launches) > 0 {
		t.Fatal("launched without pairing")
	}
	v.TestOwner = "paired"
	if _, err := d.Sample(ctx, v); err != nil {
		t.Fatal(err)
	}
	caps := d.Hardware(ctx)
	if caps.TestOwner != "paired" || !caps.DebugBiometry || !caps.AutomaticBiometry || caps.App != bundle || caps.Biometric != "" {
		t.Fatalf("caps: %+v", caps)
	}
	const id = "00000000-0000-4000-8000-000000000001"
	const next = "00000000-0000-4000-8000-000000000002"
	state.Request = id
	publish()
	v.Action = "biometricStatus"
	if r, err := d.Sample(ctx, v); err != nil || r.RequestID != id {
		t.Fatalf("pending %v %v", r, err)
	}
	for _, bad := range []target.Sample{
		{App: bundle, Action: "biometricStatus", TestOwner: "other"},
		{App: bundle, Action: "endTest", TestOwner: "other"},
		{App: bundle, Action: "confirmBiometric", RequestID: id, TestOwner: "other"},
		{App: "other", Action: "confirmBiometric", RequestID: id, TestOwner: "paired"},
		{App: bundle, Action: "confirmBiometric", RequestID: next, TestOwner: "paired"},
		{App: bundle, Action: "match", TestOwner: "paired"},
	} {
		if _, err := d.Sample(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if len(f.copies) > 0 {
		t.Fatalf("unexpected copies %v", f.copies)
	}
	f.onCopy = func(dst string, b []byte) {
		var r struct{ Run, RequestID, Result string }
		if dst != phoneTestReply || json.Unmarshal(b, &r) != nil || r.Run != state.Run || r.RequestID != state.Request || r.Result != "simulatedMatch" {
			t.Fatalf("unexpected event %s", b)
		}
		state.Request = ""
		if r.RequestID == id {
			state.Received = id
		}
		publish()
	}
	v.Action = "confirmBiometric"
	v.RequestID = id
	if _, err := d.Sample(ctx, v); err != nil {
		t.Fatal(err)
	}
	state.Request = id
	publish()
	if _, err := d.Sample(ctx, v); err == nil || len(f.copies) != 1 {
		t.Fatal("replayed consumed request")
	}
	state.Request = next
	publish()
	v.RequestID = next
	if _, err := d.Sample(ctx, v); err == nil || len(f.copies) != 2 {
		t.Fatal("accepted missing acknowledgement")
	}
	v.Action = "endTest"
	v.RequestID = ""
	if _, err := d.Sample(ctx, v); err != nil {
		t.Fatal(err)
	}
	if len(f.launches) != 2 || d.Hardware(ctx).AutomaticBiometry {
		t.Fatal("test session survived end")
	}
}

func TestPhysicalDebugTestNeedsFreshMarker(t *testing.T) {
	d, f := newFakePhone(t)
	f.files[phoneTestStatus] = []byte(`{"run":"old","pid":6001}`)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := d.Sample(ctx, target.Sample{Action: "launchTest", App: bundle, TestOwner: "paired"}); err == nil || len(f.launches) != 1 || d.Hardware(t.Context()).AutomaticBiometry {
		t.Fatal("stale marker enabled testing")
	}
}

func TestCheckoutRecoversDeliveredReplyWithoutResending(t *testing.T) {
	d, f := newFakePhone(t)
	f.running = true
	c := &d.phoneTest
	c.app, c.owner, c.pid, c.run = target.CheckoutApp, "paired", f.pid, "run"
	const id = "00000000-0000-4000-8000-000000000001"
	state := phoneTestState{PID: c.pid, Run: c.run, Order: target.CheckoutOrder, Request: id}
	f.files[phoneTestStatus], _ = json.Marshal(state)
	f.onCopy = func(dst string, b []byte) {
		if !strings.Contains(string(b), `"result":"approve"`) {
			t.Fatal("missing approval")
		}
		state.Request, state.Received = "", id
		f.files[phoneTestStatus], _ = json.Marshal(state)
	}
	missed := false
	devicectl = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if flag(args, "--destination") == phoneTestReply {
			// The fixture consumed the file before the transfer reported success.
			if _, err := f.run(ctx, env, args...); err != nil {
				t.Fatal(err)
			}
			return nil, os.ErrNotExist
		}
		if len(f.copies) > 0 && !missed && flag(args, "--source") == phoneTestStatus {
			missed = true
			return nil, os.ErrNotExist
		}
		return f.run(ctx, env, args...)
	}
	v := target.Sample{Action: "confirmBiometric", App: c.app, TestOwner: c.owner, RequestID: id, Decision: "approve"}
	if _, err := d.Sample(t.Context(), v); err != nil || !missed || len(f.copies) != 1 {
		t.Fatalf("receipt %v, missed %v, writes %d", err, missed, len(f.copies))
	}
}
