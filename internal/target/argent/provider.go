package argent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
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
	RunCLI     RunCLIFunc
	DialStream StreamDialer
	Now        func() time.Time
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
	ReqScope  string    `json:"reqScope,omitempty"`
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
	dialStream StreamDialer
	now        func() time.Time

	mu        sync.Mutex
	items     []*leaseItem
	targets   map[string]*Target
	stopping  map[string]bool
	starting  sync.WaitGroup
	releasing sync.WaitGroup
	// relAt/relWait back off release retries for Stopping leases.
	relAt   map[string]time.Time
	relWait map[string]time.Duration
	closing bool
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
	dialFn := cfg.DialStream
	if dialFn == nil {
		dialFn = DialWebSocketStream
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
		dialStream: dialFn,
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

func (p *Provider) execCLI(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error) {
	bin := p.findCLI()
	if bin == "" {
		return nil, nil, cloud.ErrNotInstalled
	}
	env := make([]string, 0, len(extraEnv)+2)
	if key := p.apiKey(); key != "" {
		// Both names: the argent binaries read the first, sim-remote the
		// second, and an inherited value of either must not outrank the key
		// loupe resolved.
		env = append(env, EnvAPIKey+"="+key, EnvAPIKeyLegacy+"="+key)
	}
	env = append(env, extraEnv...)
	return p.runCLI(ctx, bin, env, args...)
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
		if creds.Scope != "" {
			acct.Scopes = []string{creds.Scope}
		}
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
	Authenticated bool   `json:"authenticated"`
	SignedIn      bool   `json:"signedIn"`
	SignedInSnake bool   `json:"signed_in"`
	Email         string `json:"email"`
	Org           string `json:"org"`
}

func (p *Provider) checkCLIAuth(ctx context.Context, bin string) (cliAuthInfo, bool) {
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _, err := p.runCLI(actx, bin, nil, "cloud", "auth", "status", "--json")
	if err != nil {
		return cliAuthInfo{}, false
	}
	var info cliAuthInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return cliAuthInfo{}, false
	}
	if info.Authenticated || info.SignedIn || info.SignedInSnake {
		return info, true
	}
	return cliAuthInfo{}, false
}

// SignIn implements cloud.Authenticator. It validates and stores req.APIKey in
// CredStore and never logs or traces the secret.
func (p *Provider) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	key := strings.TrimSpace(req.APIKey)
	if !ValidAPIKey(key) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: valid apiKey is required", cloud.ErrBadRequest)
	}
	scope := strings.TrimSpace(req.Scope)
	if scope != "" && !ValidScope(scope) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: invalid scope", cloud.ErrBadRequest)
	}
	if p.creds == nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: credential store unavailable", cloud.ErrUpstream)
	}
	if err := p.beginAccountChange("stop Argent Cloud devices before changing the API key", false); err != nil {
		return 0, cloud.AccountStatus{}, err
	}
	defer p.endAccountChange()
	if err := p.creds.Set(ProviderID, cloud.Credentials{APIKey: key, Scope: scope}); err != nil {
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

// Catalog implements cloud.Provider by listing available remote iOS simulators
// via `argent cloud simctl list devices available -j`.
func (p *Provider) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	if scope != "" && !ValidScope(scope) {
		return cloud.Catalog{}, fmt.Errorf("%w: invalid scope", cloud.ErrBadRequest)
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
	out, stderr, err := p.execCLI(ctx, nil, "cloud", "simctl", "list", "devices", "available", "-j")
	if err != nil {
		if looksLikeAuthError(stderr, err) {
			return cloud.Catalog{}, fmt.Errorf("%w: %v", cloud.ErrNotSignedIn, cliError("cloud simctl list", stderr, err, creds.APIKey))
		}
		return cloud.Catalog{}, fmt.Errorf("%w: %v", cloud.ErrUpstream, cliError("cloud simctl list", stderr, err, creds.APIKey))
	}
	cat, err := ParseSimctlCatalog(out)
	if err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: %v", cloud.ErrUpstream, err)
	}
	return cat, nil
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
			Scope:     it.ReqScope,
			State:     it.State,
			Reason:    it.Reason,
			Error:     it.Error,
			StopError: it.StopError,
			ViewerURL: it.Lease.ViewerURL,
			StartedAt: it.StartedAt,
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
	if req.Scope != "" && !ValidScope(req.Scope) {
		return cloud.StartResponse{}, fmt.Errorf("%w: invalid scope", cloud.ErrBadRequest)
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
		ReqScope:  req.Scope,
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

type acquireOutput struct {
	LeaseID    string  `json:"lease_id"`
	LeaseIDAlt string  `json:"leaseId"`
	SessionID  string  `json:"session_id"`
	ID         string  `json:"id"`
	UDID       string  `json:"udid"`
	DeviceUDID string  `json:"device_udid"`
	Model      string  `json:"model"`
	DeviceName string  `json:"device_name"`
	OSVersion  string  `json:"os_version"`
	OSVerAlt   string  `json:"osVersion"`
	ViewerURL  string  `json:"viewer_url"`
	ViewerAlt  string  `json:"viewerUrl"`
	StreamURL  string  `json:"stream_url"`
	StreamAlt  string  `json:"streamUrl"`
	ExpiresAt  string  `json:"expires_at"`
	ExpiresAlt string  `json:"expiresAt"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	Scale      float64 `json:"scale"`
}

// acquireLeaseID reads the lease ID out of acquire output on its own, before
// any other field is decoded: a wrongly typed width or scale must not hide a
// lease that already exists and bills. Fields that are not strings are
// skipped. It returns "" when raw is not a JSON object or holds no valid ID.
func acquireLeaseID(raw []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	for _, name := range []string{"lease_id", "leaseId", "session_id", "id"} {
		var id string
		if json.Unmarshal(fields[name], &id) == nil && ValidLeaseID(id) {
			return id
		}
	}
	return ""
}

// parseAcquireOutput decodes `cloud acquire --json`. The returned Lease
// carries at least the lease ID whenever the output held a valid one, even
// with a non-nil error, so the caller can release it.
func parseAcquireOutput(raw []byte, req cloud.StartRequest) (Lease, error) {
	leaseID := acquireLeaseID(raw)
	// From here on the lease exists remotely: a later decoding or validation
	// error still returns its ID so the caller can release it.
	held := Lease{LeaseID: leaseID}
	var out acquireOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		if leaseID == "" {
			return Lease{}, fmt.Errorf("parse acquire output: %w", err)
		}
		return held, fmt.Errorf("parse acquire output: %w", err)
	}
	if leaseID == "" {
		bad := firstNonEmpty(out.LeaseID, out.LeaseIDAlt, out.SessionID, out.ID)
		return Lease{}, fmt.Errorf("argent acquire: invalid or missing lease ID %q", bad)
	}
	udid := firstNonEmpty(out.UDID, out.DeviceUDID, req.DeviceID)
	if udid != "" && !ValidUDID(udid) {
		return held, fmt.Errorf("argent acquire: invalid UDID")
	}
	viewerURL := firstNonEmpty(out.ViewerURL, out.ViewerAlt)
	if viewerURL != "" {
		if err := ValidHTTPOrWSURL(viewerURL); err != nil {
			return held, fmt.Errorf("argent acquire: invalid viewer URL")
		}
	}
	streamURL := firstNonEmpty(out.StreamURL, out.StreamAlt)
	if streamURL != "" {
		if err := ValidHTTPOrWSURL(streamURL); err != nil {
			return held, fmt.Errorf("argent acquire: invalid stream URL")
		}
	}
	var expiresAt time.Time
	if expStr := firstNonEmpty(out.ExpiresAt, out.ExpiresAlt); expStr != "" {
		if t, err := time.Parse(time.RFC3339, expStr); err == nil {
			expiresAt = t.UTC()
		}
	}
	model := firstNonEmpty(out.Model, out.DeviceName, req.Model)
	osVer := firstNonEmpty(out.OSVersion, out.OSVerAlt, req.OSVersion)

	return Lease{
		LeaseID:   leaseID,
		UDID:      udid,
		Model:     model,
		OSVersion: osVer,
		ViewerURL: viewerURL,
		StreamURL: streamURL,
		ExpiresAt: expiresAt,
		Width:     out.Width,
		Height:    out.Height,
		Scale:     out.Scale,
	}, nil
}

func (p *Provider) runStart(key string, req cloud.StartRequest) {
	defer p.starting.Done()

	base := p.startCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, acquireTimeout)
	defer cancel()

	args := []string{"cloud", "acquire", "--platform", "ios", "--json"}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.OSVersion != "" {
		args = append(args, "--os-version", req.OSVersion)
	}
	if req.DeviceID != "" {
		args = append(args, "--udid", req.DeviceID)
	}
	if req.Scope != "" {
		args = append(args, "--scope", req.Scope)
	}

	raw, stderr, err := p.execCLI(ctx, nil, args...)
	if err != nil {
		msg := cliError("cloud acquire", stderr, err, p.apiKey()).Error()
		p.failStart(key, msg)
		return
	}
	lease, err := parseAcquireOutput(raw, req)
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

	// Wait for the remote simulator to finish booting if a UDID was returned.
	if lease.UDID != "" {
		bctx, bcancel := context.WithTimeout(ctx, bootTimeout)
		_, bstderr, berr := p.execCLI(bctx, nil, "cloud", "simctl", "bootstatus", lease.UDID, "-b")
		bcancel()
		if berr != nil {
			msg := cliError("cloud simctl bootstatus", bstderr, berr, p.apiKey()).Error()
			p.record(map[string]any{"op": "boot-failed", "key": key, "err": msg})
			p.releaseFailedStart(key, lease, msg)
			return
		}
	}

	tgt := &Target{
		lease:      lease,
		runCLI:     p.execCLI,
		apiKey:     p.apiKey,
		dialStream: p.dialStream,
		trace:      p.trace,
		now:        p.now,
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
		tgt.closeAllStreams()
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
// `argent cloud release <leaseID>` and unregistering the target with "shutDown".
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
	targetID := it.Target
	tgt := p.targets[key]
	delete(p.targets, key)
	p.mu.Unlock()

	if tgt != nil {
		tgt.closeAllStreams()
	}
	if targetID != "" && p.unregister != nil {
		p.unregister(targetID, "shutDown")
	}

	var relErr error
	if leaseID != "" {
		if !ValidLeaseID(leaseID) {
			relErr = fmt.Errorf("argent release: invalid lease ID %q", leaseID)
		} else {
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			_, stderr, err := p.execCLI(cctx, nil, "cloud", "release", leaseID)
			cancel()
			if err != nil {
				relErr = cliError("cloud release", stderr, err, p.apiKey())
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
			ViewerURL: it.Lease.ViewerURL,
			Scope:     it.ReqScope,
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
			label := "Argent iOS"
			if it.ReqModel != "" {
				label = "Argent " + it.ReqModel
			}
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
			if !it.Lease.ExpiresAt.IsZero() && now.After(it.Lease.ExpiresAt) {
				it.State = cloud.StateStopping
				it.Reason = "expired"
				_ = p.saveLocked()
				toRelease = append(toRelease, it.Key)
			}
		}
	}
	p.mu.Unlock()

	for _, key := range toRelease {
		go p.releaseItem(ctx, key)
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
