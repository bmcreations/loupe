package argent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// The argent-cloud CLI keeps one login in a background daemon, shared by every
// caller on the machine. Loupe's stored key says which account loupe means to
// use; the daemon says which account it is signed in to; nothing ties the two
// together. This file does.
//
// Loupe only ever calls `login` when the daemon holds no login, and records
// first which key it used and, once `status` reports one, the principal the
// daemon then showed. A daemon that is signed in is trusted for a key only when
// that record names the key. It never calls `logout` (the CLI's logout releases
// the leases that login holds) and never logs in over an existing login.

// ErrDaemonIdentity means the argent-cloud daemon is signed in as someone other
// than the login loupe needs, or loupe cannot tell. Nothing was acquired or
// released.
var ErrDaemonIdentity = errors.New("argent: the argent-cloud daemon is signed in as a different login than loupe's API key")

// daemonIdentityHint is what the user can do about it. Loupe does not do it:
// the CLI's logout releases every lease the login holds.
const daemonIdentityHint = "run `argent-cloud logout` yourself (it releases the leases that login holds), then try again"

// loginRecord is what loupe knows about the daemon's login. It holds hashes
// only: neither the key nor the account name is written to disk.
type loginRecord struct {
	// KeyID identifies the API key loupe logged the daemon in with.
	KeyID string `json:"keyId"`
	// Principal is a hash of the identity `status --json` reported after that
	// login, empty when it reported none.
	Principal string    `json:"principal,omitempty"`
	At        time.Time `json:"at"`
}

// keyID names an API key without revealing it.
func keyID(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("loupe-argent-key:" + key))
	return hex.EncodeToString(sum[:])
}

func principalID(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("loupe-argent-principal:" + s))
	return hex.EncodeToString(sum[:])
}

// loginPath is where the login record lives, beside the state file. Empty when
// there is no state file: the record then lives in memory only.
func loginPath(statePath string) string {
	if statePath == "" {
		return ""
	}
	return strings.TrimSuffix(statePath, ".json") + "-login.json"
}

func (p *Provider) loadLoginRecord() loginRecord {
	var rec loginRecord
	if path := loginPath(p.statePath); path != "" {
		// An unreadable file is moved aside and reads as no record: a daemon
		// that is signed in then fails the check, which is the safe side.
		if err := cloud.LoadJSON(path, &rec); err != nil {
			return loginRecord{}
		}
		return rec
	}
	return p.memLogin
}

func (p *Provider) saveLoginRecord(rec loginRecord) error {
	rec.At = p.now().UTC()
	if path := loginPath(p.statePath); path != "" {
		return cloud.SaveJSON(path, rec)
	}
	p.memLogin = rec
	return nil
}

// clearLoginRecord forgets the recorded login. An empty record vouches for no key.
func (p *Provider) clearLoginRecord() {
	_ = p.saveLoginRecord(loginRecord{})
}

// daemonStatus is what `status --json` says about the daemon's login.
type daemonStatus struct {
	LoggedIn bool
	cliAuthInfo
}

// statusPrincipalKeys are the fields `status --json` may hold the identity in.
// Prefer the stable account fields over the legacy spellings.
var statusPrincipalKeys = []string{"principal", "email", "user_email", "user", "account", "login"}

// readDaemonStatus runs `status --json`. Unlike checkCLIAuth it reports a
// failure to ask, or an answer that is not JSON, as an error: a daemon that
// cannot be read is not one that is logged out.
func (p *Provider) readDaemonStatus(ctx context.Context) (daemonStatus, error) {
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, stderr, err := p.execCLI(sctx, nil, "status", "--json")
	if err != nil {
		return daemonStatus{}, cliError("status", stderr, err, p.apiKey())
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil || doc == nil {
		return daemonStatus{}, errors.New("argent status: unreadable output")
	}
	info, loggedIn := statusLogin(doc)
	return daemonStatus{LoggedIn: loggedIn, cliAuthInfo: info}, nil
}

// A session renewal changes account.session_expires_at but not the login.
func statusPrincipal(doc map[string]any) string {
	if account, ok := doc["account"].(map[string]any); ok {
		user, _ := account["user"].(string)
		tenant, _ := account["tenant"].(string)
		if user != "" {
			return principalID(tenant + "\x00" + user)
		}
	}
	for _, k := range statusPrincipalKeys {
		switch v := doc[k].(type) {
		case string:
			if v != "" {
				return principalID(v)
			}
		case map[string]any:
			if len(v) > 0 {
				b, _ := json.Marshal(v)
				return principalID(string(b))
			}
		}
	}
	return ""
}

// loginOnce signs the daemon in with key. The record is written first, so a
// crash between the login and the record cannot leave a login loupe made and
// cannot vouch for. Callers hold p.loginMu and have seen the daemon logged out.
func (p *Provider) loginOnce(ctx context.Context, key string) (daemonStatus, error) {
	if err := p.saveLoginRecord(loginRecord{KeyID: keyID(key)}); err != nil {
		return daemonStatus{}, fmt.Errorf("%w: save login record: %v", cloud.ErrUpstream, err)
	}
	// A record written for a login that did not happen must not vouch for a
	// login someone makes by hand afterwards.
	if err := p.loginWithKey(ctx, key); err != nil {
		p.clearLoginRecord()
		return daemonStatus{}, err
	}
	st, err := p.readDaemonStatus(ctx)
	if err != nil {
		p.clearLoginRecord()
		return st, err
	}
	if !st.LoggedIn {
		p.clearLoginRecord()
		return st, errors.New("argent: login finished but the daemon reports no login")
	}
	if st.Principal != "" {
		if err := p.saveLoginRecord(loginRecord{KeyID: keyID(key), Principal: st.Principal}); err != nil {
			return st, fmt.Errorf("%w: save login record: %v", cloud.ErrUpstream, err)
		}
	}
	return st, nil
}

// recordVouchesFor reports whether the record, with the daemon's current
// status, says the daemon's login was made with the key whose ID is id.
func recordVouchesFor(rec loginRecord, st daemonStatus, id string) bool {
	if id == "" || rec.KeyID != id {
		return false
	}
	if rec.Principal != "" && st.Principal != "" && rec.Principal != st.Principal {
		return false
	}
	return true
}

// ensureDaemonLogin makes the daemon hold the login for key, or says why it
// cannot. A logged-out daemon is signed in with the key. A signed-in daemon is
// accepted only when loupe's own record says it signed it in with this key.
func (p *Provider) ensureDaemonLogin(ctx context.Context, key string) (daemonStatus, error) {
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	st, err := p.readDaemonStatus(ctx)
	if err != nil {
		return st, err
	}
	if !st.LoggedIn {
		return p.loginOnce(ctx, key)
	}
	if !recordVouchesFor(p.loadLoginRecord(), st, keyID(key)) {
		return st, fmt.Errorf("%w; %s", ErrDaemonIdentity, daemonIdentityHint)
	}
	return st, nil
}

// ensureReleaseIdentity checks, before `release --lease`, that the daemon's
// login is the one that holds the lease. Loupe may have restarted since the
// acquire, and the stored key may have changed since.
//
// owner is the key ID the lease was acquired with, "" when it was acquired on
// the CLI's own login. The daemon passes when the record says it was signed in
// with that key. Otherwise it passes only when `list --json` shows the lease:
// the router lists every lease the account holds, so a rotated key on the same
// account still works and another account's login never does.
func (p *Provider) ensureReleaseIdentity(ctx context.Context, leaseID, owner string) error {
	key := p.apiKey()
	if key == "" && owner == "" {
		return nil
	}
	var st daemonStatus
	if key != "" {
		var err error
		st, err = p.ensureDaemonLoginForRelease(ctx, key)
		if err != nil {
			return err
		}
	} else {
		var err error
		st, err = p.readDaemonStatus(ctx)
		if err != nil {
			return err
		}
	}
	if !st.LoggedIn {
		// No key to sign in with and the daemon is signed out: the release
		// below fails in the CLI's own words.
		return nil
	}
	p.loginMu.Lock()
	rec := p.loadLoginRecord()
	p.loginMu.Unlock()
	if recordVouchesFor(rec, st, owner) {
		return nil
	}
	listed, err := p.listLeases(ctx)
	if err != nil {
		return fmt.Errorf("%w: cannot confirm the daemon holds lease %s: %v; %s", ErrDaemonIdentity, cloud.Sanitize(leaseID), err, daemonIdentityHint)
	}
	if !listed[leaseID] {
		return fmt.Errorf("%w: lease %s is not listed for the daemon's login; restore the API key it was acquired with, or %s", ErrDaemonIdentity, cloud.Sanitize(leaseID), daemonIdentityHint)
	}
	return nil
}

// ensureDaemonLoginForRelease signs a logged-out daemon in with key, and
// leaves a signed-in one alone: unlike acquire, a release does not need the
// daemon to be the stored key's login, only to hold the lease.
func (p *Provider) ensureDaemonLoginForRelease(ctx context.Context, key string) (daemonStatus, error) {
	p.loginMu.Lock()
	defer p.loginMu.Unlock()
	st, err := p.readDaemonStatus(ctx)
	if err != nil {
		return st, err
	}
	if st.LoggedIn {
		return st, nil
	}
	return p.loginOnce(ctx, key)
}

// Only an explicit array of leases proves which IDs are held. An unknown
// response must neither authorize a release nor end a billed session.
func (p *Provider) listLeases(ctx context.Context) (map[string]bool, error) {
	lctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, stderr, err := p.execCLI(lctx, nil, "list", "--json")
	if err != nil {
		return nil, cliError("list", stderr, err, p.apiKey())
	}
	var doc struct {
		Leases []struct {
			ID string `json:"lease_id"`
		} `json:"leases"`
	}
	if json.Unmarshal(out, &doc) != nil || doc.Leases == nil {
		return nil, errors.New("argent list: invalid lease list")
	}
	listed := make(map[string]bool, len(doc.Leases))
	for _, lease := range doc.Leases {
		if !ValidLeaseID(lease.ID) {
			return nil, errors.New("argent list: invalid lease ID")
		}
		listed[lease.ID] = true
	}
	return listed, nil
}
