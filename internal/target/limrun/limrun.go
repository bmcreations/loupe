// Package limrun implements the Limrun hybrid cloud device provider for loupe.
//
// Limrun delivers both Android emulators and iOS simulators under one provider:
//   - Android uses Camp 1 (ADB tunnel): `lim android create --json` provisions
//     the emulator and `lim android connect <id>` exposes a local ADB serial
//     (`localhost:<port>`) handled by loupe's Android target pipeline.
//   - iOS uses Camp 2 (custom target.Target): `lim ios create --json` provisions
//     the simulator and registers an *IOSTarget that streams H.264 video and
//     exchanges control messages over Limrun's multiplexed WebSocket protocol.
package limrun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	providerID     = "limrun"
	providerLabel  = "Limrun"
	apiKeyEnvVar   = "LIM_API_KEY" // named in docs.limrun.com; passed to `lim`
	apiKeyAlias    = "LIMRUN_API_KEY"
	startTimeout   = 4 * time.Minute
	callTimeout    = 45 * time.Second
	connectTimeout = 45 * time.Second
	watchInterval  = 5 * time.Second
	// reconcileInterval is how often Watch asks `lim <platform> list` whether
	// the instances loupe owns still exist. Slower than watchInterval: a list
	// is a cloud call per platform, and an instance dying upstream is not
	// something five seconds matters for.
	reconcileInterval = 30 * time.Second
	// reconcileGrace keeps a session out of reconciliation for this long after
	// it turned active, so a listing that lags a create cannot end it.
	reconcileGrace = 60 * time.Second
	maxBackoff     = 5 * time.Minute
)

// Config configures a Limrun hybrid cloud device provider.
type Config struct {
	FindCLI    func() string
	Creds      *cloud.CredStore
	StatePath  string
	Register   func(target.Target)
	Unregister func(id, reason string)
	Presence   func(id string) string
	Trace      func(map[string]any)

	// Optional test hooks.
	RunCLI        func(ctx context.Context, env []string, args ...string) ([]byte, error)
	StartTunnel   func(ctx context.Context, env []string, instanceID string) (serial string, closeFn func() error, err error)
	DialIOSStream func(ctx context.Context, endpoint, token string) (IOSConn, error)
	Now           func() time.Time
}

// persistedItem is one Limrun session tracked in memory and persisted to
// StatePath so crash-leftover sessions are reaped on restart. Access tokens and
// stream secrets are intentionally excluded from JSON serialization.
type persistedItem struct {
	Key       string    `json:"key"`
	SessionID string    `json:"sessionId,omitempty"`
	Platform  string    `json:"platform"` // "android" or "ios"
	Target    string    `json:"target,omitempty"`
	Model     string    `json:"model,omitempty"`
	OSVersion string    `json:"osVersion,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	Error     string    `json:"error,omitempty"`
	StopError string    `json:"stopError,omitempty"`
	Adopted   bool      `json:"adopted,omitempty"`
	ViewerURL string    `json:"viewerUrl,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	ActiveAt  time.Time `json:"activeAt,omitempty"`
	EndedAt   time.Time `json:"endedAt,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

// Provider manages Limrun Android ADB-tunnel emulators and Limrun iOS custom
// WebSocket targets under one cloud.Provider.
type Provider struct {
	findCLI       func() string
	creds         *cloud.CredStore
	statePath     string
	register      func(target.Target)
	unregister    func(id, reason string)
	presence      func(id string) string
	trace         func(map[string]any)
	runCLIHook    func(ctx context.Context, env []string, args ...string) ([]byte, error)
	startTunnelFn func(ctx context.Context, env []string, instanceID string) (string, func() error, error)
	dialIOSStream func(ctx context.Context, endpoint, token string) (IOSConn, error)
	now           func() time.Time
	// keepAliveEvery overrides the iOS headless keepAlive period; tests only.
	keepAliveEvery time.Duration

	mu           sync.Mutex
	items        []*persistedItem
	tunnels      map[string]func() error
	iosTargets   map[string]*IOSTarget
	stopping     map[string]bool
	reconnecting map[string]bool
	retryAt      map[string]time.Time
	retryWait    map[string]time.Duration
	// relAt/relWait back off release retries for Stopping sessions.
	relAt     map[string]time.Time
	relWait   map[string]time.Duration
	releasing sync.WaitGroup
	closing   bool
	starting  sync.WaitGroup
	// reconcileAt is when the last reconcile started (zero until the first
	// tick); reconciling is set while one runs, and reconciles lets StopAll
	// wait for it.
	reconcileAt time.Time
	reconciling bool
	reconciles  sync.WaitGroup
	// stateErr is set when the state file could not be read. The file was
	// moved aside and no new session starts until loupe restarts.
	stateErr     error
	startCtx     context.Context
	cancelStarts context.CancelFunc

	// accountBusy is held while a SignIn or SignOut runs, so a Start that
	// arrives meanwhile cannot create an instance under the old credentials.
	accountBusy bool
}

var (
	_ cloud.Provider      = (*Provider)(nil)
	_ cloud.Authenticator = (*Provider)(nil)
)

// NewProvider constructs a Limrun provider, loads persisted session state, and
// schedules asynchronous cleanup of any non-adopted orphan sessions left behind
// by a previous crashed process.
func NewProvider(cfg Config) (*Provider, error) {
	findCLI := cfg.FindCLI
	if findCLI == nil {
		findCLI = func() string {
			p, _ := exec.LookPath("lim")
			return p
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	p := &Provider{
		findCLI:       findCLI,
		creds:         cfg.Creds,
		statePath:     cfg.StatePath,
		register:      cfg.Register,
		unregister:    cfg.Unregister,
		presence:      cfg.Presence,
		trace:         cfg.Trace,
		runCLIHook:    cfg.RunCLI,
		startTunnelFn: cfg.StartTunnel,
		dialIOSStream: cfg.DialIOSStream,
		now:           nowFn,
		tunnels:       map[string]func() error{},
		iosTargets:    map[string]*IOSTarget{},
		stopping:      map[string]bool{},
		reconnecting:  map[string]bool{},
		retryAt:       map[string]time.Time{},
		retryWait:     map[string]time.Duration{},
		relAt:         map[string]time.Time{},
		relWait:       map[string]time.Duration{},
	}
	p.startCtx, p.cancelStarts = context.WithCancel(context.Background())
	if err := p.load(); err != nil {
		p.stateErr = err
		return p, err
	}
	return p, nil
}

// Meta describes the Limrun hybrid provider.
func (p *Provider) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:            providerID,
		Label:         providerLabel,
		Kind:          cloud.KindHybrid,
		Platforms:     []string{"android", "ios"},
		AuthModes:     []cloud.AuthMode{cloud.AuthAPIKey, cloud.AuthCLI},
		SupportsAdopt: true,
	}
}

func (p *Provider) load() error {
	if p.statePath == "" {
		return nil
	}
	var saved []*persistedItem
	if err := cloud.LoadJSON(p.statePath, &saved); err != nil {
		return err
	}
	var orphans []*persistedItem
	for _, it := range saved {
		if it == nil || it.Adopted {
			continue
		}
		switch it.State {
		case cloud.StateActive, cloud.StateStarting, cloud.StateStopping:
			if it.Platform == "" {
				it.Platform = "android"
			}
			if validPlatform(it.Platform) && validInstanceID(it.SessionID) {
				// The target belonged to the previous process: its adb port
				// may be another device's now, and nothing is registered under
				// it here. A release must never unregister it.
				it.Target = ""
				it.State = cloud.StateStopping
				it.Reason = "orphan"
				orphans = append(orphans, it)
				p.items = append(p.items, it)
			}
		}
	}
	_ = p.saveLocked()
	for _, it := range orphans {
		go p.releaseItem(context.Background(), it.Key)
	}
	return nil
}

func (p *Provider) saveLocked() error {
	if p.statePath == "" {
		return nil
	}
	if p.stateErr != nil {
		return p.stateErr
	}
	return cloud.SaveJSON(p.statePath, p.items)
}

func (p *Provider) record(ev map[string]any) {
	if p.trace == nil {
		return
	}
	ev["kind"] = "cloud"
	ev["provider"] = providerID
	p.trace(ev)
}

func (p *Provider) cliPath() string {
	if p.findCLI == nil {
		return ""
	}
	return strings.TrimSpace(p.findCLI())
}

func (p *Provider) cliAvailable() bool {
	return p.runCLIHook != nil || p.cliPath() != ""
}

func (p *Provider) resolveAPIKey() (key string, source string) {
	envFn := func() cloud.Credentials {
		for _, name := range []string{apiKeyEnvVar, apiKeyAlias} {
			if v := strings.TrimSpace(os.Getenv(name)); v != "" {
				return cloud.Credentials{APIKey: v}
			}
		}
		return cloud.Credentials{}
	}
	if p.creds != nil {
		c, src := p.creds.Resolve(providerID, envFn)
		return strings.TrimSpace(c.APIKey), src
	}
	if c := envFn(); c.APIKey != "" {
		return c.APIKey, "env"
	}
	return "", ""
}

func (p *Provider) cliEnvWithKey(apiKey string) []string {
	env := []string{"NO_COLOR=1"}
	if apiKey != "" {
		env = append(env, apiKeyEnvVar+"="+apiKey)
	}
	return env
}

func (p *Provider) cliEnv() []string {
	key, _ := p.resolveAPIKey()
	return p.cliEnvWithKey(key)
}

func (p *Provider) runCLI(ctx context.Context, extraEnv []string, args ...string) ([]byte, error) {
	secret := extractEnvValue(extraEnv, apiKeyEnvVar)
	if secret == "" {
		secret, _ = p.resolveAPIKey()
	}
	if p.runCLIHook != nil {
		out, err := p.runCLIHook(ctx, extraEnv, args...)
		if err != nil {
			return out, errors.New(cloud.Sanitize(redactSecrets(err.Error(), secret), secret))
		}
		return out, nil
	}
	bin := p.cliPath()
	if bin == "" {
		return nil, cloud.ErrNotInstalled
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = childEnv(extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = lastLine(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		msg = cloud.Sanitize(redactSecrets(msg, secret), secret)
		return stdout.Bytes(), fmt.Errorf("lim %s: %s", cliVerb(args), msg)
	}
	return stdout.Bytes(), nil
}

type limWhoami struct {
	Authenticated bool   `json:"authenticated"`
	Email         string `json:"email"`
	User          string `json:"user"`
	Org           string `json:"org"`
	OrgName       string `json:"org_name"`
	Organization  string `json:"organization"`
}

// UnmarshalJSON reads both whoami shapes. lim 0.78 prints
// {"type":"organization","organization":{"id":…,"displayName":…},
// "permissions":[…]}; "organization" is an object there, so decoding it into a
// string failed, dropped the reply to the plain-text path and left the org
// empty. The flat {"authenticated","email","org"} form stays accepted.
func (w *limWhoami) UnmarshalJSON(b []byte) error {
	var raw struct {
		Type          string          `json:"type"`
		Authenticated bool            `json:"authenticated"`
		Email         string          `json:"email"`
		User          json.RawMessage `json:"user"`
		Org           json.RawMessage `json:"org"`
		OrgName       string          `json:"org_name"`
		Organization  json.RawMessage `json:"organization"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	// nameOf takes a JSON string, or an object's display name, name or email.
	nameOf := func(m json.RawMessage) (name, email string) {
		if len(m) == 0 {
			return "", ""
		}
		var s string
		if json.Unmarshal(m, &s) == nil {
			return s, ""
		}
		var o struct {
			DisplayName string `json:"displayName"`
			Name        string `json:"name"`
			Email       string `json:"email"`
		}
		if json.Unmarshal(m, &o) == nil {
			return firstNonEmpty(o.DisplayName, o.Name), o.Email
		}
		return "", ""
	}
	orgA, _ := nameOf(raw.Org)
	orgB, _ := nameOf(raw.Organization)
	userName, userEmail := nameOf(raw.User)
	*w = limWhoami{
		Authenticated: raw.Authenticated,
		Email:         firstNonEmpty(raw.Email, userEmail),
		User:          userName,
		Org:           orgA,
		OrgName:       raw.OrgName,
		Organization:  orgB,
	}
	if raw.Type != "" {
		w.Authenticated = true
	}
	return nil
}

func (p *Provider) whoami(ctx context.Context, env []string) (limWhoami, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	out, err := p.runCLI(cctx, env, "whoami", "--json")
	if err != nil {
		// Fall back to plain `lim whoami` if the installed CLI lacks --json.
		if strings.Contains(strings.ToLower(err.Error()), "unknown flag") {
			out, err = p.runCLI(cctx, env, "whoami")
		}
	}
	if err != nil {
		// Some CLIs exit non-zero while still emitting JSON on stdout.
		var w limWhoami
		if len(out) > 0 && json.Unmarshal(out, &w) == nil {
			return w, nil
		}
		return limWhoami{}, err
	}
	var w limWhoami
	if json.Unmarshal(out, &w) == nil {
		if !w.Authenticated && (w.Email != "" || w.User != "" || w.Org != "" || w.OrgName != "" || w.Organization != "") {
			w.Authenticated = true
		}
		return w, nil
	}
	// Plain-text fallback.
	line := strings.TrimSpace(string(out))
	lower := strings.ToLower(line)
	if line != "" && !strings.Contains(lower, "not logged in") && !strings.Contains(lower, "unauthenticated") {
		w.Authenticated = true
		for _, tok := range strings.Fields(line) {
			if strings.Contains(tok, "@") {
				w.Email = strings.Trim(tok, "<>(),.;:\"'")
				break
			}
		}
		return w, nil
	}
	return limWhoami{}, nil
}

// Account reports CLI availability and authentication status without ever
// exposing secrets.
func (p *Provider) Account(ctx context.Context) cloud.AccountStatus {
	acct := cloud.AccountStatus{
		CLIInstalled: p.cliPath() != "",
	}
	key, src := p.resolveAPIKey()
	if key != "" {
		acct.SignedIn = true
		if src == "env" {
			acct.AuthMethod = "env"
		} else {
			acct.AuthMethod = string(cloud.AuthAPIKey)
		}
		if p.cliAvailable() {
			if w, err := p.whoami(ctx, p.cliEnvWithKey(key)); err == nil {
				acct.Email = firstNonEmpty(w.Email, w.User)
				acct.Org = firstNonEmpty(w.Org, w.OrgName, w.Organization)
			}
		}
		return acct
	}
	if p.cliAvailable() {
		if w, err := p.whoami(ctx, p.cliEnvWithKey("")); err == nil && w.Authenticated {
			acct.SignedIn = true
			acct.AuthMethod = string(cloud.AuthCLI)
			acct.Email = firstNonEmpty(w.Email, w.User)
			acct.Org = firstNonEmpty(w.Org, w.OrgName, w.Organization)
		}
	}
	return acct
}

// SignIn stores a validated API key in CredStore, or reports CLI login status
// when no API key is provided.
func (p *Provider) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	p.mu.Lock()
	if p.accountBusy {
		p.mu.Unlock()
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: a %s credential change is already in progress", cloud.ErrConflict, providerLabel)
	}
	if p.blocksSignInLocked() {
		p.mu.Unlock()
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: stop %s devices before changing the account", cloud.ErrConflict, providerLabel)
	}
	p.accountBusy = true
	p.mu.Unlock()
	defer p.endAccountChange()
	return p.signIn(ctx, req)
}

func (p *Provider) endAccountChange() {
	p.mu.Lock()
	p.accountBusy = false
	p.mu.Unlock()
}

func (p *Provider) signIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	if req.APIKey != "" {
		key := strings.TrimSpace(req.APIKey)
		if key == "" || strings.ContainsAny(key, "\r\n\t ") {
			return 0, cloud.AccountStatus{}, fmt.Errorf("%w: invalid Limrun API key", cloud.ErrBadRequest)
		}
		if p.cliAvailable() {
			w, err := p.whoami(ctx, p.cliEnvWithKey(key))
			if err != nil {
				return 0, cloud.AccountStatus{}, cloud.Errorf(http.StatusUnauthorized, "limrun: API key validation failed: %s", redactSecrets(err.Error(), key))
			}
			if !w.Authenticated && w.Email == "" && w.User == "" && w.Org == "" && w.OrgName == "" && w.Organization == "" {
				return 0, cloud.AccountStatus{}, cloud.Errorf(http.StatusUnauthorized, "limrun: API key rejected")
			}
		}
		if p.creds == nil {
			return 0, cloud.AccountStatus{}, errors.New("limrun: credential store unavailable")
		}
		if err := p.creds.Set(providerID, cloud.Credentials{APIKey: key}); err != nil {
			return 0, cloud.AccountStatus{}, fmt.Errorf("limrun: save credentials: %w", err)
		}
		p.record(map[string]any{"op": "sign-in", "method": "apiKey"})
		return http.StatusOK, p.Account(ctx), nil
	}

	if !p.cliAvailable() {
		return 0, cloud.AccountStatus{}, cloud.ErrNotInstalled
	}
	acct := p.Account(ctx)
	if acct.SignedIn {
		return http.StatusOK, acct, nil
	}
	acct.AuthMethod = string(cloud.AuthCLI)
	acct.LoginError = "run `lim login` in your terminal or provide a Limrun API key"
	return http.StatusAccepted, acct, nil
}

// blocksSignInLocked reports whether a Starting or Active owned session
// still uses the current credentials. Stopping ones only need a release,
// which a replacement key can complete. p.mu must be held.
func (p *Provider) blocksSignInLocked() bool {
	for _, it := range p.items {
		if !it.Adopted && (it.State == cloud.StateStarting || it.State == cloud.StateActive) {
			return true
		}
	}
	return false
}

func (p *Provider) liveOwnedLocked() int {
	n := 0
	for _, it := range p.items {
		if it.Adopted {
			continue
		}
		switch it.State {
		case cloud.StateStarting, cloud.StateActive, cloud.StateStopping:
			n++
		}
	}
	return n
}

// SignOut refuses while Loupe holds active non-adopted Limrun sessions, then
// clears stored API key credentials and logs out of the CLI when CLI-authed.
func (p *Provider) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	p.mu.Lock()
	if p.accountBusy {
		p.mu.Unlock()
		return cloud.AccountStatus{}, fmt.Errorf("%w: a %s credential change is already in progress", cloud.ErrConflict, providerLabel)
	}
	if p.liveOwnedLocked() > 0 {
		p.mu.Unlock()
		return cloud.AccountStatus{}, fmt.Errorf("%w: stop active %s devices before signing out", cloud.ErrConflict, providerLabel)
	}
	p.accountBusy = true
	p.mu.Unlock()
	defer p.endAccountChange()

	if p.creds != nil {
		if err := p.creds.Delete(providerID); err != nil {
			return cloud.AccountStatus{}, fmt.Errorf("limrun: clear credentials: %w", err)
		}
	}

	if p.cliAvailable() {
		if w, err := p.whoami(ctx, p.cliEnvWithKey("")); err == nil && w.Authenticated {
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, _ = p.runCLI(cctx, p.cliEnvWithKey(""), "logout")
			cancel()
		}
	}
	p.record(map[string]any{"op": "sign-out"})
	return p.Account(ctx), nil
}

// Catalog returns the Limrun models loupe can start. `lim` has no catalog
// command, so the list is static: the enums its create commands accept.
func (p *Provider) Catalog(context.Context, string) (cloud.Catalog, error) {
	return staticCatalog(), nil
}

func buildCatalog(models []cloud.CatalogModel) cloud.Catalog {
	byPlatform := map[string][]cloud.CatalogModel{}
	out := make([]cloud.CatalogModel, 0, len(models))
	for _, m := range models {
		plat := strings.ToLower(strings.TrimSpace(m.Platform))
		if plat == "" {
			continue
		}
		m.Platform = plat
		out = append(out, m)
		byPlatform[plat] = append(byPlatform[plat], m)
	}
	return cloud.Catalog{
		Platforms: byPlatform,
		Models:    out,
	}
}

// Sessions lists tracked Limrun sessions. When sync is true and the CLI is
// available, running remote instances not already tracked are adopted.
func (p *Provider) Sessions(ctx context.Context, syncRemote bool) ([]cloud.Session, error) {
	if syncRemote && p.cliAvailable() {
		p.syncAdopted(ctx)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotLocked(), nil
}

// parseInstanceList decodes `lim <platform> list --json`: a bare array, or
// an object with "instances" or "items". ok is false for anything else, so
// an error object is never read as an empty account.
func parseInstanceList(out []byte) (list []limInstanceInfo, ok bool) {
	out = bytes.TrimSpace(out)
	if string(out) == "null" {
		return nil, true
	}
	if json.Unmarshal(out, &list) == nil {
		return list, true
	}
	var wrap struct {
		Instances *[]limInstanceInfo `json:"instances"`
		Items     *[]limInstanceInfo `json:"items"`
	}
	if json.Unmarshal(out, &wrap) != nil {
		return nil, false
	}
	switch {
	case wrap.Instances != nil:
		return *wrap.Instances, true
	case wrap.Items != nil:
		return *wrap.Items, true
	}
	return nil, false
}

// syncAdopted adds running remote instances loupe does not own as adopted
// rows, and drops adopted rows whose instance a successful listing no longer
// shows. A platform whose listing failed or did not parse is left as is.
func (p *Provider) syncAdopted(ctx context.Context) {
	for _, plat := range []string{"android", "ios"} {
		// Read before the call: a session that turns active after this
		// instant may be missing from the listing only because it is newer.
		listedAt := p.now()
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out, err := p.runCLI(cctx, p.cliEnv(), plat, "list", "--json", "--all")
		cancel()
		if err != nil {
			continue
		}
		list, ok := parseInstanceList(out)
		if !ok {
			continue
		}
		seen := map[string]bool{}
		p.mu.Lock()
		for _, inst := range list {
			id := inst.instanceID()
			// --all lists terminated and still-provisioning instances too.
			// Only a ready one is a device loupe can drive, and an adopted
			// row whose instance is no longer ready is dropped below.
			if !validInstanceID(id) || !inst.ready() {
				continue
			}
			seen[id] = true
			if p.findBySessionIDLocked(id) != nil {
				continue
			}
			it := &persistedItem{
				Key:       newKey(),
				SessionID: id,
				Platform:  plat,
				Model:     inst.Model,
				OSVersion: inst.osVersion(),
				State:     cloud.StateActive,
				Adopted:   true,
				ViewerURL: inst.viewerURL(),
				StartedAt: p.now().UTC(),
				ActiveAt:  p.now().UTC(),
			}
			if exp := inst.expiresAt(); !exp.IsZero() {
				it.ExpiresAt = exp
			}
			if plat == "ios" {
				it.Target = "limrun:" + id
			}
			p.items = append(p.items, it)
		}
		kept := p.items[:0]
		for _, it := range p.items {
			if it.Adopted && it.Platform == plat && !seen[it.SessionID] && !p.stopping[it.Key] {
				delete(p.relAt, it.Key)
				delete(p.relWait, it.Key)
				continue
			}
			kept = append(kept, it)
		}
		clear(p.items[len(kept):])
		p.items = kept
		ended := p.endStaleLocked(plat, list, listedAt)
		p.mu.Unlock()
		p.finishStale(ended)
	}
}

// staleSession is what an ended session leaves to tear down once p.mu is
// released.
type staleSession struct {
	key, target, platform, why string
	tunnelClose                func() error
	ios                        *IOSTarget
}

// endStaleLocked ends the active sessions loupe owns on plat that a
// successful listing shows terminated, or does not show at all. listedAt is
// read before the list call, so a session that became active after it is
// never judged by a listing that predates it; one active for less than
// reconcileGrace is left too. Adopted rows (syncAdopted drops those),
// sessions still starting, stopping, or reconnecting, and rows without an
// instance ID are skipped. The ended item leaves the table, as a released one
// does. Callers hold p.mu and pass the result to finishStale after unlocking.
func (p *Provider) endStaleLocked(plat string, list []limInstanceInfo, listedAt time.Time) []staleSession {
	status := make(map[string]string, len(list))
	for _, inst := range list {
		if id := inst.instanceID(); id != "" {
			status[id] = inst.Status.State
		}
	}
	var out []staleSession
	for _, it := range append([]*persistedItem(nil), p.items...) {
		// A row mid-reconnect is not skipped: a terminated Android instance is
		// exactly what keeps reconnectAndroid trying for connectTimeout, and it
		// re-finds the row afterwards and closes a tunnel it opened for a row
		// that has since ended.
		if it.Adopted || it.Platform != plat || it.State != cloud.StateActive || it.SessionID == "" ||
			p.stopping[it.Key] {
			continue
		}
		if !it.ActiveAt.IsZero() && listedAt.Sub(it.ActiveAt) < reconcileGrace {
			continue
		}
		st, listed := status[it.SessionID]
		why := ""
		switch {
		case !listed:
			why = "missing from the instance list"
		case st == "terminated":
			why = "instance terminated"
		default:
			continue
		}
		it.State = cloud.StateEnded
		it.Reason = "terminated"
		it.EndedAt = p.now().UTC()
		s := staleSession{key: it.Key, target: it.Target, platform: plat, why: why,
			tunnelClose: p.tunnels[it.Key], ios: p.iosTargets[it.Key]}
		it.Target = ""
		delete(p.tunnels, it.Key)
		delete(p.iosTargets, it.Key)
		delete(p.retryAt, it.Key)
		delete(p.retryWait, it.Key)
		delete(p.relAt, it.Key)
		delete(p.relWait, it.Key)
		p.removeLocked(it.Key)
		out = append(out, s)
	}
	if len(out) > 0 {
		_ = p.saveLocked()
	}
	return out
}

// finishStale closes the local side of sessions endStaleLocked ended: the ADB
// tunnel or the iOS control and keepAlive loop, then the registered target.
func (p *Provider) finishStale(ended []staleSession) {
	for _, s := range ended {
		if s.tunnelClose != nil {
			_ = s.tunnelClose()
		}
		if s.ios != nil {
			s.ios.shutdown()
		}
		if s.target != "" && p.unregister != nil {
			p.unregister(s.target, "shutDown")
		}
		p.record(map[string]any{"op": "terminated", "key": s.key, "platform": s.platform, "reason": "terminated", "why": s.why})
	}
}

// reconcile lists each platform that has an active owned session and ends the
// ones the account no longer has. A listing that fails or does not parse
// changes nothing.
func (p *Provider) reconcile(ctx context.Context) {
	defer func() {
		p.mu.Lock()
		p.reconciling = false
		p.mu.Unlock()
		p.reconciles.Done()
	}()
	for _, plat := range []string{"android", "ios"} {
		if ctx.Err() != nil {
			return
		}
		listedAt := p.now()
		p.mu.Lock()
		due := false
		for _, it := range p.items {
			if !it.Adopted && it.Platform == plat && it.State == cloud.StateActive && it.SessionID != "" &&
				!p.stopping[it.Key] && (it.ActiveAt.IsZero() || listedAt.Sub(it.ActiveAt) >= reconcileGrace) {
				due = true
				break
			}
		}
		closing := p.closing
		p.mu.Unlock()
		if !due || closing {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out, err := p.runCLI(cctx, p.cliEnv(), plat, "list", "--json", "--all")
		cancel()
		if err != nil {
			continue
		}
		list, ok := parseInstanceList(out)
		if !ok {
			continue
		}
		p.mu.Lock()
		var ended []staleSession
		if !p.closing {
			ended = p.endStaleLocked(plat, list, listedAt)
		}
		p.mu.Unlock()
		p.finishStale(ended)
	}
}

func (p *Provider) snapshotLocked() []cloud.Session {
	out := make([]cloud.Session, 0, len(p.items))
	for _, it := range p.items {
		if it.State == cloud.StateEnded {
			continue
		}
		s := cloud.Session{
			Key:       it.Key,
			Provider:  providerID,
			SessionID: it.SessionID,
			Target:    it.Target,
			Platform:  it.Platform,
			Model:     it.Model,
			OSVersion: it.OSVersion,
			Scope:     it.Scope,
			State:     it.State,
			Reason:    it.Reason,
			Error:     it.Error,
			StopError: it.StopError,
			Adopted:   it.Adopted,
			ViewerURL: it.ViewerURL,
			StartedAt: it.StartedAt,
		}
		if !it.ExpiresAt.IsZero() {
			s.ExpiresAt = it.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, s)
	}
	return out
}

// Start provisions a new Limrun Android emulator or iOS simulator asynchronously
// and returns its tracking key immediately.
func (p *Provider) Start(_ context.Context, req cloud.StartRequest) (cloud.StartResponse, error) {
	if !p.cliAvailable() {
		return cloud.StartResponse{}, cloud.ErrNotInstalled
	}
	plat := strings.ToLower(strings.TrimSpace(req.Platform))
	if plat == "" {
		plat = "android"
	}
	if plat != "android" && plat != "ios" {
		return cloud.StartResponse{}, fmt.Errorf("%w: unsupported Limrun platform %q (want android or ios)", cloud.ErrBadRequest, req.Platform)
	}
	req.Platform = plat
	ca, err := resolveCreate(req)
	if err != nil {
		return cloud.StartResponse{}, err
	}
	req.Model, req.OSVersion = ca.Model, ca.OSVersion

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: loupe is shutting down", cloud.ErrConflict)
	}
	if p.stateErr != nil {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: %s state file is unreadable; it was kept aside, check it and restart loupe", cloud.ErrConflict, providerLabel)
	}
	if p.accountBusy {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: credentials are being changed; retry once that finishes", cloud.ErrBusy)
	}
	if live, max := p.liveOwnedLocked(), cloud.MaxSessions(); live >= max {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: %d %s devices already reserved or releasing (limit %d, set %s)", cloud.ErrBusy, live, providerLabel, max, cloud.EnvMaxSessions)
	}
	key := newKey()
	it := &persistedItem{
		Key:       key,
		Platform:  plat,
		Model:     req.Model,
		OSVersion: req.OSVersion,
		Scope:     req.Scope,
		State:     cloud.StateStarting,
		StartedAt: p.now().UTC(),
	}
	p.items = append(p.items, it)
	if err := p.saveLocked(); err != nil {
		p.removeLocked(key)
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: save %s state: %v", cloud.ErrUpstream, providerLabel, err)
	}
	p.starting.Add(1)
	p.mu.Unlock()

	p.record(map[string]any{"op": "start", "key": key, "platform": plat, "model": req.Model})
	go p.runStart(key, req)
	return cloud.StartResponse{Key: key}, nil
}

type limInstanceInfo struct {
	ID           string  `json:"id"`
	InstanceID   string  `json:"instance_id"`
	InstanceIDCC string  `json:"instanceId"`
	Model        string  `json:"model"`
	OSVersion    string  `json:"os_version"`
	OSVersionCC  string  `json:"osVersion"`
	Token        string  `json:"token"`
	AuthToken    string  `json:"auth_token"`
	AccessToken  string  `json:"access_token"`
	ViewerURL    string  `json:"viewer_url"`
	ViewerURLCC  string  `json:"viewerUrl"`
	ExpiresAt    string  `json:"expires_at"`
	ExpiresAtCC  string  `json:"expiresAt"`
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	ScreenWidth  int     `json:"screen_width"`
	ScreenHeight int     `json:"screen_height"`
	Scale        float64 `json:"scale"`

	// Nested resource shape (docs.limrun.com/reference/instances):
	// metadata.id and status.{token,endpointWebSocketUrl}. Preferred over
	// the flat fields when present.
	Metadata limMetadata `json:"metadata"`
	Status   limStatus   `json:"status"`

	ConsoleURL string `json:"consoleUrl"`
}

type limMetadata struct {
	ID string `json:"id"`
}

type limStatus struct {
	// State is unknown|creating|assigned|ready|terminating|terminated.
	State string `json:"state"`
	// Token authorizes the instance's control API. StreamToken opens the
	// screen-streaming WebSocket and nothing else (least privilege), and
	// SignedStreamURL carries it pre-signed.
	Token                string `json:"token"`
	StreamToken          string `json:"streamToken"`
	SignedStreamURL      string `json:"signedStreamUrl"`
	EndpointWebSocketURL string `json:"endpointWebSocketUrl"`
	APIURL               string `json:"apiUrl"`
	ConsoleURL           string `json:"consoleUrl"`
	ErrorMessage         string `json:"errorMessage"`
}

// UnmarshalJSON accepts any JSON value: a flat-shape response may carry
// "status" as a plain string, which must not fail the whole decode.
func (m *limMetadata) UnmarshalJSON(b []byte) error {
	type plain limMetadata
	var v plain
	if json.Unmarshal(b, &v) == nil {
		*m = limMetadata(v)
	}
	return nil
}

func (s *limStatus) UnmarshalJSON(b []byte) error {
	type plain limStatus
	var v plain
	if json.Unmarshal(b, &v) == nil {
		*s = limStatus(v)
	}
	return nil
}

func (i limInstanceInfo) instanceID() string {
	return firstNonEmpty(i.Metadata.ID, i.ID, i.InstanceID, i.InstanceIDCC)
}

func (i limInstanceInfo) osVersion() string {
	return firstNonEmpty(i.OSVersion, i.OSVersionCC)
}

// ready reports whether the instance can be driven: status.state is "ready".
// An instance listed with --all in any other state (creating, assigned,
// terminating, terminated) is not a device.
func (i limInstanceInfo) ready() bool { return i.Status.State == "ready" }

// signalingURL is where the iOS control socket is dialed: status.apiUrl with
// the scheme moved to wss and "/signaling" appended. The token is not part of
// it; DialWSConn adds it as a query parameter. Empty when the instance has no
// apiUrl. Whether the host is one the token may be sent to is decided at dial
// time, by instanceOrigin.
func (i limInstanceInfo) signalingURL() string {
	return signalingURLFrom(i.Status.APIURL)
}

// authToken is the instance control token (status.token). It authorizes the
// signaling socket's performActions and deviceInfo requests.
func (i limInstanceInfo) authToken() string {
	return firstNonEmpty(i.Status.Token, i.Token, i.AuthToken, i.AccessToken)
}

// viewerURL is the link shown to the user: the explicit viewer URL, else the
// console URL (top-level or under status). A URL that is not https on a
// Limrun host is dropped, since the UI renders it as a link.
func (i limInstanceInfo) viewerURL() string {
	for _, u := range []string{i.ViewerURL, i.ViewerURLCC, i.Status.ConsoleURL, i.ConsoleURL} {
		if limrunURLAllowed(u) {
			return u
		}
	}
	return ""
}

// limrunURLAllowed reports whether raw is an https URL on *.limrun.com,
// *.limrun.app, or the older limrun.net and limrun.dev domains.
func limrunURLAllowed(raw string) bool {
	return strings.TrimSpace(raw) != "" && streamOrigins.Check(raw) == nil
}

// instanceIDProbe reads only the id fields, so a malformed optional field
// elsewhere in the create output cannot hide a valid instance id.
type instanceIDProbe struct {
	ID           json.RawMessage `json:"id"`
	InstanceID   json.RawMessage `json:"instance_id"`
	InstanceIDCC json.RawMessage `json:"instanceId"`
	Metadata     json.RawMessage `json:"metadata"`
}

func rawString(b json.RawMessage) string {
	var s string
	if json.Unmarshal(b, &s) == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

// extractInstanceID returns the instance id from lim create output, nested
// metadata.id first, without decoding any other field.
func extractInstanceID(out []byte) string {
	var probe instanceIDProbe
	if json.Unmarshal(out, &probe) != nil {
		return ""
	}
	var meta struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(probe.Metadata, &meta)
	return firstNonEmpty(rawString(meta.ID), rawString(probe.ID), rawString(probe.InstanceID), rawString(probe.InstanceIDCC))
}

func (i limInstanceInfo) expiresAt() time.Time {
	raw := firstNonEmpty(i.ExpiresAt, i.ExpiresAtCC)
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func (i limInstanceInfo) dimensions() (int, int) {
	w, h := i.Width, i.Height
	if w <= 0 {
		w = i.ScreenWidth
	}
	if h <= 0 {
		h = i.ScreenHeight
	}
	return w, h
}

func (p *Provider) runStart(key string, req cloud.StartRequest) {
	defer p.starting.Done()

	base := p.startCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, startTimeout)
	defer cancel()

	// --no-open: without it `lim create` opens the console in a browser on the
	// host once the instance is ready. Start already resolved Model and
	// OSVersion to the CLI's enums, and there is no --api flag.
	args := []string{req.Platform, "create", "--json", "--no-open"}
	if req.Platform == "android" {
		// `lim android create` connects by default and runs the tunnel as a
		// detached background daemon, which would be a second tunnel beside
		// the one loupe starts and owns in finishStartAndroid.
		args = append(args, "--no-connect")
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.OSVersion != "" {
		args = append(args, "--os-version", req.OSVersion)
	}

	out, err := p.runCLI(ctx, p.cliEnv(), args...)
	if err != nil {
		p.failStart(key, err)
		return
	}
	instanceID := extractInstanceID(out)
	if instanceID == "" {
		p.failStart(key, errors.New("limrun: create response missing instance id; an instance may exist, check the Limrun console"))
		return
	}
	if !validInstanceID(instanceID) {
		// Not safe to pass back to `lim delete`; nothing loupe can release.
		p.failStart(key, errors.New("limrun: create returned an invalid instance id"))
		return
	}

	// Record the id before decoding anything else, so a bad optional field
	// below leaves a releasable record instead of a leaked instance.
	p.mu.Lock()
	closing := p.closing
	var saveErr error
	if it := p.findLocked(key); it != nil {
		it.SessionID = instanceID
		if closing {
			it.State = cloud.StateStopping
			it.Reason = "shutdown"
		}
		saveErr = p.saveLocked()
	}
	p.mu.Unlock()

	if closing {
		_ = p.releaseItem(context.Background(), key)
		return
	}
	if saveErr != nil {
		// A session loupe could not record is released now rather than
		// left to leak if loupe crashes.
		p.releaseFailedStart(key, errors.New("limrun: could not save session state"))
		return
	}

	var info limInstanceInfo
	if err := json.Unmarshal(out, &info); err != nil {
		p.releaseFailedStart(key, errors.New("limrun: could not read the create response; the instance is being released"))
		return
	}
	if st := info.Status.State; st != "" && st != "ready" {
		got, err := p.waitReady(ctx, req.Platform, instanceID)
		if err != nil {
			p.releaseFailedStart(key, err)
			return
		}
		info = got
	}
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		if info.Model != "" {
			it.Model = info.Model
		}
		if ov := info.osVersion(); ov != "" {
			it.OSVersion = ov
		}
		if v := info.viewerURL(); v != "" {
			it.ViewerURL = v
		}
		if exp := info.expiresAt(); !exp.IsZero() {
			it.ExpiresAt = exp
		}
		saveErr = p.saveLocked()
	}
	p.mu.Unlock()
	if saveErr != nil {
		p.releaseFailedStart(key, errors.New("limrun: could not save session state"))
		return
	}

	if req.Platform == "android" {
		p.finishStartAndroid(ctx, key, instanceID)
	} else {
		p.finishStartIOS(key, instanceID, info)
	}
}

// readyPollInterval is how often waitReady re-reads an instance that was not
// ready when create returned. Tests shorten it.
var readyPollInterval = 2 * time.Second

// waitReady polls `lim <platform> get` until status.state is "ready". A
// terminating or terminated instance, or one with an errorMessage, ends the
// wait with an error.
func (p *Provider) waitReady(ctx context.Context, plat, id string) (limInstanceInfo, error) {
	for {
		out, err := p.runCLI(ctx, p.cliEnv(), plat, "get", id, "--json")
		if err == nil {
			var info limInstanceInfo
			if json.Unmarshal(out, &info) == nil {
				switch {
				case info.ready():
					return info, nil
				case info.Status.State == "terminating" || info.Status.State == "terminated":
					return info, fmt.Errorf("limrun: instance is %s before it became ready", info.Status.State)
				case info.Status.ErrorMessage != "":
					return info, fmt.Errorf("limrun: instance failed to start: %s", cloud.Sanitize(info.Status.ErrorMessage))
				}
			}
		} else if ctx.Err() != nil {
			return limInstanceInfo{}, fmt.Errorf("limrun: waiting for the instance to be ready: %w", ctx.Err())
		}
		select {
		case <-ctx.Done():
			return limInstanceInfo{}, fmt.Errorf("limrun: waiting for the instance to be ready: %w", ctx.Err())
		case <-time.After(readyPollInterval):
		}
	}
}

func (p *Provider) failStart(key string, err error) {
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		it.State = cloud.StateFailed
		it.Error = err.Error()
		it.EndedAt = p.now().UTC()
		p.pruneFailedLocked()
		_ = p.saveLocked()
	}
	p.mu.Unlock()
	p.record(map[string]any{"op": "start-failed", "key": key, "err": err.Error()})
}

// releaseFailedStart keeps a start that failed after the instance was
// created as a Stopping record until `lim delete` succeeds; the watcher
// retries it. Once deleted it shows as Failed with err.
func (p *Provider) releaseFailedStart(key string, err error) {
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		it.State = cloud.StateStopping
		if it.Reason != "shutdown" {
			it.Reason = "start-failed"
		}
		it.Error = err.Error()
		_ = p.saveLocked()
	}
	p.mu.Unlock()
	p.record(map[string]any{"op": "start-failed", "key": key, "err": err.Error()})
	_ = p.releaseItem(context.Background(), key)
}

func (p *Provider) pruneFailedLocked() {
	n := 0
	for _, it := range p.items {
		if it.State == cloud.StateFailed {
			n++
		}
	}
	for i := 0; n > cloud.MaxFailedKept && i < len(p.items); {
		if p.items[i].State == cloud.StateFailed {
			p.items = append(p.items[:i], p.items[i+1:]...)
			n--
			continue
		}
		i++
	}
}

func (p *Provider) finishStartAndroid(ctx context.Context, key, instanceID string) {
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	serial, closeFn, err := p.connectAndroid(cctx, instanceID)
	cancel()
	if err != nil {
		p.releaseFailedStart(key, err)
		return
	}

	p.mu.Lock()
	it := p.findLocked(key)
	if p.closing || it == nil || it.State != cloud.StateStarting {
		// Shut down or released while the tunnel opened: the tunnel is
		// never stored, so close it here.
		closing := p.closing
		p.mu.Unlock()
		if closeFn != nil {
			_ = closeFn()
		}
		if closing {
			_ = p.releaseItem(context.Background(), key)
		}
		return
	}
	it.Target = serial
	it.State = cloud.StateActive
	it.ActiveAt = p.now().UTC()
	it.Error = ""
	if closeFn != nil {
		p.tunnels[key] = closeFn
	}
	_ = p.saveLocked()
	p.mu.Unlock()
	p.record(map[string]any{"op": "active", "key": key, "platform": "android", "target": serial, "sessionId": instanceID})
}

func (p *Provider) finishStartIOS(key, instanceID string, info limInstanceInfo) {
	p.mu.Lock()
	it := p.findLocked(key)
	if it == nil || p.closing {
		p.mu.Unlock()
		if p.closing {
			_ = p.releaseItem(context.Background(), key)
		}
		return
	}
	model := firstNonEmpty(info.Model, it.Model)
	osVer := firstNonEmpty(info.osVersion(), it.OSVersion)
	p.mu.Unlock()

	w, h := info.dimensions()
	tgt := &IOSTarget{
		instanceID: instanceID,
		model:      model,
		osVersion:  osVer,
		endpoint:   info.signalingURL(),
		token:      info.authToken(),
		// Video is WebRTC signaled over the endpoint socket, which only the
		// stream token opens (ios_rtc.go).
		videoEndpoint: socketURLFrom(info.Status.EndpointWebSocketURL),
		videoToken:    info.Status.StreamToken,
		runCLI:        p.runCLI,
		envFn:         p.cliEnv,
		dial:          p.dialIOSStream,
		now:           p.now,
		trace:         p.trace,
		width:         w,
		height:        h,
		scale:         info.Scale,

		keepAliveEvery: p.keepAliveEvery,
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		_ = p.releaseItem(context.Background(), key)
		return
	}
	cur := p.findLocked(key)
	if cur == nil || cur.State != cloud.StateStarting {
		// Stopped or dropped while the target was being built: the stop path
		// owns the release, and nothing was registered.
		p.mu.Unlock()
		return
	}
	cur.Target = tgt.ID()
	cur.State = cloud.StateActive
	cur.ActiveAt = p.now().UTC()
	cur.Error = ""
	p.iosTargets[key] = tgt
	_ = p.saveLocked()
	p.mu.Unlock()

	if p.register != nil {
		p.register(tgt)
	}

	// A Stop can run between the state change above and the registration:
	// it unregisters a target that does not exist yet and drops tgt from
	// iosTargets. Undo the registration it could not.
	p.mu.Lock()
	stale := p.iosTargets[key] != tgt
	p.mu.Unlock()
	if stale {
		if p.unregister != nil {
			p.unregister(tgt.ID(), "shutDown")
		}
		tgt.shutdown()
		return
	}
	// Keep the instance alive for headless use (no viewer stream).
	tgt.startKeepAlive()
	p.record(map[string]any{"op": "active", "key": key, "platform": "ios", "target": tgt.ID(), "sessionId": instanceID})
}

// androidConnectArgs is `lim android connect --id <id> --no-detach`. The
// instance is a flag, not a positional, and the command detaches into a
// background daemon unless told not to; loupe owns the process so closing the
// tunnel is killing it.
func androidConnectArgs(instanceID string) []string {
	return []string{"android", "connect", "--id", instanceID, "--no-detach"}
}

var adbSerialPattern = lazyregexp.New(`\b(?:localhost|127\.0\.0\.1):(\d{2,5})\b`)

// connectAndroid opens the ADB tunnel and refuses any serial that is not a
// loopback ADB address, since loupe later registers and unregisters it.
func (p *Provider) connectAndroid(ctx context.Context, instanceID string) (string, func() error, error) {
	serial, closeFn, err := p.openADBTunnel(ctx, instanceID)
	if err != nil {
		return "", nil, err
	}
	if !canonicalADBSerial(serial) {
		if closeFn != nil {
			_ = closeFn()
		}
		return "", nil, errors.New("limrun android connect: tunnel did not report a loopback adb serial")
	}
	return serial, closeFn, nil
}

func (p *Provider) openADBTunnel(ctx context.Context, instanceID string) (string, func() error, error) {
	env := p.cliEnv()
	if p.startTunnelFn != nil {
		return p.startTunnelFn(ctx, env, instanceID)
	}
	if p.runCLIHook != nil {
		out, err := p.runCLI(ctx, env, androidConnectArgs(instanceID)...)
		if err != nil {
			return "", nil, err
		}
		serial := parseADBSerial(out)
		if serial == "" {
			return "", nil, errors.New("limrun android connect: no adb serial in output")
		}
		return serial, func() error { return nil }, nil
	}

	bin := p.cliPath()
	if bin == "" {
		return "", nil, cloud.ErrNotInstalled
	}
	tunnelCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(tunnelCtx, bin, androidConnectArgs(instanceID)...)
	cmd.Env = childEnv(env)

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		return "", nil, fmt.Errorf("lim android connect: %w", err)
	}

	// exited is closed once the process is reaped, so any number of
	// closers can wait on it.
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		_ = pw.Close()
		close(exited)
	}()

	serialCh := make(chan string, 1)
	var readErr error // set before serialCh closes
	go func() {
		readErr = scanTunnelOutput(pr, func(serial string) { serialCh <- serial })
		close(serialCh)
	}()

	var closeOnce sync.Once
	closeFn := func() error {
		closeOnce.Do(func() {
			cancel()
			_ = pr.Close()
		})
		<-exited
		return nil
	}

	select {
	case serial, ok := <-serialCh:
		if !ok || serial == "" {
			// Stop the child and the reader before waiting: a child blocked
			// writing to a pipe nobody reads never exits, and cmd.Wait waits
			// for the copy goroutine behind that pipe.
			cancel()
			_ = pr.Close()
			<-exited
			if readErr != nil && !errors.Is(readErr, io.ErrClosedPipe) {
				return "", nil, fmt.Errorf("lim android connect: reading output: %w", readErr)
			}
			if err := waitErr; err != nil {
				return "", nil, fmt.Errorf("lim android connect: %w", err)
			}
			return "", nil, errors.New("lim android connect: exited before reporting adb serial")
		}
		return serial, closeFn, nil
	case <-ctx.Done():
		_ = closeFn()
		return "", nil, fmt.Errorf("lim android connect: %w", ctx.Err())
	}
}

// maxTunnelLine bounds how much of one output line is kept for parsing.
const maxTunnelLine = 64 << 10

// scanTunnelOutput reads r to EOF, calling found once with the first adb
// serial it sees. A line longer than maxTunnelLine is truncated rather than
// ending the scan, and the reader keeps draining after the serial is found
// so the child never blocks on a full pipe.
func scanTunnelOutput(r io.Reader, found func(string)) error {
	br := bufio.NewReaderSize(r, 4096)
	var line []byte
	done := false
	for {
		chunk, isPrefix, err := br.ReadLine()
		if room := maxTunnelLine - len(line); room > 0 {
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
		}
		if !isPrefix && len(line) > 0 {
			if !done {
				if s := parseADBSerial(line); s != "" {
					done = true
					found(s)
				}
			}
			line = line[:0]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func parseADBSerial(b []byte) string {
	var j struct {
		Serial string `json:"serial"`
		ADB    string `json:"adb"`
		Host   string `json:"host"`
		Port   int    `json:"port"`
	}
	if json.Unmarshal(bytes.TrimSpace(b), &j) == nil {
		if j.Serial != "" {
			return j.Serial
		}
		if j.ADB != "" {
			return j.ADB
		}
		if j.Port > 0 {
			host := j.Host
			if host == "" {
				host = "localhost"
			}
			return fmt.Sprintf("%s:%d", host, j.Port)
		}
	}
	if m := adbSerialPattern.FindString(string(b)); m != "" {
		return m
	}
	return ""
}

// Stop stops a Limrun session identified by key, target ID, or instance ID.
func (p *Provider) Stop(ctx context.Context, keyOrTarget string) ([]cloud.Session, error) {
	if keyOrTarget == "" {
		return nil, fmt.Errorf("%w: key or target is required", cloud.ErrBadRequest)
	}
	p.mu.Lock()
	it := p.findByKeyOrTargetLocked(keyOrTarget)
	if it == nil {
		p.mu.Unlock()
		return nil, cloud.ErrNotFound
	}
	if it.State == cloud.StateFailed {
		p.removeLocked(it.Key)
		_ = p.saveLocked()
		out := p.snapshotLocked()
		p.mu.Unlock()
		return out, nil
	}
	if it.State == cloud.StateStarting {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: device is still starting; stop it once it is active", cloud.ErrConflict)
	}
	if p.stopping[it.Key] {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: device is already stopping", cloud.ErrConflict)
	}
	it.State = cloud.StateStopping
	it.Reason = "released"
	it.StopError = ""
	p.stopping[it.Key] = true
	p.releasing.Add(1)
	defer p.releasing.Done()
	key := it.Key
	_ = p.saveLocked()
	p.mu.Unlock()

	if err := p.releaseClaimed(ctx, key); err != nil {
		p.mu.Lock()
		out := p.snapshotLocked()
		p.mu.Unlock()
		return out, fmt.Errorf("%w: %v", cloud.ErrUpstream, err)
	}
	p.mu.Lock()
	out := p.snapshotLocked()
	p.mu.Unlock()
	return out, nil
}

func (p *Provider) releaseItem(ctx context.Context, key string) error {
	p.mu.Lock()
	if p.stopping[key] || p.findLocked(key) == nil {
		p.mu.Unlock()
		return nil
	}
	p.stopping[key] = true
	p.releasing.Add(1)
	p.mu.Unlock()
	defer p.releasing.Done()
	return p.releaseClaimed(ctx, key)
}

var _ cloud.Abandoner = (*Provider)(nil)

// Abandon drops a Stopping session whose release keeps failing. It tries
// the release once; if that fails the record is dropped anyway and the
// warning says the instance may still be billed.
func (p *Provider) Abandon(ctx context.Context, keyOrTarget string) ([]cloud.Session, string, error) {
	if keyOrTarget == "" {
		return nil, "", fmt.Errorf("%w: key or target is required", cloud.ErrBadRequest)
	}
	p.mu.Lock()
	it := p.findByKeyOrTargetLocked(keyOrTarget)
	if it == nil {
		p.mu.Unlock()
		return nil, "", cloud.ErrNotFound
	}
	if it.State != cloud.StateStopping {
		p.mu.Unlock()
		return nil, "", fmt.Errorf("%w: only a stopping session can be abandoned; stop it first", cloud.ErrConflict)
	}
	if p.stopping[it.Key] {
		p.mu.Unlock()
		return nil, "", fmt.Errorf("%w: a release is already in flight; retry once it finishes", cloud.ErrConflict)
	}
	p.stopping[it.Key] = true
	p.releasing.Add(1)
	key, sessionID := it.Key, it.SessionID
	p.mu.Unlock()
	defer p.releasing.Done()

	warning := ""
	if err := p.releaseClaimed(ctx, key); err != nil {
		warning = fmt.Sprintf("dropped the local record after a failed release; the %s instance %s may still be running and billed, so check the provider console", providerLabel, cloud.Sanitize(sessionID))
		p.mu.Lock()
		p.removeLocked(key)
		delete(p.relAt, key)
		delete(p.relWait, key)
		_ = p.saveLocked()
		p.mu.Unlock()
		p.record(map[string]any{"op": "abandoned", "key": key})
	}
	p.mu.Lock()
	out := p.snapshotLocked()
	p.mu.Unlock()
	return out, warning, nil
}

func (p *Provider) releaseClaimed(ctx context.Context, key string) error {
	defer func() {
		p.mu.Lock()
		delete(p.stopping, key)
		p.mu.Unlock()
	}()

	p.mu.Lock()
	it := p.findLocked(key)
	if it == nil {
		p.mu.Unlock()
		return nil
	}
	sessionID := it.SessionID
	plat := it.Platform
	// Detach the local target once, on the first attempt. A retry minutes
	// later must not unregister whatever device adb has since put on the same
	// localhost port.
	targetID := it.Target
	it.Target = ""
	if targetID != "" {
		_ = p.saveLocked()
	}
	adopted := it.Adopted
	tunnelClose := p.tunnels[key]
	delete(p.tunnels, key)
	iosTgt := p.iosTargets[key]
	delete(p.iosTargets, key)
	p.mu.Unlock()

	if tunnelClose != nil {
		_ = tunnelClose()
	}
	if iosTgt != nil {
		iosTgt.shutdown()
	}
	if targetID != "" && p.unregister != nil {
		p.unregister(targetID, "shutDown")
	}

	var relErr error
	if sessionID != "" && !adopted {
		if plat == "" {
			plat = "android"
		}
		if !validPlatform(plat) || !validInstanceID(sessionID) {
			relErr = errors.New("limrun: refusing to delete an invalid platform or instance id")
		} else {
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			_, relErr = p.runCLI(cctx, p.cliEnv(), plat, "delete", sessionID)
			cancel()
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.findLocked(key)
	if cur == nil {
		return relErr
	}
	if relErr != nil {
		cur.StopError = relErr.Error()
		p.relWait[key] = cloud.NextBackoff(p.relWait[key], watchInterval, maxBackoff)
		p.relAt[key] = p.now().Add(p.relWait[key])
		_ = p.saveLocked()
		p.record(map[string]any{"op": "release-failed", "key": key, "err": relErr.Error()})
		return relErr
	}
	delete(p.relAt, key)
	delete(p.relWait, key)
	cur.EndedAt = p.now().UTC()
	if cur.Reason == "start-failed" {
		cur.State = cloud.StateFailed
		cur.StopError = ""
		p.pruneFailedLocked()
	} else {
		cur.State = cloud.StateEnded
		p.removeLocked(key)
	}
	_ = p.saveLocked()
	p.record(map[string]any{"op": "released", "key": key, "platform": plat})
	return nil
}

// Decorations returns placeholder rows for starting Limrun sessions and
// cloud.Info attachments for active Android and iOS targets.
func (p *Provider) Decorations() []cloud.TargetDecoration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []cloud.TargetDecoration
	for _, it := range p.items {
		info := cloud.Info{
			Provider:  providerID,
			Key:       it.Key,
			SessionID: it.SessionID,
			ViewerURL: it.ViewerURL,
			Scope:     it.Scope,
		}
		if !it.ExpiresAt.IsZero() {
			info.ExpiresAt = it.ExpiresAt.UTC().Format(time.RFC3339)
		}
		switch it.State {
		case cloud.StateActive:
			if it.Target != "" {
				out = append(out, cloud.TargetDecoration{
					MatchTargetID: it.Target,
					Info:          info,
				})
			}
		case cloud.StateStarting:
			kind := "emulator"
			defaultLabel := "Limrun Android"
			if it.Platform == "ios" {
				kind = "cloud"
				defaultLabel = "Limrun iOS"
			}
			label := it.Model
			if label == "" {
				label = defaultLabel
			}
			out = append(out, cloud.TargetDecoration{
				Placeholder: &cloud.PlaceholderRow{
					ID:        "limrun-starting:" + it.Key,
					Kind:      kind,
					Label:     label,
					State:     cloud.StateStarting,
					Reason:    "Starting…",
					OS:        it.Platform,
					OSVersion: it.OSVersion,
				},
				Info: info,
			})
		}
	}
	return out
}

// Watch monitors active Android ADB tunnels (reconnecting when Presence drops),
// expires timed leases, and retries failed session deletions.
func (p *Provider) Watch(ctx context.Context) {
	t := time.NewTicker(watchInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.tick(ctx)
		}
	}
}

func (p *Provider) tick(ctx context.Context) {
	now := p.now()
	var toReconnect []string
	var toRetryRelease []string

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return
	}
	for _, it := range p.items {
		switch it.State {
		case cloud.StateStopping:
			if !p.stopping[it.Key] && it.SessionID != "" && !now.Before(p.relAt[it.Key]) {
				toRetryRelease = append(toRetryRelease, it.Key)
			}
		case cloud.StateActive:
			if !it.Adopted && !it.ExpiresAt.IsZero() && now.After(it.ExpiresAt) {
				// Stopping, so a failing delete backs off like any other.
				it.State = cloud.StateStopping
				it.Reason = "expired"
				_ = p.saveLocked()
				toRetryRelease = append(toRetryRelease, it.Key)
				continue
			}
			if it.Platform == "android" && p.presence != nil && it.Target != "" && !p.reconnecting[it.Key] {
				st := p.presence(it.Target)
				if st == "missing" || st == "offline" || st == "" {
					if now.Sub(it.ActiveAt) >= watchInterval && !now.Before(p.retryAt[it.Key]) {
						p.reconnecting[it.Key] = true
						toReconnect = append(toReconnect, it.Key)
					}
				} else if st == "device" {
					delete(p.retryAt, it.Key)
					delete(p.retryWait, it.Key)
				}
			}
		}
	}
	startReconcile := false
	switch {
	case p.reconcileAt.IsZero():
		// The first reconcile waits a full interval after the first tick.
		p.reconcileAt = now
	case !p.reconciling && now.Sub(p.reconcileAt) >= reconcileInterval && p.cliAvailable():
		p.reconcileAt = now
		p.reconciling = true
		p.reconciles.Add(1)
		startReconcile = true
	}
	p.mu.Unlock()

	if startReconcile {
		go p.reconcile(ctx)
	}
	for _, key := range toRetryRelease {
		go p.releaseItem(ctx, key)
	}
	for _, key := range toReconnect {
		go p.reconnectAndroid(ctx, key)
	}
}

func (p *Provider) reconnectAndroid(ctx context.Context, key string) {
	defer func() {
		p.mu.Lock()
		delete(p.reconnecting, key)
		p.mu.Unlock()
	}()

	p.mu.Lock()
	it := p.findLocked(key)
	if it == nil || it.State != cloud.StateActive || it.Platform != "android" || p.closing {
		p.mu.Unlock()
		return
	}
	sessionID := it.SessionID
	oldClose := p.tunnels[key]
	delete(p.tunnels, key)
	p.mu.Unlock()

	if oldClose != nil {
		_ = oldClose()
	}

	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	serial, closeFn, err := p.connectAndroid(cctx, sessionID)
	cancel()

	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.findLocked(key)
	if cur == nil || cur.State != cloud.StateActive {
		if err == nil && closeFn != nil {
			_ = closeFn()
		}
		return
	}
	if err != nil {
		cur.Error = err.Error()
		wait := p.retryWait[key]
		if wait == 0 {
			wait = watchInterval
		} else {
			wait *= 2
			if wait > maxBackoff {
				wait = maxBackoff
			}
		}
		p.retryWait[key] = wait
		p.retryAt[key] = p.now().Add(wait)
		_ = p.saveLocked()
		return
	}
	if cur.Target != "" && cur.Target != serial && p.unregister != nil {
		oldTarget := cur.Target
		go p.unregister(oldTarget, "shutDown")
	}
	cur.Target = serial
	cur.Error = ""
	if closeFn != nil {
		p.tunnels[key] = closeFn
	}
	delete(p.retryAt, key)
	delete(p.retryWait, key)
	_ = p.saveLocked()
}

// StopAll deletes all owned (non-adopted) Limrun sessions concurrently on exit.
//
// Known sessions are deleted at once, in parallel with in-flight starts,
// which are cancelled through their context; nothing waits on a start
// before deleting, so the exit budget in ctx goes to the deletes.
func (p *Provider) StopAll(ctx context.Context) {
	p.mu.Lock()
	p.closing = true
	var keys []string
	for _, it := range p.items {
		if it.Adopted {
			continue
		}
		if it.State == cloud.StateActive || it.State == cloud.StateStopping || (it.State == cloud.StateStarting && it.SessionID != "") {
			if it.State != cloud.StateStopping {
				it.State = cloud.StateStopping
				it.Reason = "shutdown"
			}
			keys = append(keys, it.Key)
		}
	}
	_ = p.saveLocked()
	p.mu.Unlock()
	if p.cancelStarts != nil {
		p.cancelStarts()
	}

	var wg sync.WaitGroup
	for _, k := range keys {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			_ = p.releaseItem(ctx, key)
		}(k)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		p.starting.Wait()
		// Releases already in flight (a tick or Stop) finish before shutdown
		// cancels their context.
		p.releasing.Wait()
		p.reconciles.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	// Anything a release did not reach (an item already dropped from the
	// table) still has a keepAlive loop to stop.
	p.mu.Lock()
	var left []*IOSTarget
	for k, tgt := range p.iosTargets {
		left = append(left, tgt)
		delete(p.iosTargets, k)
	}
	p.mu.Unlock()
	for _, tgt := range left {
		tgt.shutdown()
	}
}

func (p *Provider) findLocked(key string) *persistedItem {
	for _, it := range p.items {
		if it.Key == key {
			return it
		}
	}
	return nil
}

func (p *Provider) findBySessionIDLocked(id string) *persistedItem {
	for _, it := range p.items {
		if it.SessionID != "" && it.SessionID == id {
			return it
		}
	}
	return nil
}

func (p *Provider) findByKeyOrTargetLocked(keyOrTarget string) *persistedItem {
	for _, it := range p.items {
		if it.Key == keyOrTarget ||
			(it.Target != "" && it.Target == keyOrTarget) ||
			(it.SessionID != "" && it.SessionID == keyOrTarget) {
			return it
		}
	}
	return nil
}

func (p *Provider) removeLocked(key string) {
	for i, it := range p.items {
		if it.Key == key {
			p.items = append(p.items[:i], p.items[i+1:]...)
			return
		}
	}
}

var (
	instanceIDPattern = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	loopbackADBSerial = lazyregexp.New(`^(?:127\.0\.0\.1|localhost):([0-9]{1,5})$`)
)

func validPlatform(p string) bool { return p == "android" || p == "ios" }

// validInstanceID admits only IDs that are safe as a CLI argument.
func validInstanceID(id string) bool {
	return len(id) <= 128 && instanceIDPattern.MatchString(id)
}

// canonicalADBSerial reports whether s is a loopback ADB address with a
// port in range.
func canonicalADBSerial(s string) bool {
	m := loopbackADBSerial.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	port, err := strconv.Atoi(m[1])
	return err == nil && port > 0 && port <= 65535
}

// childEnv is the minimal environment for `lim`: PATH, HOME, proxies and
// LIM_* / LIMRUN_* only, so no other provider's secrets reach it.
func childEnv(extra []string) []string {
	return cloud.ChildEnv([]string{"LIM_", "LIMRUN_"}, extra...)
}

func newKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var (
	urlPattern        = lazyregexp.New(`(?i)\b(?:https?|wss?)://\S+`)
	bearerPattern     = lazyregexp.New(`(?i)\bBearer\s+\S+`)
	apiKeyAssignRegex = lazyregexp.New(`(?i)\bLIM(?:RUN)?_API_KEY=\S+`)
)

func redactSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "<redacted>")
		}
	}
	s = apiKeyAssignRegex.ReplaceAllStringFunc(s, func(m string) string {
		name, _, _ := strings.Cut(m, "=")
		return name + "=<redacted>"
	})
	s = bearerPattern.ReplaceAllString(s, "Bearer <redacted>")
	s = urlPattern.ReplaceAllString(s, "<url>")
	return s
}

func redactTextError(err error, text string) error {
	if err == nil || len(text) < 4 || !strings.Contains(err.Error(), text) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), text, "<text>"))
}

func extractEnvValue(env []string, name string) string {
	prefix := name + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func cliVerb(args []string) string {
	var words []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") || len(words) == 2 {
			break
		}
		words = append(words, a)
	}
	return strings.Join(words, " ")
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func clip(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}
