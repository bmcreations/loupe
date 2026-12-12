package argent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	acquireTimeout = 4 * time.Minute
	bootTimeout    = 2 * time.Minute
	callTimeout    = 45 * time.Second
	watchInterval  = 5 * time.Second
	maxBackoff     = 5 * time.Minute
	// keepaliveEvery is how often loupe pings the CLI daemon while a lease is
	// active, so the daemon's idle timeout does not release the machine.
	keepaliveEvery = time.Minute
	// anyModel is the one catalog entry: acquire takes no model, so the
	// simulator is whatever the leased machine offers.
	anyModel = "Any iOS simulator"
)

// Config configures an Argent Cloud provider.
type Config struct {
	FindCLI    func() string
	Creds      *cloud.CredStore
	StatePath  string
	Register   func(target.Target)
	Unregister func(id, reason string)
	Trace      func(map[string]any)

	// Optional test hooks. When nil, production defaults are used.
	RunCLI RunCLIFunc
	Now    func() time.Time
}

type leaseItem struct {
	Key       string    `json:"key"`
	Lease     Lease     `json:"lease"`
	Target    string    `json:"target,omitempty"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	Error     string    `json:"error,omitempty"`
	StopError string    `json:"stopError,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	ActiveAt  time.Time `json:"activeAt,omitempty"`
	EndedAt   time.Time `json:"endedAt,omitempty"`
	ReqModel  string    `json:"reqModel,omitempty"`
	ReqOS     string    `json:"reqOS,omitempty"`
	// OwnerKeyID is the ID (a hash, never the key) of the API key the lease
	// was acquired with, empty when it was acquired on the CLI's own login.
	// A release checks the daemon's login against it.
	OwnerKeyID string `json:"ownerKeyId,omitempty"`
}

// Provider implements cloud.Provider and cloud.Authenticator for Software
// Mansion's Argent Cloud remote iOS simulators.
type Provider struct {
	findCLI    func() string
	creds      *cloud.CredStore
	statePath  string
	register   func(target.Target)
	unregister func(id, reason string)
	trace      func(map[string]any)
	runCLI     RunCLIFunc
	now        func() time.Time

	mu        sync.Mutex
	items     []*leaseItem
	targets   map[string]*Target
	stopping  map[string]bool
	starting  sync.WaitGroup
	releasing sync.WaitGroup
	// lastKeepalive is when the watcher last pinged the CLI daemon.
	lastKeepalive time.Time
	// relAt/relWait back off release retries for Stopping leases.
	relAt   map[string]time.Time
	relWait map[string]time.Duration
	closing bool
	// loginMu serializes checks and changes of the CLI daemon's login, and
	// guards memLogin, the login record kept when there is no state file.
	loginMu  sync.Mutex
	memLogin loginRecord
	// accountBusy is held while SignIn or SignOut changes the credentials, so
	// no start can begin on a key that is being replaced or removed, and no
	// credential change can begin once a start has been admitted.
	accountBusy bool
	// stateErr is set when the state file could not be read. The file was
	// moved aside and no new lease starts until loupe restarts.
	stateErr     error
	startCtx     context.Context
	cancelStarts context.CancelFunc
}

var (
	_ cloud.Provider      = (*Provider)(nil)
	_ cloud.Authenticator = (*Provider)(nil)
)

// NewProvider constructs an Argent Cloud provider, loads any persisted lease
// state from cfg.StatePath, and schedules asynchronous release for crash-leftover
// leases so billed cloud simulators do not leak across restarts.
func NewProvider(cfg Config) (*Provider, error) {
	findFn := cfg.FindCLI
	if findFn == nil {
		findFn = func() string { return FindCLI("") }
	}
	runFn := cfg.RunCLI
	if runFn == nil {
		runFn = defaultRunCLI
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	p := &Provider{
		findCLI:    findFn,
		creds:      cfg.Creds,
		statePath:  cfg.StatePath,
		register:   cfg.Register,
		unregister: cfg.Unregister,
		trace:      cfg.Trace,
		runCLI:     runFn,
		now:        nowFn,
		targets:    map[string]*Target{},
		stopping:   map[string]bool{},
		relAt:      map[string]time.Time{},
		relWait:    map[string]time.Duration{},
	}
	p.startCtx, p.cancelStarts = context.WithCancel(context.Background())
	if err := p.load(); err != nil {
		p.stateErr = err
		return p, err
	}
	return p, nil
}

func (p *Provider) load() error {
	if p.statePath == "" {
		return nil
	}
	var saved []*leaseItem
	if err := cloud.LoadJSON(p.statePath, &saved); err != nil {
		return err
	}
	var orphans []*leaseItem
	for _, it := range saved {
		if it == nil {
			continue
		}
		switch it.State {
		case cloud.StateActive, cloud.StateStarting, cloud.StateStopping:
			if it.Lease.LeaseID != "" && ValidLeaseID(it.Lease.LeaseID) {
				it.State = cloud.StateStopping
				it.Reason = "orphan"
				orphans = append(orphans, it)
				p.items = append(p.items, it)
			}
		}
	}
	_ = p.saveLocked()
	for _, it := range orphans {
		p.releasing.Add(1)
		go func(key string) {
			defer p.releasing.Done()
			_ = p.releaseItem(context.Background(), key)
		}(it.Key)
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
	ev["provider"] = ProviderID
	p.trace(ev)
}

func (p *Provider) resolveCreds() (cloud.Credentials, string) {
	return p.creds.Resolve(ProviderID, envCreds)
}

func (p *Provider) apiKey() string {
	creds, _ := p.resolveCreds()
	return creds.APIKey
}

// execCLI runs the CLI with the inherited environment only. The API key is not
// added here: the CLI keeps its login in a background daemon, and only `login`
// receives the key (see loginWithKey).
func (p *Provider) execCLI(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
	bin := p.findCLI()
	if bin == "" {
		return nil, nil, cloud.ErrNotInstalled
	}
	return p.runCLI(ctx, bin, extraEnv, args...)
}

// loginWithKey runs `login --api-key` with the key in the environment, never
// argv. Every name the CLI reads is set, so an inherited value of any of them
// cannot outrank the key loupe resolved.
func (p *Provider) loginWithKey(ctx context.Context, key string) error {
	env := make([]string, 0, len(keyEnvNames))
	for _, name := range keyEnvNames {
		env = append(env, name+"="+key)
	}
	_, stderr, err := p.execCLI(ctx, env, "login", "--api-key")
	if err != nil {
		return cliError("login", stderr, err, key)
	}
	return nil
}

// Meta implements cloud.Provider.
func (p *Provider) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:        ProviderID,
		Label:     "Argent Cloud",
		Kind:      cloud.KindCustom,
		Platforms: []string{"ios"},
		AuthModes: []cloud.AuthMode{cloud.AuthAPIKey, cloud.AuthCLI},
	}
}

// Account implements cloud.Provider. Secrets never appear in the returned status.
func (p *Provider) Account(ctx context.Context) cloud.AccountStatus {
	bin := p.findCLI()
	acct := cloud.AccountStatus{
		CLIInstalled: bin != "",
	}
	creds, src := p.resolveCreds()
	if creds.APIKey != "" {
		acct.SignedIn = true
		acct.AuthMethod = src
	}
	if bin == "" {
		return acct
	}

	vctx, vcancel := context.WithTimeout(ctx, 5*time.Second)
	if out, _, err := p.runCLI(vctx, bin, nil, "--version"); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			if idx := strings.IndexByte(v, '\n'); idx >= 0 {
				v = strings.TrimSpace(v[:idx])
			}
			acct.CLIVersion = v
		}
	}
	vcancel()

	if !acct.SignedIn {
		if cliAcct, ok := p.checkCLIAuth(ctx, bin); ok {
			acct.SignedIn = true
			acct.AuthMethod = "cli"
			acct.Email = cliAcct.Email
			acct.Org = cliAcct.Org
		}
	}
	return acct
}

type cliAuthInfo struct {
	Email string
	Org   string
}

// statusLoggedInKeys are the booleans `status --json` may use for the login
// state; statusLoginKeys are the fields that hold an identity when it does
// not. The shape of `status --json` is not documented, so both lists are
// tolerant and unverified against a live account.
var (
	statusLoggedInKeys = []string{"logged_in", "loggedIn", "authenticated", "signed_in", "signedIn"}
	statusLoginKeys    = []string{"login", "user", "account", "email"}
)

// parseStatusLogin reads `status --json`: whether the CLI holds a login, and
// the email or org when it reports them. An explicit false wins; output with
// none of the known fields counts as not logged in.
func parseStatusLogin(out []byte) (cliAuthInfo, bool) {
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		return cliAuthInfo{}, false
	}
	info := cliAuthInfo{}
	for _, k := range []string{"email", "user_email"} {
		if v, ok := doc[k].(string); ok && v != "" {
			info.Email = v
		}
	}
	if v, ok := doc["org"].(string); ok {
		info.Org = v
	}
	for _, k := range statusLoggedInKeys {
		if v, ok := doc[k].(bool); ok {
			return info, v
		}
	}
	for _, k := range statusLoginKeys {
		switch v := doc[k].(type) {
		case string:
			if v != "" {
				if info.Email == "" && k == "email" {
					info.Email = v
				}
				return info, true
			}
		case map[string]any:
			if len(v) > 0 {
				if e, ok := v["email"].(string); ok && info.Email == "" {
					info.Email = e
				}
				return info, true
			}
		}
	}
	return info, false
}

// checkCLIAuth asks the CLI whether it already holds a login (`status --json`).
func (p *Provider) checkCLIAuth(ctx context.Context, bin string) (cliAuthInfo, bool) {
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _, err := p.runCLI(actx, bin, nil, "status", "--json")
	if err != nil {
		return cliAuthInfo{}, false
	}
	return parseStatusLogin(out)
}

// SignIn implements cloud.Authenticator. It validates and stores req.APIKey in
// CredStore and never logs or traces the secret.
func (p *Provider) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	key := strings.TrimSpace(req.APIKey)
	if !ValidAPIKey(key) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: valid apiKey is required", cloud.ErrBadRequest)
	}
	if strings.TrimSpace(req.Scope) != "" {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: Argent Cloud has no scopes", cloud.ErrBadRequest)
	}
	if p.creds == nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: credential store unavailable", cloud.ErrUpstream)
	}
	if err := p.beginAccountChange("stop Argent Cloud devices before changing the API key", false); err != nil {
		return 0, cloud.AccountStatus{}, err
	}
	defer p.endAccountChange()
	if err := p.creds.Set(ProviderID, cloud.Credentials{APIKey: key}); err != nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: save credentials: %v", cloud.ErrUpstream, err)
	}
	p.record(map[string]any{"op": "sign-in", "authMethod": "stored"})
	return http.StatusOK, p.Account(ctx), nil
}

// beginAccountChange claims the account for a credential change. It fails
// with ErrBusy while another change runs, and with ErrConflict while a lease
// still depends on the current key: Starting or Active ones always, Stopping
// ones too when stoppingBlocks is set (a replacement key can complete a
// release, but removing the key cannot). The check and the claim happen under
// one lock hold, as Start's admission does, so neither can slip between them.
func (p *Provider) beginAccountChange(conflict string, stoppingBlocks bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accountBusy {
		return fmt.Errorf("%w: another Argent Cloud account change is in progress", cloud.ErrBusy)
	}
	for _, it := range p.items {
		switch it.State {
		case cloud.StateStarting, cloud.StateActive:
			return fmt.Errorf("%w: %s", cloud.ErrConflict, conflict)
		case cloud.StateStopping:
			if stoppingBlocks {
				return fmt.Errorf("%w: %s", cloud.ErrConflict, conflict)
			}
		}
	}
	p.accountBusy = true
	return nil
}

func (p *Provider) endAccountChange() {
	p.mu.Lock()
	p.accountBusy = false
	p.mu.Unlock()
}

// SignOut implements cloud.Authenticator. It refuses with cloud.ErrConflict
// while loupe holds active or starting leases, and clears stored credentials.
func (p *Provider) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	if err := p.beginAccountChange("stop active Argent Cloud devices before signing out", true); err != nil {
		return cloud.AccountStatus{}, err
	}
	defer p.endAccountChange()

	if p.creds != nil {
		if err := p.creds.Delete(ProviderID); err != nil {
			return cloud.AccountStatus{}, fmt.Errorf("%w: clear credentials: %v", cloud.ErrUpstream, err)
		}
	}
	p.record(map[string]any{"op": "sign-out"})
	return p.Account(ctx), nil
}

// Catalog implements cloud.Provider. argent-cloud has no catalog for iOS:
// `configs` lists Android presets only, and an iOS lease is a machine whose
// simulators are known only after acquire. The catalog is therefore one entry
// that stands for "whatever the machine offers"; Start treats it as no
// selector.
func (p *Provider) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	if scope != "" {
		return cloud.Catalog{}, fmt.Errorf("%w: Argent Cloud has no scopes", cloud.ErrBadRequest)
	}
	bin := p.findCLI()
	if bin == "" {
		return cloud.Catalog{}, cloud.ErrNotInstalled
	}
	creds, _ := p.resolveCreds()
	if creds.APIKey == "" {
		if _, ok := p.checkCLIAuth(ctx, bin); !ok {
			return cloud.Catalog{}, cloud.ErrNotSignedIn
		}
	}
	m := cloud.CatalogModel{ID: "any", Model: anyModel, Platform: "ios", Form: "phone", Available: true}
	return cloud.Catalog{
		Platforms: map[string][]cloud.CatalogModel{"ios": {m}},
		Models:    []cloud.CatalogModel{m},
	}, nil
}

// Sessions implements cloud.Provider.
func (p *Provider) Sessions(_ context.Context, _ bool) ([]cloud.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotLocked(), nil
}

func (p *Provider) snapshotLocked() []cloud.Session {
	out := make([]cloud.Session, 0, len(p.items))
	for _, it := range p.items {
		if it.State == cloud.StateEnded {
			continue
		}
		model := it.Lease.Model
		if model == "" {
			model = it.ReqModel
		}
		osVer := it.Lease.OSVersion
		if osVer == "" {
			osVer = it.ReqOS
		}
		s := cloud.Session{
			Key:       it.Key,
			Provider:  ProviderID,
			SessionID: it.Lease.LeaseID,
			Target:    it.Target,
			Platform:  "ios",
			Model:     model,
			OSVersion: osVer,
			State:     it.State,
			Reason:    it.Reason,
			Error:     it.Error,
			StopError: it.StopError,
			StartedAt: it.StartedAt,
		}
		if s.State == cloud.StateActive && s.Reason == "" {
			s.Reason = ControlOnlyReason
		}
		if !it.Lease.ExpiresAt.IsZero() {
			s.ExpiresAt = it.Lease.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, s)
	}
	return out
}

func newKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Start implements cloud.Provider, asynchronously acquiring a remote Argent Cloud
// iOS simulator lease, waiting for it to boot, and registering the resulting
// *Target.
func (p *Provider) Start(ctx context.Context, req cloud.StartRequest) (cloud.StartResponse, error) {
	if req.Platform != "" && req.Platform != "ios" {
		return cloud.StartResponse{}, fmt.Errorf("%w: Argent Cloud supports ios only, got %q", cloud.ErrBadRequest, req.Platform)
	}
	if req.Model != "" && !ValidModel(req.Model) {
		return cloud.StartResponse{}, fmt.Errorf("%w: invalid model", cloud.ErrBadRequest)
	}
	if req.OSVersion != "" && !ValidOSVersion(req.OSVersion) {
		return cloud.StartResponse{}, fmt.Errorf("%w: invalid osVersion", cloud.ErrBadRequest)
	}
	if req.DeviceID != "" && !ValidUDID(req.DeviceID) {
		return cloud.StartResponse{}, fmt.Errorf("%w: invalid deviceId UDID", cloud.ErrBadRequest)
	}
	if req.Scope != "" {
		return cloud.StartResponse{}, fmt.Errorf("%w: Argent Cloud has no scopes", cloud.ErrBadRequest)
	}
	if req.Model == anyModel {
		req.Model = ""
	}

	bin := p.findCLI()
	if bin == "" {
		return cloud.StartResponse{}, cloud.ErrNotInstalled
	}
	creds, _ := p.resolveCreds()
	if creds.APIKey == "" {
		if _, ok := p.checkCLIAuth(ctx, bin); !ok {
			return cloud.StartResponse{}, cloud.ErrNotSignedIn
		}
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: loupe is shutting down", cloud.ErrConflict)
	}
	if p.accountBusy {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: the Argent Cloud account is being changed", cloud.ErrBusy)
	}
	if p.stateErr != nil {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: Argent Cloud state file is unreadable; it was kept aside, check it and restart loupe", cloud.ErrConflict)
	}
	live := 0
	for _, it := range p.items {
		switch it.State {
		case cloud.StateStarting, cloud.StateActive, cloud.StateStopping:
			live++
		}
	}
	if max := cloud.MaxSessions(); live >= max {
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: %d Argent Cloud devices already reserved or releasing (limit %d, set %s)", cloud.ErrBusy, live, max, cloud.EnvMaxSessions)
	}
	key := newKey()
	it := &leaseItem{
		Key:       key,
		State:     cloud.StateStarting,
		StartedAt: p.now().UTC(),
		ReqModel:  req.Model,
		ReqOS:     req.OSVersion,
	}
	p.items = append(p.items, it)
	if err := p.saveLocked(); err != nil {
		p.removeLocked(key)
		p.mu.Unlock()
		return cloud.StartResponse{}, fmt.Errorf("%w: save Argent Cloud state: %v", cloud.ErrUpstream, err)
	}
	p.starting.Add(1)
	p.mu.Unlock()

	p.record(map[string]any{"op": "start", "key": key, "model": req.Model})
	go p.runStart(key, req)
	return cloud.StartResponse{Key: key}, nil
}

// The key names `acquire --json` is read with. The output shape is not
// documented and was not captured from a live account, so each field accepts
// the spellings seen elsewhere in the CLI; all of them live here.
var (
	acquireLeaseKeys   = []string{"lease_id", "leaseId", "lease", "session_id", "id"}
	acquireUDIDKeys    = []string{"udid", "device_udid", "deviceUdid", "simulator_udid"}
	acquireModelKeys   = []string{"model", "device_name", "deviceName", "name"}
	acquireOSKeys      = []string{"os_version", "osVersion"}
	acquireExpiresKeys = []string{"expires_at", "expiresAt"}
)

// jsonString returns the first of names that holds a non-empty string.
func jsonString(fields map[string]json.RawMessage, names []string) string {
	for _, name := range names {
		var v string
		if json.Unmarshal(fields[name], &v) == nil && v != "" {
			return v
		}
	}
	return ""
}

// acquireLeaseID reads the lease ID out of acquire output on its own, before
// any other field is decoded: a wrongly typed field elsewhere must not hide a
// lease that already exists and bills. Fields that are not strings are
// skipped. It returns "" when raw is not a JSON object or holds no valid ID.
func acquireLeaseID(raw []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	for _, name := range acquireLeaseKeys {
		var id string
		if json.Unmarshal(fields[name], &id) == nil && ValidLeaseID(id) {
			return id
		}
	}
	return ""
}

// parseAcquireOutput decodes `acquire --json`. The returned Lease carries at
// least the lease ID whenever the output held a valid one, even with a non-nil
// error, so the caller can release it. The UDID may be empty: an iOS lease is
// a machine, and the simulator is chosen from `simctl list devices` after.
func parseAcquireOutput(raw []byte) (Lease, error) {
	leaseID := acquireLeaseID(raw)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return Lease{}, fmt.Errorf("parse acquire output: %w", err)
	}
	if leaseID == "" {
		return Lease{}, fmt.Errorf("argent acquire: invalid or missing lease ID %q", jsonString(fields, acquireLeaseKeys))
	}
	// From here on the lease exists remotely: a later validation error still
	// returns its ID so the caller can release it.
	held := Lease{LeaseID: leaseID}
	udid := jsonString(fields, acquireUDIDKeys)
	if udid != "" && !ValidUDID(udid) {
		return held, fmt.Errorf("argent acquire: invalid UDID")
	}
	var expiresAt time.Time
	if exp := jsonString(fields, acquireExpiresKeys); exp != "" {
		if t, err := time.Parse(time.RFC3339, exp); err == nil {
			expiresAt = t.UTC()
		}
	}
	return Lease{
		LeaseID:   leaseID,
		UDID:      udid,
		Model:     jsonString(fields, acquireModelKeys),
		OSVersion: jsonString(fields, acquireOSKeys),
		ExpiresAt: expiresAt,
	}, nil
}

// acquireArgs are the arguments for an iOS lease. The CLI's own wait is kept
// shorter than loupe's context so a timeout surfaces as the CLI's message.
func acquireArgs() []string {
	secs := int((acquireTimeout - 10*time.Second) / time.Second)
	return []string{"acquire", "--platform", "ios", "--json", "--timeout", strconv.Itoa(secs)}
}

// selectSimulator picks the simulator on the leased machine that matches req
// and returns the lease updated with it.
func (p *Provider) selectSimulator(ctx context.Context, lease Lease, req cloud.StartRequest) (Lease, error) {
	if lease.UDID != "" && req.Model == "" && req.OSVersion == "" && req.DeviceID == "" {
		return lease, nil
	}
	out, stderr, err := p.execCLI(ctx, nil, "simctl", "list", "devices", "-j")
	if err != nil {
		return lease, cliError("simctl list devices", stderr, err, p.apiKey())
	}
	sims, err := parseSimulators(out)
	if err != nil {
		return lease, err
	}
	want := req.DeviceID
	if want == "" && req.Model == "" && req.OSVersion == "" {
		want = lease.UDID
	}
	sim, err := pickSimulator(sims, req.Model, req.OSVersion, want)
	if err != nil {
		return lease, err
	}
	lease.UDID, lease.Model, lease.OSVersion = sim.UDID, sim.Name, sim.OSVersion
	return lease, nil
}

func (p *Provider) runStart(key string, req cloud.StartRequest) {
	defer p.starting.Done()

	base := p.startCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, acquireTimeout)
	defer cancel()

	if err := p.ensureLogin(ctx); err != nil {
		p.failStart(key, err.Error())
		return
	}
	raw, stderr, err := p.execCLI(ctx, nil, acquireArgs()...)
	if err != nil {
		msg := cliError("acquire", stderr, err, p.apiKey()).Error()
		p.failStart(key, msg)
		return
	}
	lease, err := parseAcquireOutput(raw)
	if err != nil {
		msg := redactSecrets(err.Error(), p.apiKey())
		if lease.LeaseID == "" {
			p.failStart(key, msg)
			return
		}
		p.releaseFailedStart(key, lease, msg)
		return
	}

	// Persist the acquired lease immediately so a crash during bootstatus still
	// releases it on restart. A lease loupe could not record is released now.
	p.mu.Lock()
	closing := p.closing
	var saveErr error
	if it := p.findLocked(key); it != nil {
		it.Lease = lease
		it.OwnerKeyID = keyID(p.apiKey())
		if closing {
			it.State = cloud.StateStopping
			it.Reason = "shutdown"
		}
		saveErr = p.saveLocked()
	}
	p.mu.Unlock()
	if saveErr != nil && !closing {
		p.releaseFailedStart(key, lease, "could not save Argent Cloud state")
		return
	}
	if closing {
		_ = p.releaseItem(context.Background(), key)
		return
	}

	// The lease is a machine: pick the simulator on it, then boot and wait.
	picked, perr := p.selectSimulator(ctx, lease, req)
	if perr != nil {
		msg := redactSecrets(perr.Error(), p.apiKey())
		p.record(map[string]any{"op": "select-failed", "key": key, "err": msg})
		p.releaseFailedStart(key, lease, msg)
		return
	}
	lease = picked
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		it.Lease = lease
		_ = p.saveLocked()
	}
	p.mu.Unlock()

	if lease.UDID != "" {
		bctx, bcancel := context.WithTimeout(ctx, bootTimeout)
		_, bstderr, berr := p.execCLI(bctx, nil, "simctl", "bootstatus", lease.UDID, "-b")
		bcancel()
		if berr != nil {
			msg := cliError("simctl bootstatus", bstderr, berr, p.apiKey()).Error()
			p.record(map[string]any{"op": "boot-failed", "key": key, "err": msg})
			p.releaseFailedStart(key, lease, msg)
			return
		}
	}

	tgt := &Target{
		lease:  lease,
		runCLI: p.execCLI,
		apiKey: p.apiKey,
		trace:  p.trace,
		now:    p.now,
	}

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		_ = p.releaseItem(context.Background(), key)
		return
	}
	if it := p.findLocked(key); it != nil {
		it.Target = tgt.ID()
		it.State = cloud.StateActive
		it.ActiveAt = p.now().UTC()
		it.Error = ""
		p.targets[key] = tgt
		_ = p.saveLocked()
	}
	p.mu.Unlock()

	if p.register != nil {
		p.register(tgt)
	}
	// A Stop, an expiry or a shutdown can claim this lease between the state
	// change above and the Register call. Its release unregistered a target
	// that was not yet registered, so the one registered here would outlive
	// the lease. Settle it now: the release deletes p.targets[key] before it
	// unregisters, so a missing entry means the lease is gone or going.
	p.mu.Lock()
	owned := p.targets[key] == tgt
	p.mu.Unlock()
	if !owned {
		tgt.markClosed()
		if p.unregister != nil {
			p.unregister(tgt.ID(), "shutDown")
		}
		return
	}
	p.record(map[string]any{"op": "active", "key": key, "target": tgt.ID(), "leaseId": lease.LeaseID})
}

func (p *Provider) failStart(key, msg string) {
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		it.State = cloud.StateFailed
		it.Error = msg
		it.EndedAt = p.now().UTC()
		p.pruneFailedLocked()
		_ = p.saveLocked()
	}
	p.mu.Unlock()
	p.record(map[string]any{"op": "start-failed", "key": key, "err": msg})
}

// releaseFailedStart keeps a start that failed after the lease was acquired
// as a Stopping record until the release succeeds; the watcher retries it.
// Once released it shows as Failed with msg.
func (p *Provider) releaseFailedStart(key string, lease Lease, msg string) {
	p.mu.Lock()
	if it := p.findLocked(key); it != nil {
		if it.Lease.LeaseID == "" {
			it.Lease = lease
			it.OwnerKeyID = keyID(p.apiKey())
		}
		it.State = cloud.StateStopping
		if it.Reason != "shutdown" {
			it.Reason = "start-failed"
		}
		it.Error = msg
		_ = p.saveLocked()
	}
	p.mu.Unlock()
	p.record(map[string]any{"op": "start-failed", "key": key, "err": msg})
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

// Stop implements cloud.Provider, releasing the Argent Cloud lease via
// `argent-cloud release --lease <leaseID>` and unregistering the target with "shutDown".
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
	key := it.Key
	_ = p.saveLocked()
	p.mu.Unlock()

	err := p.releaseClaimed(ctx, key)
	p.releasing.Done()
	if err != nil {
		p.mu.Lock()
		out := p.snapshotLocked()
		p.mu.Unlock()
		if errors.Is(err, ErrDaemonIdentity) {
			return out, fmt.Errorf("%w: %w", cloud.ErrConflict, err)
		}
		return out, fmt.Errorf("%w: %v", cloud.ErrUpstream, err)
	}
	p.mu.Lock()
	out := p.snapshotLocked()
	p.mu.Unlock()
	return out, nil
}

var _ cloud.Abandoner = (*Provider)(nil)

// Abandon drops a Stopping lease whose release keeps failing. It tries the
// release once; if that fails the record is dropped anyway and the warning
// says the lease may still be billed.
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
	key, leaseID := it.Key, it.Lease.LeaseID
	p.mu.Unlock()
	defer p.releasing.Done()

	warning := ""
	if err := p.releaseClaimed(ctx, key); err != nil {
		warning = fmt.Sprintf("dropped the local record after a failed release; the Argent Cloud lease %s may still be running and billed, so check the provider console", cloud.Sanitize(leaseID))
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
	leaseID := it.Lease.LeaseID
	owner := it.OwnerKeyID
	targetID := it.Target
	tgt := p.targets[key]
	delete(p.targets, key)
	p.mu.Unlock()

	if tgt != nil {
		tgt.markClosed()
	}
	if targetID != "" && p.unregister != nil {
		p.unregister(targetID, "shutDown")
	}

	var relErr error
	if leaseID != "" {
		if !ValidLeaseID(leaseID) {
			relErr = fmt.Errorf("argent release: invalid lease ID %q", leaseID)
		} else if err := p.ensureReleaseIdentity(ctx, leaseID, owner); err != nil {
			// Not the daemon that holds this lease: a release now could end
			// another account's lease or fail on this one. Retried later.
			relErr = err
		} else {
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			_, stderr, err := p.execCLI(cctx, nil, "release", "--lease", leaseID)
			cancel()
			if err != nil {
				relErr = cliError("release", stderr, err, p.apiKey())
			}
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
	p.record(map[string]any{"op": "released", "key": key, "leaseId": leaseID})
	return nil
}

// Decorations implements cloud.Provider, providing placeholder rows while
// starting and cloud metadata decorations once active.
func (p *Provider) Decorations() []cloud.TargetDecoration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []cloud.TargetDecoration
	for _, it := range p.items {
		info := cloud.Info{
			Provider:  ProviderID,
			Key:       it.Key,
			SessionID: it.Lease.LeaseID,
		}
		if !it.Lease.ExpiresAt.IsZero() {
			info.ExpiresAt = it.Lease.ExpiresAt.UTC().Format(time.RFC3339)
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
			label := controlOnlyLabel(it.ReqModel)
			out = append(out, cloud.TargetDecoration{
				Placeholder: &cloud.PlaceholderRow{
					ID:        "argent-starting:" + it.Key,
					Kind:      string(target.KindCloud),
					Label:     label,
					State:     cloud.StateStarting,
					Reason:    "Reserving…",
					OS:        "ios",
					OSVersion: it.ReqOS,
				},
				Info: info,
			})
		}
	}
	return out
}

// Watch implements cloud.Provider, periodically retrying failed releases and
// releasing expired leases until ctx is cancelled.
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
	var toRelease []string
	keepalive := false

	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return
	}
	for _, it := range p.items {
		switch it.State {
		case cloud.StateStopping:
			if !p.stopping[it.Key] && it.Lease.LeaseID != "" && !now.Before(p.relAt[it.Key]) {
				toRelease = append(toRelease, it.Key)
			}
		case cloud.StateActive:
			keepalive = true
			if !it.Lease.ExpiresAt.IsZero() && now.After(it.Lease.ExpiresAt) {
				it.State = cloud.StateStopping
				it.Reason = "expired"
				_ = p.saveLocked()
				toRelease = append(toRelease, it.Key)
			}
		}
	}
	if keepalive && now.Sub(p.lastKeepalive) >= keepaliveEvery {
		p.lastKeepalive = now
	} else {
		keepalive = false
	}
	p.mu.Unlock()

	for _, key := range toRelease {
		go p.releaseItem(ctx, key)
	}
	if keepalive {
		go p.pingDaemon(ctx)
	}
}

// pingDaemon sends a bare `keepalive`, which pings the CLI daemon once, so its
// idle timeout does not release a machine loupe still drives. Whether a bare
// ping is enough was not checked against a live lease.
func (p *Provider) pingDaemon(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if _, stderr, err := p.execCLI(cctx, nil, "keepalive"); err != nil {
		p.record(map[string]any{"op": "keepalive-failed", "err": cliError("keepalive", stderr, err, p.apiKey()).Error()})
	}
}

// StopAll implements cloud.Provider, releasing all owned Argent Cloud leases
// concurrently on shutdown.
//
// Known leases are released at once, in parallel with in-flight starts,
// which are cancelled through their context; nothing waits on a start
// before releasing, so the exit budget in ctx goes to the releases.
func (p *Provider) StopAll(ctx context.Context) {
	p.mu.Lock()
	p.closing = true
	var keys []string
	for _, it := range p.items {
		if it.State == cloud.StateActive || it.State == cloud.StateStopping || (it.State == cloud.StateStarting && it.Lease.LeaseID != "") {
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
		p.releasing.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (p *Provider) findLocked(key string) *leaseItem {
	for _, it := range p.items {
		if it.Key == key {
			return it
		}
	}
	return nil
}

func (p *Provider) findByKeyOrTargetLocked(keyOrTarget string) *leaseItem {
	for _, it := range p.items {
		if it.Key == keyOrTarget ||
			(it.Target != "" && it.Target == keyOrTarget) ||
			(it.Lease.LeaseID != "" && it.Lease.LeaseID == keyOrTarget) {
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
