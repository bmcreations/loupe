// Package browserstack implements the BrowserStack cloud device provider
// (Camp 1: ADB-tunnel) for loupe.
//
// Authentication uses BrowserStack username + access key from the environment
// (BROWSERSTACK_USERNAME / BROWSERSTACK_ACCESS_KEY) or loupe's 0600 credential
// store. Device sessions are forwarded as local ADB serials (localhost:<port>)
// via BrowserStack's `device-tunnel` CLI with credentials supplied exclusively
// through subprocess environment variables.
package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	// ProviderID is the registry identifier for the BrowserStack provider.
	ProviderID = "browserstack"
	// DefaultBaseURL is the default BrowserStack App Automate REST API root.
	DefaultBaseURL = "https://api-cloud.browserstack.com"
	// EnvUsername is the environment variable holding the BrowserStack username.
	EnvUsername = "BROWSERSTACK_USERNAME"
	// EnvAccessKey is the environment variable holding the BrowserStack access key.
	EnvAccessKey = "BROWSERSTACK_ACCESS_KEY"
	// CLIName is the BrowserStack ADB tunnel CLI binary name.
	CLIName = "device-tunnel"
	// CLIInstallHint is surfaced in AccountStatus.CLIUpgrade when device-tunnel is absent.
	CLIInstallHint = "Install BrowserStack device-tunnel CLI and add it to PATH (or configure its binary path)"
)

const (
	metaKeyDeviceID           = "deviceId"
	metaKeySerial             = "serial"
	metaKeySyntheticSessionID = "syntheticSessionId"
	maxAPIResponseBytes       = 8 << 20 // 8 MiB
	maxCLIArgLen              = 128
)

// Config configures a BrowserStack Driver and ADBTunnelManager provider.
type Config struct {
	// Creds is loupe's 0600 credential store. May be nil if using env vars only.
	Creds *cloud.CredStore
	// CLIOverride is an explicit path to the device-tunnel binary.
	CLIOverride string
	// BaseURL overrides DefaultBaseURL (e.g. for custom endpoints or tests).
	BaseURL string
	// StatePath persists active reservations across restarts for orphan cleanup.
	StatePath string
	// Presence reports adb's state for a serial ("device", "offline", "missing", "").
	Presence func(id string) string
	// EndTarget closes any open loupe session and removes the target row.
	EndTarget func(id, reason string)
	// Trace receives sanitized cloud lifecycle events.
	Trace func(map[string]any)
	// Now overrides time.Now for tests.
	Now func() time.Time
	// HTTPClient overrides the HTTP client used for BrowserStack API calls.
	// Inject a client with a custom http.RoundTripper in tests to avoid network I/O.
	HTTPClient *http.Client
	// Runner overrides subprocess execution for `device-tunnel` commands.
	Runner CLIRunner
	// FindCLI overrides FindCLI(CLIOverride) discovery (primarily for tests).
	FindCLI func() string
	// Getenv overrides os.Getenv (primarily for tests).
	Getenv func(string) string
}

// Driver implements cloud.ADBTunnelDriver and cloud.Authenticator for BrowserStack.
type Driver struct {
	creds       *cloud.CredStore
	cliOverride string
	baseURL     string
	httpClient  *http.Client
	runner      CLIRunner
	findCLIFn   func() string
	getenv      func(string) string

	// Tunable timeouts for tests.
	tunnelStartTimeout time.Duration
	sessionIDGrace     time.Duration

	mu      sync.Mutex
	tunnels map[string]*activeTunnel
}

var (
	_ cloud.ADBTunnelDriver = (*Driver)(nil)
	_ cloud.Authenticator   = (*Driver)(nil)
)

// NewDriver constructs a BrowserStack Driver from cfg.
func NewDriver(cfg Config) *Driver {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if client.CheckRedirect == nil {
		c := *client
		c.CheckRedirect = apiOrigins(baseURL).CheckRedirect
		client = &c
	}
	runner := cfg.Runner
	if runner == nil {
		runner = execRunner{}
	}
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	findCLI := cfg.FindCLI
	if findCLI == nil {
		override := cfg.CLIOverride
		findCLI = func() string { return FindCLI(override) }
	}
	return &Driver{
		creds:       cfg.Creds,
		cliOverride: cfg.CLIOverride,
		baseURL:     baseURL,
		httpClient:  client,
		runner:      runner,
		findCLIFn:   findCLI,
		getenv:      getenv,
		tunnels:     map[string]*activeTunnel{},
	}
}

// NewProvider constructs a cloud.ADBTunnelManager backed by a BrowserStack Driver.
func NewProvider(cfg Config) (*cloud.ADBTunnelManager, error) {
	drv := NewDriver(cfg)
	return cloud.NewADBTunnelManager(cloud.ADBTunnelConfig{
		Driver:    drv,
		StatePath: cfg.StatePath,
		Presence:  cfg.Presence,
		EndTarget: cfg.EndTarget,
		Trace:     cfg.Trace,
		Now:       cfg.Now,
	})
}

// FindCLI locates the BrowserStack `device-tunnel` binary. It checks override
// first, then common installation paths, PATH, and loupe's private bin dir.
// Returns "" if not found.
func FindCLI(override string) string {
	cands := []string{strings.TrimSpace(override)}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands,
			filepath.Join(home, ".browserstack", "bin", CLIName),
			filepath.Join(home, ".local", "bin", CLIName),
		)
	}
	cands = append(cands,
		filepath.Join("/opt/homebrew/bin", CLIName),
		filepath.Join("/usr/local/bin", CLIName),
	)
	if p, err := exec.LookPath(CLIName); err == nil {
		cands = append(cands, p)
	}
	if cfgDir, err := os.UserConfigDir(); err == nil {
		cands = append(cands, filepath.Join(cfgDir, "loupe", "bin", CLIName))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func (d *Driver) findCLI() string {
	if d.findCLIFn != nil {
		return d.findCLIFn()
	}
	return FindCLI(d.cliOverride)
}

func (d *Driver) envCreds() cloud.Credentials {
	u := strings.TrimSpace(d.getenv(EnvUsername))
	k := strings.TrimSpace(d.getenv(EnvAccessKey))
	if u == "" || k == "" {
		return cloud.Credentials{}
	}
	return cloud.Credentials{Username: u, AccessKey: k}
}

func (d *Driver) resolveCreds() (cloud.Credentials, string) {
	c, src := d.creds.Resolve(ProviderID, d.envCreds)
	c.Username = strings.TrimSpace(c.Username)
	c.AccessKey = strings.TrimSpace(c.AccessKey)
	if c.Username == "" || c.AccessKey == "" {
		return cloud.Credentials{}, ""
	}
	return c, src
}

// Meta describes the BrowserStack provider to clients.
func (d *Driver) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:        ProviderID,
		Label:     "BrowserStack",
		Kind:      cloud.KindADBTunnel,
		Platforms: []string{"android"},
		AuthModes: []cloud.AuthMode{cloud.AuthAPIKey},
	}
}

// Account reports CLI installation and credential state. Secrets never appear
// in the returned AccountStatus.
func (d *Driver) Account(_ context.Context) cloud.AccountStatus {
	cliPath := d.findCLI()
	creds, src := d.resolveCreds()
	st := cloud.AccountStatus{
		CLIInstalled: cliPath != "",
	}
	if cliPath == "" {
		st.CLIUpgrade = CLIInstallHint
	}
	if creds.Username != "" && creds.AccessKey != "" {
		st.SignedIn = true
		st.Email = creds.Username
		st.AuthMethod = src
	}
	return st
}

// SignIn validates username and accessKey against the BrowserStack API over
// HTTP Basic Auth, persists them to the 0600 CredStore on success, and returns
// HTTP 200 with updated AccountStatus. AccessKey is never logged or returned.
func (d *Driver) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	username := strings.TrimSpace(req.Username)
	accessKey := strings.TrimSpace(req.AccessKey)
	if username == "" {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: username is required", cloud.ErrBadRequest)
	}
	if accessKey == "" {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: accessKey is required", cloud.ErrBadRequest)
	}
	if !validUsername(username) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: username contains invalid characters", cloud.ErrBadRequest)
	}
	if !validSecret(accessKey) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: accessKey contains invalid characters", cloud.ErrBadRequest)
	}

	creds := cloud.Credentials{Username: username, AccessKey: accessKey}
	if err := d.verifyCredentials(ctx, creds); err != nil {
		return 0, cloud.AccountStatus{}, err
	}
	if err := d.creds.Set(ProviderID, creds); err != nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("save BrowserStack credentials: %w", err)
	}
	return http.StatusOK, d.Account(ctx), nil
}

// SignOut removes stored BrowserStack credentials from CredStore.
func (d *Driver) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	if err := d.creds.Delete(ProviderID); err != nil {
		return cloud.AccountStatus{}, fmt.Errorf("delete BrowserStack credentials: %w", err)
	}
	return d.Account(ctx), nil
}

func (d *Driver) verifyCredentials(ctx context.Context, creds cloud.Credentials) error {
	status, body, err := d.apiGet(ctx, "/app-automate/plan.json", creds)
	if err != nil {
		return fmt.Errorf("%w: BrowserStack verification request failed: %s", cloud.ErrUpstream, redactCreds(err.Error(), creds))
	}
	// If plan.json is unavailable on a custom endpoint, fall back to the v2 devices API.
	if status == http.StatusNotFound {
		status, body, err = d.apiGet(ctx, "/app-automate/api/v2/devices", creds)
		if err != nil {
			return fmt.Errorf("%w: BrowserStack verification request failed: %s", cloud.ErrUpstream, redactCreds(err.Error(), creds))
		}
	}
	return checkAPIStatus("credential verification", status, body, creds)
}

// Catalog fetches available Android real devices from BrowserStack's v2 devices API.
func (d *Driver) Catalog(ctx context.Context, _ string) (cloud.Catalog, error) {
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.Catalog{}, cloud.ErrNotSignedIn
	}
	status, body, err := d.apiGet(ctx, "/app-automate/api/v2/devices", creds)
	if err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: fetch BrowserStack devices: %s", cloud.ErrUpstream, redactCreds(err.Error(), creds))
	}
	if err := checkAPIStatus("devices catalog", status, body, creds); err != nil {
		return cloud.Catalog{}, err
	}
	models, err := parseDevicesCatalog(body)
	if err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: parse BrowserStack devices: %v", cloud.ErrUpstream, err)
	}
	return cloud.Catalog{
		Platforms: map[string][]cloud.CatalogModel{"android": models},
		Models:    models,
	}, nil
}

func (d *Driver) apiGet(ctx context.Context, path string, creds cloud.Credentials) (int, []byte, error) {
	if err := apiOrigins(d.baseURL).Check(d.baseURL + path); err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.SetBasicAuth(creds.Username, creds.AccessKey)
	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func checkAPIStatus(op string, status int, body []byte, creds cloud.Credentials) error {
	if status >= 200 && status < 300 {
		return nil
	}
	detail := sanitizeBody(body, creds)
	switch status {
	case http.StatusUnauthorized:
		return cloud.Errorf(http.StatusUnauthorized, "BrowserStack rejected credentials (HTTP 401): check username and access key")
	case http.StatusForbidden:
		lower := strings.ToLower(detail)
		if isPlanGatedText(lower) {
			return &cloud.StatusError{
				Code: http.StatusForbidden,
				Err:  fmt.Errorf("%w: %s", ErrPlanUnsupported, detail),
			}
		}
		if detail != "" {
			return cloud.Errorf(http.StatusForbidden, "BrowserStack %s forbidden (HTTP 403): %s", op, detail)
		}
		return cloud.Errorf(http.StatusForbidden, "BrowserStack %s forbidden (HTTP 403)", op)
	default:
		if detail != "" {
			return fmt.Errorf("%w: BrowserStack %s failed (HTTP %d): %s", cloud.ErrUpstream, op, status, detail)
		}
		return fmt.Errorf("%w: BrowserStack %s failed (HTTP %d)", cloud.ErrUpstream, op, status)
	}
}

type apiDevice struct {
	OS            string `json:"os"`
	OSVersion     string `json:"os_version"`
	OSVersionAlt  string `json:"osVersion"`
	Device        string `json:"device"`
	DeviceName    string `json:"device_name"`
	DeviceNameAlt string `json:"deviceName"`
	Name          string `json:"name"`
	Model         string `json:"model"`
	RealMobile    *bool  `json:"real_mobile"`
	RealMobileAlt *bool  `json:"realMobile"`
	DeviceType    string `json:"device_type"`
	Type          string `json:"type"`
	UDID          string `json:"udid"`
	DeviceID      string `json:"device_id"`
	DeviceIDAlt   string `json:"deviceId"`
	ID            string `json:"id"`
	FormFactor    string `json:"form_factor"`
	FormFactorAlt string `json:"formFactor"`
	Available     *bool  `json:"available"`
	Status        string `json:"status"`
}

func parseDevicesCatalog(body []byte) ([]cloud.CatalogModel, error) {
	trimmed := bytesTrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty response body")
	}

	var raw []apiDevice
	defaultOS := ""

	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return nil, err
		}
	case '{':
		var wrapped struct {
			Devices []apiDevice `json:"devices"`
			Android []apiDevice `json:"android"`
			Data    []apiDevice `json:"data"`
		}
		if err := json.Unmarshal(trimmed, &wrapped); err != nil {
			return nil, err
		}
		switch {
		case wrapped.Devices != nil:
			raw = wrapped.Devices
		case wrapped.Android != nil:
			raw = wrapped.Android
			defaultOS = "android"
		case wrapped.Data != nil:
			raw = wrapped.Data
		default:
			return []cloud.CatalogModel{}, nil
		}
	default:
		return nil, fmt.Errorf("unexpected JSON token %q", string(trimmed[0]))
	}

	models := make([]cloud.CatalogModel, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))

	for _, d := range raw {
		osName := strings.TrimSpace(d.OS)
		if osName == "" {
			osName = defaultOS
		}
		if !strings.EqualFold(osName, "android") {
			continue
		}
		if !isRealDevice(d) {
			continue
		}
		modelName := firstNonEmpty(d.Device, d.DeviceName, d.DeviceNameAlt, d.Name, d.Model)
		if modelName == "" {
			continue
		}
		lowerModel := strings.ToLower(modelName)
		if strings.Contains(lowerModel, "emulator") || strings.Contains(lowerModel, "simulator") {
			continue
		}
		osVer := firstNonEmpty(d.OSVersion, d.OSVersionAlt)
		id := firstNonEmpty(d.UDID, d.DeviceID, d.DeviceIDAlt, d.ID)
		form := strings.ToLower(firstNonEmpty(d.FormFactor, d.FormFactorAlt))

		avail := true
		if d.Available != nil {
			avail = *d.Available
		} else if st := strings.ToLower(strings.TrimSpace(d.Status)); st != "" {
			switch st {
			case "offline", "unavailable", "busy", "in_use", "in-use", "maintenance":
				avail = false
			}
		}

		dedupKey := id + "\x00" + modelName + "\x00" + osVer
		if _, dup := seen[dedupKey]; dup {
			continue
		}
		seen[dedupKey] = struct{}{}

		models = append(models, cloud.CatalogModel{
			ID:         id,
			Model:      modelName,
			Platform:   "android",
			OSVersion:  osVer,
			Form:       form,
			RealDevice: true,
			Available:  avail,
		})
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].Model != models[j].Model {
			return models[i].Model < models[j].Model
		}
		if models[i].OSVersion != models[j].OSVersion {
			return compareVersionDesc(models[i].OSVersion, models[j].OSVersion)
		}
		return models[i].ID < models[j].ID
	})

	return models, nil
}

func isRealDevice(d apiDevice) bool {
	if d.RealMobile != nil {
		return *d.RealMobile
	}
	if d.RealMobileAlt != nil {
		return *d.RealMobileAlt
	}
	typ := strings.ToLower(firstNonEmpty(d.DeviceType, d.Type))
	if strings.Contains(typ, "emulator") || strings.Contains(typ, "simulator") || strings.Contains(typ, "virtual") {
		return false
	}
	return true
}

func compareVersionDesc(a, b string) bool {
	ap := strings.Split(a, ".")
	bp := strings.Split(b, ".")
	n := len(ap)
	if len(bp) > n {
		n = len(bp)
	}
	for i := 0; i < n; i++ {
		var ai, bi int
		var aErr, bErr error
		if i < len(ap) {
			ai, aErr = strconv.Atoi(ap[i])
		}
		if i < len(bp) {
			bi, bErr = strconv.Atoi(bp[i])
		}
		if aErr != nil || bErr != nil {
			return a > b
		}
		if ai != bi {
			return ai > bi
		}
	}
	return a > b
}

// Reserve validates the request, starts BrowserStack's `device-tunnel start`
// subprocess with credentials passed solely in subprocess env, parses the
// forwarded localhost:<port> serial and session/tunnel ID, and returns a
// cloud.TunnelReservation.
func (d *Driver) Reserve(ctx context.Context, req cloud.StartRequest) (cloud.TunnelReservation, error) {
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.TunnelReservation{}, cloud.ErrNotSignedIn
	}
	if req.Platform != "" && !strings.EqualFold(strings.TrimSpace(req.Platform), "android") {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: BrowserStack ADB tunnel only supports android (got %q)", cloud.ErrBadRequest, req.Platform)
	}
	model := strings.TrimSpace(req.Model)
	osVersion := strings.TrimSpace(req.OSVersion)
	deviceID := strings.TrimSpace(req.DeviceID)
	if model == "" && deviceID == "" {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: model or deviceId is required", cloud.ErrBadRequest)
	}
	if model != "" && !validCLIArg(model) {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: invalid model name", cloud.ErrBadRequest)
	}
	if osVersion != "" && !validCLIArg(osVersion) {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: invalid osVersion", cloud.ErrBadRequest)
	}
	if deviceID != "" && !validCLIArg(deviceID) {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: invalid deviceId", cloud.ErrBadRequest)
	}

	at, parsed, err := d.startTunnel(ctx, creds, model, osVersion, deviceID)
	if err != nil {
		return cloud.TunnelReservation{}, err
	}

	meta := map[string]string{
		metaKeySerial: parsed.Serial,
	}
	if deviceID != "" {
		meta[metaKeyDeviceID] = deviceID
	}
	sessionID := parsed.SessionID
	if sessionID == "" {
		sessionID = syntheticSessionID()
		meta[metaKeySyntheticSessionID] = "true"
	}

	d.mu.Lock()
	d.tunnels[sessionID] = at
	d.mu.Unlock()

	return cloud.TunnelReservation{
		SessionID:  sessionID,
		Model:      model,
		OSVersion:  osVersion,
		Scope:      strings.TrimSpace(req.Scope),
		DeviceKind: "device",
		Metadata:   meta,
	}, nil
}

// Connect returns a live TunnelHandle{Serial, Close} for res. Immediately after
// Reserve it attaches to the already-started tunnel; on reconnect after Close
// it starts a fresh `device-tunnel start` subprocess.
func (d *Driver) Connect(ctx context.Context, res cloud.TunnelReservation) (cloud.TunnelHandle, error) {
	d.mu.Lock()
	at := d.tunnels[res.SessionID]
	if at != nil {
		at.mu.Lock()
		canClaim := !at.claimed && !at.closed
		serial := at.serial
		if canClaim {
			at.claimed = true
		}
		at.mu.Unlock()
		if canClaim && serial != "" {
			d.mu.Unlock()
			return d.makeHandle(res.SessionID, at, serial), nil
		}
	}
	d.mu.Unlock()

	// Reconnect path (or direct Connect without Reserve): start a fresh tunnel.
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.TunnelHandle{}, cloud.ErrNotSignedIn
	}
	model := strings.TrimSpace(res.Model)
	osVersion := strings.TrimSpace(res.OSVersion)
	deviceID := ""
	if res.Metadata != nil {
		deviceID = strings.TrimSpace(res.Metadata[metaKeyDeviceID])
	}
	if model == "" && deviceID == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: reservation missing model and deviceId", cloud.ErrBadRequest)
	}
	if model != "" && !validCLIArg(model) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid model name", cloud.ErrBadRequest)
	}
	if osVersion != "" && !validCLIArg(osVersion) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid osVersion", cloud.ErrBadRequest)
	}
	if deviceID != "" && !validCLIArg(deviceID) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid deviceId", cloud.ErrBadRequest)
	}

	fresh, parsed, err := d.startTunnel(ctx, creds, model, osVersion, deviceID)
	if err != nil {
		return cloud.TunnelHandle{}, err
	}
	fresh.mu.Lock()
	fresh.claimed = true
	fresh.mu.Unlock()

	// A fresh start that reports its own session ID is a new remote session:
	// key the tunnel by it and hand it back so the manager persists it.
	key, replacement := res.SessionID, ""
	if parsed.SessionID != "" && parsed.SessionID != res.SessionID {
		key, replacement = parsed.SessionID, parsed.SessionID
	}
	if key == "" {
		key = syntheticSessionID()
	}
	d.mu.Lock()
	var stale []*activeTunnel
	for _, k := range []string{key, res.SessionID} {
		if old := d.tunnels[k]; old != nil && old != fresh {
			stale = append(stale, old)
		}
		delete(d.tunnels, k)
	}
	d.tunnels[key] = fresh
	d.mu.Unlock()
	for _, old := range stale {
		_ = old.stop()
	}

	h := d.makeHandle(key, fresh, parsed.Serial)
	h.SessionID = replacement
	return h, nil
}

func (d *Driver) makeHandle(sessionID string, at *activeTunnel, serial string) cloud.TunnelHandle {
	return cloud.TunnelHandle{
		Serial: serial,
		Close: func() error {
			d.mu.Lock()
			if d.tunnels[sessionID] == at {
				delete(d.tunnels, sessionID)
			}
			d.mu.Unlock()
			return at.stop()
		},
	}
}

// Release cleanly stops any active device-tunnel subprocess and invokes
// `device-tunnel stop` to release remote/daemon tunnel state when applicable.
func (d *Driver) Release(ctx context.Context, res cloud.TunnelReservation) error {
	d.mu.Lock()
	at := d.tunnels[res.SessionID]
	delete(d.tunnels, res.SessionID)
	d.mu.Unlock()

	stoppedLocal := false
	serial := strings.TrimSpace(res.Metadata[metaKeySerial])
	if at != nil {
		at.mu.Lock()
		if at.serial != "" {
			serial = at.serial
		}
		at.mu.Unlock()
		_ = at.stop()
		stoppedLocal = true
	}

	if res.SessionID == "" {
		return nil
	}
	args := []string{"stop", "--session-id", res.SessionID}
	if res.Metadata[metaKeySyntheticSessionID] == "true" && strings.HasPrefix(res.SessionID, syntheticPrefix) {
		// The CLI never named the session, so stop the remote tunnel by the
		// local serial it was forwarded to.
		if serial == "" {
			return nil
		}
		args = []string{"stop", "--serial", serial}
	}
	if !validCLIArg(args[2]) {
		return fmt.Errorf("%w: invalid sessionId", cloud.ErrBadRequest)
	}

	cliPath := d.findCLI()
	if cliPath == "" {
		if stoppedLocal {
			return nil
		}
		return fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		if stoppedLocal {
			return nil
		}
		return cloud.ErrNotSignedIn
	}

	extraEnv := []string{
		EnvUsername + "=" + creds.Username,
		EnvAccessKey + "=" + creds.AccessKey,
	}
	stdout, stderr, err := d.runner.Run(ctx, cliPath, args, extraEnv)
	if err == nil {
		return nil
	}
	combined := strings.TrimSpace(string(stderr) + "\n" + string(stdout))
	lower := strings.ToLower(combined)
	// A CLI that rejects the flag itself ("option --serial not found") has
	// stopped nothing: keep the release retryable.
	if isAlreadyStoppedText(lower) && !isUsageErrorText(lower) {
		return nil
	}
	detail := redactCreds(combined, creds)
	if detail == "" {
		detail = redactCreds(err.Error(), creds)
	}
	return fmt.Errorf("%w: device-tunnel stop failed: %s", cloud.ErrUpstream, detail)
}

func validUsername(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for _, r := range s {
		if r == ':' || r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validSecret(s string) bool {
	if s == "" || len(s) > 512 {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validCLIArg(s string) bool {
	if s == "" || len(s) > maxCLIArgLen || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// redactCreds bounds s and redacts the access key in every form it is sent.
func redactCreds(s string, creds cloud.Credentials) string {
	return cloud.SanitizeCreds(s, creds)
}

// apiOrigins is where BrowserStack credentials may be sent: browserstack.com
// over https, plus the exact host of a Config.BaseURL override, a test-only
// hook that production never sets.
func apiOrigins(baseURL string) cloud.OriginPolicy {
	p := cloud.OriginPolicy{Suffixes: []string{"browserstack.com"}}
	if baseURL != DefaultBaseURL {
		if u, err := url.Parse(baseURL); err == nil && u.Hostname() != "" {
			p.Suffixes = append(p.Suffixes, u.Hostname())
			p.AllowLoopback = true
		}
	}
	return p
}

func sanitizeBody(body []byte, creds cloud.Credentials) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &obj) == nil {
		if msg := firstNonEmpty(obj.Message, obj.Error, obj.Detail); msg != "" {
			s = msg
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	return clip(redactCreds(s, creds), 240)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
