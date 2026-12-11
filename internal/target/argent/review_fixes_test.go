package argent

import (
	"context"
	"errors"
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

func writeExe(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Discovery order: argent-cloud, then argent, then sim-remote.
func TestFindCLIPrefersArgentCloud(t *testing.T) {
	dir := t.TempDir()
	simRemote := writeExe(t, dir, "sim-remote")
	t.Setenv("PATH", dir)
	t.Setenv("HOME", t.TempDir())
	if got := FindCLI(""); got != simRemote {
		t.Fatalf("sim-remote only = %q", got)
	}
	argentBin := writeExe(t, dir, "argent")
	if got := FindCLI(""); got != argentBin {
		t.Fatalf("argent + sim-remote = %q, want %q", got, argentBin)
	}
	cloudBin := writeExe(t, dir, "argent-cloud")
	if got := FindCLI(""); got != cloudBin {
		t.Fatalf("argent-cloud present = %q, want %q", got, cloudBin)
	}
}

func TestEnvCredsLegacyFallbackAndPrecedence(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvAPIKeyLegacy, "")
	if got := envCreds(); got.APIKey != "" {
		t.Fatalf("empty env = %+v", got)
	}
	t.Setenv(EnvAPIKeyLegacy, "ak_legacy_key_1234567890")
	if got := envCreds(); got.APIKey != "ak_legacy_key_1234567890" {
		t.Fatalf("SIM_REMOTE_API_KEY fallback = %+v", got)
	}
	t.Setenv(EnvAPIKey, "ak_new_key_1234567890")
	if got := envCreds(); got.APIKey != "ak_new_key_1234567890" {
		t.Fatalf("ARGENT_CLOUD_API_KEY must win = %+v", got)
	}
}

func TestRedactsBothKeyVariables(t *testing.T) {
	out := redactSecrets("failed ARGENT_CLOUD_API_KEY=abc123 SIM_REMOTE_API_KEY=def456")
	if strings.Contains(out, "abc123") || strings.Contains(out, "def456") {
		t.Fatalf("key leaked: %q", out)
	}
}

func TestChildEnvCarriesBothKeyVariables(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvAPIKeyLegacy, testAPIKey) // resolved through the legacy fallback
	var seen []string
	p, err := NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		RunCLI: func(_ context.Context, _ string, env []string, _ ...string) ([]byte, []byte, error) {
			seen = env
			return nil, nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = p.execCLI(context.Background(), nil)
	c := cliCall{Env: seen}
	if c.envVal(EnvAPIKey) != testAPIKey || c.envVal(EnvAPIKeyLegacy) != testAPIKey {
		t.Fatalf("env = %v", seen)
	}
}

// A start that races an API key change is refused instead of admitted under
// the old key, and the key change is refused while a start is in flight.
func TestStartRefusedWhileAccountChanges(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	p := newHardeningProvider(t, "", &fakeCLI{})
	if err := p.beginAccountChange("conflict", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("Start during account change = %v, want ErrBusy", err)
	}
	if err := p.beginAccountChange("conflict", false); !errors.Is(err, cloud.ErrBusy) {
		t.Fatalf("second change = %v, want ErrBusy", err)
	}
	p.endAccountChange()
	if err := p.beginAccountChange("conflict", false); err != nil {
		t.Fatalf("change after end = %v", err)
	}
	p.endAccountChange()
}

func TestSignOutBlockedWhileStarting(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	gate := make(chan struct{})
	cli := &fakeCLI{handler: func(ctx context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if isAcquire(args) {
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
		return nil, nil, errors.New("cancelled")
	}}
	p := newHardeningProvider(t, "", cli)
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SignOut(context.Background()); !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("SignOut while Starting = %v, want ErrConflict", err)
	}
	close(gate)
	p.StopAll(context.Background())
}

// A lease_id survives a body that fails the rest of decoding, so the start
// can release it.
func TestAcquireKeepsLeaseIDWhenFieldsDoNotDecode(t *testing.T) {
	for name, raw := range map[string]string{
		"width as string": `{"lease_id":"lease-typed","udid":"` + testUDID + `","width":"wide"}`,
		"id alias":        `{"leaseId":"lease-typed","udid":"` + testUDID + `","height":[1]}`,
	} {
		lease, err := parseAcquireOutput([]byte(raw), cloud.StartRequest{Platform: "ios"})
		if err == nil {
			t.Fatalf("%s: want an error", name)
		}
		if lease.LeaseID != "lease-typed" {
			t.Fatalf("%s: lease ID dropped: %+v", name, lease)
		}
	}
	if lease, err := parseAcquireOutput([]byte(`{"udid":"x"}`), cloud.StartRequest{Platform: "ios"}); err == nil || lease.LeaseID != "" {
		t.Fatalf("no ID: lease %+v err %v", lease, err)
	}
}

func TestAcquireWithUndecodableFieldsReleasesLease(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	var released atomic.Bool
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-typed","udid":"` + testUDID + `","width":"wide"}`), nil, nil
		case isRelease(args):
			released.Store(args[2] == "lease-typed")
			return []byte(`{}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	}}
	p := newHardeningProvider(t, filepath.Join(t.TempDir(), "s.json"), cli)
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, released.Load, "release of the lease with undecodable fields")
}

// A Stop that lands between the Active transition and Register must not
// leave a registered target behind. The fake manager is a live set: Register
// adds, Unregister removes. The Stop's own unregister happens before Register
// returns (so it removes nothing), then Register adds the target; only the
// provider's recheck after Register can empty the set again.
func TestStopDuringRegisterUnregistersTarget(t *testing.T) {
	t.Setenv(EnvAPIKey, testAPIKey)
	var (
		p    *Provider
		mu   sync.Mutex
		live = map[string]bool{}
		done = make(chan struct{})
	)
	cli := &fakeCLI{handler: func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			return []byte(`{"lease_id":"lease-race","udid":"` + testUDID + `"}`), nil, nil
		}
		return []byte(`{}`), nil, nil
	}}
	var err error
	p, err = NewProvider(Config{
		FindCLI: func() string { return "/fake/argent" },
		RunCLI:  cli.run,
		Register: func(tg target.Target) {
			// The stop (and its unregister) completes before this returns.
			if _, serr := p.Stop(context.Background(), tg.ID()); serr != nil {
				t.Errorf("Stop: %v", serr)
			}
			mu.Lock()
			live[tg.ID()] = true
			mu.Unlock()
			close(done)
		},
		Unregister: func(id, _ string) {
			mu.Lock()
			delete(live, id)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("target was never registered")
	}
	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(live) == 0
	}, "registered target of a stopped lease to be unregistered")
}

// ---- stream ----

func annexB(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

func openTestStream(t *testing.T) (*Target, target.Stream, *mockViewerStream) {
	t.Helper()
	mock := newMockViewerStream()
	tgt := &Target{
		lease: Lease{LeaseID: "lease-s", UDID: testUDID},
		dialStream: func(context.Context, StreamConfig) (ViewerStream, error) {
			return mock, nil
		},
		apiKey: func() string { return testAPIKey },
	}
	st, err := tgt.Open(context.Background(), target.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return tgt, st, mock
}

func readFrame(t *testing.T, st target.Stream) (target.Frame, bool) {
	t.Helper()
	select {
	case f, ok := <-st.Frames():
		return f, ok
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading frame")
	}
	return target.Frame{}, false
}

var (
	testSPS   = mustHexNoT("6742c0298d681e0227e59080808083c2211a80")
	testPPS   = []byte{0x68, 0xce, 0x3c, 0x80}
	testIDR   = []byte{0x65, 0x88, 0x84, 0x21, 0xa0}
	testSlice = []byte{0x41, 0x9a, 0x24, 0x6c, 0x01}
	testAUD   = []byte{0x09, 0x10}
	testSEI   = []byte{0x06, 0x05, 0x01, 0x00, 0x80}
)

func mustHexNoT(s string) []byte {
	b := make([]byte, len(s)/2)
	for i := range b {
		var v byte
		for _, c := range s[2*i : 2*i+2] {
			v <<= 4
			switch {
			case c >= '0' && c <= '9':
				v |= byte(c - '0')
			default:
				v |= byte(c-'a') + 10
			}
		}
		b[i] = v
	}
	return b
}

// SPS and PPS arriving in separate packets still produce one [SPS][PPS]
// Config, right before the IDR, and never an SPS-only Config.
func TestStreamCombinesSeparateSPSAndPPS(t *testing.T) {
	_, st, mock := openTestStream(t)
	defer st.Close()
	mock.push(annexB(testSPS), time.Millisecond)
	mock.push(annexB(testPPS), 2*time.Millisecond)
	mock.push(annexB(testIDR), 3*time.Millisecond)
	f1, _ := readFrame(t, st)
	if !f1.Config || f1.Key {
		t.Fatalf("first frame = Config:%v Key:%v, want a Config", f1.Config, f1.Key)
	}
	if want := annexB(testSPS, testPPS); string(f1.Data) != string(want) {
		t.Fatalf("Config = %x, want %x", f1.Data, want)
	}
	f2, _ := readFrame(t, st)
	if f2.Config || !f2.Key {
		t.Fatalf("second frame = Config:%v Key:%v, want the IDR", f2.Config, f2.Key)
	}
	if m := st.Meta(); m.Width != 480 || m.Height != 1080 {
		t.Fatalf("Meta = %+v", m)
	}
}

// Packets with no VCL NAL (AUD, SEI, parameter sets alone) are not samples.
func TestStreamDropsNonPictureAccessUnits(t *testing.T) {
	_, st, mock := openTestStream(t)
	defer st.Close()
	mock.push(annexB(testAUD), time.Millisecond)
	mock.push(annexB(testSEI), 2*time.Millisecond)
	mock.push(annexB(testSPS, testPPS), 3*time.Millisecond)
	mock.push(annexB(testAUD, testSEI, testIDR), 4*time.Millisecond)
	f, _ := readFrame(t, st)
	if !f.Config {
		t.Fatalf("first frame = %+v, want the Config for the IDR", f)
	}
	f, _ = readFrame(t, st)
	if !f.Key || f.Config {
		t.Fatalf("second frame = %+v, want the IDR", f)
	}
	mock.push(annexB(testSlice), 5*time.Millisecond)
	f, _ = readFrame(t, st)
	if f.Key || f.Config || len(f.Data) == 0 {
		t.Fatalf("third frame = %+v, want the P slice", f)
	}
}

// A remote EOF removes the dead stream from the target, so input falls back
// to the CLI instead of going to a closed stream.
func TestStreamEOFDetachesFromTarget(t *testing.T) {
	tgt, st, mock := openTestStream(t)
	if tgt.liveStream() == nil {
		t.Fatal("stream not attached after Open")
	}
	close(mock.packets) // remote EOF
	if _, ok := readFrame(t, st); ok {
		t.Fatal("expected the frame channel to close")
	}
	waitUntil(t, 2*time.Second, func() bool { return tgt.liveStream() == nil }, "detach after EOF")
}

// Close returns while the reader is still blocked in a read.
func TestStreamCloseDoesNotWaitOnReader(t *testing.T) {
	block := make(chan struct{})
	vs := &blockingViewerStream{release: block}
	tgt := &Target{
		lease:      Lease{LeaseID: "lease-b", UDID: testUDID},
		dialStream: func(context.Context, StreamConfig) (ViewerStream, error) { return vs, nil },
		apiKey:     func() string { return testAPIKey },
	}
	st, err := tgt.Open(context.Background(), target.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = st.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on the reader")
	}
	if tgt.liveStream() != nil {
		t.Fatal("closed stream is still attached")
	}
	close(block)
}

type blockingViewerStream struct{ release chan struct{} }

func (b *blockingViewerStream) ReadPacket(context.Context) ([]byte, time.Duration, error) {
	<-b.release // ignores ctx, like a read stuck in the network stack
	return nil, 0, errors.New("released")
}
func (b *blockingViewerStream) SendInput(context.Context, InputEvent) error { return nil }
func (b *blockingViewerStream) Close() error                                { return nil }

// An adaptive relaunch opens the new stream while the old one still serves
// viewers; Open must not close it.
func TestOpenKeepsPreviousStreamForRelaunch(t *testing.T) {
	var n int
	var mu sync.Mutex
	mocks := []*mockViewerStream{newMockViewerStream(), newMockViewerStream(), newMockViewerStream(), newMockViewerStream()}
	tgt := &Target{
		lease: Lease{LeaseID: "lease-r", UDID: testUDID},
		dialStream: func(context.Context, StreamConfig) (ViewerStream, error) {
			mu.Lock()
			defer mu.Unlock()
			m := mocks[n]
			n++
			return m, nil
		},
		apiKey: func() string { return testAPIKey },
	}
	first, err := tgt.Open(context.Background(), target.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	second, err := tgt.Open(context.Background(), target.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	mocks[0].mu.Lock()
	closed := mocks[0].closed
	mocks[0].mu.Unlock()
	if closed {
		t.Fatal("Open closed the previous stream")
	}
	if err := first.Touch(target.Touch{Action: target.TouchDown, PointerID: 1, X: 1, Y: 1}); err != nil {
		t.Fatalf("previous stream unusable after relaunch Open: %v", err)
	}
	if tgt.liveStream() != second.(*argentStream) {
		t.Fatal("input should follow the newest stream")
	}
	// The session closes the old stream after the swap.
	_ = first.Close()
	if tgt.liveStream() != second.(*argentStream) {
		t.Fatal("closing the old stream detached the new one")
	}
	_ = second.Close()
	if _, err := tgt.Open(context.Background(), target.DefaultOptions()); err != nil {
		t.Fatalf("Open before release = %v", err)
	}
	tgt.closeAllStreams()
	if _, err := tgt.Open(context.Background(), target.DefaultOptions()); err == nil {
		t.Fatal("Open after the device was released should fail")
	}
}

// ---- swipe ----

func TestSwipePacesMovesOverDuration(t *testing.T) {
	_, st, mock := openTestStream(t)
	defer st.Close()
	tgt := st.(*argentStream).owner
	start := time.Now()
	if err := tgt.Swipe(context.Background(), 10, 20, 110, 220, 400); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 350*time.Millisecond {
		t.Fatalf("swipe took %v, want about 400ms", el)
	}
	ins := mock.recordedInputs()
	if len(ins) < 3 || ins[0].Action != "down" || ins[len(ins)-1].Action != "up" {
		t.Fatalf("inputs = %+v", ins)
	}
	if !slices.ContainsFunc(ins, func(e InputEvent) bool { return e.Action == "move" }) {
		t.Fatalf("no move events: %+v", ins)
	}
}

func TestSwipeCancelledByContext(t *testing.T) {
	_, st, mock := openTestStream(t)
	defer st.Close()
	tgt := st.(*argentStream).owner
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := tgt.Swipe(ctx, 10, 20, 110, 220, 5000)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Swipe = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancelled swipe kept running")
	}
	ins := mock.recordedInputs()
	if last := ins[len(ins)-1]; last.Action != "cancel" {
		t.Fatalf("last input = %+v, want a touch cancel", last)
	}
}
