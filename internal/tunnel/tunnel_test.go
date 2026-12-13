//go:build !windows

package tunnel_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/tunnel"
	"github.com/bmcreations/loupe/internal/tunnel/tunneltest"
)

func TestMain(m *testing.M) {
	tunneltest.Main()
	os.Exit(m.Run())
}

const master = "loupe-master-token-do-not-leak-7f3a"

var publicRE = regexp.MustCompile(`^https://fake-\d+-\d+\.trycloudflare\.com$`)

// isolate points TMPDIR at a fresh dir, so a leaked loupe-tunnel-* dir shows
// up, and puts credentials in the parent environment that must not reach
// cloudflared.
func isolate(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("LOUPE_TOKEN", master)
	t.Setenv("TUNNEL_TOKEN", master)
	t.Setenv("LOUPE_SHARE_SECRET", master)
	return tmp
}

// origin is a loopback server answering status on /healthz.
func origin(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			hits.Add(1)
			w.WriteHeader(status)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func config(t *testing.T, f *tunneltest.Fake, originURL string) tunnel.Config {
	return tunnel.Config{
		Origin:          originURL,
		Binary:          f.Binary,
		RegisterTimeout: 10 * time.Second,
		Backoff:         func(int) time.Duration { return 10 * time.Millisecond },
		HealthTimeout:   5 * time.Second,
		HealthInterval:  20 * time.Millisecond,
		HTTPClient:      f.Client(),
		Grace:           time.Second,
		Logf:            t.Logf,
	}
}

func records(t *testing.T, f *tunneltest.Fake) []tunneltest.Record {
	t.Helper()
	recs, err := f.Records()
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// gone waits for pid to be reaped and gone.
func gone(t *testing.T, pid int) {
	t.Helper()
	if pid <= 1 {
		t.Fatalf("bad pid %d", pid)
	}
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) != syscall.ESRCH {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// allGone checks every process the fake started is gone.
func allGone(t *testing.T, f *tunneltest.Fake) {
	t.Helper()
	for _, r := range records(t, f) {
		gone(t, r.PID)
		if r.GrandchildPID != 0 {
			gone(t, r.GrandchildPID)
		}
	}
}

// noTempLeft checks no loupe-tunnel-* dir is left in tmp.
func noTempLeft(t *testing.T, tmp string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(tmp, "loupe-tunnel-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("temp dirs left: %v", left)
	}
}

// noMaster greps every file the fake wrote for the master token.
func noMaster(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			data, err := os.ReadFile(p)
			if err == nil && strings.Contains(string(data), master) {
				t.Errorf("master token found in %s", p)
			}
			return nil
		})
	}
}

func TestStartReadyCleanEnvAndClose(t *testing.T) {
	tmp := isolate(t)
	srv, hits := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	before := runtime.NumGoroutine()

	tun, err := tunnel.Start(context.Background(), config(t, f, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if !publicRE.MatchString(tun.URL) {
		t.Fatalf("URL %q", tun.URL)
	}
	if tun.Attempts != 1 {
		t.Fatalf("attempts %d", tun.Attempts)
	}
	if hits.Load() == 0 {
		t.Fatal("health check never reached the origin through the fake tunnel")
	}

	recs := records(t, f)
	if len(recs) != 1 {
		t.Fatalf("%d attempts recorded", len(recs))
	}
	want := []string{"tunnel", "--no-autoupdate", "--url", srv.URL}
	if strings.Join(recs[0].Args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv %q, want %q", recs[0].Args, want)
	}
	wantEnv := map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME"), "TMPDIR": os.Getenv("TMPDIR")}
	if len(recs[0].Env) != len(wantEnv) {
		t.Fatalf("env %q, want only PATH, HOME, TMPDIR", recs[0].Env)
	}
	for _, kv := range recs[0].Env {
		k, v, _ := strings.Cut(kv, "=")
		if w, ok := wantEnv[k]; !ok || w != v {
			t.Fatalf("env entry %q not expected", kv)
		}
	}

	fi, err := os.Stat(tun.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("log mode %v", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(tun.LogPath))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("log dir mode %v", di.Mode().Perm())
	}
	logData, err := os.ReadFile(tun.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), tun.URL) || !strings.Contains(string(logData), "Registered tunnel connection") {
		t.Fatalf("log lacks the URL or the registered line:\n%s", logData)
	}
	noMaster(t, f.Dir, filepath.Dir(tun.LogPath))
	if strings.Contains(tun.URL, master) {
		t.Fatal("master token in URL")
	}

	select {
	case <-tun.Done():
		t.Fatal("done before Close")
	default:
	}
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tun.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	<-tun.Done()
	if err := tun.Err(); err != nil {
		t.Fatalf("Err after Close: %v", err)
	}
	allGone(t, f)
	noTempLeft(t, tmp)

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines %d, before %d", runtime.NumGoroutine(), before)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEmptyParentEnvGivesEmptyChildEnv(t *testing.T) {
	isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	t.Setenv("PATH", "")
	t.Setenv("HOME", "")
	t.Setenv("TMPDIR", "")
	tun, err := tunnel.Start(context.Background(), config(t, f, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	recs := records(t, f)
	if len(recs[0].Env) != 0 {
		t.Fatalf("env %q, want empty (a nil Env would inherit everything)", recs[0].Env)
	}
}

func TestGivenDirKeptLogRemoved(t *testing.T) {
	isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	cfg := config(t, f, srv.URL)
	cfg.Dir = t.TempDir()
	tun, err := tunnel.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(tun.LogPath) != cfg.Dir {
		t.Fatalf("log %s not in %s", tun.LogPath, cfg.Dir)
	}
	tun.Close()
	if _, err := os.Stat(cfg.Dir); err != nil {
		t.Fatalf("given dir removed: %v", err)
	}
	if _, err := os.Stat(tun.LogPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log left: %v", err)
	}
}

func TestRetriesAfterRateLimit(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{RateLimit: 2})
	var notes []string
	cfg := config(t, f, srv.URL)
	cfg.Logf = func(format string, a ...any) {
		notes = append(notes, format)
		t.Logf(format, a...)
	}
	tun, err := tunnel.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if tun.Attempts != 3 || len(records(t, f)) != 3 {
		t.Fatalf("attempts %d, recorded %d", tun.Attempts, len(records(t, f)))
	}
	if !strings.HasPrefix(tun.URL, "https://fake-3-") {
		t.Fatalf("URL %q is not the third attempt's (api.trycloudflare.com must never be taken)", tun.URL)
	}
	retries := 0
	for _, n := range notes {
		if strings.Contains(n, "retrying in") {
			retries++
		}
	}
	if retries != 2 {
		t.Fatalf("%d retry notes, want 2", retries)
	}
	tun.Close()
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestFailsAfterAttempts(t *testing.T) {
	cases := []struct {
		name     string
		b        tunneltest.Behavior
		attempts int
		wantText []string
	}{
		{"rate limited every time", tunneltest.Behavior{RateLimit: 9}, 3,
			[]string{"after 3 attempts", "429 Too Many Requests", "last log line", "wait a few minutes"}},
		{"exits early", tunneltest.Behavior{Exit: true}, 3,
			[]string{"after 3 attempts", "fake failure"}},
		{"no URL", tunneltest.Behavior{NoURL: true}, 2,
			[]string{"after 2 attempts", "Registered tunnel connection"}},
		{"never registers", tunneltest.Behavior{NoRegister: true}, 2,
			[]string{"after 2 attempts", "+----"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := isolate(t)
			srv, _ := origin(t, http.StatusOK)
			f := tunneltest.New(t, tc.b)
			cfg := config(t, f, srv.URL)
			cfg.Attempts = tc.attempts
			cfg.RegisterTimeout = 500 * time.Millisecond
			start := time.Now()
			tun, err := tunnel.Start(context.Background(), cfg)
			if err == nil {
				tun.Close()
				t.Fatal("started")
			}
			if !errors.Is(err, tunnel.ErrNoTunnel) {
				t.Fatalf("err %v is not ErrNoTunnel", err)
			}
			for _, w := range tc.wantText {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if strings.Contains(err.Error(), master) {
				t.Fatal("master token in error")
			}
			if n := len(records(t, f)); n != tc.attempts {
				t.Fatalf("%d attempts recorded, want %d", n, tc.attempts)
			}
			if d := time.Since(start); d > time.Duration(tc.attempts)*(cfg.RegisterTimeout+cfg.Grace)+2*time.Second {
				t.Fatalf("took %s", d)
			}
			allGone(t, f)
			noTempLeft(t, tmp)
			noMaster(t, f.Dir)
		})
	}
}

func TestUnhealthyFailsAndCleansUp(t *testing.T) {
	tmp := isolate(t)
	srv, hits := origin(t, http.StatusServiceUnavailable)
	f := tunneltest.New(t, tunneltest.Behavior{})
	cfg := config(t, f, srv.URL)
	cfg.HealthTimeout = time.Second
	_, err := tunnel.Start(context.Background(), cfg)
	if !errors.Is(err, tunnel.ErrUnhealthy) {
		t.Fatalf("err %v is not ErrUnhealthy", err)
	}
	if !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "/healthz") {
		t.Fatalf("error %q", err)
	}
	if hits.Load() < 2 {
		t.Fatalf("health polled %d times", hits.Load())
	}
	if n := len(records(t, f)); n != 1 {
		t.Fatalf("%d attempts; an unhealthy tunnel is not restarted", n)
	}
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestCancelDuringStart(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{NoRegister: true})
	cfg := config(t, f, srv.URL)
	cfg.RegisterTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if recs, _ := f.Records(); len(recs) > 0 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := tunnel.Start(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("cancel took %s", d)
	}
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestCancelledBeforeStartRunsNothing(t *testing.T) {
	isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tunnel.Start(ctx, config(t, f, srv.URL)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if n := len(records(t, f)); n != 0 {
		t.Fatalf("%d attempts ran", n)
	}
}

func TestDeadlineTearsDown(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tun, err := tunnel.Start(ctx, config(t, f, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tun.Done():
	case <-time.After(6 * time.Second):
		t.Fatal("not down after the deadline")
	}
	if !errors.Is(tun.Err(), context.DeadlineExceeded) {
		t.Fatalf("Err %v", tun.Err())
	}
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestExitAfterReady(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{ExitAfterReady: 700 * time.Millisecond})
	tun, err := tunnel.Start(context.Background(), config(t, f, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tun.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("exit not noticed")
	}
	if !errors.Is(tun.Err(), tunnel.ErrExited) || !strings.Contains(tun.Err().Error(), "fake connection lost") {
		t.Fatalf("Err %v", tun.Err())
	}
	tun.Close()
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestCloseKillsGroupThatIgnoresTERM(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{IgnoreTERM: true, Grandchild: true})
	cfg := config(t, f, srv.URL)
	cfg.Grace = 300 * time.Millisecond
	tun, err := tunnel.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := records(t, f)[0]
	if rec.GrandchildPID == 0 {
		t.Fatal("no grandchild")
	}
	pgid, err := syscall.Getpgid(rec.GrandchildPID)
	if err != nil || pgid != rec.PID {
		t.Fatalf("grandchild pgid %d (%v), want the leader's %d", pgid, err, rec.PID)
	}
	start := time.Now()
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %s", d)
	}
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestFailedAttemptKillsGrandchild(t *testing.T) {
	tmp := isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{Exit: true, Grandchild: true})
	cfg := config(t, f, srv.URL)
	cfg.Attempts = 2
	cfg.Grace = 300 * time.Millisecond
	if _, err := tunnel.Start(context.Background(), cfg); !errors.Is(err, tunnel.ErrNoTunnel) {
		t.Fatalf("err %v", err)
	}
	allGone(t, f)
	noTempLeft(t, tmp)
}

func TestOriginRefused(t *testing.T) {
	isolate(t)
	f := tunneltest.New(t, tunneltest.Behavior{})
	cases := []struct {
		origin string
		deny   []string
	}{
		{"https://127.0.0.1:9000", nil},
		{"http://localhost:9000", nil},
		{"http://0.0.0.0:9000", nil},
		{"http://10.0.0.5:9000", nil},
		{"http://100.64.0.1:9000", nil},
		{"http://127.0.0.1", nil},
		{"http://127.0.0.1:0", nil},
		{"http://127.0.0.1:18456", nil},
		{"http://[::1]:18456", nil},
		{"http://127.0.0.1:9000/api", nil},
		{"http://127.0.0.1:9000/?token=x", nil},
		{"http://user:pw@127.0.0.1:9000", nil},
		{"127.0.0.1:9000", nil},
		{"http://127.0.0.1:9000", []string{":9000"}},
		{"http://127.0.0.1:9000", []string{"0.0.0.0:9000"}},
		{"http://127.0.0.1:9000", []string{"localhost:9000"}},
		{"http://[::1]:9000", []string{"[::]:9000"}},
		{"http://127.0.0.1:9000", []string{"127.0.0.1:9000"}},
	}
	for _, tc := range cases {
		cfg := config(t, f, tc.origin)
		cfg.Deny = tc.deny
		_, err := tunnel.Start(context.Background(), cfg)
		if !errors.Is(err, tunnel.ErrBadOrigin) {
			t.Errorf("%s deny %v: err %v, want ErrBadOrigin", tc.origin, tc.deny, err)
		}
	}
	if n := len(records(t, f)); n != 0 {
		t.Fatalf("cloudflared ran %d times for refused origins", n)
	}
	for _, ok := range []struct {
		origin string
		deny   []string
	}{
		{"http://127.0.0.1:9000", nil},
		{"http://127.0.0.1:9000/", []string{"127.0.0.1:9001", "100.64.0.1:9000"}},
		{"http://[::1]:9000", []string{"127.0.0.1:9000"}},
	} {
		if err := tunnel.CheckOrigin(ok.origin, ok.deny); err != nil {
			t.Errorf("%s deny %v refused: %v", ok.origin, ok.deny, err)
		}
	}
}

func TestBinaryNotFound(t *testing.T) {
	isolate(t)
	srv, _ := origin(t, http.StatusOK)
	_, err := tunnel.Start(context.Background(), tunnel.Config{Origin: srv.URL, Binary: filepath.Join(t.TempDir(), "cloudflared")})
	if !errors.Is(err, tunnel.ErrNotFound) || !strings.Contains(err.Error(), "brew install cloudflared") {
		t.Fatalf("err %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := tunnel.Start(context.Background(), tunnel.Config{Origin: srv.URL}); !errors.Is(err, tunnel.ErrNotFound) {
		t.Fatalf("PATH lookup err %v", err)
	}
}

func TestFindsCloudflaredOnPATH(t *testing.T) {
	isolate(t)
	srv, _ := origin(t, http.StatusOK)
	f := tunneltest.New(t, tunneltest.Behavior{})
	t.Setenv("PATH", f.Dir)
	cfg := config(t, f, srv.URL)
	cfg.Binary = ""
	tun, err := tunnel.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tun.Close()
	if n := len(records(t, f)); n != 1 {
		t.Fatalf("%d attempts", n)
	}
}
