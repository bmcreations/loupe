package awsdf

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/android"
)

// ---- Finding 4: cleanup never starts a bridge --------------------------

func TestCleanupNeverStartsABridge(t *testing.T) {
	res := cloud.TunnelReservation{SessionID: testSessionARN}
	timeoutErr := "devicefarm-connect: error: timed out talking to the bridge"

	t.Run("a failed remove with no bridge asks status, never list", func(t *testing.T) {
		f := &bridgeFake{removeStderr: timeoutErr}
		if err := f.driver().Release(context.Background(), res); err != nil {
			t.Fatalf("Release = %v: only the aws stop decides", err)
		}
		want := []string{"device remove --session-arn " + testSessionARN, "bridge status --json"}
		if got := f.dcCalls(); !reflect.DeepEqual(got, want) {
			t.Fatalf("devicefarm-connect calls = %v, want %v", got, want)
		}
		if up, _ := f.state(); up {
			t.Fatal("cleanup started a bridge: `device list` ran with none up")
		}
	})

	t.Run("a nothing-to-detach remove with no bridge asks status, never list", func(t *testing.T) {
		f := &bridgeFake{removeStderr: "devicefarm-connect: error: device is not attached"}
		if err := f.driver().Release(context.Background(), res); err != nil {
			t.Fatalf("Release = %v: only the aws stop decides", err)
		}
		want := []string{"device remove --session-arn " + testSessionARN, "bridge status --json"}
		if got := f.dcCalls(); !reflect.DeepEqual(got, want) {
			t.Fatalf("devicefarm-connect calls = %v, want %v", got, want)
		}
		if up, _ := f.state(); up {
			t.Fatal("cleanup started a bridge: `device list` ran with none up")
		}
	})

	t.Run("an unreadable status keeps the bridge for a retry", func(t *testing.T) {
		for name, out := range map[string]string{
			"no JSON":          "bridge: ok\n",
			"no running key":   `{"devices":[]}`,
			"running a string": `{"running":"yes"}`,
		} {
			t.Run(name, func(t *testing.T) {
				o := out
				f := &bridgeFake{bridgeUp: true, removeStderr: timeoutErr, statusOut: &o}
				_ = f.driver().Release(context.Background(), res)
				if f.count("device list") != 0 || f.count("bridge stop") != 0 {
					t.Fatalf("acted on an unreadable status: %v", f.dcCalls())
				}
				if up, _ := f.state(); !up {
					t.Fatal("bridge stopped on an unreadable status")
				}
			})
		}
	})

	t.Run("a failing status keeps the bridge for a retry", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, removeStderr: timeoutErr, statusStderr: "devicefarm-connect: error: boom"}
		_ = f.driver().Release(context.Background(), res)
		if f.count("device list") != 0 || f.count("bridge stop") != 0 {
			t.Fatalf("acted on a failed status: %v", f.dcCalls())
		}
	})

	t.Run("a failed remove with a running bridge still lists and stops when empty", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, removeStderr: timeoutErr}
		_ = f.driver().Release(context.Background(), res)
		want := []string{"device remove --session-arn " + testSessionARN, "bridge status --json", "device list --json", "bridge stop"}
		if got := f.dcCalls(); !reflect.DeepEqual(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
	})

	t.Run("a failed remove leaves another session's device and bridge alone", func(t *testing.T) {
		other := "arn:aws:devicefarm:us-west-2:123456789012:session:070fc3ca-7ec1-4741-9c1f-d3e044efc506/bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"
		f := &bridgeFake{bridgeUp: true, removeStderr: timeoutErr, devices: []fakeDevice{{serial: "67890DFDEVICE", arn: other}}}
		_ = f.driver().Release(context.Background(), res)
		if f.count("bridge stop") != 0 {
			t.Fatalf("stopped a bridge another session uses: %v", f.dcCalls())
		}
	})

	t.Run("a bad device list does not stop the bridge", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, listJSON: func([]fakeDevice) string { return `{"error":"transient"}` + "\n" }}
		_ = f.driver().Release(context.Background(), res)
		if f.count("bridge stop") != 0 {
			t.Fatalf("stopped the bridge on a list without a devices field: %v", f.dcCalls())
		}
		if up, _ := f.state(); !up {
			t.Fatal("bridge stopped")
		}
	})

	t.Run("a bad device list fails Close for a retry", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver()
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.listJSON = func([]fakeDevice) string { return `{"devices":null}` }
		f.mu.Unlock()
		if err := h.Close(); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("Close = %v, want ErrUpstream so the caller retries", err)
		}
		if f.count("bridge stop") != 0 {
			t.Fatalf("stopped the bridge on a null device list: %v", f.dcCalls())
		}
	})
}

func TestParseDeviceListRejectsAMissingDevicesField(t *testing.T) {
	for _, bad := range []string{`{}`, `{"error":"x"}`, `{"devices":null}`, `{"Devices":null}`, `banner {"status":"ok"}`} {
		if _, err := parseDeviceList(bad); err == nil {
			t.Errorf("parseDeviceList(%q) accepted", bad)
		}
	}
	for _, ok := range []string{`{"devices":[]}`, `{"Devices":[]}`} {
		if devs, err := parseDeviceList(ok); err != nil || len(devs) != 0 {
			t.Errorf("parseDeviceList(%q) = %v, %v", ok, devs, err)
		}
	}
}

func TestConnectRetriesAListWithoutDevices(t *testing.T) {
	f := &bridgeFake{}
	calls := 0
	f.listJSON = func(devs []fakeDevice) string {
		calls++
		if calls == 1 {
			return `{}` + "\n"
		}
		return listREADME(devs)
	}
	h, err := f.driver().Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if h.Serial != "12345DFDEVICE" {
		t.Fatalf("serial = %q", h.Serial)
	}
}

func TestBridgeStatusFakeMatchesTheRealShape(t *testing.T) {
	f := &bridgeFake{}
	out, _, err := f.runDC([]string{"bridge", "status", "--json"}, nil)
	if err != nil || strings.TrimSpace(out) != `{"running":false,"devices":[]}` {
		t.Fatalf("status with no bridge = %q, %v", out, err)
	}
	if f.bridgeUp {
		t.Fatal("bridge status started a bridge")
	}
	f.listCalls = 0
	if _, _, err := f.runDC([]string{"device", "list", "--json"}, nil); err != nil || !f.bridgeUp {
		t.Fatal("the fake's `device list` must start a bridge, or the cleanup tests prove nothing")
	}
}

// ---- Finding 4: the bridge is registered with loupe's adb recovery ------

type regRecorder struct {
	mu     sync.Mutex
	regs   int
	unregs int
	active []func() bool
}

func (r *regRecorder) register(name string, active func() bool) func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.regs++
	r.active = append(r.active, active)
	return func() {
		r.mu.Lock()
		r.unregs++
		r.mu.Unlock()
	}
}

// isActive reports whether a registration is live and its callback says so.
func (r *regRecorder) isActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.regs-r.unregs <= 0 {
		return false
	}
	return r.active[len(r.active)-1]()
}

func (r *regRecorder) counts() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.regs, r.unregs
}

func TestBridgeRegistration(t *testing.T) {
	res := cloud.TunnelReservation{SessionID: testSessionARN}
	const arnB = "arn:aws:devicefarm:us-west-2:123456789012:session:070fc3ca-7ec1-4741-9c1f-d3e044efc506/bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"

	t.Run("active before device add can start a bridge, inactive after a confirmed stop", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{}
		var activeAtAdd, sawAdd bool
		drv := f.driver(func(c *Config) {
			c.RegisterBridge = rec.register
			inner := c.RunCLI
			c.RunCLI = func(ctx context.Context, bin string, args []string, env []string) (string, string, error) {
				if bin == fakeDCBin && len(args) > 1 && args[0] == "device" && args[1] == "add" {
					sawAdd, activeAtAdd = true, rec.isActive()
				}
				return inner(ctx, bin, args, env)
			}
		})
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		if !sawAdd || !activeAtAdd {
			t.Fatalf("device add ran (%v) with the bridge active=%v: adb recovery could kill-server under the new bridge", sawAdd, activeAtAdd)
		}
		if !rec.isActive() {
			t.Fatal("not active while attached")
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		if rec.isActive() {
			t.Fatal("still active after bridge stop")
		}
		if regs, unregs := rec.counts(); regs != 1 || unregs != 1 {
			t.Fatalf("registrations=%d unregistrations=%d", regs, unregs)
		}
	})

	t.Run("a failed add that leaves no bridge unregisters", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{addFail: true, addStderr: "devicefarm-connect: error: nope"}
		_, err := f.driver(func(c *Config) { c.RegisterBridge = rec.register }).Connect(context.Background(), res)
		if err == nil {
			t.Fatal("Connect succeeded")
		}
		if rec.isActive() {
			t.Fatal("active with no bridge running")
		}
	})

	t.Run("stays active while another device is attached", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{serialOf: func(arn string) string {
			if arn == testSessionARN {
				return "12345DFDEVICE"
			}
			return "67890DFDEVICE"
		}}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		ha, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		hb, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: arnB})
		if err != nil {
			t.Fatal(err)
		}
		if err := ha.Close(); err != nil {
			t.Fatal(err)
		}
		if !rec.isActive() {
			t.Fatal("went inactive while session B still uses the bridge")
		}
		if err := hb.Close(); err != nil {
			t.Fatal(err)
		}
		if rec.isActive() {
			t.Fatal("still active after the last device left")
		}
	})

	t.Run("stays active when bridge stop fails", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.stopStderr = "devicefarm-connect: error: permission denied"
		f.mu.Unlock()
		if err := h.Close(); err == nil {
			t.Fatal("Close succeeded although bridge stop failed")
		}
		if !rec.isActive() {
			t.Fatal("went inactive although the bridge may still run")
		}
	})

	t.Run("stays active when cleanup cannot tell", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.removeStderr = "devicefarm-connect: error: timed out"
		f.statusStderr = "devicefarm-connect: error: boom"
		f.mu.Unlock()
		_ = h.Close()
		if !rec.isActive() {
			t.Fatal("went inactive on an unanswered status")
		}
	})

	t.Run("the real registry sees it", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) { c.RegisterBridge = android.RegisterExternalADBBridge })
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		if got := android.ActiveExternalADBBridge(); got != bridgeRegName {
			t.Fatalf("ActiveExternalADBBridge = %q, want %q", got, bridgeRegName)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		if got := android.ActiveExternalADBBridge(); got != "" {
			t.Fatalf("ActiveExternalADBBridge = %q after stop", got)
		}
	})
}

func TestSeedBridgeAfterRestart(t *testing.T) {
	t.Run("no saved session: nothing registered, no CLI", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{bridgeUp: true}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		drv.seedBridge(false)
		if rec.isActive() || len(f.snapshot()) != 0 {
			t.Fatalf("active=%v calls=%v", rec.isActive(), f.snapshot())
		}
	})

	t.Run("a running bridge stays registered", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{bridgeUp: true, devices: []fakeDevice{{serial: "12345DFDEVICE", arn: testSessionARN}}}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		drv.seedBridge(true)
		if !rec.isActive() {
			t.Fatal("not registered right after a restart with a saved session")
		}
		waitFor(t, "status probe", func() bool { return f.count("bridge status") == 1 })
		time.Sleep(20 * time.Millisecond)
		if !rec.isActive() {
			t.Fatal("unregistered although the bridge runs")
		}
	})

	t.Run("a confirmed absent bridge unregisters", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		drv.seedBridge(true)
		waitFor(t, "unregister", func() bool { return !rec.isActive() })
		if up, _ := f.state(); up {
			t.Fatal("the probe started a bridge")
		}
	})

	t.Run("an unanswered probe keeps it registered", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{statusStderr: "devicefarm-connect: error: boom"}
		drv := f.driver(func(c *Config) { c.RegisterBridge = rec.register })
		drv.seedBridge(true)
		waitFor(t, "status probe", func() bool { return f.count("bridge status") == 1 })
		time.Sleep(20 * time.Millisecond)
		if !rec.isActive() {
			t.Fatal("unregistered on an unanswered probe")
		}
	})
}

// ---- Finding 4: no takeover while other adb devices are attached --------

func TestLocalADBDeviceGuard(t *testing.T) {
	local := func(serials ...string) func(*Config) {
		return func(c *Config) {
			c.LocalADBDevices = func(context.Context) ([]string, error) { return serials, nil }
		}
	}
	req := cloud.StartRequest{Platform: "android", DeviceID: testDeviceARN, Scope: testProjectARN}

	t.Run("preflight refuses before any session exists", func(t *testing.T) {
		f := &bridgeFake{}
		err := f.driver(local("emulator-5554")).Preflight(context.Background(), req)
		if !errors.Is(err, ErrLocalADBDevices) || !errors.Is(err, cloud.ErrConflict) {
			t.Fatalf("err = %v, want ErrLocalADBDevices wrapping ErrConflict", err)
		}
		if !strings.Contains(err.Error(), "emulator-5554") {
			t.Fatalf("error does not name the device: %v", err)
		}
		if len(f.snapshot()) != 0 {
			t.Fatalf("CLI ran: %v", f.snapshot())
		}
	})

	t.Run("connect refuses without registering or adding", func(t *testing.T) {
		rec := &regRecorder{}
		f := &bridgeFake{}
		drv := f.driver(local("R5CT1234567"), func(c *Config) { c.RegisterBridge = rec.register })
		_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
		if !errors.Is(err, ErrLocalADBDevices) {
			t.Fatalf("err = %v", err)
		}
		if f.count("device add") != 0 || rec.isActive() {
			t.Fatalf("added or registered despite the guard: %v", f.dcCalls())
		}
	})

	t.Run("no local devices passes", func(t *testing.T) {
		f := &bridgeFake{}
		if err := f.driver(local()).Preflight(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an unreadable adb fails open", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) {
			c.LocalADBDevices = func(context.Context) ([]string, error) { return nil, errors.New("adb: not found") }
		})
		if err := drv.Preflight(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a bridge of ours already running is not a local device", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver(local("12345DFDEVICE"))
		// Simulate a bridge this provider started: its own device shows up in
		// the adb listing.
		drv.markBridge(true)
		if err := drv.Preflight(context.Background(), req); err != nil {
			t.Fatalf("Preflight = %v", err)
		}
	})
}

func TestNewADBListerUsesTheConfiguredAdb(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a /bin/sh script")
	}
	bin := filepath.Join(t.TempDir(), "adb")
	script := "#!/bin/sh\necho 'List of devices attached'\necho 'emulator-5554          device product:sdk model:sdk device:emu'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := newADBLister(bin)(context.Background())
	if err != nil || !reflect.DeepEqual(got, []string{"emulator-5554"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestConnectExportsCredentialsForAWSLogin(t *testing.T) {
	var seenEnv []string
	var sawExport bool
	drv := NewDriver(Config{
		AWSCLI:           "/fake/aws",
		DeviceConnectCLI: "/fake/devicefarm-connect",
		FindAWS:          func(string) string { return "/fake/aws" },
		FindConnect:      func(string) string { return "/fake/devicefarm-connect" },
		LocalADBDevices:  func(context.Context) ([]string, error) { return nil, nil },
		RegisterBridge:   func(string, func() bool) func() { return func() {} },
		Getenv:           func(string) string { return "" },
		RunCLI: func(_ context.Context, bin string, args []string, env []string) (string, string, error) {
			switch bin {
			case "/fake/aws":
				if strings.Join(args, " ") == "configure export-credentials --format process" {
					sawExport = true
					return `{"Version":1,"AccessKeyId":"ASIAFAKE","SecretAccessKey":"secret-fake","SessionToken":"tok-fake"}`, "", nil
				}
			case "/fake/devicefarm-connect":
				switch args[0] + " " + args[1] {
				case "device add":
					seenEnv = append([]string(nil), env...)
					return "devicefarm-connect listening on port 5037", "", nil
				case "device list":
					return `{"devices":[{"serial":"emulator-5554","sessionArn":"` + testSessionARN + `"}]}`, "", nil
				case "device remove", "bridge stop":
					return "", "", nil
				}
			}
			return "", "", errors.New("unexpected call: " + bin + " " + strings.Join(args, " "))
		},
	})
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
	if err != nil {
		t.Fatalf("Connect = %v", err)
	}
	defer h.Close()
	if !sawExport {
		t.Fatal("expected aws configure export-credentials to run")
	}
	for _, want := range []string{"AWS_ACCESS_KEY_ID=ASIAFAKE", "AWS_SECRET_ACCESS_KEY=secret-fake", "AWS_SESSION_TOKEN=tok-fake", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
		found := false
		for _, e := range seenEnv {
			if e == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("device add env %v missing %q", seenEnv, want)
		}
	}
}

func TestConnectWaitsForPresenceBeforeReturning(t *testing.T) {
	var checks int
	var mu sync.Mutex
	f := &bridgeFake{}
	drv := f.driver(func(c *Config) {
		c.Presence = func(id string) string {
			mu.Lock()
			defer mu.Unlock()
			checks++
			if id == "12345DFDEVICE" && checks >= 3 {
				return "device"
			}
			return "missing"
		}
	})
	drv.connectTimeout = 2 * time.Second
	h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
	if err != nil {
		t.Fatalf("Connect = %v", err)
	}
	defer h.Close()
	mu.Lock()
	got := checks
	mu.Unlock()
	if got < 3 {
		t.Fatalf("Presence checks = %d, want >= 3", got)
	}
}

func TestCanonicalDeviceFarmARNAndSerialMatch(t *testing.T) {
	aatp := "arn:aws:aatp:us-west-2:123456789012:session:proj-1/sess-1/00000"
	want := "arn:aws:devicefarm:us-west-2:123456789012:session:proj-1/sess-1/00000"
	if got := canonicalDeviceFarmARN(aatp); got != want {
		t.Fatalf("canonicalDeviceFarmARN = %q, want %q", got, want)
	}
	if got := regionFromARN(aatp); got != "us-west-2" {
		t.Fatalf("regionFromARN = %q, want us-west-2", got)
	}
	devs := []attachedDevice{{Serial: "emulator-5554", SessionARN: aatp}}
	if got := serialFor(devs, want); got != "emulator-5554" {
		t.Fatalf("serialFor = %q, want emulator-5554", got)
	}
}

func TestDetachUsesExportedCredentialsAndSecretRunner(t *testing.T) {
	var secretCalls int
	var envsByOp = map[string][]string{}
	drv := NewDriver(Config{
		FindAWS:         func(string) string { return "/fake/aws" },
		FindConnect:     func(string) string { return "/fake/devicefarm-connect" },
		LocalADBDevices: func(context.Context) ([]string, error) { return nil, nil },
		RegisterBridge:  func(string, func() bool) func() { return func() {} },
		Getenv:          func(string) string { return "" },
		RunSecretCLI: func(_ context.Context, bin string, args []string, _ []string) (string, string, error) {
			secretCalls++
			if bin != "/fake/aws" || strings.Join(args, " ") != "configure export-credentials --format process" {
				return "", "", errors.New("unexpected secret call: " + bin)
			}
			return `{"Version":1,"AccessKeyId":"AKIASTATIC","SecretAccessKey":"secret-static"}`, "", nil
		},
		RunCLI: func(_ context.Context, bin string, args []string, env []string) (string, string, error) {
			if bin == "/fake/aws" {
				t.Errorf("export-credentials must use RunSecretCLI, not RunCLI: %v", args)
				return "", "", errors.New("unexpected aws call on RunCLI")
			}
			op := args[0] + " " + args[1]
			envsByOp[op] = append([]string(nil), env...)
			switch op {
			case "device remove", "bridge stop":
				return "", "", nil
			case "device list":
				return `{"devices":[]}`, "", nil
			default:
				return "", "", errors.New("unexpected call: " + op)
			}
		},
	})

	if err := drv.detachLocked("/fake/devicefarm-connect", resolvedConfig{region: DefaultRegion}, testSessionARN); err != nil {
		t.Fatalf("detachLocked = %v", err)
	}
	if secretCalls != 1 {
		t.Fatalf("RunSecretCLI calls = %d, want 1", secretCalls)
	}
	for _, op := range []string{"device remove", "device list", "bridge stop"} {
		env := envsByOp[op]
		for _, want := range []string{
			"AWS_ACCESS_KEY_ID=AKIASTATIC",
			"AWS_SECRET_ACCESS_KEY=secret-static",
			"AWS_SESSION_TOKEN",
			"AWS_SECURITY_TOKEN",
			"AWS_PROFILE",
			"AWS_DEFAULT_PROFILE",
		} {
			found := false
			for _, e := range env {
				if e == want {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s env %v missing %q", op, env, want)
			}
		}
	}
}
