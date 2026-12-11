package browserstack

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

func newRegDriver(runner *fakeRunner) *Driver {
	d := NewDriver(Config{
		FindCLI: func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:  mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:  runner,
	})
	d.sessionIDGrace = 15 * time.Millisecond
	return d
}

// recorderCtx returns a ctx whose reservation recorder appends to the slice
// the returned func reads.
func recorderCtx(ctx context.Context) (context.Context, func() []cloud.TunnelReservation) {
	var mu sync.Mutex
	var got []cloud.TunnelReservation
	ctx = cloud.WithReservationRecorder(ctx, func(r cloud.TunnelReservation) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r)
		return nil
	})
	return ctx, func() []cloud.TunnelReservation {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// Fix 1: the driver implements ADBTunnelPreflight with typed errors.
func TestPreflightTypedErrors(t *testing.T) {
	var _ cloud.ADBTunnelPreflight = (*Driver)(nil)
	creds := map[string]string{EnvUsername: "u", EnvAccessKey: "k"}
	cli := func() string { return "/usr/local/bin/device-tunnel" }
	cases := []struct {
		name string
		d    *Driver
		req  cloud.StartRequest
		want error
	}{
		{"cli missing", NewDriver(Config{FindCLI: func() string { return "" }, Getenv: mapEnv(creds)}), cloud.StartRequest{Model: "Pixel 8"}, cloud.ErrNotInstalled},
		{"no credentials", NewDriver(Config{FindCLI: cli, Getenv: emptyEnv}), cloud.StartRequest{Model: "Pixel 8"}, cloud.ErrNotSignedIn},
		{"ios platform", NewDriver(Config{FindCLI: cli, Getenv: mapEnv(creds)}), cloud.StartRequest{Platform: "ios", Model: "iPhone 15"}, cloud.ErrBadRequest},
		{"no selector", NewDriver(Config{FindCLI: cli, Getenv: mapEnv(creds)}), cloud.StartRequest{}, cloud.ErrBadRequest},
		{"flag-shaped model", NewDriver(Config{FindCLI: cli, Getenv: mapEnv(creds)}), cloud.StartRequest{Model: "--x"}, cloud.ErrBadRequest},
		{"ok model", NewDriver(Config{FindCLI: cli, Getenv: mapEnv(creds)}), cloud.StartRequest{Model: "Pixel 8"}, nil},
		{"ok android + device id", NewDriver(Config{FindCLI: cli, Getenv: mapEnv(creds)}), cloud.StartRequest{Platform: "android", DeviceID: "udid-1"}, nil},
	}
	for _, tc := range cases {
		err := tc.d.Preflight(context.Background(), tc.req)
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: Preflight = %v, want nil", tc.name, err)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: Preflight = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// Fix 1 through the manager: Start refuses synchronously and starts nothing.
func TestManagerStartRefusesBeforeReserve(t *testing.T) {
	runner := &fakeRunner{}
	m, err := NewProvider(Config{
		StatePath: filepath.Join(t.TempDir(), "bs.json"),
		FindCLI:   func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:    emptyEnv,
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	_, err = m.Start(context.Background(), cloud.StartRequest{Model: "Pixel 8"})
	if !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Start = %v, want ErrNotSignedIn", err)
	}
	if n := len(runner.snapshotCalls()); n != 0 {
		t.Fatalf("runner calls = %d, want 0", n)
	}

	// A refusal only Preflight can make: credentials are present, so Reserve
	// would not fail synchronously. No row may exist afterwards.
	m2, err := NewProvider(Config{
		StatePath: filepath.Join(t.TempDir(), "bs2.json"),
		FindCLI:   func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:    mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := m2.Start(context.Background(), cloud.StartRequest{Platform: "ios", Model: "iPhone 15"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("ios Start = %v, want ErrBadRequest", err)
	}
	if ss, _ := m2.Sessions(context.Background(), false); len(ss) != 0 {
		t.Fatalf("rejected Start left rows: %+v", ss)
	}
	if n := len(runner.snapshotCalls()); n != 0 {
		t.Fatalf("runner calls after rejected Start = %d, want 0", n)
	}
}

// Fix 2: stop never takes --serial.
func TestStopArgsUseDeviceTunnelFlags(t *testing.T) {
	cases := []struct {
		name string
		res  cloud.TunnelReservation
		want []string
	}{
		{"real id", cloud.TunnelReservation{SessionID: "bs-1", Model: "Pixel 8", Metadata: map[string]string{metaKeySerial: "localhost:1"}},
			[]string{"stop", "--session-id", "bs-1"}},
		{"synthetic with device id", cloud.TunnelReservation{SessionID: syntheticPrefix + "a", Model: "Pixel 8", Metadata: map[string]string{
			metaKeySyntheticSessionID: "true", metaKeyDeviceID: "udid-1", metaKeySerial: "localhost:1"}},
			[]string{"stop", "--device-id", "udid-1"}},
		{"synthetic with model", cloud.TunnelReservation{SessionID: syntheticPrefix + "a", Model: "Pixel 8", Metadata: map[string]string{
			metaKeySyntheticSessionID: "true", metaKeySerial: "localhost:1"}},
			[]string{"stop", "--device-name", "Pixel 8"}},
	}
	for _, tc := range cases {
		got := stopArgs(tc.res)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: stopArgs = %v, want %v", tc.name, got, tc.want)
		}
		if slices.Contains(got, "--serial") {
			t.Errorf("%s: stopArgs contains --serial", tc.name)
		}
	}
	if got := stopArgs(cloud.TunnelReservation{SessionID: syntheticPrefix + "a", Metadata: map[string]string{metaKeySyntheticSessionID: "true"}}); got != nil {
		t.Errorf("stopArgs with no id/model = %v, want nil", got)
	}
}

func TestReleaseRunsStopWithSessionID(t *testing.T) {
	var gotArgs []string
	runner := &fakeRunner{onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
		gotArgs = slices.Clone(args)
		return nil, nil, nil
	}}
	d := newRegDriver(runner)
	if err := d.Release(context.Background(), cloud.TunnelReservation{SessionID: "bs-77", Model: "Pixel 8"}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !slices.Equal(gotArgs, []string{"stop", "--session-id", "bs-77"}) {
		t.Fatalf("stop args = %v", gotArgs)
	}
}

// Fix 3: the session ID is recorded as soon as it is parsed, and a start that
// fails afterwards returns it.
func TestFailedStartAfterSessionIDIsRecordedAndReturned(t *testing.T) {
	runner := &fakeRunner{onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
		p := newFakeProcess()
		go func() {
			// Session ID, then silence: no serial ever appears.
			_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-early-1\n")
		}()
		return p, nil
	}}
	d := newRegDriver(runner)
	d.tunnelStartTimeout = 150 * time.Millisecond
	ctx, recorded := recorderCtx(context.Background())

	res, err := d.Reserve(ctx, cloud.StartRequest{Model: "Pixel 8"})
	if err == nil {
		t.Fatal("Reserve succeeded, want timeout error")
	}
	if res.SessionID != "bs-early-1" {
		t.Fatalf("returned reservation SessionID = %q, want bs-early-1", res.SessionID)
	}
	got := recorded()
	if len(got) == 0 || got[0].SessionID != "bs-early-1" {
		t.Fatalf("recorded = %+v, want bs-early-1 first", got)
	}
	if got[0].Model != "Pixel 8" {
		t.Fatalf("recorded reservation Model = %q, want Pixel 8", got[0].Model)
	}
}

func TestFailedStartCLIExitKeepsSessionID(t *testing.T) {
	runner := &fakeRunner{onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
		p := newFakeProcess()
		go func() {
			_, _ = io.WriteString(p.stdoutW, "Session ID: bs-exit-1\nError: lost connection\n")
			p.finish(errors.New("exit status 1"))
		}()
		return p, nil
	}}
	d := newRegDriver(runner)
	ctx, recorded := recorderCtx(context.Background())
	res, err := d.Reserve(ctx, cloud.StartRequest{Model: "Pixel 8"})
	if err == nil {
		t.Fatal("Reserve succeeded, want error")
	}
	if res.SessionID != "bs-exit-1" {
		t.Fatalf("SessionID = %q, want bs-exit-1", res.SessionID)
	}
	if got := recorded(); len(got) == 0 || got[0].SessionID != "bs-exit-1" {
		t.Fatalf("recorded = %+v", got)
	}
}

func TestFailedStartCancelledKeepsSessionID(t *testing.T) {
	runner := &fakeRunner{onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
		p := newFakeProcess()
		go func() { _, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-cancel-1\n") }()
		return p, nil
	}}
	d := newRegDriver(runner)
	ctx, cancel := context.WithCancel(context.Background())
	ctx, recorded := recorderCtx(ctx)
	go func() {
		for len(recorded()) == 0 {
			time.Sleep(2 * time.Millisecond)
		}
		cancel()
	}()
	res, err := d.Reserve(ctx, cloud.StartRequest{Model: "Pixel 8"})
	if err == nil {
		t.Fatal("Reserve succeeded after cancel")
	}
	if res.SessionID != "bs-cancel-1" {
		t.Fatalf("SessionID = %q, want bs-cancel-1", res.SessionID)
	}
}

// Fix 3 through the manager: the failed start's session is stopped remotely.
func TestManagerReleasesSessionOfFailedStart(t *testing.T) {
	var mu sync.Mutex
	var stops [][]string
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			p := newFakeProcess()
			go func() {
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-mgr-1\nError: lost connection\n")
				p.finish(errors.New("exit status 1"))
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			mu.Lock()
			stops = append(stops, slices.Clone(args))
			mu.Unlock()
			return nil, nil, nil
		},
	}
	m, err := NewProvider(Config{
		StatePath: filepath.Join(t.TempDir(), "bs.json"),
		FindCLI:   func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:    mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := m.Start(context.Background(), cloud.StartRequest{Model: "Pixel 8"}); err != nil {
		// Start may return the row immediately; failure surfaces async.
		t.Logf("Start: %v", err)
	}
	waitFor(t, "stop of bs-mgr-1", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range stops {
			if slices.Equal(a, []string{"stop", "--session-id", "bs-mgr-1"}) {
				return true
			}
		}
		return false
	})
}

// Fix 4: Reconnect that creates a new session returns it as a replacement
// with its own serial and metadata, recorded before the call returns.
func TestReconnectReturnsReplacementReservation(t *testing.T) {
	n := 0
	runner := &fakeRunner{onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
		n++
		p := newFakeProcess()
		id, port := "bs-A", "15601"
		if n > 1 {
			id, port = "bs-B", "15602"
		}
		go func() {
			_, _ = io.WriteString(p.stdoutW, "Tunnel ID: "+id+"\nConnected on 127.0.0.1:"+port+"\n")
		}()
		return p, nil
	}}
	d := newRegDriver(runner)
	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8", DeviceID: "udid-1"})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if res.SessionID != "bs-A" || res.Metadata[metaKeySerial] != "localhost:15601" {
		t.Fatalf("res = %+v", res)
	}
	h1, err := d.Connect(context.Background(), res)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = h1.Close()

	ctx, recorded := recorderCtx(context.Background())
	h2, repl, err := d.Reconnect(ctx, res)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	defer h2.Close()
	if repl == nil {
		t.Fatal("replacement = nil, want bs-B")
	}
	if repl.SessionID != "bs-B" {
		t.Fatalf("replacement SessionID = %q", repl.SessionID)
	}
	if repl.Metadata[metaKeySerial] != "localhost:15602" || h2.Serial != "localhost:15602" {
		t.Fatalf("replacement serial = %q, handle serial = %q, want localhost:15602", repl.Metadata[metaKeySerial], h2.Serial)
	}
	if repl.Metadata[metaKeyDeviceID] != "udid-1" || repl.Model != "Pixel 8" {
		t.Fatalf("replacement metadata not carried: %+v", repl)
	}
	if got := recorded(); len(got) == 0 || got[0].SessionID != "bs-B" {
		t.Fatalf("recorded = %+v, want bs-B first", got)
	}
}

// Fix 4 through the real manager: when the tunnel drops and Reconnect creates
// B, A is released independently by session ID and B is the live session.
func TestManagerReleasesOldSessionOnReconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the manager's 5s watch tick")
	}
	var mu sync.Mutex
	var stops [][]string
	starts := 0
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			mu.Lock()
			starts++
			cur := starts
			mu.Unlock()
			p := newFakeProcess()
			id, port := "bs-A", "15711"
			if cur > 1 {
				id, port = "bs-B", "15712"
			}
			go func() {
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: "+id+"\nConnected on 127.0.0.1:"+port+"\n")
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			mu.Lock()
			stops = append(stops, slices.Clone(args))
			mu.Unlock()
			return nil, nil, nil
		},
	}
	var offset atomic.Int64
	base := time.Now()
	var dropped atomic.Bool
	m, err := NewProvider(Config{
		StatePath: filepath.Join(t.TempDir(), "bs.json"),
		FindCLI:   func() string { return "/usr/local/bin/device-tunnel" },
		Getenv:    mapEnv(map[string]string{EnvUsername: "u", EnvAccessKey: "k"}),
		Runner:    runner,
		Now:       func() time.Time { return base.Add(time.Duration(offset.Load())) },
		Presence: func(id string) string {
			if id == "localhost:15711" && dropped.Load() {
				return "missing"
			}
			return "device"
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := m.Start(context.Background(), cloud.StartRequest{Model: "Pixel 8"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "session A active", func() bool {
		ss, _ := m.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive && ss[0].Target == "localhost:15711"
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Watch(ctx)
	offset.Store(int64(time.Minute))
	dropped.Store(true)

	deadline := time.Now().Add(15 * time.Second)
	for {
		ss, _ := m.Sessions(context.Background(), false)
		if len(ss) == 1 && ss[0].Target == "localhost:15712" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reconnect to localhost:15712; sessions = %+v", ss)
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitFor(t, "stop of bs-A", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(stops, func(a []string) bool {
			return slices.Equal(a, []string{"stop", "--session-id", "bs-A"})
		})
	})
	mu.Lock()
	for _, a := range stops {
		if slices.Contains(a, "bs-B") {
			t.Errorf("replacement bs-B was stopped: %v", a)
		}
	}
	mu.Unlock()

	// Stopping the row releases B, the live session.
	ss, _ := m.Sessions(context.Background(), false)
	if _, err := m.Stop(context.Background(), ss[0].Key); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(stops, func(a []string) bool { return slices.Equal(a, []string{"stop", "--session-id", "bs-B"}) }) {
		t.Fatalf("stops = %v, want a stop of bs-B after Stop", stops)
	}
}

// Fix 4: a reconnect that fails after the new session printed returns it so
// the manager can release it.
func TestReconnectFailureReturnsPartialReplacement(t *testing.T) {
	n := 0
	runner := &fakeRunner{onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
		n++
		p := newFakeProcess()
		first := n == 1
		go func() {
			if first {
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-A\nConnected on 127.0.0.1:15621\n")
				return
			}
			_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-B\n")
		}()
		return p, nil
	}}
	d := newRegDriver(runner)
	d.tunnelStartTimeout = 100 * time.Millisecond
	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8"})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := d.Connect(context.Background(), res)
	_ = h.Close()
	ctx, recorded := recorderCtx(context.Background())
	_, repl, err := d.Reconnect(ctx, res)
	if err == nil {
		t.Fatal("Reconnect succeeded, want error")
	}
	if repl == nil || repl.SessionID != "bs-B" {
		t.Fatalf("partial replacement = %+v, want bs-B", repl)
	}
	if got := recorded(); len(got) == 0 || got[0].SessionID != "bs-B" {
		t.Fatalf("recorded = %+v", got)
	}
}

// Fix 4: a reconnect for a synthetic session frees the device first, and the
// later release of the old reservation does not stop the replacement.
func TestReconnectSyntheticStopsDeviceOnceAndSupersedes(t *testing.T) {
	var mu sync.Mutex
	var stops [][]string
	n := 0
	runner := &fakeRunner{
		onStart: func(_ context.Context, _ string, _ []string, _ []string) (Process, error) {
			mu.Lock()
			n++
			cur := n
			mu.Unlock()
			p := newFakeProcess()
			go func() {
				if cur == 1 {
					_, _ = io.WriteString(p.stdoutW, "ADB forwarded to localhost:15631\n")
					return
				}
				_, _ = io.WriteString(p.stdoutW, "Tunnel ID: bs-real-2\nADB forwarded to localhost:15632\n")
			}()
			return p, nil
		},
		onRun: func(_ context.Context, _ string, args []string, _ []string) ([]byte, []byte, error) {
			mu.Lock()
			stops = append(stops, slices.Clone(args))
			mu.Unlock()
			return nil, nil, nil
		},
	}
	d := newRegDriver(runner)
	res, err := d.Reserve(context.Background(), cloud.StartRequest{Model: "Pixel 8"})
	if err != nil || !isSyntheticReservation(res) {
		t.Fatalf("Reserve = %+v, %v; want synthetic", res, err)
	}
	h, _ := d.Connect(context.Background(), res)
	_ = h.Close()
	h2, repl, err := d.Reconnect(context.Background(), res)
	if err != nil || repl == nil {
		t.Fatalf("Reconnect = %+v, %v", repl, err)
	}
	defer h2.Close()
	if err := d.Release(context.Background(), res); err != nil {
		t.Fatalf("Release old: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stops) != 1 || !slices.Equal(stops[0], []string{"stop", "--device-name", "Pixel 8"}) {
		t.Fatalf("stops = %v, want exactly one device stop before the replacement", stops)
	}
}

// Fix 5: only an explicit session/tunnel not-found or already-ended message
// counts as already stopped.
func TestAlreadyStoppedMatching(t *testing.T) {
	notStopped := []string{
		"error: configuration file not found",
		"device-tunnel: command not found",
		"device-tunnel not found",
		"error: no session id provided",
		"error: file not found: /etc/hosts",
		"error: device not found",
		"error: invalid access key",
		"network is unreachable",
		"error: unknown option '--session-id'",
		"error: session token has expired",
		"error: session token not found",
		"error: tunnel binary not found",
		"error: session config not found",
		"error: 401 unauthorized: session expired, please log in",
	}
	for _, s := range notStopped {
		if isAlreadyStoppedText(strings.ToLower(s), "abc123") {
			t.Errorf("isAlreadyStoppedText(%q) = true, want false", s)
		}
	}
	stopped := []string{
		"error: session abc123 not found",
		"error: tunnel not found",
		"error: no active tunnel",
		"error: no such session",
		"session has ended",
		"tunnel is already closed",
		"session abc123 was already terminated",
		"tunnel 'abc123' not found",
	}
	for _, s := range stopped {
		if !isAlreadyStoppedText(strings.ToLower(s), "abc123") {
			t.Errorf("isAlreadyStoppedText(%q) = false, want true", s)
		}
	}
}

func TestReleaseUnrelatedCLIFailureIsRetried(t *testing.T) {
	runner := &fakeRunner{onRun: func(context.Context, string, []string, []string) ([]byte, []byte, error) {
		return nil, []byte("Error: configuration file not found"), errors.New("exit status 1")
	}}
	d := newRegDriver(runner)
	err := d.Release(context.Background(), cloud.TunnelReservation{SessionID: "bs-9", Model: "Pixel 8"})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("Release = %v, want ErrUpstream so the release is retried", err)
	}
}
