package limrun

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex decode: %v", err)
	}
	return b
}

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

// mockIOSConn is a zero-network, thread-safe in-memory IOSConn for unit tests.
type mockIOSConn struct {
	inbound chan mockWSFrame

	mu      sync.Mutex
	written []mockWSFrame
	closed  bool
	closeCh chan struct{}

	// replyFn, when set, answers each written JSON frame. Its result gets the
	// request's id and goes back as a text frame; nil means no reply.
	replyFn func(req map[string]any) map[string]any
}

type mockWSFrame struct {
	typ  WSMessageType
	data []byte
	err  error
}

func newMockIOSConn() *mockIOSConn {
	return &mockIOSConn{
		inbound: make(chan mockWSFrame, 32),
		closeCh: make(chan struct{}),
	}
}

func (c *mockIOSConn) pushBinary(b []byte) {
	c.inbound <- mockWSFrame{typ: WSMessageBinary, data: b}
}

func (c *mockIOSConn) pushText(s string) {
	c.inbound <- mockWSFrame{typ: WSMessageText, data: []byte(s)}
}

func (c *mockIOSConn) Read(ctx context.Context) (WSMessageType, []byte, error) {
	select {
	case f := <-c.inbound:
		if f.err != nil {
			return 0, nil, f.err
		}
		return f.typ, f.data, nil
	case <-c.closeCh:
		return 0, nil, errors.New("connection closed")
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (c *mockIOSConn) Write(_ context.Context, typ WSMessageType, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("write on closed connection")
	}
	c.written = append(c.written, mockWSFrame{typ: typ, data: append([]byte(nil), data...)})
	if c.replyFn != nil && typ == WSMessageText {
		var req map[string]any
		if json.Unmarshal(data, &req) == nil {
			if rep := c.replyFn(req); rep != nil {
				rep["id"] = req["id"]
				b, _ := json.Marshal(rep)
				go func() {
					select {
					case c.inbound <- mockWSFrame{typ: WSMessageText, data: b}:
					case <-c.closeCh:
					}
				}()
			}
		}
	}
	return nil
}

// sdkReplier answers like a healthy instance: every action of a
// performActions batch succeeds, and deviceInfo reports the given geometry.
func sdkReplier(info map[string]any) func(map[string]any) map[string]any {
	return func(req map[string]any) map[string]any {
		switch req["type"] {
		case "performActions":
			acts, _ := req["actions"].([]any)
			res := make([]any, 0, len(acts))
			for _, a := range acts {
				m, _ := a.(map[string]any)
				res = append(res, map[string]any{"type": m["type"]})
			}
			return map[string]any{"type": "performActionsResult", "results": res}
		case "deviceInfo":
			rep := map[string]any{"type": "deviceInfoResult"}
			for k, v := range info {
				rep[k] = v
			}
			return rep
		}
		return nil
	}
}

// actionTypes lists the action types of every performActions frame, in order.
func (c *mockIOSConn) actionTypes(t *testing.T) [][]string {
	t.Helper()
	var out [][]string
	for _, m := range c.writtenJSON(t) {
		if m["type"] != "performActions" {
			continue
		}
		var types []string
		acts, _ := m["actions"].([]any)
		for _, a := range acts {
			am, _ := a.(map[string]any)
			types = append(types, fmt.Sprint(am["type"]))
		}
		out = append(out, types)
	}
	return out
}

func (c *mockIOSConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closeCh)
	}
	c.mu.Unlock()
	return nil
}

func (c *mockIOSConn) writtenJSON(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]map[string]any, 0, len(c.written))
	for _, f := range c.written {
		var m map[string]any
		if err := json.Unmarshal(f.data, &m); err != nil {
			t.Fatalf("unmarshal written frame %q: %v", string(f.data), err)
		}
		out = append(out, m)
	}
	return out
}

func TestMetaAndCatalog(t *testing.T) {
	p, err := NewProvider(Config{
		FindCLI: func() string { return "" },
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	meta := p.Meta()
	if meta.ID != "limrun" || meta.Label != "Limrun" || meta.Kind != cloud.KindHybrid {
		t.Fatalf("Meta = %+v", meta)
	}
	if !slices.Equal(meta.Platforms, []string{"android", "ios"}) {
		t.Fatalf("Platforms = %v", meta.Platforms)
	}
	if !slices.Equal(meta.AuthModes, []cloud.AuthMode{cloud.AuthAPIKey, cloud.AuthCLI}) {
		t.Fatalf("AuthModes = %v", meta.AuthModes)
	}
	if !meta.SupportsAdopt {
		t.Fatalf("SupportsAdopt = false, want true")
	}

	// lim 0.78 has no `catalog` command, so the catalog is static and the CLI
	// is never consulted, signed in or not.
	var calls atomic.Int32
	pCLI, err := NewProvider(Config{
		FindCLI: func() string { return "/usr/local/bin/lim" },
		RunCLI: func(context.Context, []string, ...string) ([]byte, error) {
			calls.Add(1)
			return nil, errors.New("catalog must not call the CLI")
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	for _, prov := range []*Provider{p, pCLI} {
		cat, err := prov.Catalog(context.Background(), "")
		if err != nil {
			t.Fatalf("Catalog: %v", err)
		}
		if got, want := len(cat.Platforms["android"]), len(androidOSVersions)*len(androidModels); got != want || want != 12 {
			t.Fatalf("android catalog = %d entries, want %d (4 OS x 3 models)", got, want)
		}
		if got, want := len(cat.Platforms["ios"]), len(iosOSVersions)*len(iosModels); got != want || want != 32 {
			t.Fatalf("ios catalog = %d entries, want %d (4 OS x 8 models)", got, want)
		}
		if len(cat.Models) != 44 {
			t.Fatalf("flat catalog = %d entries, want 44", len(cat.Models))
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("Catalog ran the CLI %d times", n)
	}
}

func TestAuthEnvPrecedenceCredStoreAndRedaction(t *testing.T) {
	t.Setenv("LIM_API_KEY", "")
	t.Setenv("LIMRUN_API_KEY", "")

	dir := t.TempDir()
	credPath := filepath.Join(dir, "cloud-creds.json")
	cs, err := cloud.NewCredStore(credPath)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}

	var (
		mu         sync.Mutex
		cliLogged  = true
		logoutCnt  int
		seenKeyEnv []string
		traces     []map[string]any
	)

	p, err := NewProvider(Config{
		FindCLI: func() string { return "/usr/local/bin/lim" },
		Creds:   cs,
		Trace: func(ev map[string]any) {
			mu.Lock()
			traces = append(traces, ev)
			mu.Unlock()
		},
		RunCLI: func(_ context.Context, env []string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			k := extractEnvValue(env, "LIM_API_KEY")
			if k != "" {
				seenKeyEnv = append(seenKeyEnv, k)
			}
			if len(args) > 0 && args[0] == "whoami" {
				if k == "bad-secret-999" {
					return nil, fmt.Errorf("unauthorized for LIM_API_KEY=%s at https://api.limrun.dev/v1?token=%s", k, k)
				}
				if k != "" {
					return []byte(`{"authenticated":true,"email":"key@limrun.dev","org":"LimrunOrg"}`), nil
				}
				if cliLogged {
					return []byte(`{"authenticated":true,"email":"cli@limrun.dev","org":"CLIOrg"}`), nil
				}
				return []byte(`{"authenticated":false}`), nil
			}
			if len(args) > 0 && args[0] == "logout" {
				cliLogged = false
				logoutCnt++
				return []byte(`{}`), nil
			}
			return nil, fmt.Errorf("unexpected cli call %v", args)
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	// 1. CLI auth works when no API key is configured.
	acct := p.Account(context.Background())
	if !acct.CLIInstalled || !acct.SignedIn || acct.AuthMethod != "cli" || acct.Email != "cli@limrun.dev" {
		t.Fatalf("Account(cli) = %+v", acct)
	}

	// 2. Rejected API key fails and NEVER leaks secret or URL in error message.
	_, _, err = p.SignIn(context.Background(), cloud.SignInRequest{APIKey: "bad-secret-999"})
	if err == nil {
		t.Fatal("expected SignIn failure for bad key")
	}
	if strings.Contains(err.Error(), "bad-secret-999") || strings.Contains(err.Error(), "https://api.limrun.dev") {
		t.Fatalf("SignIn error leaked secret/url: %q", err.Error())
	}

	// 3. Valid API key is stored in 0600 CredStore and never echoed in Account or traces.
	secretKey := "lim_live_stored_secret_abc123"
	status, acct, err := p.SignIn(context.Background(), cloud.SignInRequest{APIKey: secretKey})
	if err != nil {
		t.Fatalf("SignIn(valid): %v", err)
	}
	if status != http.StatusOK || !acct.SignedIn || acct.AuthMethod != "apiKey" || acct.Email != "key@limrun.dev" {
		t.Fatalf("SignIn(valid) = (%d, %+v)", status, acct)
	}
	fi, err := os.Stat(credPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cred store stat = (%v, %o)", err, fi.Mode().Perm())
	}
	acctBytes, _ := json.Marshal(acct)
	if strings.Contains(string(acctBytes), secretKey) {
		t.Fatalf("AccountStatus leaked API key: %s", string(acctBytes))
	}
	mu.Lock()
	traceBytes, _ := json.Marshal(traces)
	mu.Unlock()
	if strings.Contains(string(traceBytes), secretKey) {
		t.Fatalf("Trace leaked API key: %s", string(traceBytes))
	}

	// 4. LIMRUN_API_KEY env takes precedence over stored key.
	envKey := "lim_live_env_override_xyz789"
	t.Setenv("LIMRUN_API_KEY", envKey)
	gotKey, gotSrc := p.resolveAPIKey()
	if gotKey != envKey || gotSrc != "env" {
		t.Fatalf("resolveAPIKey = (%q, %q), want env precedence", gotKey, gotSrc)
	}
	acctEnv := p.Account(context.Background())
	if acctEnv.AuthMethod != "env" || !acctEnv.SignedIn {
		t.Fatalf("Account(env) = %+v", acctEnv)
	}
	t.Setenv("LIM_API_KEY", "")
	t.Setenv("LIMRUN_API_KEY", "")

	// 5. SignOut refuses with ErrConflict while an owned session is active.
	p.mu.Lock()
	p.items = append(p.items, &persistedItem{Key: "k1", SessionID: "and-1", Platform: "android", State: cloud.StateActive})
	p.mu.Unlock()
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut with active session err = %v, want ErrConflict", err)
	}

	// Clear active session; SignOut clears stored creds and runs lim logout.
	p.mu.Lock()
	p.items = nil
	p.mu.Unlock()
	acctOut, err := p.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acctOut.SignedIn {
		t.Fatalf("after SignOut SignedIn = true, want false: %+v", acctOut)
	}
	if _, ok := cs.Get("limrun"); ok {
		t.Fatal("expected CredStore entry deleted")
	}
	mu.Lock()
	if logoutCnt != 1 {
		t.Fatalf("lim logout count = %d, want 1", logoutCnt)
	}
	mu.Unlock()

	// 6. SignIn with empty APIKey when signed out reports CLI flow cleanly.
	status, acctCLI, err := p.SignIn(context.Background(), cloud.SignInRequest{})
	if err != nil {
		t.Fatalf("SignIn(cli flow): %v", err)
	}
	if status != http.StatusAccepted || !acctCLI.CLIInstalled || acctCLI.SignedIn {
		t.Fatalf("SignIn(cli flow) = (%d, %+v)", status, acctCLI)
	}
}

func TestAndroidADBTunnelStartDecorateReconnectAndStop(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun-state.json")
	createGate := make(chan struct{})

	var (
		mu            sync.Mutex
		connectCalls  int
		tunnelClosed  int
		deletedIDs    []string
		unregistered  []string
		gotCreate     []string
		presentStatus atomic.Value
	)
	presentStatus.Store("device")

	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/usr/local/bin/lim" },
		StatePath: statePath,
		Presence:  func(string) string { return presentStatus.Load().(string) },
		Unregister: func(id, reason string) {
			mu.Lock()
			unregistered = append(unregistered, id+":"+reason)
			mu.Unlock()
		},
		RunCLI: strictRun(t, func(ctx context.Context, _ []string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "android" && args[1] == "create" {
				mu.Lock()
				gotCreate = append([]string(nil), args...)
				mu.Unlock()
				select {
				case <-createGate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return []byte(`{"metadata":{"id":"and_42"},"status":{"state":"ready"}}`), nil
			}
			if len(args) >= 3 && args[0] == "android" && args[1] == "delete" {
				mu.Lock()
				deletedIDs = append(deletedIDs, args[2])
				mu.Unlock()
				return []byte(`{"deleted":true}`), nil
			}
			return nil, fmt.Errorf("unexpected cli %v", args)
		}),
		StartTunnel: func(_ context.Context, _ []string, instanceID string) (string, func() error, error) {
			if instanceID != "and_42" {
				return "", nil, fmt.Errorf("unexpected instanceID %q", instanceID)
			}
			mu.Lock()
			connectCalls++
			port := 5554 + connectCalls
			mu.Unlock()
			return fmt.Sprintf("localhost:%d", port), func() error {
				mu.Lock()
				tunnelClosed++
				mu.Unlock()
				return nil
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := p.Start(context.Background(), cloud.StartRequest{
		Platform:  "android",
		Model:     "phone",
		OSVersion: "15",
		API:       35,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// While starting, Decorations emits an emulator placeholder row.
	decs := p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil {
		t.Fatalf("starting decorations = %+v", decs)
	}
	ph := decs[0].Placeholder
	if ph.ID != "limrun-starting:"+resp.Key || ph.Kind != "emulator" || ph.OS != "android" || ph.State != cloud.StateStarting {
		t.Fatalf("placeholder = %+v", ph)
	}

	// Unblock create -> transitions to active with ADB serial localhost:5555.
	close(createGate)
	waitFor(t, "android active", func() bool {
		ss, _ := p.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive && ss[0].Target == "localhost:5555"
	})

	decs = p.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "localhost:5555" || decs[0].Info.Provider != "limrun" || decs[0].Info.SessionID != "and_42" {
		t.Fatalf("active decorations = %+v", decs)
	}

	// Simulate ADB tunnel drop -> Watch tick reconnects to localhost:5556.
	p.mu.Lock()
	p.items[0].ActiveAt = time.Now().Add(-time.Minute)
	p.mu.Unlock()
	presentStatus.Store("missing")
	p.tick(context.Background())

	waitFor(t, "android reconnect", func() bool {
		ss, _ := p.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].Target == "localhost:5556"
	})

	// Stop closes tunnel, unregisters serial, and deletes instance.
	ss, err := p.Stop(context.Background(), resp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(ss) != 0 {
		t.Fatalf("sessions after Stop = %+v, want empty", ss)
	}

	mu.Lock()
	defer mu.Unlock()
	// L2: the API level never reaches the CLI; the OS major version does.
	if want := []string{"android", "create", "--json", "--no-open", "--no-connect", "--model", "phone", "--os-version", "15"}; !slices.Equal(gotCreate, want) {
		t.Fatalf("create argv = %v, want %v", gotCreate, want)
	}
	if connectCalls != 2 {
		t.Fatalf("connectCalls = %d, want 2", connectCalls)
	}
	if tunnelClosed != 2 {
		t.Fatalf("tunnelClosed = %d, want 2", tunnelClosed)
	}
	if !slices.Equal(deletedIDs, []string{"and_42"}) {
		t.Fatalf("deletedIDs = %v, want [and_42]", deletedIDs)
	}
	if !slices.Contains(unregistered, "localhost:5556:shutDown") {
		t.Fatalf("unregistered = %v, want localhost:5556:shutDown", unregistered)
	}
}

func TestIOSCustomTargetLifecycleStreamAndOperations(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun-ios-state.json")
	createGate := make(chan struct{})
	pngBytes := makeTestPNG(t)
	mockConn := newMockIOSConn()
	// The device is 393x852 points; the stream below is 480x1080 pixels, so
	// the two axes scale by different factors (1.2214 and 1.2676).
	mockConn.replyFn = sdkReplier(map[string]any{
		"screenWidth": 393, "screenHeight": 852,
		"displayWidth": 393, "displayHeight": 852, "orientation": "portrait",
	})

	var (
		mu           sync.Mutex
		registered   []target.Target
		unregistered []string
		deletedIDs   []string
		gotCreate    []string
		cliCalls     [][]string
		dialEndpoint string
		dialToken    string
	)

	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/usr/local/bin/lim" },
		StatePath: statePath,
		Register: func(tgt target.Target) {
			mu.Lock()
			registered = append(registered, tgt)
			mu.Unlock()
		},
		Unregister: func(id, reason string) {
			mu.Lock()
			unregistered = append(unregistered, id+":"+reason)
			mu.Unlock()
		},
		DialIOSStream: func(_ context.Context, endpoint, token string) (IOSConn, error) {
			mu.Lock()
			dialEndpoint = endpoint
			dialToken = token
			mu.Unlock()
			return mockConn, nil
		},
		RunCLI: strictRun(t, func(ctx context.Context, _ []string, args ...string) ([]byte, error) {
			mu.Lock()
			cliCalls = append(cliCalls, append([]string(nil), args...))
			mu.Unlock()
			if len(args) >= 2 && args[0] == "ios" {
				switch args[1] {
				case "create":
					mu.Lock()
					gotCreate = append([]string(nil), args...)
					mu.Unlock()
					select {
					case <-createGate:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					// The nested shape of the SDK's InstanceInfo.
					return []byte(`{
						"metadata": {"id": "ios_99"},
						"width": 480, "height": 1080,
						"status": {
							"state": "ready",
							"token": "tok_secret_ios_99",
							"apiUrl": "https://ios-99.limrun.app"
						}
					}`), nil
				case "delete":
					mu.Lock()
					deletedIDs = append(deletedIDs, args[2])
					mu.Unlock()
					return []byte(`{"deleted":true}`), nil
				case "screenshot":
					// Raw PNG bytes on stdout; nothing is written to the path.
					return pngBytes, nil
				case "ax":
					return []byte(`{
						"width": 393,
						"height": 852,
						"scale": 3,
						"root": {
							"type": "XCUIElementTypeApplication",
							"label": "DemoApp",
							"frame": {"x": 0, "y": 0, "width": 393, "height": 852},
							"children": [
								{
									"type": "XCUIElementTypeButton",
									"AXUniqueId": "login_btn",
									"AXLabel": "Sign In",
									"enabled": true,
									"frame": {"x": 20, "y": 400, "width": 353, "height": 48}
								},
								{
									"type": "XCUIElementTypeSecureTextField",
									"identifier": "pass_field",
									"label": "Password",
									"focused": true,
									"frame": {"x": 20, "y": 300, "width": 353, "height": 44}
								}
							]
						}
					}`), nil
				case "install":
					return []byte(`{"bundleId":"com.example.demo","output":"installed"}`), nil
				case "launch-app":
					if len(args) >= 3 && args[2] == "com.example.missing" {
						return nil, errors.New("app com.example.missing is not installed")
					}
					return []byte(`{"pid":4321}`), nil
				}
			}
			return nil, fmt.Errorf("unexpected cli %v", args)
		}),
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := p.Start(context.Background(), cloud.StartRequest{
		Platform:  "ios",
		Model:     "iphone-16-pro-max",
		OSVersion: "26",
	})
	if err != nil {
		t.Fatalf("Start iOS: %v", err)
	}

	// Placeholder decoration uses Kind "cloud" for iOS.
	decs := p.Decorations()
	if len(decs) != 1 || decs[0].Placeholder == nil || decs[0].Placeholder.Kind != "cloud" || decs[0].Placeholder.ID != "limrun-starting:"+resp.Key {
		t.Fatalf("iOS starting decorations = %+v", decs)
	}

	close(createGate)
	waitFor(t, "ios registered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(registered) == 1
	})

	mu.Lock()
	tgt := registered[0]
	// L3: the create line is exactly the real one, with no positional
	// (the optional [XCODEID] is the Xcode build to install).
	if want := []string{"ios", "create", "--json", "--no-open", "--model", "iphone-16-pro-max", "--os-version", "26"}; !slices.Equal(gotCreate, want) {
		t.Fatalf("create argv = %v, want %v", gotCreate, want)
	}
	mu.Unlock()
	iosTgt, ok := tgt.(*IOSTarget)
	if !ok {
		t.Fatalf("registered target type = %T, want *IOSTarget", tgt)
	}
	if iosTgt.ID() != "limrun:ios_99" || iosTgt.Kind() != target.KindCloud || iosTgt.Label() != "Limrun iphone-16-pro-max" {
		t.Fatalf("IOSTarget identity = (%q, %q, %q)", iosTgt.ID(), iosTgt.Kind(), iosTgt.Label())
	}

	// Active decoration matches target ID.
	decs = p.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "limrun:ios_99" || decs[0].Info.SessionID != "ios_99" {
		t.Fatalf("iOS active decorations = %+v", decs)
	}

	// Ensure state file does NOT persist the iOS auth token.
	stateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if strings.Contains(string(stateBytes), "tok_secret_ios_99") {
		t.Fatalf("state file leaked iOS stream token!")
	}

	// Describe.
	desc, err := iosTgt.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if desc.OS != "ios" || desc.Transport != "cloud" || desc.OSVersion != "26" || desc.Form != "phone" {
		t.Fatalf("Describe = %+v", desc)
	}

	// Open the control stream.
	st, err := iosTgt.Open(context.Background(), target.Options{MaxSize: 1080, MaxFPS: 60, BitRate: 4_000_000})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	mu.Lock()
	// L7: <status.apiUrl>/signaling, and the token as given (the query
	// parameter is added by DialWSConn, not here).
	if dialEndpoint != "wss://ios-99.limrun.app/signaling" || dialToken != "tok_secret_ios_99" {
		t.Fatalf("dial args = (%q, %q)", dialEndpoint, dialToken)
	}
	mu.Unlock()
	// Open asks the instance for its size in points, once.
	waitFor(t, "point size learned", func() bool {
		iosTgt.mu.Lock()
		defer iosTgt.mu.Unlock()
		return iosTgt.havePointsLocked()
	})

	// Feed H.264 Annex B frames:
	// 1. SPS (480x1080) + PPS config-only packet
	// 2. IDR keyframe
	// 3. Non-IDR delta slice
	// 4. Combined SPS+PPS+IDR packet (should emit Config then Key)
	startCode := []byte{0x00, 0x00, 0x00, 0x01}
	sps := mustHex(t, "6742c0298d681e0227e59080808083c2211a80")
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x10}
	delta := []byte{0x41, 0x9a, 0x22, 0x11}

	configPkt := append(append(append([]byte(nil), startCode...), sps...), append(startCode, pps...)...)
	idrPkt := append(append([]byte(nil), startCode...), idr...)
	deltaPkt := append(append([]byte(nil), startCode...), delta...)
	combinedPkt := append(append([]byte(nil), configPkt...), idrPkt...)

	mockConn.pushBinary(configPkt)
	mockConn.pushBinary(idrPkt)
	mockConn.pushBinary(deltaPkt)
	mockConn.pushBinary(combinedPkt)

	readFrame := func() target.Frame {
		t.Helper()
		select {
		case f, ok := <-st.Frames():
			if !ok {
				t.Fatal("frames channel closed early")
			}
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for frame")
			return target.Frame{}
		}
	}

	f1 := readFrame()
	if !f1.Config || f1.Key {
		t.Fatalf("f1 = {Config:%v Key:%v}, want Config=true Key=false", f1.Config, f1.Key)
	}
	// SPS updated stream Meta dimensions to 480x1080.
	if m := st.Meta(); m.Width != 480 || m.Height != 1080 || m.Codec != "h264" {
		t.Fatalf("Meta after SPS = %+v, want 480x1080 h264", m)
	}
	// ScreenSize is native pixels from the create response. It matches the
	// stream's size here only because the fake device streams at native size.
	w, h, err := iosTgt.ScreenSize(context.Background())
	if err != nil || w != 480 || h != 1080 {
		t.Fatalf("ScreenSize = (%d, %d, %v), want 480x1080", w, h, err)
	}

	f2 := readFrame()
	if f2.Config || !f2.Key {
		t.Fatalf("f2 = {Config:%v Key:%v}, want Config=false Key=true", f2.Config, f2.Key)
	}
	f3 := readFrame()
	if f3.Config || f3.Key {
		t.Fatalf("f3 = {Config:%v Key:%v}, want delta frame", f3.Config, f3.Key)
	}
	f4a := readFrame()
	f4b := readFrame()
	if !f4a.Config || f4a.Key || f4b.Config || !f4b.Key {
		t.Fatalf("combined split = f4a{Config:%v Key:%v} f4b{Config:%v Key:%v}", f4a.Config, f4a.Key, f4b.Config, f4b.Key)
	}

	// Stream input controls (Touch, Scroll, Key, Text, RequestKeyframe).
	if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: 100, Y: 200}); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 0, X: 100, Y: 200}); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	if err := st.Scroll(target.Scroll{X: 100, Y: 200, HScroll: 0, VScroll: -1}); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	if err := st.Key(target.Key{Action: target.KeyDown, Keycode: target.KeycodeHome, Mods: target.ModMeta}); err != nil {
		t.Fatalf("Key: %v", err)
	}
	if err := st.Key(target.Key{Action: target.KeyDown, Keycode: 9999}); !errors.Is(err, target.ErrNoControl) {
		t.Fatalf("unsupported Key err = %v, want ErrNoControl", err)
	}
	typer, ok := st.(target.TextTyper)
	if !ok {
		t.Fatal("stream does not implement target.TextTyper")
	}
	if err := typer.Text("hello world"); err != nil {
		t.Fatalf("Text: %v", err)
	}
	if err := st.RequestKeyframe(); err != nil {
		t.Fatalf("RequestKeyframe: %v", err)
	}

	// Actuator calls while the stream is open travel over the same socket.
	if err := iosTgt.Tap(context.Background(), 50, 60); err != nil {
		t.Fatalf("Tap: %v", err)
	}
	if err := iosTgt.Swipe(context.Background(), 10, 20, 30, 40, 250); err != nil {
		t.Fatalf("Swipe: %v", err)
	}
	if err := iosTgt.TypeText(context.Background(), "abc"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := iosTgt.PressKey(context.Background(), target.KeycodeHome); err != nil {
		t.Fatalf("PressKey: %v", err)
	}

	// L8: every frame is {type, id, ...}; input is performActions; no
	// invented message types (stream.start, touch, tap, swipe, key, text).
	msgs := mockConn.writtenJSON(t)
	seen := map[string]bool{}
	for i, m := range msgs {
		id, _ := m["id"].(string)
		if id == "" || seen[id] {
			t.Fatalf("frame %d has a missing or repeated id: %v", i, m)
		}
		seen[id] = true
		if m["type"] != "performActions" && m["type"] != "deviceInfo" {
			t.Fatalf("frame %d type = %v, want performActions or deviceInfo", i, m["type"])
		}
	}
	if len(msgs) == 0 || msgs[0]["type"] != "deviceInfo" {
		t.Fatalf("first frame = %v, want deviceInfo (nothing starts a stream)", msgs)
	}
	wantActs := [][]string{
		{"touchDown"}, // pointer 1 is ignored; pointer 0 goes through
		{"scroll"},
		{"buttonDown"},
		{"typeText"},
		{"tap"},
		{"touchDown", "wait", "touchMove", "wait", "touchMove", "wait", "touchMove", "wait", "touchMove", "touchUp"},
		{"typeText"},
		{"buttonDown", "buttonUp"},
	}
	if got := mockConn.actionTypes(t); !reflect.DeepEqual(got, wantActs) {
		t.Fatalf("action batches = %v, want %v", got, wantActs)
	}
	// Non-uniform scaling on the wire: 100 px of 480 over 393 pt, 200 px of
	// 1080 over 852 pt.
	first := msgs[1]["actions"].([]any)[0].(map[string]any)
	if x, y := first["x"].(float64), first["y"].(float64); math.Abs(x-81.88) > 0.02 || math.Abs(y-157.78) > 0.02 {
		t.Fatalf("touchDown at (%v, %v), want about (81.88, 157.78)", x, y)
	}
	// The tap carries pixels plus the pixel space they are in.
	var tapAct map[string]any
	for _, m := range msgs {
		if acts, _ := m["actions"].([]any); len(acts) == 1 {
			if a := acts[0].(map[string]any); a["type"] == "tap" {
				tapAct = a
			}
		}
	}
	if tapAct == nil || tapAct["x"] != float64(50) || tapAct["y"] != float64(60) || tapAct["screenWidth"] != float64(480) || tapAct["screenHeight"] != float64(1080) {
		t.Fatalf("tap action = %v, want x=50 y=60 screenWidth=480 screenHeight=1080", tapAct)
	}

	// Clean Close closes Frames() and leaves Err() == nil.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for range st.Frames() {
	}
	if err := st.Err(); err != nil {
		t.Fatalf("Err after clean Close = %v, want nil", err)
	}

	// Screenshot returns valid PNG.
	shot, err := iosTgt.Screenshot(context.Background())
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.HasPrefix(shot, target.PNGMagic) {
		t.Fatalf("Screenshot missing PNG magic")
	}

	// Inspect parses the accessibility tree into *target.UI, in stream pixels.
	ui, err := iosTgt.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	// 480x1080 px over 393x852 pt: x scales by 1.2214, y by 1.2676. A single
	// factor would put the y of the button off by 3% (about 14 px).
	if ui.Width != 480 || ui.Height != 1080 || ui.Root == nil {
		t.Fatalf("Inspect UI header = %+v", ui)
	}
	if len(ui.Root.Children) != 2 {
		t.Fatalf("Inspect children = %d, want 2", len(ui.Root.Children))
	}
	btn := ui.Root.Children[0]
	if btn.Class != "Button" || btn.ID != "login_btn" || btn.Text != "Sign In" || !btn.Clickable || btn.Bounds != [4]int{24, 507, 456, 568} || btn.Center != [2]int{240, 537} {
		t.Fatalf("button node = %+v", btn)
	}
	pass := ui.Root.Children[1]
	if pass.Class != "SecureTextField" || !pass.Password || !pass.Focused {
		t.Fatalf("password node = %+v", pass)
	}

	// InstallApp.
	instRes, err := iosTgt.InstallApp(context.Background(), "/tmp/demo.ipa")
	if err != nil {
		t.Fatalf("InstallApp: %v", err)
	}
	if instRes.BundleID != "com.example.demo" {
		t.Fatalf("InstallApp = %+v", instRes)
	}

	// CheckLaunch & Launch.
	if err := iosTgt.CheckLaunch("bad bundle", ""); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("CheckLaunch bad bundle err = %v", err)
	}
	if err := iosTgt.CheckLaunch("com.example.demo", ".MainActivity"); !errors.Is(err, target.ErrBadLaunchName) {
		t.Fatalf("CheckLaunch activity err = %v", err)
	}
	if _, err := iosTgt.Launch(context.Background(), "com.example.missing", ""); !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("Launch missing app err = %v, want ErrAppNotInstalled", err)
	}
	lres, err := iosTgt.Launch(context.Background(), "com.example.demo", "")
	if err != nil || lres.PID != 4321 {
		t.Fatalf("Launch = (%+v, %v), want PID 4321", lres, err)
	}

	// Stop unregisters target and deletes instance via CLI.
	ss, err := p.Stop(context.Background(), "limrun:ios_99")
	if err != nil {
		t.Fatalf("Stop iOS: %v", err)
	}
	if len(ss) != 0 {
		t.Fatalf("sessions after Stop = %+v, want empty", ss)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(deletedIDs, []string{"ios_99"}) {
		t.Fatalf("deletedIDs = %v, want [ios_99]", deletedIDs)
	}
	if !slices.Equal(unregistered, []string{"limrun:ios_99:shutDown"}) {
		t.Fatalf("unregistered = %v, want [limrun:ios_99:shutDown]", unregistered)
	}
	_ = cliCalls
}

func TestOrphanCleanupOnReloadAndStopAllOnExit(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "limrun-orphans.json")

	// Pre-seed crash-leftover state: one Android orphan, one iOS orphan, and one
	// adopted session that must NOT be deleted.
	if err := cloud.SaveJSON(statePath, []*persistedItem{
		{Key: "orp1", SessionID: "and_orphan_1", Platform: "android", State: cloud.StateActive},
		{Key: "orp2", SessionID: "ios_orphan_2", Platform: "ios", State: cloud.StateStarting},
		{Key: "adp1", SessionID: "ios_adopted_3", Platform: "ios", State: cloud.StateActive, Adopted: true},
	}); err != nil {
		t.Fatalf("SaveJSON: %v", err)
	}

	var (
		mu      sync.Mutex
		deleted []string
	)
	p, err := NewProvider(Config{
		FindCLI:   func() string { return "/usr/local/bin/lim" },
		StatePath: statePath,
		RunCLI: strictRun(t, func(_ context.Context, _ []string, args ...string) ([]byte, error) {
			if len(args) >= 3 && args[1] == "delete" {
				mu.Lock()
				deleted = append(deleted, args[0]+":"+args[2])
				mu.Unlock()
				return []byte(`{"deleted":true}`), nil
			}
			if len(args) >= 2 && args[1] == "create" {
				if args[0] == "android" {
					return []byte(`{"metadata":{"id":"and_live_1"},"status":{"state":"ready"}}`), nil
				}
				return []byte(`{"metadata":{"id":"ios_live_2"},"status":{"state":"ready","token":"tok_live_2","apiUrl":"https://ios-live-2.limrun.app"}}`), nil
			}
			return nil, fmt.Errorf("unexpected cli %v", args)
		}),
		StartTunnel: func(_ context.Context, _ []string, _ string) (string, func() error, error) {
			return "localhost:5560", func() error { return nil }, nil
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	waitFor(t, "both orphans reaped", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(deleted, "android:and_orphan_1") && slices.Contains(deleted, "ios:ios_orphan_2")
	})

	mu.Lock()
	if slices.Contains(deleted, "ios:ios_adopted_3") {
		t.Fatalf("adopted session was unexpectedly deleted: %v", deleted)
	}
	deleted = nil
	mu.Unlock()

	// Start both an Android and an iOS owned session, plus track an adopted one.
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "android", Model: "phone", OSVersion: "15"}); err != nil {
		t.Fatalf("Start android: %v", err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iphone", OSVersion: "18"}); err != nil {
		t.Fatalf("Start ios: %v", err)
	}
	waitFor(t, "both live sessions active", func() bool {
		ss, _ := p.Sessions(context.Background(), false)
		active := 0
		for _, s := range ss {
			if s.State == cloud.StateActive {
				active++
			}
		}
		return active == 2
	})

	p.mu.Lock()
	p.items = append(p.items, &persistedItem{
		Key:       "ext1",
		SessionID: "ios_external_9",
		Platform:  "ios",
		State:     cloud.StateActive,
		Adopted:   true,
	})
	p.mu.Unlock()

	// StopAll deletes both owned sessions concurrently and skips the adopted one.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.StopAll(ctx)

	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(deleted, "android:and_live_1") || !slices.Contains(deleted, "ios:ios_live_2") {
		t.Fatalf("StopAll deleted = %v, want both owned sessions", deleted)
	}
	if slices.Contains(deleted, "ios:ios_external_9") {
		t.Fatalf("StopAll deleted adopted session: %v", deleted)
	}
}
