// Package browserstack implements the BrowserStack cloud device provider
// (Camp 1: ADB-tunnel) for loupe.
//
// It drives BrowserStack's Custom Device Lab: dedicated or private devices
// reached through the `device-tunnel` subcommand of the multi-command
// `browserstack` binary (v1.29.0). That binary does not dispatch on argv[0],
// so every call is `<bin> device-tunnel <command>`. One persistent
// orchestrator (`device-tunnel start`) serves all sessions; each session is a
// `connect --device-id <UDID>` (or `--device-name`) and ends with
// `stop --device-id <UDID>`. Credentials reach the CLI only through the
// subprocess environment (BROWSERSTACK_USERNAME / BROWSERSTACK_ACCESS_KEY).
//
// The public App Automate / Live real-device cloud is a different product and
// is not reachable through this CLI, so this provider makes no REST calls to
// it.
package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	"github.com/bmcreations/loupe/internal/lazyregexp"
)

const (
	// ProviderID is the registry identifier for the BrowserStack provider.
	ProviderID = "browserstack"
	// EnvUsername is the environment variable holding the BrowserStack username.
	EnvUsername = "BROWSERSTACK_USERNAME"
	// EnvAccessKey is the environment variable holding the BrowserStack access key.
	EnvAccessKey = "BROWSERSTACK_ACCESS_KEY"
	// CLISubcommand is the subcommand of the browserstack binary that holds the
	// device tunnel: every invocation is `<bin> device-tunnel <command>`.
	CLISubcommand = "device-tunnel"
	// MinCLIVersion is the oldest binary this provider was written against.
	MinCLIVersion = "1.29.0"
	// CLIInstallHint is surfaced in AccountStatus.CLIUpgrade when the CLI is absent.
	CLIInstallHint = "Install the BrowserStack CLI (the multi-command `browserstack` binary, " + MinCLIVersion + " or newer, from the Custom Device Lab docs) and add it to PATH, or configure its binary path"
	// orchestratorPort is the CLI's default orchestrator port. It is passed
	// explicitly to start and status, the commands that document the flag;
	// connect, disconnect and stop reach the orchestrator on the default.
	orchestratorPort = "8080"
)

// cliNames are the binary names FindCLI looks for. The real file is the
// multi-command `browserstack` binary, which some installs rename.
var cliNames = []string{"browserstack", CLISubcommand}

const (
	metaKeyDeviceID           = "deviceId"
	metaKeySerial             = "serial"
	metaKeySyntheticSessionID = "syntheticSessionId"
	metaKeyReplaces           = "replaces"
	maxCLIArgLen              = 128
)

// Config configures a BrowserStack Driver and ADBTunnelManager provider.
type Config struct {
	// Creds is loupe's 0600 credential store. May be nil if using env vars only.
	Creds *cloud.CredStore
	// CLIOverride is an explicit path to the browserstack binary.
	CLIOverride string
	// StatePath persists active reservations across restarts for orphan
	// cleanup. The manager owns the file; the driver writes nothing beside it.
	StatePath string
	// Presence reports adb's state for a serial ("device", "offline", "missing", "").
	Presence func(id string) string
	// EndTarget closes any open loupe session and removes the target row.
	EndTarget func(id, reason string)
	// Trace receives sanitized cloud lifecycle events.
	Trace func(map[string]any)
	// ADBBin is the adb loupe runs, as android.ADB.Path takes it. Empty means
	// adb on PATH. Preflight looks this binary up.
	ADBBin string
	// Now overrides time.Now for tests.
	Now func() time.Time
	// Runner overrides subprocess execution for the CLI.
	Runner CLIRunner
	// FindCLI overrides FindCLI(CLIOverride) discovery (primarily for tests).
	FindCLI func() string
	// Getenv overrides os.Getenv (primarily for tests).
	Getenv func(string) string
	// LookPath overrides exec.LookPath for the adb check (primarily for tests).
	LookPath func(string) (string, error)
}

// Driver implements cloud.ADBTunnelDriver and cloud.Authenticator for BrowserStack.
type Driver struct {
	creds       *cloud.CredStore
	cliOverride string
	runner      CLIRunner
	findCLIFn   func() string
	getenv      func(string) string
	lookPath    func(string) (string, error)
	adbBin      string
	now         func() time.Time

	// Tunable timeouts for tests.
	tunnelStartTimeout time.Duration
	sessionIDGrace     time.Duration
	orchPoll           time.Duration
	orchTimeout        time.Duration

	mu      sync.Mutex
	tunnels map[string]*activeTunnel
	// own tracks the live sessions this process started; it is memory only.
	// See owners.go.
	own ownership

	orch orchestrator
}

var (
	_ cloud.ADBTunnelDriver = (*Driver)(nil)
	_ cloud.Authenticator   = (*Driver)(nil)

	_ cloud.ADBTunnelPreflight   = (*Driver)(nil)
	_ cloud.ADBTunnelReconnector = (*Driver)(nil)
)

// NewDriver constructs a BrowserStack Driver from cfg.
func NewDriver(cfg Config) *Driver {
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
	lookPath := cfg.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	d := &Driver{
		creds:       cfg.Creds,
		cliOverride: cfg.CLIOverride,
		runner:      runner,
		findCLIFn:   findCLI,
		getenv:      getenv,
		lookPath:    lookPath,
		adbBin:      cfg.ADBBin,
		now:         now,
		tunnels:     map[string]*activeTunnel{},
	}
	return d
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

// FindCLI locates the BrowserStack CLI. It checks override first, then the
// common install locations (including the copy the BrowserStack SDK keeps in
// ~/.browserstack/cli), PATH, and loupe's private bin dir. The file may be
// named browserstack or device-tunnel; either way it is the multi-command
// binary and is run as `<bin> device-tunnel <command>`. Returns "" if not found.
func FindCLI(override string) string {
	cands := []string{strings.TrimSpace(override)}
	var dirs []string
	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		dirs = append(dirs, filepath.Join(home, ".browserstack", "bin"), filepath.Join(home, ".local", "bin"))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	for _, dir := range dirs {
		for _, name := range cliNames {
			cands = append(cands, filepath.Join(dir, name))
		}
	}
	if homeErr == nil {
		// The SDK's own copy: binary-macos-arm64, binary-linux-x64, ...
		if m, err := filepath.Glob(filepath.Join(home, ".browserstack", "cli", "binary-*")); err == nil {
			sort.Strings(m)
			cands = append(cands, m...)
		}
	}
	for _, name := range cliNames {
		if p, err := exec.LookPath(name); err == nil {
			cands = append(cands, p)
		}
	}
	if cfgDir, err := os.UserConfigDir(); err == nil {
		for _, name := range cliNames {
			cands = append(cands, filepath.Join(cfgDir, "loupe", "bin", name))
		}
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

// dt builds the argument list for a device-tunnel command.
func dt(command string, rest ...string) []string {
	return append([]string{CLISubcommand, command}, rest...)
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

// credEnv is the only way credentials reach the CLI: its environment, never
// its arguments.
func credEnv(creds cloud.Credentials) []string {
	return []string{
		EnvUsername + "=" + creds.Username,
		EnvAccessKey + "=" + creds.AccessKey,
	}
}

// Meta describes the BrowserStack provider to clients.
func (d *Driver) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:           ProviderID,
		Label:        "BrowserStack",
		Experimental: true,
		Kind:         cloud.KindADBTunnel,
		Platforms:    []string{"android"},
		AuthModes:    []cloud.AuthMode{cloud.AuthAPIKey},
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

// SignIn validates username and accessKey by listing the account's Custom
// Device Lab devices through the CLI (credentials in its environment only),
// persists them to the 0600 CredStore on success, and returns HTTP 200 with
// updated AccountStatus. AccessKey is never logged or returned. It needs the
// CLI installed: the CLI is the only supported way into the device lab.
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
	if _, err := d.listDevices(ctx, creds); err != nil {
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

// cliFailure turns a failed CLI run into a typed error.
func cliFailure(stdout, stderr []byte, runErr error, creds cloud.Credentials) error {
	var lines []string
	for _, b := range [][]byte{stderr, stdout} {
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(reANSI.ReplaceAllString(l, "")); l != "" {
				lines = append(lines, l)
			}
		}
	}
	return classifyTunnelError(lines, runErr, creds)
}

// listDevices runs `device-tunnel devices --json --platform android` and
// returns its stdout. Whether `devices` needs a running orchestrator is not
// known: it is tried without one, and retried once with one when the CLI's
// complaint names the orchestrator.
func (d *Driver) listDevices(ctx context.Context, creds cloud.Credentials) ([]byte, error) {
	cli := d.findCLI()
	if cli == "" {
		return nil, fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	args := dt("devices", "--json", "--platform", "android")
	stdout, stderr, err := d.runner.Run(ctx, cli, args, credEnv(creds))
	if err != nil && strings.Contains(strings.ToLower(string(stdout)+string(stderr)), "orchestrator") {
		const holder = "catalog"
		if oerr := d.ensureOrch(ctx, creds, holder); oerr != nil {
			return nil, oerr
		}
		defer d.dropHolder(holder)
		stdout, stderr, err = d.runner.Run(ctx, cli, args, credEnv(creds))
	}
	if err != nil {
		return nil, cliFailure(stdout, stderr, err, creds)
	}
	return stdout, nil
}

// Catalog lists the account's Custom Device Lab Android devices.
func (d *Driver) Catalog(ctx context.Context, _ string) (cloud.Catalog, error) {
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.Catalog{}, cloud.ErrNotSignedIn
	}
	body, err := d.listDevices(ctx, creds)
	if err != nil {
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

// apiDevice is one entry of `device-tunnel devices --json`. The real field
// names are unverified (they need an account), so every plausible spelling is
// accepted.
type apiDevice struct {
	OS            string `json:"os"`
	Platform      string `json:"platform"`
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

// jsonStart returns body from its first JSON token, so a banner line printed
// before the JSON does not break parsing.
func jsonStart(body []byte) []byte {
	s := strings.TrimSpace(string(body))
	if i := strings.IndexAny(s, "[{"); i > 0 {
		s = s[i:]
	}
	return []byte(s)
}

func parseDevicesCatalog(body []byte) ([]cloud.CatalogModel, error) {
	trimmed := jsonStart(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty response body")
	}

	var raw []apiDevice
	// `devices` is asked for android only, so an entry that names no OS is one.
	defaultOS := "android"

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
		osName := firstNonEmpty(d.OS, d.Platform)
		if osName == "" {
			osName = defaultOS
		}
		if !strings.EqualFold(osName, "android") {
			continue
		}
		if !isRealDevice(d) {
			continue
		}
		osVer := firstNonEmpty(d.OSVersion, d.OSVersionAlt)
		modelName := firstNonEmpty(d.Device, d.DeviceName, d.DeviceNameAlt, d.Name, d.Model)
		// Names read "Google Pixel 7 Pro-13.0": the OS version is part of the
		// name connect --device-name takes, and deviceNameFor puts it back.
		if osVer != "" {
			modelName = strings.TrimSuffix(modelName, "-"+osVer)
		}
		if modelName == "" {
			continue
		}
		lowerModel := strings.ToLower(modelName)
		if strings.Contains(lowerModel, "emulator") || strings.Contains(lowerModel, "simulator") {
			continue
		}
		id := firstNonEmpty(d.UDID, d.DeviceID, d.DeviceIDAlt, d.ID)
		form := strings.ToLower(firstNonEmpty(d.FormFactor, d.FormFactorAlt))

		avail := true
		if d.Available != nil {
			avail = *d.Available
		} else if st := strings.ToLower(strings.TrimSpace(d.Status)); st != "" {
			switch st {
			case "offline", "unavailable", "busy", "in_use", "in-use", "maintenance", "blocked":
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

// tunnelSelector is which device a connect asks for.
type tunnelSelector struct {
	model     string
	osVersion string
	deviceID  string
}

// deviceNameFor is the name `connect --device-name` takes: the model and its
// OS version joined as "Google Pixel 7 Pro-13.0". Isolated here because the
// exact form is only known from the CLI's help example.
func deviceNameFor(model, osVersion string) string {
	if osVersion == "" || strings.HasSuffix(model, "-"+osVersion) {
		return model
	}
	return model + "-" + osVersion
}

// connectArgs is the `connect` invocation for sel. --device-id and
// --device-name are mutually exclusive in the CLI, so an explicit UDID wins.
func (s tunnelSelector) connectArgs() []string {
	if s.deviceID != "" {
		return dt("connect", "--device-id", s.deviceID)
	}
	return dt("connect", "--device-name", deviceNameFor(s.model, s.osVersion), "--platform", "android")
}

// liveRec is what the ownership registry keeps about a session of this spec.
func (s startSpec) liveRec(deviceID string) liveRec {
	return liveRec{
		deviceID: firstNonEmpty(deviceID, s.sel.deviceID),
		name:     deviceNameFor(s.sel.model, s.sel.osVersion),
	}
}

// markReplaces records on res the session it replaced. It is lineage for
// whoever reads the state file; recovery never skips a release because of it.
func markReplaces(res cloud.TunnelReservation, old string) cloud.TunnelReservation {
	if old == "" || old == res.SessionID {
		return res
	}
	res.Metadata[metaKeyReplaces] = old
	return res
}

// startSpec is a validated start request: what to ask the CLI for and what
// the reservation records about it.
type startSpec struct {
	sel   tunnelSelector
	scope string
}

// validateStart checks a start request's platform and device selector. It is
// shared by Preflight and Reserve so a request Preflight accepts is one
// Reserve will not reject as malformed.
func validateStart(req cloud.StartRequest) (startSpec, error) {
	if p := strings.TrimSpace(req.Platform); p != "" && !strings.EqualFold(p, "android") {
		return startSpec{}, fmt.Errorf("%w: BrowserStack ADB tunnel only supports android (got %q)", cloud.ErrBadRequest, req.Platform)
	}
	sel := tunnelSelector{
		model:     strings.TrimSpace(req.Model),
		osVersion: strings.TrimSpace(req.OSVersion),
		deviceID:  strings.TrimSpace(req.DeviceID),
	}
	if sel.model == "" && sel.deviceID == "" {
		return startSpec{}, fmt.Errorf("%w: model or deviceId is required", cloud.ErrBadRequest)
	}
	if sel.model != "" && !validCLIArg(sel.model) {
		return startSpec{}, fmt.Errorf("%w: invalid model name", cloud.ErrBadRequest)
	}
	if sel.osVersion != "" && !validCLIArg(sel.osVersion) {
		return startSpec{}, fmt.Errorf("%w: invalid osVersion", cloud.ErrBadRequest)
	}
	if sel.deviceID != "" && !validCLIArg(sel.deviceID) {
		return startSpec{}, fmt.Errorf("%w: invalid deviceId", cloud.ErrBadRequest)
	}
	return startSpec{sel: sel, scope: strings.TrimSpace(req.Scope)}, nil
}

var reVersion = lazyregexp.New(`\b(\d+)\.(\d+)\.(\d+)\b`)

// versionAtLeast reports whether v ("1.29.0", possibly with surrounding text)
// is at least min.
func versionAtLeast(v, min string) bool {
	m := reVersion.FindStringSubmatch(v)
	n := reVersion.FindStringSubmatch(min)
	if m == nil || n == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		a, _ := strconv.Atoi(m[i])
		b, _ := strconv.Atoi(n[i])
		if a != b {
			return a > b
		}
	}
	return true
}

// checkCLI runs `<bin> version` and rejects a binary that is not the
// BrowserStack CLI or is older than MinCLIVersion.
func (d *Driver) checkCLI(ctx context.Context, cli string) error {
	stdout, stderr, err := d.runner.Run(ctx, cli, []string{"version"}, nil)
	out := strings.TrimSpace(string(stdout) + " " + string(stderr))
	if err != nil || reVersion.FindString(out) == "" {
		return fmt.Errorf("%w: %s did not report a BrowserStack CLI version (`version`); %s", cloud.ErrNotInstalled, cli, CLIInstallHint)
	}
	if !versionAtLeast(out, MinCLIVersion) {
		return fmt.Errorf("%w: BrowserStack CLI %s is older than %s; %s", cloud.ErrNotInstalled, reVersion.FindString(out), MinCLIVersion, CLIInstallHint)
	}
	return nil
}

var _ cloud.ADBTunnelPreflight = (*Driver)(nil)

// Preflight rejects a start that cannot succeed before anything is reserved.
func (d *Driver) Preflight(ctx context.Context, req cloud.StartRequest) error {
	cli := d.findCLI()
	if cli == "" {
		return fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	if creds, _ := d.resolveCreds(); creds.Username == "" || creds.AccessKey == "" {
		return cloud.ErrNotSignedIn
	}
	if _, err := validateStart(req); err != nil {
		return err
	}
	adb := d.adbBin
	if adb == "" {
		adb = "adb"
	}
	if _, err := d.lookPath(adb); err != nil {
		return fmt.Errorf("%w: adb not found; the BrowserStack tunnel is exposed to loupe as an adb serial", cloud.ErrNotInstalled)
	}
	return d.checkCLI(ctx, cli)
}

// reservation builds the reservation for sessionID. serial and deviceID may be
// empty while the CLI has not yet printed them; the early record made on the
// first session ID line has no serial.
func (spec startSpec) reservation(sessionID, serial, deviceID string) cloud.TunnelReservation {
	meta := map[string]string{}
	if serial != "" {
		meta[metaKeySerial] = serial
	}
	if deviceID = firstNonEmpty(deviceID, spec.sel.deviceID); deviceID != "" {
		meta[metaKeyDeviceID] = deviceID
	}
	if strings.HasPrefix(sessionID, syntheticPrefix) {
		meta[metaKeySyntheticSessionID] = "true"
	}
	return cloud.TunnelReservation{
		SessionID:  sessionID,
		Model:      spec.sel.model,
		OSVersion:  spec.sel.osVersion,
		Scope:      spec.scope,
		DeviceKind: "device",
		Metadata:   meta,
	}
}

// Reserve makes sure the orchestrator is up, runs `device-tunnel connect`
// for the requested device with credentials solely in the subprocess env,
// parses the forwarded localhost:<port> serial, the device ID and the session
// ID from its banner, and returns a cloud.TunnelReservation.
//
// The session ID is recorded with cloud.RecordReservation the moment the CLI
// prints it. A connect that fails afterwards (timeout, cancellation, a CLI
// that exits) returns the partial reservation with the error, so the manager
// releases the session instead of losing it. Nothing is recorded or returned
// before the banner names a session: devices are shared, and a device-keyed
// stop of a connect that never succeeded could end somebody else's session.
func (d *Driver) Reserve(ctx context.Context, req cloud.StartRequest) (cloud.TunnelReservation, error) {
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.TunnelReservation{}, cloud.ErrNotSignedIn
	}
	spec, err := validateStart(req)
	if err != nil {
		return cloud.TunnelReservation{}, err
	}
	// A device holds one session. Asking for one a live reservation owns would
	// reattach to that session; refuse before running connect at all.
	if d.own.deviceLive(spec.sel.deviceID) {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: device %s already has a live BrowserStack reservation", cloud.ErrConflict, spec.sel.deviceID)
	}

	holder := tmpHolder()
	if err := d.ensureOrch(ctx, creds, holder); err != nil {
		d.dropHolder(holder)
		return cloud.TunnelReservation{}, err
	}

	var cl claimState
	at, parsed, err := d.startTunnel(ctx, creds, spec.sel.connectArgs(), func(p ParsedTunnel) error {
		// Claimed before it is recorded: a session another reservation owns
		// must never reach the manager's state as a second row.
		undo, err := d.own.claim(p.SessionID, spec.liveRec(p.DeviceID), "")
		if err != nil {
			return err
		}
		if err := cloud.RecordReservation(ctx, spec.reservation(p.SessionID, "", p.DeviceID)); err != nil {
			undo()
			return err
		}
		cl.set(p.SessionID, undo)
		d.renameHolder(holder, p.SessionID)
		return nil
	}, d.serialFromListing)
	if err != nil {
		if errors.Is(err, errDuplicateOwner) {
			// The session is another reservation's: return nothing for the
			// manager to release. startTunnel already ended our connect process.
			d.dropHolder(holder)
			return cloud.TunnelReservation{}, err
		}
		if parsed.SessionID != "" {
			d.renameHolder(holder, parsed.SessionID)
			return spec.reservation(parsed.SessionID, parsed.Serial, parsed.DeviceID), err
		}
		d.dropHolder(holder)
		return cloud.TunnelReservation{}, err
	}

	sessionID := parsed.SessionID
	if sessionID == "" {
		sessionID = syntheticSessionID()
	}
	if !cl.has(sessionID) {
		undo, cerr := d.own.claim(sessionID, spec.liveRec(parsed.DeviceID), "")
		if cerr != nil {
			_ = at.stop()
			d.dropHolder(holder)
			return cloud.TunnelReservation{}, cerr
		}
		cl.set(sessionID, undo)
	}
	d.own.setDevice(sessionID, parsed.DeviceID)

	d.mu.Lock()
	if prev := d.tunnels[sessionID]; prev != nil && prev != at {
		d.mu.Unlock()
		cl.rollback()
		_ = at.stop()
		d.dropHolder(holder)
		return cloud.TunnelReservation{}, errDuplicateOwner
	}
	d.tunnels[sessionID] = at
	d.mu.Unlock()
	d.renameHolder(holder, sessionID)

	return spec.reservation(sessionID, parsed.Serial, parsed.DeviceID), nil
}

// Connect attaches to the tunnel Reserve started for res and returns its
// handle. It never starts a new tunnel: a replacement remote session must go
// through Reconnect, which records it for release.
func (d *Driver) Connect(_ context.Context, res cloud.TunnelReservation) (cloud.TunnelHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	at := d.tunnels[res.SessionID]
	if at == nil {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: no live BrowserStack tunnel for session %s", cloud.ErrUnavailable, res.SessionID)
	}
	at.mu.Lock()
	canClaim := !at.claimed && !at.closed
	serial := at.serial
	if canClaim {
		at.claimed = true
	}
	at.mu.Unlock()
	if !canClaim || serial == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: BrowserStack tunnel for session %s is not available", cloud.ErrUnavailable, res.SessionID)
	}
	return d.makeHandle(res.SessionID, at, serial), nil
}

var _ cloud.ADBTunnelReconnector = (*Driver)(nil)

// specFromReservation rebuilds the start spec a reservation was made from.
// The device ID the banner reported, when there is one, outranks the name.
func specFromReservation(res cloud.TunnelReservation) (startSpec, error) {
	req := cloud.StartRequest{
		Model:     res.Model,
		OSVersion: res.OSVersion,
		Scope:     res.Scope,
	}
	if res.Metadata != nil {
		req.DeviceID = res.Metadata[metaKeyDeviceID]
	}
	return validateStart(req)
}

func isSyntheticReservation(res cloud.TunnelReservation) bool {
	return res.Metadata[metaKeySyntheticSessionID] == "true" && strings.HasPrefix(res.SessionID, syntheticPrefix)
}

// Reconnect re-opens the tunnel for old after its adb serial went away: it
// drops the stale tunnel with `disconnect`, then runs `connect` for the same
// device, which reattaches to the device's running session. It never stops
// old first: a stop is keyed by device, so it would end the very session the
// reconnect is about to reattach to.
//
// BrowserStack may still hand out a new remote session (the old one expired).
// When the banner names one, it is recorded as soon as it is printed and
// returned as the replacement, and ownership of the device moves to it, so a
// later release of old is a no-op instead of ending the replacement (see
// owners.go). A nil replacement means old is still the live session.
func (d *Driver) Reconnect(ctx context.Context, old cloud.TunnelReservation) (cloud.TunnelHandle, *cloud.TunnelReservation, error) {
	creds, _ := d.resolveCreds()
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.TunnelHandle{}, nil, cloud.ErrNotSignedIn
	}
	spec, err := specFromReservation(old)
	if err != nil {
		return cloud.TunnelHandle{}, nil, fmt.Errorf("%w: reservation cannot be reconnected: %v", cloud.ErrBadRequest, err)
	}
	if err := d.ensureOrch(ctx, creds, old.SessionID); err != nil {
		return cloud.TunnelHandle{}, nil, err
	}
	d.disconnect(ctx, creds, spec.sel)

	var cl claimState
	at, parsed, err := d.startTunnel(ctx, creds, spec.sel.connectArgs(), func(p ParsedTunnel) error {
		if p.SessionID == old.SessionID {
			return nil
		}
		// Claimed first, so a session another reservation owns is refused
		// before it is recorded, and the replacement takes old's place in
		// memory only once its row is written.
		undo, err := d.own.claim(p.SessionID, spec.liveRec(p.DeviceID), old.SessionID)
		if err != nil {
			return err
		}
		if err := cloud.RecordReservation(ctx, markReplaces(spec.reservation(p.SessionID, "", p.DeviceID), old.SessionID)); err != nil {
			undo()
			return err
		}
		cl.set(p.SessionID, undo)
		d.renameHolder("", p.SessionID)
		return nil
	}, d.serialFromListing)
	if err != nil {
		if errors.Is(err, errDuplicateOwner) {
			return cloud.TunnelHandle{}, nil, err
		}
		if parsed.SessionID != "" && parsed.SessionID != old.SessionID {
			d.renameHolder("", parsed.SessionID)
			partial := markReplaces(spec.reservation(parsed.SessionID, parsed.Serial, parsed.DeviceID), old.SessionID)
			return cloud.TunnelHandle{}, &partial, err
		}
		return cloud.TunnelHandle{}, nil, err
	}

	key := old.SessionID
	var repl *cloud.TunnelReservation
	if parsed.SessionID != "" && parsed.SessionID != old.SessionID {
		key = parsed.SessionID
		if !cl.has(key) {
			undo, cerr := d.own.claim(key, spec.liveRec(parsed.DeviceID), old.SessionID)
			if cerr != nil {
				_ = at.stop()
				return cloud.TunnelHandle{}, nil, cerr
			}
			cl.set(key, undo)
		}
		d.own.setDevice(key, parsed.DeviceID)
		r := markReplaces(spec.reservation(key, parsed.Serial, parsed.DeviceID), old.SessionID)
		repl = &r
	}
	// Otherwise the CLI named no new session (or the same one): old is still
	// the live session, now behind a new local serial.
	at.mu.Lock()
	at.claimed = true
	at.mu.Unlock()

	d.mu.Lock()
	var stale []*activeTunnel
	for _, k := range []string{key, old.SessionID} {
		if prev := d.tunnels[k]; prev != nil && prev != at {
			stale = append(stale, prev)
		}
		delete(d.tunnels, k)
	}
	d.tunnels[key] = at
	d.mu.Unlock()
	for _, prev := range stale {
		_ = prev.stop()
	}
	return d.makeHandle(key, at, parsed.Serial), repl, nil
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

// disconnect drops the local tunnel for sel with `device-tunnel disconnect`
// (the device stays allocated and its session keeps running). It is best
// effort: a tunnel that is already gone is the usual reason it fails.
func (d *Driver) disconnect(ctx context.Context, creds cloud.Credentials, sel tunnelSelector) {
	cli := d.findCLI()
	if cli == "" {
		return
	}
	var args []string
	if sel.deviceID != "" {
		args = dt("disconnect", "--device-id", sel.deviceID)
	} else {
		args = dt("disconnect", "--device-name", deviceNameFor(sel.model, sel.osVersion), "--platform", "android")
	}
	_, _, _ = d.runner.Run(ctx, cli, args, credEnv(creds))
}

// serialFromListing is the fallback for a connect that exited cleanly without
// printing the local port: `device-tunnel list-tunnels` names every active
// tunnel, and the line mentioning this device or session carries its port.
// The listing's format is unverified, so any line that names either and holds
// a localhost:<port> counts.
func (d *Driver) serialFromListing(p ParsedTunnel) string {
	creds, _ := d.resolveCreds()
	cli := d.findCLI()
	if cli == "" || (p.DeviceID == "" && p.SessionID == "") {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stdout, _, err := d.runner.Run(ctx, cli, dt("list-tunnels"), credEnv(creds))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		lower := strings.ToLower(line)
		if (p.DeviceID != "" && strings.Contains(lower, strings.ToLower(p.DeviceID))) ||
			(p.SessionID != "" && strings.Contains(lower, strings.ToLower(p.SessionID))) {
			if s := ParseTunnelLine(line).Serial; s != "" {
				return s
			}
		}
	}
	return ""
}

// stopTarget is how a stop names its device or session.
type stopTarget struct {
	flag  string
	value string
}

// stopTargetFor picks how to stop res: by device ID (the CLI's documented
// per-device stop), else by the legacy session ID when the CLI named one,
// else by device name. ok is false when res names none of them.
func stopTargetFor(res cloud.TunnelReservation) (stopTarget, bool) {
	if id := strings.TrimSpace(res.Metadata[metaKeyDeviceID]); id != "" {
		return stopTarget{"--device-id", id}, true
	}
	if res.SessionID != "" && !isSyntheticReservation(res) {
		return stopTarget{"--session-id", res.SessionID}, true
	}
	if name := strings.TrimSpace(res.Model); name != "" {
		return stopTarget{"--device-name", deviceNameFor(name, strings.TrimSpace(res.OSVersion))}, true
	}
	return stopTarget{}, false
}

// stopArgs is the `device-tunnel stop` invocation for res, or nil when res
// names no device or session. Plain `stop` would stop the whole orchestrator.
func stopArgs(res cloud.TunnelReservation) []string {
	t, ok := stopTargetFor(res)
	if !ok {
		return nil
	}
	args := dt("stop", t.flag, t.value)
	if t.flag == "--device-name" {
		args = append(args, "--platform", "android")
	}
	return args
}

// stopRemote runs `device-tunnel stop` for res. A CLI that says the session is
// already gone counts as stopped; any other failure is returned so the release
// is retried.
func (d *Driver) stopRemote(ctx context.Context, res cloud.TunnelReservation, creds cloud.Credentials) error {
	tgt, ok := stopTargetFor(res)
	if !ok {
		return nil
	}
	if !validCLIArg(tgt.value) {
		return fmt.Errorf("%w: invalid device or session id", cloud.ErrBadRequest)
	}
	cliPath := d.findCLI()
	if cliPath == "" {
		return fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	stdout, stderr, err := d.runner.Run(ctx, cliPath, stopArgs(res), credEnv(creds))
	if err == nil {
		return nil
	}
	combined := strings.TrimSpace(string(stderr) + "\n" + string(stdout))
	lower := strings.ToLower(combined)
	// A CLI that rejects a flag itself ("unknown option --device-id") has
	// stopped nothing: keep the release retryable.
	if isAlreadyStoppedText(lower, tgt.value) && !isUsageErrorText(lower) {
		return nil
	}
	detail := redactCreds(combined, creds)
	if detail == "" {
		detail = redactCreds(err.Error(), creds)
	}
	return fmt.Errorf("%w: device-tunnel stop failed: %s", cloud.ErrUpstream, detail)
}

// Release stops the local connect process and runs `device-tunnel stop` for
// the device to release the remote session. A session a reconnect in this
// process replaced is only cleaned up locally: the device holds the
// replacement now, and a stop by device would end it.
//
// A failed remote stop keeps the session's hold on the orchestrator and its
// place in the registry, so the retry still has an orchestrator to talk to and
// nothing issues a plain `stop`, which would end every other session too.
func (d *Driver) Release(ctx context.Context, res cloud.TunnelReservation) error {
	d.mu.Lock()
	at := d.tunnels[res.SessionID]
	delete(d.tunnels, res.SessionID)
	d.mu.Unlock()

	if at != nil {
		_ = at.stop()
	}
	if res.SessionID == "" {
		return nil
	}
	finish := func() {
		d.dropHeldHolder(res.SessionID)
		d.own.done(res.SessionID)
	}

	if d.own.isReplaced(res.SessionID) {
		finish()
		return nil
	}
	tgt, ok := stopTargetFor(res)
	if !ok {
		finish()
		return nil
	}
	// A stop by name ends whichever same-named device a session holds, so it
	// cannot tell two sessions apart. Wait until the others are gone.
	if tgt.flag == "--device-name" && d.own.shareName(res.SessionID, tgt.value) {
		return fmt.Errorf("%w: another live session was requested as %s and has no device ID, so a stop by name could end it; retrying", cloud.ErrUnavailable, tgt.value)
	}

	creds, _ := d.resolveCreds()
	if d.findCLI() == "" {
		return fmt.Errorf("%w: %s", cloud.ErrNotInstalled, CLIInstallHint)
	}
	if creds.Username == "" || creds.AccessKey == "" {
		return cloud.ErrNotSignedIn
	}
	// After a restart there is no orchestrator child; the stop needs one.
	if err := d.ensureOrch(ctx, creds, res.SessionID); err != nil {
		return err
	}
	if err := d.stopRemote(ctx, res, creds); err != nil {
		return err
	}
	finish()
	return nil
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

// validCLIArg accepts a value that is safe as one CLI argument. A comma is
// refused: --device-id and --device-name take comma-separated lists, so a
// comma would connect or stop several devices.
func validCLIArg(s string) bool {
	if s == "" || len(s) > maxCLIArgLen || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == ',' {
			return false
		}
	}
	return true
}

// redactCreds bounds s and redacts the access key in every form it is sent.
func redactCreds(s string, creds cloud.Credentials) string {
	return cloud.SanitizeCreds(s, creds)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
