package browserstack

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

type recordedCall struct {
	op       string // "start" or "run"
	bin      string
	args     []string
	extraEnv []string
}

// fakeProcess is a subprocess whose output the test writes and whose exit the
// test (or Stop) controls.
type fakeProcess struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	exitCh   chan error
	stopOnce sync.Once
	stopped  bool
	mu       sync.Mutex
	onStop   func()
}

func newFakeProcess() *fakeProcess {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeProcess{
		stdoutR: outR,
		stdoutW: outW,
		stderrR: errR,
		stderrW: errW,
		exitCh:  make(chan error, 1),
	}
}

func (p *fakeProcess) Stdout() io.Reader { return p.stdoutR }
func (p *fakeProcess) Stderr() io.Reader { return p.stderrR }

func (p *fakeProcess) Wait() error { return <-p.exitCh }

func (p *fakeProcess) Stop() error {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopped = true
		hook := p.onStop
		p.mu.Unlock()
		if hook != nil {
			hook()
		}
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		select {
		case p.exitCh <- nil:
		default:
		}
	})
	return nil
}

func (p *fakeProcess) wasStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

func (p *fakeProcess) finish(err error) {
	_ = p.stdoutW.Close()
	_ = p.stderrW.Close()
	select {
	case p.exitCh <- err:
	default:
	}
}

// fakeRunner is a scriptable CLIRunner for the tests that do not need the
// grammar-enforcing fakeCLI.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	onStart func(ctx context.Context, bin string, args []string, extraEnv []string) (Process, error)
	onRun   func(ctx context.Context, bin string, args []string, extraEnv []string) ([]byte, []byte, error)
}

func (r *fakeRunner) Start(ctx context.Context, bin string, args []string, extraEnv []string) (Process, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{op: "start", bin: bin, args: slices.Clone(args), extraEnv: slices.Clone(extraEnv)})
	fn := r.onStart
	r.mu.Unlock()
	if fn == nil {
		return nil, errors.New("unexpected Start call")
	}
	return fn(ctx, bin, args, extraEnv)
}

func (r *fakeRunner) Run(ctx context.Context, bin string, args []string, extraEnv []string) ([]byte, []byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{op: "run", bin: bin, args: slices.Clone(args), extraEnv: slices.Clone(extraEnv)})
	fn := r.onRun
	r.mu.Unlock()
	if fn == nil {
		return nil, nil, nil
	}
	return fn(ctx, bin, args, extraEnv)
}

func newTestCredStore(t *testing.T) (*cloud.CredStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloud-credentials.json")
	cs, err := cloud.NewCredStore(path)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	return cs, path
}

func emptyEnv(string) string { return "" }

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func assertNoSecretLeak(t *testing.T, label, text, secret, username string) {
	t.Helper()
	if secret != "" && strings.Contains(text, secret) {
		t.Fatalf("%s leaked raw accessKey: %q", label, text)
	}
	if username != "" && secret != "" {
		b64 := base64.StdEncoding.EncodeToString([]byte(username + ":" + secret))
		if strings.Contains(text, b64) {
			t.Fatalf("%s leaked basic-auth token: %q", label, text)
		}
	}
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
