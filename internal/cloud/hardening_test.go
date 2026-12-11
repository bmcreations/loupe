package cloud

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptDriver is a fakeTunnelDriver whose Reserve and Connect are
// scripted per test, and which implements Authenticator.
type scriptDriver struct {
	fakeTunnelDriver
	reserveFn func(ctx context.Context, req StartRequest) (TunnelReservation, error)
	connectFn func(ctx context.Context, res TunnelReservation) (TunnelHandle, error)
	signIns   int
}

func (d *scriptDriver) Reserve(ctx context.Context, req StartRequest) (TunnelReservation, error) {
	if d.reserveFn != nil {
		return d.reserveFn(ctx, req)
	}
	return d.fakeTunnelDriver.Reserve(ctx, req)
}

func (d *scriptDriver) Connect(ctx context.Context, res TunnelReservation) (TunnelHandle, error) {
	if d.connectFn != nil {
		return d.connectFn(ctx, res)
	}
	return d.fakeTunnelDriver.Connect(ctx, res)
}

func (d *scriptDriver) SignIn(context.Context, SignInRequest) (int, AccountStatus, error) {
	d.mu.Lock()
	d.signIns++
	d.mu.Unlock()
	return 200, AccountStatus{SignedIn: true}, nil
}

func (d *scriptDriver) SignOut(context.Context) (AccountStatus, error) {
	return AccountStatus{}, nil
}

func (d *scriptDriver) setReleaseErr(err error) {
	d.mu.Lock()
	d.releaseErr = err
	d.mu.Unlock()
}

func (d *scriptDriver) releasedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.released...)
}

func sessionsOf(m *ADBTunnelManager) []Session {
	ss, _ := m.Sessions(context.Background(), false)
	return ss
}

func TestWriteFileAtomicIgnoresSymlinkAtOldTmpPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud-x.json")
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := SaveJSON(path, map[string]string{"a": "b"}); err != nil {
		t.Fatalf("SaveJSON: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim overwritten: %q", b)
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("state file not regular: %v %v", fi, err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", fi.Mode().Perm())
	}
}

func TestReadsRefuseSymlinksAndLoosePermissions(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{"aws":{"profile":"p"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if _, err := NewCredStore(link); err == nil {
		t.Fatal("NewCredStore followed a symlink")
	}
	if _, err := NewCredStore(real); err != nil {
		t.Fatalf("NewCredStore(0600): %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(real, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := NewCredStore(real); err == nil {
			t.Fatal("NewCredStore accepted a group/other-readable file")
		}
	}
	var v map[string]any
	if err := LoadJSON(link, &v); !errors.Is(err, ErrStateUnreadable) {
		t.Fatalf("LoadJSON(symlink) = %v, want ErrStateUnreadable", err)
	}
}

func TestUnreadableStateIsKeptAsideAndStartsRefused(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	orig := []byte(`[{"key":"k","state":"active","res":{"sessionId":"live-1"`) // truncated
	if err := os.WriteFile(statePath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	drv := &scriptDriver{}
	mgr, err := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: statePath})
	if !errors.Is(err, ErrStateUnreadable) || mgr == nil {
		t.Fatalf("NewADBTunnelManager err = %v", err)
	}
	if b, _ := os.ReadFile(statePath + ".corrupt"); string(b) != string(orig) {
		t.Fatalf("corrupt copy = %q", b)
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "Pixel"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("Start err = %v, want ErrConflict", err)
	}
	if _, err := os.Lstat(statePath); !os.IsNotExist(err) {
		t.Fatalf("state file recreated: %v", err)
	}
}

func TestStopAllReleasesKnownSessionsWithoutWaitingForStarts(t *testing.T) {
	drv := &scriptDriver{}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: filepath.Join(t.TempDir(), "s.json")})

	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })

	// Second start records its ID and then polls until cancelled.
	recorded := make(chan struct{})
	drv.reserveFn = func(ctx context.Context, _ StartRequest) (TunnelReservation, error) {
		res := TunnelReservation{SessionID: "sess-polling"}
		if err := RecordReservation(ctx, res); err != nil {
			return res, err
		}
		close(recorded)
		<-ctx.Done()
		return res, ctx.Err()
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "B"}); err != nil {
		t.Fatal(err)
	}
	<-recorded

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	began := time.Now()
	mgr.StopAll(ctx)
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("StopAll took %v", d)
	}
	got := strings.Join(drv.releasedIDs(), ",")
	if !strings.Contains(got, "sess-123") || !strings.Contains(got, "sess-polling") {
		t.Fatalf("released = %q, want both sessions", got)
	}
}

func TestCreatedSessionKeepsReleaseRecordUntilConfirmed(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "s.json")
	drv := &scriptDriver{}
	drv.reserveFn = func(ctx context.Context, _ StartRequest) (TunnelReservation, error) {
		res := TunnelReservation{SessionID: "sess-created"}
		if err := RecordReservation(ctx, res); err != nil {
			return res, err
		}
		return res, errors.New("poll failed: Authorization: Bearer abcdef123456")
	}
	drv.setReleaseErr(errors.New("provider unavailable"))
	clk := newTestClock()
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: statePath, Now: clk.Now})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "release attempted", func() bool {
		s := sessionsOf(mgr)
		return len(s) == 1 && s[0].State == StateStopping && s[0].StopError != ""
	})
	s := sessionsOf(mgr)[0]
	if s.SessionID != "sess-created" || strings.Contains(s.Error, "abcdef123456") {
		t.Fatalf("session = %+v", s)
	}
	b, _ := os.ReadFile(statePath)
	if !strings.Contains(string(b), "sess-created") {
		t.Fatalf("state file lost the session: %s", b)
	}

	drv.setReleaseErr(nil)
	mgr.tick(context.Background()) // still inside the backoff window: no retry
	if n := drv.releaseCount(); n != 1 {
		t.Fatalf("release retried inside the backoff window: %d calls", n)
	}
	clk.Advance(tunnelWatchInterval + time.Second)
	mgr.tick(context.Background())
	waitFor(t, "released", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateFailed })
	if ids := drv.releasedIDs(); len(ids) != 1 || ids[0] != "sess-created" {
		t.Fatalf("released = %v", ids)
	}
}

func TestStateSaveFailureAfterReserveReleases(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix permissions as non-root")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	gate := make(chan struct{})
	drv := &scriptDriver{fakeTunnelDriver: fakeTunnelDriver{reserveGate: gate}}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: filepath.Join(dir, "s.json")})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitFor(t, "release after save failure", func() bool { return len(drv.releasedIDs()) == 1 })
	waitFor(t, "failed row", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateFailed })
}

func TestAccountChangeRulesWithPendingRecords(t *testing.T) {
	drv := &scriptDriver{}
	drv.setReleaseErr(errors.New("down"))
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	// Active record: SignIn and SignOut are both refused.
	if _, _, err := mgr.SignIn(context.Background(), SignInRequest{}); !errors.Is(err, ErrConflict) || HTTPStatus(err) != http.StatusConflict {
		t.Fatalf("SignIn with Active err = %v", err)
	}
	if drv.signIns != 0 {
		t.Fatal("driver SignIn ran with an Active record")
	}
	if _, err := mgr.Stop(context.Background(), sessionsOf(mgr)[0].Key); err == nil {
		t.Fatal("Stop should report the release failure")
	}
	// Only a Stopping record is left: SignIn may proceed (it is how a rotated
	// key gets fixed), SignOut stays refused while any record exists.
	if _, _, err := mgr.SignIn(context.Background(), SignInRequest{}); err != nil {
		t.Fatalf("SignIn with only Stopping err = %v", err)
	}
	if drv.signIns != 1 {
		t.Fatalf("driver SignIn calls = %d, want 1", drv.signIns)
	}
	if _, err := mgr.SignOut(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("SignOut err = %v", err)
	}
}

func TestSignInBlockedWhileStarting(t *testing.T) {
	gate := make(chan struct{})
	drv := &scriptDriver{fakeTunnelDriver: fakeTunnelDriver{reserveGate: gate}}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.SignIn(context.Background(), SignInRequest{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("SignIn while Starting err = %v", err)
	}
	close(gate)
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	mgr.StopAll(context.Background())
}

func TestNextBackoff(t *testing.T) {
	first, max := 5*time.Second, 5*time.Minute
	cur := time.Duration(0)
	var got []time.Duration
	for i := 0; i < 9; i++ {
		cur = NextBackoff(cur, first, max)
		got = append(got, cur)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff[%d] = %v, want %v (all %v)", i, got[i], want[i], got)
		}
	}
}

func TestAbandonDropsStuckStoppingRecord(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "s.json")
	drv := &scriptDriver{}
	drv.setReleaseErr(errors.New("unauthorized"))
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: statePath})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	key := sessionsOf(mgr)[0].Key

	// An Active record cannot be abandoned: stop it first.
	if _, _, err := mgr.Abandon(context.Background(), key); !errors.Is(err, ErrConflict) {
		t.Fatalf("Abandon on Active err = %v", err)
	}
	if _, _, err := mgr.Abandon(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Abandon unknown err = %v", err)
	}
	if _, err := mgr.Stop(context.Background(), key); err == nil {
		t.Fatal("Stop should report the release failure")
	}
	if s := sessionsOf(mgr); len(s) != 1 || s[0].State != StateStopping {
		t.Fatalf("sessions = %+v", s)
	}

	before := drv.releaseCount()
	sessions, warning, err := mgr.Abandon(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if drv.releaseCount() != before+1 {
		t.Fatalf("Abandon made %d release attempts, want exactly 1", drv.releaseCount()-before)
	}
	if len(sessions) != 0 || len(sessionsOf(mgr)) != 0 {
		t.Fatalf("record not dropped: %+v", sessions)
	}
	if !strings.Contains(warning, "billed") || !strings.Contains(warning, "sess-123") {
		t.Fatalf("warning = %q", warning)
	}
	b, _ := os.ReadFile(statePath)
	if strings.Contains(string(b), "sess-123") {
		t.Fatalf("state file still holds the session: %s", b)
	}
}

func TestAbandonReleasesCleanlyWithoutWarning(t *testing.T) {
	drv := &scriptDriver{}
	drv.setReleaseErr(errors.New("flaky"))
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	key := sessionsOf(mgr)[0].Key
	_, _ = mgr.Stop(context.Background(), key)
	drv.setReleaseErr(nil)
	_, warning, err := mgr.Abandon(context.Background(), key)
	if err != nil || warning != "" {
		t.Fatalf("warning=%q err=%v", warning, err)
	}
	if ids := drv.releasedIDs(); len(ids) != 1 {
		t.Fatalf("released = %v", ids)
	}
	if len(sessionsOf(mgr)) != 0 {
		t.Fatalf("record kept after a successful release: %+v", sessionsOf(mgr))
	}
}

func TestStopAllWaitsForInFlightRelease(t *testing.T) {
	gate := make(chan struct{})
	drv := &scriptDriver{}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: &gatedReleaseDriver{scriptDriver: drv, gate: gate}})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	key := sessionsOf(mgr)[0].Key
	stopped := make(chan struct{})
	go func() { _, _ = mgr.Stop(context.Background(), key); close(stopped) }()
	waitFor(t, "release in flight", func() bool { return drv.releaseCount() == 1 })

	done := make(chan struct{})
	go func() { mgr.StopAll(context.Background()); close(done) }()
	select {
	case <-done:
		t.Fatal("StopAll returned while a release was still in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("StopAll never returned")
	}
	<-stopped
}

// gatedReleaseDriver blocks Release until gate closes, after recording the call.
type gatedReleaseDriver struct {
	*scriptDriver
	gate chan struct{}
}

func (g *gatedReleaseDriver) Release(ctx context.Context, res TunnelReservation) error {
	g.mu.Lock()
	g.releaseCalls++
	g.mu.Unlock()
	<-g.gate
	return nil
}

// testClock is a manually advanced clock for backoff tests.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Now()} }
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (d *scriptDriver) releaseCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.releaseCalls
}

func TestSessionCapAndFailedPruning(t *testing.T) {
	t.Setenv(EnvMaxSessions, "5")
	if MaxSessions() != 5 {
		t.Fatalf("MaxSessions = %d", MaxSessions())
	}
	t.Setenv(EnvMaxSessions, "nope")
	if MaxSessions() != 3 {
		t.Fatalf("MaxSessions default = %d", MaxSessions())
	}

	drv := &scriptDriver{}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, MaxSessions: 2})
	for i := 0; i < 2; i++ {
		if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
			t.Fatal(err)
		}
		n := i + 1
		waitFor(t, "active", func() bool {
			c := 0
			for _, s := range sessionsOf(mgr) {
				if s.State == StateActive {
					c++
				}
			}
			return c == n
		})
	}
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("third Start err = %v, want ErrBusy", err)
	}

	fdrv := &scriptDriver{}
	fdrv.reserveErr = errors.New("no capacity")
	fmgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: fdrv})
	for i := 0; i < MaxFailedKept+5; i++ {
		if _, err := fmgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "failed", func() bool {
			for _, s := range sessionsOf(fmgr) {
				if s.State == StateStarting {
					return false
				}
			}
			return true
		})
	}
	if n := len(sessionsOf(fmgr)); n != MaxFailedKept {
		t.Fatalf("failed rows = %d, want %d", n, MaxFailedKept)
	}
}

func TestReconnectReplacementReleasesOldSession(t *testing.T) {
	drv := &reconnectDriver{scriptDriver: &scriptDriver{}}
	drv.reconnectFn = func(ctx context.Context, old TunnelReservation) (TunnelHandle, *TunnelReservation, error) {
		repl := old
		repl.SessionID = "sess-new"
		return TunnelHandle{Serial: "localhost:5552"}, &repl, nil
	}
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, Presence: func(string) string { return "missing" }})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	mgr.mu.Lock()
	mgr.items[0].ActiveAt = time.Now().Add(-time.Minute)
	mgr.mu.Unlock()
	mgr.tick(context.Background())
	// The replacement is live and the old session was released on its own
	// row, which is gone once the release is confirmed.
	waitFor(t, "old released", func() bool {
		s := sessionsOf(mgr)
		ids := drv.releasedIDs()
		return len(s) == 1 && s[0].SessionID == "sess-new" && s[0].Target == "localhost:5552" &&
			len(ids) == 1 && ids[0] == "sess-123"
	})
}

func TestSanitize(t *testing.T) {
	key := "sk_live_0123456789"
	basic := base64.StdEncoding.EncodeToString([]byte("alice:" + key))
	long := strings.Repeat("x", 400)
	for _, tc := range []struct {
		name, in, absent string
		secrets          []string
	}{
		{"literal", "bad key " + key, key, []string{key}},
		{"query-escaped", "u=" + url.QueryEscape("a b"+key), key, []string{"a b" + key}},
		{"basic pair", "Authorization: Basic " + basic, basic, []string{"alice:" + key}},
		{"bearer header", "Authorization: Bearer tok_abcdef123456", "tok_abcdef123456", nil},
		{"token header", "Authorization: Token tok_abcdef123456", "tok_abcdef123456", nil},
		{"digest header", "Authorization: Digest tok_abcdef123456", "tok_abcdef123456", nil},
		{"bare bearer", "sent bearer tok_abcdef123456 upstream", "tok_abcdef123456", nil},
		{"json token", `{"token":"tok_abcdef123456"}`, "tok_abcdef123456", nil},
		{"control chars", "a\x1b[31mb\nc", "\x1b", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Sanitize(tc.in, tc.secrets...); strings.Contains(got, tc.absent) {
				t.Fatalf("Sanitize(%q) = %q still holds %q", tc.in, got, tc.absent)
			}
		})
	}
	if got := Sanitize(long); len(got) > maxDiagLen+4 {
		t.Fatalf("not clipped: %d", len(got))
	}
	if got := SanitizeCreds("Basic "+basic, Credentials{Username: "alice", AccessKey: key}); strings.Contains(got, basic) {
		t.Fatalf("SanitizeCreds leaked basic: %q", got)
	}
	err := SanitizeErr(Errorf(http.StatusConflict, "%w: key %s", ErrConflict, key), key)
	if strings.Contains(err.Error(), key) || !errors.Is(err, ErrConflict) || HTTPStatus(err) != http.StatusConflict {
		t.Fatalf("SanitizeErr = %v (status %d)", err, HTTPStatus(err))
	}
}

func TestChildEnvKeepsOnlyBaseAndProviderVars(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/h", "LC_ALL=C", "HTTPS_PROXY=p", "AWS_SECRET_ACCESS_KEY=a",
		"BROWSERSTACK_ACCESS_KEY=b", "GITHUB_TOKEN=g", "SAUCE_ACCESS_KEY=s"}
	got := strings.Join(childEnv(base, []string{"SAUCE_"}, "SAUCE_ACCESS_KEY=new"), " ")
	for _, want := range []string{"PATH=/bin", "HOME=/h", "LC_ALL=C", "HTTPS_PROXY=p", "SAUCE_ACCESS_KEY=new"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %q", want, got)
		}
	}
	for _, bad := range []string{"AWS_SECRET", "BROWSERSTACK_", "GITHUB_TOKEN", "SAUCE_ACCESS_KEY=s"} {
		if strings.Contains(got, bad) {
			t.Fatalf("leaked %s in %q", bad, got)
		}
	}
}

func TestOriginPolicy(t *testing.T) {
	p := OriginPolicy{Suffixes: []string{"limrun.dev"}}
	lp := OriginPolicy{Suffixes: []string{"limrun.dev"}, AllowLoopback: true}
	for _, tc := range []struct {
		pol  OriginPolicy
		url  string
		want bool
	}{
		{p, "https://api.limrun.dev/v1", true},
		{p, "wss://ios.limrun.dev/ws", true},
		{p, "https://limrun.dev", true},
		{p, "http://api.limrun.dev", false},
		{p, "ws://api.limrun.dev", false},
		{p, "https://limrun.dev.evil.com", false},
		{p, "https://evillimrun.dev", false},
		{p, "https://127.0.0.1:9", false},
		{p, "ws://127.0.0.1:9", false},
		{lp, "ws://127.0.0.1:9", true},
		{lp, "http://localhost:9", true},
		{lp, "http://example.com", false},
	} {
		if err := tc.pol.Check(tc.url); (err == nil) != tc.want {
			t.Errorf("Check(%s, loopback=%v) = %v, want ok=%v", tc.url, tc.pol.AllowLoopback, err, tc.want)
		}
	}
	via := func(u string) []*http.Request { pu, _ := url.Parse(u); return []*http.Request{{URL: pu}} }
	req := func(u string) *http.Request { pu, _ := url.Parse(u); return &http.Request{URL: pu} }
	if err := p.CheckRedirect(req("https://api.limrun.dev/b"), via("https://api.limrun.dev/a")); err != nil {
		t.Fatalf("same-host redirect refused: %v", err)
	}
	if err := p.CheckRedirect(req("https://other.limrun.dev/b"), via("https://api.limrun.dev/a")); err == nil {
		t.Fatal("cross-host redirect allowed")
	}
	if err := lp.CheckRedirect(req("http://127.0.0.1/b"), via("https://127.0.0.1/a")); err == nil {
		t.Fatal("scheme downgrade allowed")
	}
}

// An expired Active session moves to Stopping before its release is tried,
// so a failing release backs off and no longer blocks sign-in as "active".
func TestExpiredSessionBacksOffRelease(t *testing.T) {
	drv := &scriptDriver{}
	drv.setReleaseErr(errors.New("provider unavailable"))
	clk := newTestClock()
	mgr, _ := NewADBTunnelManager(ADBTunnelConfig{Driver: drv, StatePath: filepath.Join(t.TempDir(), "s.json"), Now: clk.Now})
	if _, err := mgr.Start(context.Background(), StartRequest{Model: "A"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "active", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateActive })
	mgr.mu.Lock()
	for _, it := range mgr.items {
		it.Res.ExpiresAt = clk.Now().Add(time.Minute)
	}
	mgr.mu.Unlock()

	clk.Advance(2 * time.Minute)
	mgr.tick(context.Background())
	waitFor(t, "first release attempt", func() bool { return drv.releaseCount() == 1 })
	waitFor(t, "stopping", func() bool { s := sessionsOf(mgr); return len(s) == 1 && s[0].State == StateStopping })
	mgr.tick(context.Background()) // inside the backoff window
	time.Sleep(50 * time.Millisecond)
	if n := drv.releaseCount(); n != 1 {
		t.Fatalf("tick retried inside the backoff window: %d releases", n)
	}
	clk.Advance(tunnelWatchInterval + time.Second)
	mgr.tick(context.Background())
	waitFor(t, "second release attempt", func() bool { return drv.releaseCount() == 2 })
}
