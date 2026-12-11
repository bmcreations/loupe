package argent

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	testUDID   = "A1B2C3D4-E5F6-4789-ABCD-0123456789AB"
	testUDID2  = "11111111-2222-4333-8444-555555555555"
	testAPIKey = "ak_argent_super_secret_987654321"
)

type cliCall struct {
	Bin  string
	Env  []string
	Args []string
}

func (c cliCall) envVal(key string) string {
	prefix := key + "="
	for _, kv := range c.Env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}

type fakeCLI struct {
	mu      sync.Mutex
	calls   []cliCall
	handler func(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error)
}

func (f *fakeCLI) run(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error) {
	call := cliCall{
		Bin:  bin,
		Env:  append([]string(nil), env...),
		Args: append([]string(nil), args...),
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	h := f.handler
	f.mu.Unlock()
	if h == nil {
		return nil, nil, errors.New("unexpected CLI call: " + strings.Join(args, " "))
	}
	return h(ctx, bin, env, args...)
}

func (f *fakeCLI) snapshot() []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cliCall(nil), f.calls...)
}

type mockPacket struct {
	data []byte
	pts  time.Duration
	err  error
}

// mockViewerStream is an in-memory ViewerStream with zero network or loopback I/O.
type mockViewerStream struct {
	packets chan mockPacket

	mu     sync.Mutex
	inputs []InputEvent
	closed bool
}

func newMockViewerStream() *mockViewerStream {
	return &mockViewerStream{packets: make(chan mockPacket, 32)}
}

func (m *mockViewerStream) push(data []byte, pts time.Duration) {
	m.packets <- mockPacket{data: data, pts: pts}
}

func (m *mockViewerStream) ReadPacket(ctx context.Context) ([]byte, time.Duration, error) {
	select {
	case pkt, ok := <-m.packets:
		if !ok {
			return nil, 0, io.EOF
		}
		return pkt.data, pkt.pts, pkt.err
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}

func (m *mockViewerStream) SendInput(_ context.Context, ev InputEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("stream closed")
	}
	m.inputs = append(m.inputs, ev)
	return nil
}

func (m *mockViewerStream) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.packets)
	}
	m.mu.Unlock()
	return nil
}

func (m *mockViewerStream) recordedInputs() []InputEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]InputEvent(nil), m.inputs...)
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	return b
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestMeta(t *testing.T) {
	p, err := NewProvider(Config{})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	meta := p.Meta()
	if meta.ID != "argent" {
		t.Fatalf("Meta.ID = %q, want argent", meta.ID)
	}
	if meta.Label != "Argent Cloud" {
		t.Fatalf("Meta.Label = %q, want Argent Cloud", meta.Label)
	}
	if meta.Kind != cloud.KindCustom {
		t.Fatalf("Meta.Kind = %q, want %q", meta.Kind, cloud.KindCustom)
	}
	if !slices.Equal(meta.Platforms, []string{"ios"}) {
		t.Fatalf("Meta.Platforms = %v, want [ios]", meta.Platforms)
	}
	if !slices.Equal(meta.AuthModes, []cloud.AuthMode{cloud.AuthAPIKey, cloud.AuthCLI}) {
		t.Fatalf("Meta.AuthModes = %v, want [apiKey cli]", meta.AuthModes)
	}
}

func TestFindCLI(t *testing.T) {
	dir := t.TempDir()
	simRemote := filepath.Join(dir, "sim-remote")
	if err := os.WriteFile(simRemote, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(dir, "custom-argent")
	if err := os.WriteFile(override, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Explicit override wins.
	if got := FindCLI(override); got != override {
		t.Fatalf("FindCLI(override) = %q, want %q", got, override)
	}

	// PATH lookup finds sim-remote when argent is absent.
	t.Setenv("PATH", dir)
	if got := FindCLI(""); got != simRemote {
		t.Fatalf("FindCLI('') with sim-remote on PATH = %q, want %q", got, simRemote)
	}

	// PATH lookup prefers argent over sim-remote when both exist.
	argentBin := filepath.Join(dir, "argent")
	if err := os.WriteFile(argentBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindCLI(""); got != argentBin {
		t.Fatalf("FindCLI('') with argent on PATH = %q, want %q", got, argentBin)
	}
}

func TestAuthEnvPrecedenceCredStoreAndRedaction(t *testing.T) {
	t.Setenv(EnvAPIKey, "")

	credPath := filepath.Join(t.TempDir(), "cloud-creds.json")
	creds, err := cloud.NewCredStore(credPath)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}

	var traceMu sync.Mutex
	var traces []map[string]any
	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, env []string, args ...string) ([]byte, []byte, error) {
			switch {
			case slices.Equal(args, []string{"--version"}):
				return []byte("argent 0.9.1\n"), nil, nil
			case len(args) >= 2 && args[0] == "cloud" && args[1] == "simctl":
				// Simulate a server error echoing the key and a tokenized URL.
				return nil, []byte("HTTP 500 for https://cloud.argent.dev/s/1?token=tok123 with Bearer " + testAPIKey + " " + EnvAPIKey + "=" + testAPIKey), errors.New("exit status 1")
			default:
				return nil, []byte("not authenticated"), errors.New("exit status 1")
			}
		},
	}

	p, err := NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		Creds:   creds,
		RunCLI:  cli.run,
		Trace: func(ev map[string]any) {
			traceMu.Lock()
			traces = append(traces, ev)
			traceMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	ctx := context.Background()
	acct := p.Account(ctx)
	if !acct.CLIInstalled || acct.SignedIn || acct.CLIVersion != "argent 0.9.1" {
		t.Fatalf("initial Account = %+v", acct)
	}

	// Invalid API key rejected.
	if _, _, err := p.SignIn(ctx, cloud.SignInRequest{APIKey: "bad key with spaces"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(bad key) err = %v, want ErrBadRequest", err)
	}

	// Store valid key in 0600 CredStore.
	storedKey := "ak_stored_key_111111"
	status, acct, err := p.SignIn(ctx, cloud.SignInRequest{APIKey: storedKey, Scope: "team-ios"})
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if status != http.StatusOK || !acct.SignedIn || acct.AuthMethod != "stored" {
		t.Fatalf("SignIn returned status=%d acct=%+v", status, acct)
	}
	fi, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("stat cred file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("cred file mode = %o, want 0600", fi.Mode().Perm())
	}

	// Ensure storedKey never appears in traces or AccountStatus JSON.
	acctJSON, _ := json.Marshal(acct)
	if strings.Contains(string(acctJSON), storedKey) {
		t.Fatalf("AccountStatus leaked API key: %s", acctJSON)
	}
	traceMu.Lock()
	traceJSON, _ := json.Marshal(traces)
	traceMu.Unlock()
	if strings.Contains(string(traceJSON), storedKey) {
		t.Fatalf("Trace leaked API key: %s", traceJSON)
	}

	// Env variable takes precedence over CredStore.
	t.Setenv(EnvAPIKey, testAPIKey)
	acct = p.Account(ctx)
	if !acct.SignedIn || acct.AuthMethod != "env" {
		t.Fatalf("Account with env set = %+v, want SignedIn=true AuthMethod=env", acct)
	}

	// Catalog invokes CLI passing ARGENT_CLOUD_API_KEY via env, NEVER argv,
	// and redacts any secret echoed back in stderr.
	_, catErr := p.Catalog(ctx, "")
	if catErr == nil {
		t.Fatal("expected Catalog error from fake CLI")
	}
	if strings.Contains(catErr.Error(), testAPIKey) || strings.Contains(catErr.Error(), "tok123") {
		t.Fatalf("Catalog error leaked secret or token: %v", catErr)
	}
	var sawList bool
	for _, c := range cli.snapshot() {
		for _, a := range c.Args {
			if strings.Contains(a, testAPIKey) || strings.Contains(a, storedKey) {
				t.Fatalf("API key leaked into CLI argv: %v", c.Args)
			}
		}
		if len(c.Args) >= 3 && c.Args[0] == "cloud" && c.Args[1] == "simctl" && c.Args[2] == "list" {
			sawList = true
			if got := c.envVal(EnvAPIKey); got != testAPIKey {
				t.Fatalf("subprocess %s = %q, want %q", EnvAPIKey, got, testAPIKey)
			}
		}
	}
	if !sawList {
		t.Fatal("expected cloud simctl list invocation")
	}

	// SignOut clears stored credentials when no active leases exist.
	t.Setenv(EnvAPIKey, "")
	acct, err = p.SignOut(ctx)
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acct.SignedIn {
		t.Fatalf("Account after SignOut = %+v, want SignedIn=false", acct)
	}
	if _, ok := creds.Get(ProviderID); ok {
		t.Fatal("CredStore still contains credentials after SignOut")
	}
}

func TestCatalogParsingAndErrors(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)

	simctlJSON := `{
		"devices": {
			"com.apple.CoreSimulator.SimRuntime.iOS-18-2": [
				{
					"udid": "A1B2C3D4-E5F6-4789-ABCD-0123456789AB",
					"name": "iPhone 16 Pro",
					"state": "Shutdown",
					"isAvailable": true,
					"deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"
				},
				{
					"udid": "22222222-3333-4444-8555-666666666666",
					"name": "iPad Pro 13-inch (M4)",
					"state": "Shutdown",
					"isAvailable": true,
					"deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13-inch-M4-8GB"
				},
				{
					"udid": "33333333-3333-4444-8555-666666666666",
					"name": "iPhone Old",
					"state": "Shutdown",
					"isAvailable": false,
					"deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-12"
				}
			],
			"com.apple.CoreSimulator.SimRuntime.watchOS-11-2": [
				{
					"udid": "44444444-3333-4444-8555-666666666666",
					"name": "Apple Watch Ultra 2",
					"state": "Shutdown",
					"isAvailable": true,
					"deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.Apple-Watch-Ultra-2"
				}
			],
			"iOS 17.5": [
				{
					"udid": "55555555-3333-4444-8555-666666666666",
					"name": "iPhone 15",
					"state": "Shutdown",
					"isAvailable": true,
					"deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-15"
				}
			]
		}
	}`

	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
			if slices.Equal(args, []string{"cloud", "simctl", "list", "devices", "available", "-j"}) {
				return []byte(simctlJSON), nil, nil
			}
			return nil, nil, errors.New("unexpected")
		},
	}

	p, err := NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		RunCLI:  cli.run,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	cat, err := p.Catalog(context.Background(), "")
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("len(Catalog.Models) = %d, want 3: %+v", len(cat.Models), cat.Models)
	}
	if len(cat.Platforms["ios"]) != 3 {
		t.Fatalf("len(Catalog.Platforms[ios]) = %d, want 3", len(cat.Platforms["ios"]))
	}

	// Sorted descending by OSVersion, then ascending by Model.
	if cat.Models[0].Model != "iPad Pro 13-inch (M4)" || cat.Models[0].Form != "tablet" || cat.Models[0].OSVersion != "18.2" {
		t.Fatalf("Models[0] = %+v", cat.Models[0])
	}
	if cat.Models[1].Model != "iPhone 16 Pro" || cat.Models[1].Form != "phone" || cat.Models[1].OSVersion != "18.2" || cat.Models[1].ID != testUDID {
		t.Fatalf("Models[1] = %+v", cat.Models[1])
	}
	if cat.Models[2].Model != "iPhone 15" || cat.Models[2].OSVersion != "17.5" {
		t.Fatalf("Models[2] = %+v", cat.Models[2])
	}

	// Missing CLI -> ErrNotInstalled.
	pNoCLI, _ := NewProvider(Config{FindCLI: func() string { return "" }})
	if _, err := pNoCLI.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Catalog without CLI err = %v, want ErrNotInstalled", err)
	}

	// Not signed in -> ErrNotSignedIn.
	t.Setenv(EnvAPIKey, "")
	if _, err := p.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Catalog signed out err = %v, want ErrNotSignedIn", err)
	}
}

func TestLifecycleAcquireBootDecorateRelease(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "argent-state.json")

	acquireGate := make(chan struct{})
	var regMu sync.Mutex
	var registered []target.Target
	var unregistered []string

	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, env []string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 && args[0] == "cloud" && args[1] == "acquire" {
				<-acquireGate
				return []byte(`{
					"lease_id": "lease-abc-123",
					"udid": "` + testUDID + `",
					"model": "iPhone 16 Pro",
					"os_version": "18.2",
					"viewer_url": "https://viewer.argent.dev/leases/lease-abc-123",
					"stream_url": "wss://viewer.argent.dev/leases/lease-abc-123/stream",
					"expires_at": "2026-12-11T21:00:00Z",
					"width": 1206,
					"height": 2622
				}`), nil, nil
			}
			if slices.Equal(args, []string{"cloud", "simctl", "bootstatus", testUDID, "-b"}) {
				return []byte("Booted\n"), nil, nil
			}
			if slices.Equal(args, []string{"cloud", "release", "lease-abc-123"}) {
				return []byte(`{"released":true}`), nil, nil
			}
			return nil, []byte("unexpected: " + strings.Join(args, " ")), errors.New("unexpected")
		},
	}

	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/fake/argent" },
		StatePath: statePath,
		RunCLI:    cli.run,
		Register: func(tgt target.Target) {
			regMu.Lock()
			registered = append(registered, tgt)
			regMu.Unlock()
		},
		Unregister: func(id, reason string) {
			regMu.Lock()
			unregistered = append(unregistered, id+":"+reason)
			regMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	ctx := context.Background()
	resp, err := p.Start(ctx, cloud.StartRequest{
		Platform:  "ios",
		Model:     "iPhone 16 Pro",
		OSVersion: "18.2",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if resp.Key == "" {
		t.Fatal("Start returned empty key")
	}

	// While starting, Decorations returns PlaceholderRow.
	decs := p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil {
		t.Fatalf("starting Decorations = %+v, want 1 placeholder", decs)
	}
	ph := decs[0].Placeholder
	if ph.ID != "argent-starting:"+resp.Key || ph.Kind != "cloud" || ph.OS != "ios" || ph.State != cloud.StateStarting {
		t.Fatalf("Placeholder = %+v", ph)
	}

	// SignOut must refuse with ErrConflict while lease is starting.
	if _, err := p.SignOut(ctx); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while starting err = %v, want ErrConflict", err)
	}

	// Allow acquire + bootstatus to complete.
	close(acquireGate)

	waitUntil(t, 3*time.Second, func() bool {
		regMu.Lock()
		defer regMu.Unlock()
		return len(registered) == 1
	}, "target registration")

	regMu.Lock()
	tgt := registered[0]
	regMu.Unlock()
	if tgt.ID() != "argent:lease-abc-123" || tgt.Kind() != target.KindCloud || tgt.Label() != "Argent iPhone 16 Pro" {
		t.Fatalf("registered target = (%q, %q, %q)", tgt.ID(), tgt.Kind(), tgt.Label())
	}

	// Once active, Decorations returns MatchTargetID + Info with ViewerURL.
	decs = p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder != nil {
		t.Fatalf("active Decorations = %+v, want 1 MatchTargetID", decs)
	}
	if decs[0].MatchTargetID != "argent:lease-abc-123" ||
		decs[0].Info.Provider != "argent" ||
		decs[0].Info.SessionID != "lease-abc-123" ||
		decs[0].Info.ViewerURL != "https://viewer.argent.dev/leases/lease-abc-123" {
		t.Fatalf("active decoration = %+v", decs[0])
	}

	// SignOut must refuse with ErrConflict while lease is active.
	if _, err := p.SignOut(ctx); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while active err = %v, want ErrConflict", err)
	}

	// Stop releases the lease and unregisters with "shutDown".
	remaining, err := p.Stop(ctx, "argent:lease-abc-123")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining sessions after Stop = %+v, want empty", remaining)
	}
	regMu.Lock()
	gotUnreg := append([]string(nil), unregistered...)
	regMu.Unlock()
	if !slices.Equal(gotUnreg, []string{"argent:lease-abc-123:shutDown"}) {
		t.Fatalf("unregistered = %v, want [argent:lease-abc-123:shutDown]", gotUnreg)
	}
}

func TestBootFailureReleasesLease(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	var released atomic.Bool
	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
			switch {
			case len(args) >= 2 && args[0] == "cloud" && args[1] == "acquire":
				return []byte(`{"lease_id":"lease-boot-fail","udid":"` + testUDID + `","model":"iPhone 16"}`), nil, nil
			case len(args) >= 3 && args[1] == "simctl" && args[2] == "bootstatus":
				return nil, []byte("simulator failed to boot"), errors.New("exit status 1")
			case slices.Equal(args, []string{"cloud", "release", "lease-boot-fail"}):
				released.Store(true)
				return []byte(`{"ok":true}`), nil, nil
			default:
				return nil, nil, errors.New("unexpected")
			}
		},
	}

	p, err := NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		RunCLI:  cli.run,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 3*time.Second, released.Load, "lease release after bootstatus failure")
}

func TestCrashOrphanCleanupAndStopAll(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	statePath := filepath.Join(t.TempDir(), "argent-state.json")

	// Simulate a crash-leftover active lease persisted on disk.
	saved := []*leaseItem{
		{
			Key: "orphan01",
			Lease: Lease{
				LeaseID: "lease-orphan-999",
				UDID:    testUDID,
				Model:   "iPhone 16",
			},
			Target:    "argent:lease-orphan-999",
			State:     cloud.StateActive,
			StartedAt: time.Now().Add(-10 * time.Minute).UTC(),
		},
	}
	if err := cloud.SaveJSON(statePath, saved); err != nil {
		t.Fatalf("SaveJSON: %v", err)
	}

	var orphanReleased atomic.Bool
	var releaseInFlight atomic.Int32
	var maxConcurrent atomic.Int32
	var acquireCount atomic.Int32
	releaseBarrier := make(chan struct{})
	var barrierOnce sync.Once
	var releasedIDsMu sync.Mutex
	releasedIDs := map[string]bool{}

	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
			if slices.Equal(args, []string{"cloud", "release", "lease-orphan-999"}) {
				orphanReleased.Store(true)
				return []byte(`{"ok":true}`), nil, nil
			}
			if len(args) >= 2 && args[0] == "cloud" && args[1] == "acquire" {
				n := acquireCount.Add(1)
				if n == 1 {
					return []byte(`{"lease_id":"lease-live-1","udid":"` + testUDID + `","model":"iPhone 16"}`), nil, nil
				}
				return []byte(`{"lease_id":"lease-live-2","udid":"` + testUDID2 + `","model":"iPhone 16 Pro"}`), nil, nil
			}
			if len(args) >= 3 && args[1] == "simctl" && args[2] == "bootstatus" {
				return []byte("Booted\n"), nil, nil
			}
			if len(args) == 3 && args[0] == "cloud" && args[1] == "release" {
				cur := releaseInFlight.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur >= 2 {
					barrierOnce.Do(func() { close(releaseBarrier) })
				}
				select {
				case <-releaseBarrier:
				case <-time.After(1 * time.Second):
				}
				releaseInFlight.Add(-1)
				releasedIDsMu.Lock()
				releasedIDs[args[2]] = true
				releasedIDsMu.Unlock()
				return []byte(`{"ok":true}`), nil, nil
			}
			return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
		},
	}

	var regCount atomic.Int32
	var unregMu sync.Mutex
	var unreg []string
	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/fake/argent" },
		StatePath: statePath,
		RunCLI:    cli.run,
		Register:  func(target.Target) { regCount.Add(1) },
		Unregister: func(id, reason string) {
			unregMu.Lock()
			unreg = append(unreg, id+":"+reason)
			unregMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	// Orphan lease from crashed prior run is released automatically.
	waitUntil(t, 3*time.Second, orphanReleased.Load, "orphan release")

	// Start two live leases and verify StopAll releases both concurrently.
	ctx := context.Background()
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "iPhone 16"}); err != nil {
		t.Fatalf("Start 1: %v", err)
	}
	if _, err := p.Start(ctx, cloud.StartRequest{Platform: "ios", Model: "iPhone 16 Pro"}); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool { return regCount.Load() == 2 }, "two active leases")

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p.StopAll(stopCtx)

	if maxConcurrent.Load() < 2 {
		t.Fatalf("StopAll max concurrent releases = %d, want >= 2", maxConcurrent.Load())
	}
	releasedIDsMu.Lock()
	ok1, ok2 := releasedIDs["lease-live-1"], releasedIDs["lease-live-2"]
	releasedIDsMu.Unlock()
	if !ok1 || !ok2 {
		t.Fatalf("released leases = %v, want lease-live-1 and lease-live-2", releasedIDs)
	}
	unregMu.Lock()
	gotUnreg := append([]string(nil), unreg...)
	unregMu.Unlock()
	if len(gotUnreg) < 2 {
		t.Fatalf("unregistered targets = %v, want at least 2", gotUnreg)
	}
}

func TestTargetStreamingAndInputForwarding(t *testing.T) {
	// Real SPS parameter sets from internal/h264/dimensions_test.go (480x1080 portrait and 1080x480 landscape).
	spsPortrait := mustHex(t, "6742c0298d681e0227e59080808083c2211a80")
	spsLandscape := mustHex(t, "6742c0298d680440f7979080808083c2211a80")
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x21, 0xa0}
	pSlice := []byte{0x41, 0x9a, 0x24, 0x6c, 0x01}

	annexB := func(nals ...[]byte) []byte {
		var out []byte
		for _, n := range nals {
			out = append(out, 0, 0, 0, 1)
			out = append(out, n...)
		}
		return out
	}

	mockVS := newMockViewerStream()
	var dialedCfg StreamConfig
	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, env []string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 3 && args[0] == "cloud" && args[1] == "input" {
				return []byte(`{"ok":true}`), nil, nil
			}
			return nil, nil, errors.New("unexpected")
		},
	}

	tgt := &Target{
		lease: Lease{
			LeaseID:   "lease-stream-1",
			UDID:      testUDID,
			Model:     "iPhone 16 Pro",
			OSVersion: "18.2",
			ViewerURL: "https://viewer.argent.dev/s/1",
			StreamURL: "wss://viewer.argent.dev/s/1/stream",
		},
		runCLI: func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
			return cli.run(ctx, "/fake/argent", extraEnv, args...)
		},
		apiKey: func() string { return testAPIKey },
		dialStream: func(_ context.Context, cfg StreamConfig) (ViewerStream, error) {
			dialedCfg = cfg
			return mockVS, nil
		},
	}

	desc, err := tgt.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if desc.OS != "ios" || desc.Transport != "cloud" || desc.Form != "phone" || desc.OSVersion != "18.2" {
		t.Fatalf("Describe = %+v", desc)
	}

	st, err := tgt.Open(context.Background(), target.DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if dialedCfg.LeaseID != "lease-stream-1" || dialedCfg.APIKey != testAPIKey {
		t.Fatalf("StreamConfig = %+v", dialedCfg)
	}
	if rep, ok := st.(target.InputReporter); !ok || !rep.AcceptsInput() {
		t.Fatal("expected stream to implement InputReporter with AcceptsInput() == true")
	}

	// Push portrait SPS+PPS+IDR first, verify Meta updates to 480x1080 before
	// sending the rotated landscape packet.
	mockVS.push(annexB(spsPortrait, pps, idr), 10*time.Millisecond)

	readFrame := func() target.Frame {
		select {
		case f, ok := <-st.Frames():
			if !ok {
				t.Fatal("frame channel closed unexpectedly")
			}
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("timed out reading frame")
			return target.Frame{}
		}
	}

	f1 := readFrame()
	if !f1.Config || f1.Key {
		t.Fatalf("frame 1 = Config:%v Key:%v, want Config:true Key:false", f1.Config, f1.Key)
	}
	if m := st.Meta(); m.Width != 480 || m.Height != 1080 || m.Codec != "h264" {
		t.Fatalf("Meta after portrait SPS = %+v, want 480x1080 h264", m)
	}
	w, h, err := tgt.ScreenSize(context.Background())
	if err != nil || w != 480 || h != 1080 {
		t.Fatalf("ScreenSize = (%d,%d,%v), want (480,1080,nil)", w, h, err)
	}

	f2 := readFrame()
	if f2.Config || !f2.Key {
		t.Fatalf("frame 2 = Config:%v Key:%v, want Config:false Key:true", f2.Config, f2.Key)
	}

	mockVS.push(annexB(pSlice), 26*time.Millisecond)
	f3 := readFrame()
	if f3.Config || f3.Key {
		t.Fatalf("frame 3 = Config:%v Key:%v, want Config:false Key:false", f3.Config, f3.Key)
	}

	mockVS.push(annexB(spsLandscape, pps, idr), 42*time.Millisecond)
	f4 := readFrame()
	if !f4.Config {
		t.Fatalf("frame 4 (rotation config) = Config:%v, want true", f4.Config)
	}
	if m := st.Meta(); m.Width != 1080 || m.Height != 480 {
		t.Fatalf("Meta after landscape SPS = %+v, want 1080x480", m)
	}

	f5 := readFrame()
	if !f5.Key || f5.Config {
		t.Fatalf("frame 5 (rotation IDR) = Config:%v Key:%v, want Config:false Key:true", f5.Config, f5.Key)
	}

	// Verify direct Stream input forwarding (Touch, Scroll, Key, Text, RequestKeyframe).
	if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 7, X: 100, Y: 200, Pressure: 0}); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	if err := st.Scroll(target.Scroll{X: 100, Y: 200, HScroll: 0, VScroll: -2.5}); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if err := st.Key(target.Key{Action: target.KeyDown, Keycode: target.KeycodeHome}); err != nil {
		t.Fatalf("Key: %v", err)
	}
	if err := st.(target.TextTyper).Text("hello"); err != nil {
		t.Fatalf("Text: %v", err)
	}
	if err := st.RequestKeyframe(); err != nil {
		t.Fatalf("RequestKeyframe: %v", err)
	}

	// Verify Target Actuator methods forward through live stream when open.
	ctx := context.Background()
	if err := tgt.Tap(ctx, 50, 60); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := tgt.Swipe(ctx, 10, 20, 110, 220, 200); err != nil {
		t.Fatalf("Swipe: %v", err)
	}
	if err := tgt.TypeText(ctx, "world"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := tgt.PressKey(ctx, target.KeycodeHome); err != nil {
		t.Fatalf("PressKey: %v", err)
	}

	inputs := mockVS.recordedInputs()
	// First event: TouchDown clamped Pressure 0 -> 1.
	if len(inputs) < 10 {
		t.Fatalf("recorded %d input events, want >= 10", len(inputs))
	}
	if inputs[0].Type != "touch" || inputs[0].Action != "down" || inputs[0].Pressure != 1 || inputs[0].X != 100 || inputs[0].Y != 200 {
		t.Fatalf("inputs[0] = %+v", inputs[0])
	}
	if inputs[1].Type != "scroll" || inputs[1].VScroll != -2.5 {
		t.Fatalf("inputs[1] = %+v", inputs[1])
	}
	if inputs[2].Type != "key" || inputs[2].Keycode != target.KeycodeHome {
		t.Fatalf("inputs[2] = %+v", inputs[2])
	}
	if inputs[3].Type != "text" || inputs[3].Text != "hello" {
		t.Fatalf("inputs[3] = %+v", inputs[3])
	}
	if inputs[4].Type != "keyframe" {
		t.Fatalf("inputs[4] = %+v", inputs[4])
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.Err() != nil {
		t.Fatalf("Err after clean Close = %v, want nil", st.Err())
	}

	// Headless Actuator fallback after stream closes: typed text goes via env, NEVER argv.
	secretTyped := "my_secret_password_42"
	if err := tgt.TypeText(ctx, secretTyped); err != nil {
		t.Fatalf("headless TypeText: %v", err)
	}
	calls := cli.snapshot()
	if len(calls) != 1 {
		t.Fatalf("headless CLI calls = %d, want 1", len(calls))
	}
	for _, a := range calls[0].Args {
		if strings.Contains(a, secretTyped) {
			t.Fatalf("typed text leaked into CLI argv: %v", calls[0].Args)
		}
	}
	if got := calls[0].envVal(envInputText); got != secretTyped {
		t.Fatalf("%s env = %q, want %q", envInputText, got, secretTyped)
	}
}

func TestTargetSimctlOperations(t *testing.T) {
	pngBytes := makeTestPNG(t, 390, 844)
	axTreeJSON := `{
		"role": "AXApplication",
		"label": "DemoApp",
		"frame": [0, 0, 390, 844],
		"children": [
			{
				"role": "AXButton",
				"label": "Sign In",
				"id": "signin-btn",
				"frame": [20, 400, 350, 44]
			},
			{
				"role": "AXTextField",
				"subrole": "AXSecureTextField",
				"label": "Password",
				"value": "••••",
				"focused": true,
				"frame": [20, 320, 350, 44]
			},
			{
				"role": "AXCheckBox",
				"subrole": "AXSwitch",
				"label": "Remember Me",
				"value": "1",
				"frame": [20, 260, 100, 32]
			}
		]
	}`

	var returnBadPNG atomic.Bool
	var launchNotInstalled atomic.Bool
	var urlUnhandled atomic.Bool

	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
			switch {
			case slices.Equal(args, []string{"cloud", "simctl", "io", testUDID, "screenshot", "-"}):
				if returnBadPNG.Load() {
					return []byte("not a png error message"), nil, nil
				}
				return pngBytes, nil, nil
			case slices.Equal(args, []string{"cloud", "accessibility", testUDID, "--json"}):
				return []byte(axTreeJSON), nil, nil
			case slices.Equal(args, []string{"cloud", "simctl", "install", testUDID, "/tmp/Demo.app"}):
				return []byte(`{"bundleId":"com.example.demo"}`), nil, nil
			case slices.Equal(args, []string{"cloud", "simctl", "launch", testUDID, "com.example.demo"}):
				if launchNotInstalled.Load() {
					return nil, []byte("FBSOpenApplicationErrorDomain: found nothing to launch"), errors.New("exit status 1")
				}
				return []byte("com.example.demo: 4242\n"), nil, nil
			case len(args) == 5 && args[0] == "cloud" && args[1] == "simctl" && args[2] == "openurl" && args[3] == testUDID:
				if urlUnhandled.Load() {
					return nil, []byte("LSApplicationWorkspaceErrorDomain: no application handles " + args[4]), errors.New("exit status 115")
				}
				return nil, nil, nil
			case slices.Equal(args, []string{"cloud", "simctl", "terminate", testUDID, "com.example.demo"}):
				return nil, nil, nil
			default:
				return nil, []byte("unexpected: " + strings.Join(args, " ")), errors.New("unexpected")
			}
		},
	}

	tgt := &Target{
		lease: Lease{
			LeaseID:   "lease-ops-1",
			UDID:      testUDID,
			Model:     "iPhone 16 Pro",
			OSVersion: "18.2",
			Width:     1170, // 3x scale of 390pt
			Height:    2532, // 3x scale of 844pt
		},
		runCLI: func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
			return cli.run(ctx, "/fake/argent", extraEnv, args...)
		},
		apiKey: func() string { return testAPIKey },
	}

	ctx := context.Background()

	// Screenshot valid PNG.
	gotPNG, err := tgt.Screenshot(ctx)
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.HasPrefix(gotPNG, target.PNGMagic) {
		t.Fatal("Screenshot did not return PNG bytes")
	}

	// Screenshot non-PNG stdout rejected.
	returnBadPNG.Store(true)
	if _, err := tgt.Screenshot(ctx); err == nil {
		t.Fatal("expected error for non-PNG screenshot stdout")
	}
	returnBadPNG.Store(false)

	// Inspect scales points (390x844) -> device pixels (1170x2532, scale=3).
	ui, err := tgt.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if ui.Width != 1170 || ui.Height != 2532 || ui.Scale != 3 {
		t.Fatalf("UI geometry = %dx%d scale=%v, want 1170x2532 scale=3", ui.Width, ui.Height, ui.Scale)
	}
	if ui.Root == nil || len(ui.Root.Children) != 3 {
		t.Fatalf("UI root = %+v", ui.Root)
	}
	btn := ui.Root.Children[0]
	if btn.Class != "Button" || btn.Text != "Sign In" || btn.ID != "signin-btn" || !btn.Clickable {
		t.Fatalf("button node = %+v", btn)
	}
	if btn.Bounds != [4]int{60, 1200, 1110, 1332} || btn.Center != [2]int{585, 1266} {
		t.Fatalf("button bounds=%v center=%v", btn.Bounds, btn.Center)
	}
	pw := ui.Root.Children[1]
	if !pw.Password || !pw.Focused {
		t.Fatalf("password field = %+v, want Password=true Focused=true", pw)
	}
	sw := ui.Root.Children[2]
	if !sw.Checkable || !sw.Checked {
		t.Fatalf("switch node = %+v, want Checkable=true Checked=true", sw)
	}

	// InstallApp.
	instRes, err := tgt.InstallApp(ctx, "/tmp/Demo.app")
	if err != nil {
		t.Fatalf("InstallApp: %v", err)
	}
	if instRes.BundleID != "com.example.demo" {
		t.Fatalf("InstallApp BundleID = %q, want com.example.demo", instRes.BundleID)
	}

	// Launch + PID parse.
	launchRes, err := tgt.Launch(ctx, "com.example.demo", "")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if launchRes.PID != 4242 {
		t.Fatalf("Launch PID = %d, want 4242", launchRes.PID)
	}
	launchNotInstalled.Store(true)
	if _, err := tgt.Launch(ctx, "com.example.demo", ""); !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("Launch not installed err = %v, want ErrAppNotInstalled", err)
	}

	// OpenURL + unhandled mapping + secret URL token redaction.
	if _, err := tgt.OpenURL(ctx, "https://example.com/auth?secret=topsecret"); err != nil {
		t.Fatalf("OpenURL: %v", err)
	}
	urlUnhandled.Store(true)
	_, uerr := tgt.OpenURL(ctx, "myapp://callback?token=do_not_leak")
	if !errors.Is(uerr, target.ErrNoURLHandler) {
		t.Fatalf("OpenURL unhandled err = %v, want ErrNoURLHandler", uerr)
	}
	if strings.Contains(uerr.Error(), "do_not_leak") {
		t.Fatalf("OpenURL error leaked query token: %v", uerr)
	}

	// Terminate.
	if err := tgt.Terminate(ctx, "com.example.demo"); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
}

func TestParseAccessibilityTreeXCTestArray(t *testing.T) {
	raw := `[
		{
			"type": "Application",
			"title": "Settings",
			"frame": {"x": 0, "y": 0, "width": 402, "height": 874},
			"children": [
				{
					"AXRole": "AXCell",
					"AXLabel": "Wi-Fi",
					"AXUniqueId": "wifi-cell",
					"AXEnabled": false,
					"frame": {"x": 16, "y": 100, "width": 370, "height": 44}
				}
			]
		}
	]`
	ui, err := ParseAccessibilityTree([]byte(raw), 1206, 2622)
	if err != nil {
		t.Fatalf("ParseAccessibilityTree: %v", err)
	}
	if ui.Scale != 3 || len(ui.Root.Children) != 1 {
		t.Fatalf("UI = %+v", ui)
	}
	cell := ui.Root.Children[0]
	if cell.Text != "Wi-Fi" || cell.ID != "wifi-cell" || !cell.Clickable || !cell.Disabled {
		t.Fatalf("cell = %+v", cell)
	}
}

func TestInputValidationRejectsUnsafeArgs(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)

	var invoked atomic.Bool
	cli := &fakeCLI{
		handler: func(_ context.Context, _ string, _ []string, _ ...string) ([]byte, []byte, error) {
			invoked.Store(true)
			return nil, nil, errors.New("CLI must not be called for invalid inputs")
		},
	}

	p, err := NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		RunCLI:  cli.run,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	ctx := context.Background()

	// Unsafe Start requests must fail before invoking CLI.
	badStarts := []cloud.StartRequest{
		{Platform: "android"},
		{Platform: "ios", Model: "--inject"},
		{Platform: "ios", Model: "iPhone; rm -rf /"},
		{Platform: "ios", OSVersion: "18.2;id"},
		{Platform: "ios", DeviceID: "not-a-uuid"},
		{Platform: "ios", DeviceID: "--flag"},
		{Platform: "ios", Scope: "../etc/passwd"},
	}
	for _, req := range badStarts {
		if _, err := p.Start(ctx, req); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("Start(%+v) err = %v, want ErrBadRequest", req, err)
		}
	}

	// Unsafe Catalog scope.
	if _, err := p.Catalog(ctx, "--flag"); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("Catalog('--flag') err = %v, want ErrBadRequest", err)
	}

	// Unsafe Target operations must fail before invoking CLI.
	badUDIDTarget := &Target{
		lease: Lease{LeaseID: "lease-1", UDID: "$(whoami)"},
		runCLI: func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
			return cli.run(ctx, "/fake/argent", extraEnv, args...)
		},
	}
	if _, err := badUDIDTarget.Screenshot(ctx); err == nil {
		t.Fatal("Screenshot with unsafe UDID should fail")
	}
	if _, err := badUDIDTarget.Inspect(ctx); err == nil {
		t.Fatal("Inspect with unsafe UDID should fail")
	}

	goodTarget := &Target{
		lease: Lease{LeaseID: "lease-1", UDID: testUDID},
		runCLI: func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
			return cli.run(ctx, "/fake/argent", extraEnv, args...)
		},
	}

	// Bad bundle IDs & activity on Launch.
	for _, badApp := range []string{"", "-flag", "com.example;id", "com..example", "com.example/Main"} {
		if _, err := goodTarget.Launch(ctx, badApp, ""); !errors.Is(err, target.ErrBadLaunchName) {
			t.Fatalf("Launch(%q) err = %v, want ErrBadLaunchName", badApp, err)
		}
	}
	if _, err := goodTarget.Launch(ctx, "com.example.app", ".MainActivity"); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("Launch with activity err = %v, want ErrBadLaunchName", err)
	}

	// Bad paths on InstallApp.
	for _, badPath := range []string{"", "-rf", "/tmp/bad\x00.app", "/tmp/bad\n.app"} {
		if _, err := goodTarget.InstallApp(ctx, badPath); err == nil {
			t.Fatalf("InstallApp(%q) should fail", badPath)
		}
	}

	// Bad URLs on OpenURL.
	for _, badURL := range []string{"", "not-a-url", "https://example.com/a b", "https://example.com/\n"} {
		if _, err := goodTarget.OpenURL(ctx, badURL); !errors.Is(err, target.ErrBadURL) {
			t.Fatalf("OpenURL(%q) err = %v, want ErrBadURL", badURL, err)
		}
	}

	// Lease ID & acquire output validation.
	for _, badLease := range []string{"", "-flag", "lease;rm", "a/../b", "lease id"} {
		if ValidLeaseID(badLease) {
			t.Fatalf("ValidLeaseID(%q) = true, want false", badLease)
		}
	}
	if _, err := parseAcquireOutput([]byte(`{"lease_id":"--evil","udid":"`+testUDID+`"}`), cloud.StartRequest{}); err == nil {
		t.Fatal("parseAcquireOutput should reject evil lease_id")
	}
	if _, err := parseAcquireOutput([]byte(`{"lease_id":"lease-ok","udid":"bad-udid"}`), cloud.StartRequest{}); err == nil {
		t.Fatal("parseAcquireOutput should reject invalid udid")
	}
	if _, err := parseAcquireOutput([]byte(`{"lease_id":"lease-ok","udid":"`+testUDID+`","viewer_url":"javascript:alert(1)"}`), cloud.StartRequest{}); err == nil {
		t.Fatal("parseAcquireOutput should reject javascript: viewer_url")
	}

	if invoked.Load() {
		t.Fatal("CLI was invoked despite invalid input")
	}
}

func TestResolveViewerWSURL(t *testing.T) {
	cases := []struct {
		name      string
		streamURL string
		viewerURL string
		want      string
		wantErr   bool
	}{
		{
			name:      "direct stream URL wins",
			streamURL: "wss://stream.argent.dev/v1/abc",
			viewerURL: "https://viewer.argent.dev/abc",
			want:      "wss://stream.argent.dev/v1/abc",
		},
		{
			name:      "derive wss from https viewer URL",
			viewerURL: "https://viewer.argent.dev/leases/123",
			want:      "wss://viewer.argent.dev/leases/123/stream",
		},
		{
			name:      "derive ws from http root URL",
			viewerURL: "http://viewer.internal:8080",
			want:      "ws://viewer.internal:8080/stream",
		},
		{
			name:    "empty URLs rejected",
			wantErr: true,
		},
		{
			name:      "file scheme rejected",
			streamURL: "file:///etc/passwd",
			wantErr:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveViewerWSURL(tc.streamURL, tc.viewerURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
