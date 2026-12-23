package argent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// idEnv is a loupe install that can restart: its state file, login record and
// credential store outlive any one Provider, as they do across a real restart.
// The fake CLI daemon is shared, the way the real daemon outlives loupe.
type idEnv struct {
	t         *testing.T
	statePath string
	creds     *cloud.CredStore
	cli       *fakeCLI
	acquires  atomic.Int32
	releases  atomic.Int32
	leaseSeq  atomic.Int32
}

func newIDEnv(t *testing.T, key string) *idEnv {
	t.Helper()
	clearKeyEnv(t)
	creds, _ := cloud.NewCredStore("")
	e := &idEnv{t: t, statePath: filepath.Join(t.TempDir(), "argent-state.json"), creds: creds}
	e.setKey(key)
	e.cli = newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isAcquire(args):
			e.acquires.Add(1)
			id := "lease-id-" + string(rune('a'+e.leaseSeq.Add(1)-1))
			// The daemon's login holds the lease it acquired.
			e.cli.daemon.mu.Lock()
			e.cli.daemon.leases[id] = e.cli.daemon.accountOf(e.cli.daemon.key)
			e.cli.daemon.mu.Unlock()
			return []byte(`{"lease_id":"` + id + `","udid":"` + testUDID + `"}`), nil, nil
		case isSimList(args):
			return []byte(simDevices), nil, nil
		case isBootstatus(args):
			return []byte("Booted\n"), nil, nil
		case isRelease(args):
			// What the real CLI enforces: the login must hold the lease.
			if !e.cli.daemon.canRelease(releaseOf(args)) {
				return nil, []byte("lease is held by another login"), errors.New("exit status 1")
			}
			e.releases.Add(1)
			return []byte(`{"released":true}`), nil, nil
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	})
	return e
}

func (e *idEnv) setKey(key string) {
	e.t.Helper()
	if err := e.creds.Set(ProviderID, cloud.Credentials{APIKey: key}); err != nil {
		e.t.Fatal(err)
	}
}

// provider starts a loupe process on the shared state.
func (e *idEnv) provider() *Provider {
	e.t.Helper()
	return newTestProvider(e.t, e.cli, func(c *Config) {
		c.StatePath = e.statePath
		c.Creds = e.creds
		c.Register = func(target.Target) {}
		c.Unregister = func(string, string) {}
	})
}

func (e *idEnv) startActive(p *Provider) cloud.Session {
	e.t.Helper()
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		e.t.Fatalf("Start: %v", err)
	}
	waitUntil(e.t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateActive
	}, "active lease")
	s, _ := sessionByKey(p, resp.Key)
	return s
}

func (e *idEnv) logins() int    { return e.cli.count(isLogin) }
func (e *idEnv) listCalls() int { return e.cli.count(isList) }

func (e *idEnv) noLogout() {
	e.t.Helper()
	for _, c := range e.cli.snapshot() {
		if len(c.Args) > 0 && c.Args[0] == "logout" {
			e.t.Fatal("loupe called logout, which releases the daemon's leases")
		}
	}
}

// A daemon signed in under another account must not be used for the stored
// key: no acquire, no login over it, no logout, and a typed explanation.
func TestAcquireRefusedWhenDaemonHoldsAnotherLogin(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon.loginAs(otherAPIKey) // `argent-cloud login` run by hand, as account B
	p := e.provider()

	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "refused start")
	s, _ := sessionByKey(p, resp.Key)
	if !strings.Contains(s.Error, "argent-cloud logout") {
		t.Fatalf("session error = %q, want the logout hint", s.Error)
	}
	if e.acquires.Load() != 0 || e.logins() != 0 {
		t.Fatalf("acquires=%d logins=%d, want neither", e.acquires.Load(), e.logins())
	}
	e.noLogout()
	if got := e.cli.daemon.loggedInKey(); got != otherAPIKey {
		t.Fatalf("daemon login changed to %q", got)
	}
}

// ensureLogin returns the typed error, so callers can tell a mismatch from an
// outage.
func TestEnsureLoginReturnsTypedIdentityError(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon.loginAs(otherAPIKey)
	p := e.provider()
	if _, err := p.ensureDaemonLogin(context.Background(), p.apiKey()); !errors.Is(err, ErrDaemonIdentity) {
		t.Fatalf("ensureLogin = %v, want ErrDaemonIdentity", err)
	}
}

// A signed-out daemon is signed in with the stored key and the login is
// recorded, so a later start passes without logging in again.
func TestAcquireLogsInThenAcceptsOwnLogin(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	p := e.provider()
	e.startActive(p)
	if e.logins() != 1 || e.cli.daemon.loggedInKey() != testAPIKey {
		t.Fatalf("logins=%d daemon key=%q", e.logins(), e.cli.daemon.loggedInKey())
	}
	e.startActive(p)
	if e.logins() != 1 {
		t.Fatalf("second start logged in again (%d logins)", e.logins())
	}
	// And across a restart: the record is on disk.
	p2 := e.provider()
	e.startActive(p2)
	if e.logins() != 1 || e.acquires.Load() != 3 {
		t.Fatalf("after restart logins=%d acquires=%d", e.logins(), e.acquires.Load())
	}
	e.noLogout()
}

// The stored key changes while the daemon stays signed in as the old key:
// the next start is refused instead of acquiring on the old account.
func TestKeyRotationRefusedAcquireAcrossRestart(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.startActive(e.provider())
	if e.acquires.Load() != 1 {
		t.Fatalf("acquires = %d", e.acquires.Load())
	}

	e.setKey(otherAPIKey)
	p2 := e.provider() // loupe restarted
	resp, err := p2.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p2, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "refused start under the rotated key")
	if e.acquires.Load() != 1 {
		t.Fatalf("acquired under the old account's login: %d acquires", e.acquires.Load())
	}
	if e.logins() != 1 {
		t.Fatalf("logged in over the existing login: %d logins", e.logins())
	}
	e.noLogout()
}

// Restart with the daemon still signed in as the key the lease was acquired
// with: the retried release goes through.
func TestRecoveryReleasesWithOwnersLoginAfterRotation(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.startActive(e.provider())
	e.setKey(otherAPIKey) // rotated while the lease was out
	e.provider()          // restart: the orphan is released on startup

	waitUntil(t, 3*time.Second, func() bool { return e.releases.Load() == 1 }, "orphan release")
	if e.logins() != 1 {
		t.Fatalf("logins = %d, want only the first", e.logins())
	}
	e.noLogout()
}

// Restart with the daemon signed out and a different account's key stored:
// the release is refused before the CLI is asked, and Stop reports a conflict.
func TestRecoveryRefusedAfterRotationToAnotherAccount(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	s := e.startActive(e.provider())
	e.cli.daemon.logOut() // the daemon idled out with loupe
	e.setKey(otherAPIKey)

	p2 := e.provider()
	waitUntil(t, 3*time.Second, func() bool {
		ss, ok := sessionByKey(p2, s.Key)
		return ok && ss.State == cloud.StateStopping && strings.Contains(ss.StopError, "daemon")
	}, "refused release")
	if e.releases.Load() != 0 {
		t.Fatal("released through the wrong account's login")
	}
	if got := e.cli.count(isRelease); got != 0 {
		t.Fatalf("ran release %d times; the identity check must come first", got)
	}
	if e.listCalls() == 0 {
		t.Fatal("did not ask the daemon whether it holds the lease")
	}
	if got := e.cli.daemon.loggedInKey(); got != otherAPIKey {
		t.Fatalf("daemon login = %q, want the stored key's login", got)
	}

	_, err := p2.Stop(context.Background(), s.Key)
	if !errors.Is(err, cloud.ErrConflict) || !errors.Is(err, ErrDaemonIdentity) {
		t.Fatalf("Stop = %v, want ErrConflict wrapping ErrDaemonIdentity", err)
	}
	if e.releases.Load() != 0 {
		t.Fatal("manual Stop released through the wrong login")
	}
	e.noLogout()
}

// A rotated key on the same account is not a mismatch: the daemon lists the
// lease, so the release proceeds.
func TestRecoveryAllowedAfterRotationOnSameAccount(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon.accounts[testAPIKey] = "acct-shared"
	e.cli.daemon.accounts[otherAPIKey] = "acct-shared"
	e.startActive(e.provider())
	e.cli.daemon.logOut()
	e.setKey(otherAPIKey)

	e.provider()
	waitUntil(t, 3*time.Second, func() bool { return e.releases.Load() == 1 }, "release on the same account")
	if got := e.cli.daemon.loggedInKey(); got != otherAPIKey {
		t.Fatalf("daemon login = %q, want the stored key", got)
	}
	e.noLogout()
}

// A release retried after a restart signs a signed-out daemon in from the
// stored key first; the old code ran `release` on whatever login existed.
func TestRecoveryLogsInFromStoredKeyBeforeRelease(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.startActive(e.provider())
	e.cli.daemon.logOut()

	e.provider()
	waitUntil(t, 3*time.Second, func() bool { return e.releases.Load() == 1 }, "release")
	calls := e.cli.snapshot()
	loginAt, releaseAt := -1, -1
	for i, c := range calls {
		if isLogin(c.Args) {
			loginAt = i
		}
		if isRelease(c.Args) && releaseAt < 0 {
			releaseAt = i
		}
	}
	if e.logins() != 2 || loginAt < 0 || loginAt > releaseAt {
		t.Fatalf("logins=%d loginAt=%d releaseAt=%d, want a login before the release", e.logins(), loginAt, releaseAt)
	}
}

// A state file written before owners were recorded has no owner: the daemon
// must then prove it holds the lease.
func TestRecoveryWithLegacyLeaseNeedsListProof(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	if err := cloud.SaveJSON(e.statePath, []*leaseItem{{
		Key:       "legacy01",
		Lease:     Lease{LeaseID: "lease-legacy", UDID: testUDID},
		Target:    "argent:lease-legacy",
		State:     cloud.StateActive,
		StartedAt: time.Now().Add(-time.Hour).UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	// Held by another account: refused.
	e.cli.daemon.hold("lease-legacy", otherAPIKey)
	p := e.provider()
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, "legacy01")
		return ok && strings.Contains(s.StopError, "lease-legacy")
	}, "refusal for the legacy lease")
	if e.releases.Load() != 0 || e.cli.count(isRelease) != 0 {
		t.Fatal("released a lease the daemon's login does not hold")
	}
}

// A `status --json` that cannot be read is not a signed-out daemon: acquire
// does not log in over it or go ahead.
func TestStatusUnreadableFailsClosed(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon = nil
	var statusCalls atomic.Int32
	inner := e.cli.handler
	e.cli.handler = func(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error) {
		if isStatus(args) {
			statusCalls.Add(1)
			return []byte("daemon says hi\n"), nil, nil
		}
		return inner(ctx, bin, env, args...)
	}
	p := e.provider()
	resp, err := p.Start(context.Background(), cloud.StartRequest{Platform: "ios"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		s, ok := sessionByKey(p, resp.Key)
		return ok && s.State == cloud.StateFailed
	}, "failed start")
	if e.acquires.Load() != 0 || e.logins() != 0 {
		t.Fatalf("acquires=%d logins=%d, want neither", e.acquires.Load(), e.logins())
	}
}

// With no stored key, loupe relies on the CLI's own login and checks nothing.
func TestNoStoredKeySkipsIdentityCheck(t *testing.T) {
	e := newIDEnv(t, "")
	e.cli.daemon.loginAs(otherAPIKey)
	p := e.provider()
	e.startActive(p)
	if e.logins() != 0 {
		t.Fatal("replaced CLI login")
	}
	if err := p.ensureReleaseIdentity(context.Background(), "lease-x", ""); err != nil {
		t.Fatalf("ensureReleaseIdentity with no key or owner = %v", err)
	}
}

// The status fixture the rest of the suite uses carries the account as an
// email, so the principal is never empty and a hand-made login as another
// account cannot pass on the key hash alone.
func TestStatusFixtureYieldsPrincipal(t *testing.T) {
	cli := newFakeCLI(t, func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		if isStatus(args) {
			return []byte(loggedIn), nil, nil
		}
		return nil, nil, errors.New("unexpected")
	})
	cli.daemon = nil
	p := newTestProvider(t, cli, nil)
	st, err := p.readDaemonStatus(context.Background())
	if err != nil || !st.LoggedIn || st.Principal == "" {
		t.Fatalf("readDaemonStatus = %+v, %v; want a signed-in daemon with a principal", st, err)
	}
	if strings.Contains(st.Principal, "dev@example.com") {
		t.Fatal("principal is not hashed")
	}
}

// A login that fails leaves no record behind: a login made by hand as another
// account afterwards is then refused, not vouched for by the failed attempt.
func TestFailedLoginLeavesNoVouchingRecord(t *testing.T) {
	e := newIDEnv(t, testAPIKey)
	e.cli.daemon = nil // this test scripts the daemon: login always fails
	var manual atomic.Bool
	e.cli.handler = func(_ context.Context, _ string, _ []string, args ...string) ([]byte, []byte, error) {
		switch {
		case isStatus(args):
			if manual.Load() {
				return []byte(`{"logged_in":true,"email":"someone-else@example.com"}`), nil, nil
			}
			return []byte(notLoggedIn), nil, nil
		case isLogin(args):
			return nil, []byte("bad key"), errors.New("exit status 1")
		}
		return nil, nil, errors.New("unexpected: " + strings.Join(args, " "))
	}
	p := e.provider()
	if _, err := p.ensureDaemonLogin(context.Background(), p.apiKey()); err == nil {
		t.Fatal("ensureLogin succeeded although login failed")
	}
	if rec := p.loadLoginRecord(); rec.KeyID != "" {
		t.Fatalf("record after failed login = %+v, want empty", rec)
	}
	// Someone logs in by hand as another account.
	manual.Store(true)
	if _, err := p.ensureDaemonLogin(context.Background(), p.apiKey()); !errors.Is(err, ErrDaemonIdentity) {
		t.Fatalf("ensureLogin after a manual login = %v, want ErrDaemonIdentity", err)
	}
}
