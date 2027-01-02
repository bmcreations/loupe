// Package awsdf implements the AWS Device Farm Camp 1 (ADB-tunnel) cloud device
// provider for loupe.
//
// It wraps the AWS CLI (`aws devicefarm ...`) for reserving/stopping Android
// remote access sessions and AWS Device Connect (`devicefarm-connect`, v1.0.0
// at the time of writing) for attaching the session's device to a local adb
// endpoint.
//
// devicefarm-connect is not a foreground tunnel. `device add --session-arn
// ARN` starts a background bridge that takes the place of the adb server on
// 127.0.0.1:5037 (stopping a local adb server first) and returns; the device
// then shows up under its own serial (like `12345DFDEVICE`), not as
// `localhost:<port>`. Region and credentials come from AWS_REGION and
// AWS_PROFILE in the child environment, since the CLI has no flags for them.
// `device remove` and `bridge stop` do not end the billed session; only
// `aws devicefarm stop-remote-access-session` does. Remote access is public
// pay-as-you-go Android 9+ devices in us-west-2 only.
//
// `device list` starts a bridge when none runs, and the bridge takes the adb
// port: cleanup therefore asks `bridge status --json` (which only reports)
// before it lists. While a bridge may run, the provider registers it with
// android.RegisterExternalADBBridge so loupe's adb recovery does not
// kill-server through it, and Preflight refuses to start one while other
// local adb devices are attached.
//
// Live-verified against AWS Device Farm (`us-west-2`, `devicefarm-connect`
// v1.0.0) on Android `NO_VIDEO` sessions: `aws configure export-credentials`
// bridges `aws login` (`login_session`) profiles, 3-segment session ARNs and
// legacy `aatp` service ARNs are normalized, and `Connect` waits for loupe's
// adb tracker to report the attached serial before returning.
package awsdf

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target/android"
)

const (
	// ProviderID is the stable identifier registered in cloud.Registry.
	ProviderID = "aws"
	// DefaultRegion is the AWS region hosting AWS Device Farm.
	DefaultRegion = "us-west-2"

	defaultPollInterval   = 2 * time.Second
	defaultConnectTimeout = 30 * time.Second
	cleanupTimeout        = 10 * time.Second
	// localCleanupTimeout bounds one detach: remove, list and bridge stop.
	localCleanupTimeout = 20 * time.Second
	// defaultADBPort is the adb server port devicefarm-connect's bridge takes
	// over and loupe's adb client uses unless ANDROID_ADB_SERVER_PORT says
	// otherwise.
	defaultADBPort = 5037
)

var (
	validRegionRE = lazyregexp.New(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)
	// AWS CLI profile names: forbid leading '-' to prevent flag injection and
	// forbid whitespace or shell metacharacters.
	validProfileRE = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9_.@:-]{0,63}$`)
	// AWS Device Farm project ARN (AWS also returns its internal service name
	// "aatp" on some Device Farm responses):
	// arn:aws:devicefarm:us-west-2:123456789012:project:<id>
	validProjectARNRE = lazyregexp.New(`^arn:aws(?:-[a-z0-9-]+)?:(?:devicefarm|aatp):[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:[0-9]{12}:project:[A-Za-z0-9_-]{1,128}$`)
	// AWS Device Farm device ARN (public devices have an empty account field "::"):
	// arn:aws:devicefarm:us-west-2::device:<id> or ...:<12-digit-account>:device:<id>
	validDeviceARNRE = lazyregexp.New(`^arn:aws(?:-[a-z0-9-]+)?:(?:devicefarm|aatp):[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:(?:[0-9]{12})?:device:[A-Za-z0-9_-]{1,128}$`)
	// AWS Device Farm remote access session ARN:
	// arn:aws:devicefarm:us-west-2:123456789012:session:<project-id>/<session-id>/<index>
	validSessionARNRE = lazyregexp.New(`^arn:aws(?:-[a-z0-9-]+)?:(?:devicefarm|aatp):[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:[0-9]{12}:(?:session|remote-access-session):[A-Za-z0-9_-]{1,128}(?:/[A-Za-z0-9_-]{1,128}){0,2}$`)

	// An adb serial reaches `adb -s`, so it starts alphanumeric. Device Farm
	// serials look like 12345DFDEVICE, never host:port (the bridge is not a
	// TCP-connected device), so ':' is not accepted.
	validADBSerialRE = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	// `devicefarm-connect listening on port 5037 with connected device: <name>`
	reListeningPort = lazyregexp.New(`listening on port ([0-9]{1,5})\b`)
)

// ValidRegion reports whether s is a valid AWS region name (e.g. "us-west-2").
func ValidRegion(s string) bool {
	return len(s) <= 32 && validRegionRE.MatchString(s)
}

// ValidProfile reports whether s is a safe AWS CLI profile name.
func ValidProfile(s string) bool {
	return validProfileRE.MatchString(s)
}

// ValidProjectARN reports whether s is a valid AWS Device Farm project ARN.
func ValidProjectARN(s string) bool {
	return validProjectARNRE.MatchString(s)
}

// ValidDeviceARN reports whether s is a valid AWS Device Farm device ARN.
func ValidDeviceARN(s string) bool {
	return validDeviceARNRE.MatchString(s)
}

// ValidSessionARN reports whether s is a valid AWS Device Farm remote access
// session ARN.
func ValidSessionARN(s string) bool {
	return validSessionARNRE.MatchString(s)
}

// Config configures the AWS Device Farm driver and its ADBTunnelManager.
type Config struct {
	Creds     *cloud.CredStore
	StatePath string
	AWSCLI    string
	// DeviceConnectCLI overrides discovery of the devicefarm-connect binary.
	DeviceConnectCLI string
	// ADBBin is the adb loupe runs, as android.ADB.Path takes it: empty means
	// adb on PATH. Preflight and Connect list local devices with it.
	ADBBin       string
	Region       string
	Profile      string
	DefaultScope string
	Presence     func(id string) string
	EndTarget    func(id, reason string)
	Trace        func(map[string]any)
	Now          func() time.Time

	// Optional overrides for testing; nil uses real CLI discovery and execution.
	RunCLI         RunFunc
	RunSecretCLI   RunFunc
	FindAWS        func(override string) string
	FindConnect    func(override string) string
	Getenv         func(string) string
	PollInterval   time.Duration
	ConnectTimeout time.Duration
	// LocalADBDevices lists the serials adb reports now; nil runs ADBBin.
	LocalADBDevices func(ctx context.Context) ([]string, error)
	// RegisterBridge registers the bridge with loupe's adb recovery; nil uses
	// android.RegisterExternalADBBridge.
	RegisterBridge func(name string, active func() bool) (unregister func())
}

// Driver implements cloud.ADBTunnelDriver and cloud.Authenticator for AWS
// Device Farm.
type Driver struct {
	cfg            Config
	creds          *cloud.CredStore
	run            RunFunc
	runSecret      RunFunc
	findAWS        func(override string) string
	findConnect    func(override string) string
	getenv         func(string) string
	pollInterval   time.Duration
	connectTimeout time.Duration

	// connectMu serializes every devicefarm-connect sequence. The bridge is
	// shared by every session, so an add and its serial lookup must not
	// interleave with another session's remove and bridge stop.
	connectMu sync.Mutex

	localADB       func(ctx context.Context) ([]string, error)
	registerBridge func(name string, active func() bool) func()
	// bridgeMayRun is what loupe's adb recovery reads (through the
	// registration) to leave the adb port alone. It is an atomic, never
	// connectMu, which is held across CLI calls.
	bridgeMayRun atomic.Bool
	unregMu      sync.Mutex
	unregister   func()
}

// defaultLocalADB builds the lister used when Config.LocalADBDevices is nil.
// A variable for the same reason as defaultRegisterBridge.
var defaultLocalADB = newADBLister

// defaultRegisterBridge is loupe's process-wide registry. A variable so the
// package's tests, which run drivers by the dozen, do not share it.
var defaultRegisterBridge = android.RegisterExternalADBBridge

// bridgeRegName names the bridge in loupe's adb recovery logs and trace.
const bridgeRegName = "devicefarm-connect"

// ErrLocalADBDevices is returned when a start or attach is refused because
// other adb devices are attached to loupe's adb server: the bridge replaces
// that server, so those devices would vanish from loupe. It wraps
// cloud.ErrConflict.
var ErrLocalADBDevices = fmt.Errorf("%w: local adb devices are attached", cloud.ErrConflict)

var (
	_ cloud.ADBTunnelDriver = (*Driver)(nil)
	_ cloud.Authenticator   = (*Driver)(nil)
)

// NewDriver creates an AWS Device Farm ADB-tunnel driver.
func NewDriver(cfg Config) *Driver {
	d := &Driver{
		cfg:            cfg,
		creds:          cfg.Creds,
		run:            cfg.RunCLI,
		runSecret:      cfg.RunSecretCLI,
		findAWS:        cfg.FindAWS,
		findConnect:    cfg.FindConnect,
		getenv:         cfg.Getenv,
		pollInterval:   cfg.PollInterval,
		connectTimeout: cfg.ConnectTimeout,
	}
	if d.run == nil {
		d.run = defaultRunCLI
	}
	if d.runSecret == nil {
		if cfg.RunCLI != nil {
			d.runSecret = cfg.RunCLI
		} else {
			d.runSecret = defaultRunMemoryCLI
		}
	}
	if d.findAWS == nil {
		d.findAWS = FindAWSCLI
	}
	if d.findConnect == nil {
		d.findConnect = FindDeviceConnect
	}
	if d.getenv == nil {
		d.getenv = os.Getenv
	}
	d.localADB = cfg.LocalADBDevices
	if d.localADB == nil {
		d.localADB = defaultLocalADB(cfg.ADBBin)
	}
	d.registerBridge = cfg.RegisterBridge
	if d.registerBridge == nil {
		d.registerBridge = defaultRegisterBridge
	}
	if d.pollInterval <= 0 {
		d.pollInterval = defaultPollInterval
	}
	if d.connectTimeout <= 0 {
		d.connectTimeout = defaultConnectTimeout
	}
	return d
}

// NewProvider creates an AWS Device Farm provider wrapped in an
// ADBTunnelManager for session persistence, orphan reaping, reconnect backoff,
// and target decoration.
func NewProvider(cfg Config) (*cloud.ADBTunnelManager, error) {
	drv := NewDriver(cfg)
	mgr, err := cloud.NewADBTunnelManager(cloud.ADBTunnelConfig{
		Driver:    drv,
		StatePath: cfg.StatePath,
		Presence:  cfg.Presence,
		EndTarget: cfg.EndTarget,
		Trace:     cfg.Trace,
		Now:       cfg.Now,
	})
	if mgr != nil {
		sessions, _ := mgr.Sessions(context.Background(), false)
		drv.seedBridge(len(sessions) > 0)
	}
	return mgr, err
}

// newADBLister lists the serials of the adb at path (empty: adb on PATH).
func newADBLister(path string) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		devs, err := android.ADB{Path: path}.Devices(ctx)
		if err != nil {
			return nil, err
		}
		serials := make([]string, 0, len(devs))
		for _, dev := range devs {
			serials = append(serials, dev.Serial)
		}
		return serials, nil
	}
}

// markBridge records whether the bridge may be running and keeps loupe's adb
// recovery informed: it registers the bridge while one may run and drops the
// registration once a stop or a "not running" answer confirms it is gone.
func (d *Driver) markBridge(mayRun bool) {
	d.bridgeMayRun.Store(mayRun)
	d.unregMu.Lock()
	defer d.unregMu.Unlock()
	switch {
	case mayRun && d.unregister == nil:
		d.unregister = d.registerBridge(bridgeRegName, d.bridgeMayRun.Load)
	case !mayRun && d.unregister != nil:
		d.unregister()
		d.unregister = nil
	}
}

// seedBridge re-registers the bridge after a loupe restart. The bridge is a
// background process that outlives loupe, and a saved session means this
// provider may have started it, so it is registered at once. A `bridge status
// --json` probe then drops the registration when it confirms no bridge runs.
// The probe takes connectMu so it cannot interleave with a cleanup or a
// connect that is deciding the same thing.
func (d *Driver) seedBridge(hasSavedSessions bool) {
	if !hasSavedSessions {
		return
	}
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)
	if dcBin == "" {
		return
	}
	d.markBridge(true)
	go func() {
		d.connectMu.Lock()
		defer d.connectMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if running, err := d.bridgeRunning(ctx, dcBin, nil); err == nil && !running {
			d.markBridge(false)
		}
	}()
}

// Meta describes the AWS Device Farm provider to clients.
func (d *Driver) Meta() cloud.ProviderMeta {
	return cloud.ProviderMeta{
		ID:         ProviderID,
		Label:      "AWS Device Farm",
		Kind:       cloud.KindADBTunnel,
		Platforms:  []string{"android"},
		AuthModes:  []cloud.AuthMode{cloud.AuthCLI},
		ScopeLabel: "AWS Device Farm project ARN",
		Regions:    []string{DefaultRegion},
	}
}

type resolvedConfig struct {
	profile      string
	region       string
	defaultScope string
	authMethod   string
	// defaultChain marks a profile that is empty on purpose: a reservation
	// recorded under the default credential chain. The AWS CLI reads its
	// profile from the environment too, so such a session is driven with the
	// inherited profile variables removed.
	defaultChain bool
}

// profileEnvVars are the variables the AWS CLI and SDKs read a profile from.
var profileEnvVars = []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE"}

func (d *Driver) resolveConfig() resolvedConfig {
	var stored cloud.Credentials
	if d.creds != nil {
		stored, _ = d.creds.Get(ProviderID)
	}

	rc := resolvedConfig{
		region:     DefaultRegion,
		authMethod: "cli",
	}

	envProf := strings.TrimSpace(d.getenv("AWS_PROFILE"))
	if envProf == "" {
		envProf = strings.TrimSpace(d.getenv("AWS_DEFAULT_PROFILE"))
	}
	if envProf != "" {
		rc.profile = envProf
		rc.authMethod = "env"
	} else if p := strings.TrimSpace(stored.Profile); p != "" {
		rc.profile = p
		rc.authMethod = "stored"
	} else if p := strings.TrimSpace(d.cfg.Profile); p != "" {
		rc.profile = p
		rc.authMethod = "config"
	}

	if envReg := strings.TrimSpace(d.getenv("AWS_REGION")); envReg != "" {
		rc.region = envReg
	} else if r := strings.TrimSpace(stored.Region); r != "" {
		rc.region = r
	} else if r := strings.TrimSpace(d.cfg.Region); r != "" {
		rc.region = r
	}

	if s := strings.TrimSpace(stored.Scope); s != "" {
		rc.defaultScope = s
	} else if s := strings.TrimSpace(d.cfg.DefaultScope); s != "" {
		rc.defaultScope = s
	}

	return rc
}

func (rc resolvedConfig) validate() error {
	if rc.profile != "" && !ValidProfile(rc.profile) {
		return fmt.Errorf("%w: invalid AWS profile name", cloud.ErrBadRequest)
	}
	if !ValidRegion(rc.region) {
		return fmt.Errorf("%w: invalid AWS region", cloud.ErrBadRequest)
	}
	return nil
}

func (rc resolvedConfig) withProfile(args ...string) []string {
	if rc.profile == "" {
		return args
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, "--profile", rc.profile)
	out = append(out, args...)
	return out
}

// env is the extra environment for devicefarm-connect, which has no region or
// profile flag. A default-chain reservation removes the inherited profile
// variables (see RunFunc) so the bridge cannot run under a later profile.
func (rc resolvedConfig) env() []string {
	env := []string{"AWS_REGION=" + rc.region}
	if rc.profile != "" {
		env = append(env, "AWS_PROFILE="+rc.profile)
	} else if rc.defaultChain {
		env = append(env, profileEnvVars...)
	}
	return env
}

// awsEnv is the extra environment for aws CLI calls, whose region and profile
// are flags: only the removal for a default-chain reservation.
func (rc resolvedConfig) awsEnv() []string {
	if rc.profile == "" && rc.defaultChain {
		return append([]string(nil), profileEnvVars...)
	}
	return nil
}

// connectEnv returns the child environment for devicefarm-connect. When the
// AWS CLI can export resolved credentials (`aws configure export-credentials`),
// those temporary credentials are injected directly so `devicefarm-connect`
// works with newer auth flows such as `aws login` (`login_session`) whose
// credential provider older Go AWS SDK builds do not implement. On any failure
// (e.g. an older aws CLI), it falls back to rc.env().
func (d *Driver) connectEnv(ctx context.Context, rc resolvedConfig) []string {
	base := rc.env()
	awsBin := d.findAWS(d.cfg.AWSCLI)
	if awsBin == "" {
		return base
	}
	ectx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	args := rc.withProfile("configure", "export-credentials", "--format", "process")
	stdout, _, err := d.runSecret(ectx, awsBin, args, rc.awsEnv())
	if err != nil {
		return base
	}
	var exported struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		SessionToken    string `json:"SessionToken"`
	}
	if json.Unmarshal([]byte(stdout), &exported) != nil || exported.AccessKeyID == "" || exported.SecretAccessKey == "" {
		return base
	}
	env := []string{
		"AWS_REGION=" + rc.region,
		"AWS_ACCESS_KEY_ID=" + exported.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY=" + exported.SecretAccessKey,
	}
	if exported.SessionToken != "" {
		env = append(env, "AWS_SESSION_TOKEN="+exported.SessionToken)
	} else {
		// Prevent an inherited session/security token from pairing with
		// static exported keys.
		env = append(env, "AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN")
	}
	// Strip profile variables so devicefarm-connect uses the exported env
	// credentials instead of re-reading a profile with `login_session`.
	env = append(env, profileEnvVars...)
	return env
}

// Account reports CLI installation status, active AWS caller identity, and
// available Device Farm project ARNs.
func (d *Driver) Account(ctx context.Context) cloud.AccountStatus {
	rc := d.resolveConfig()
	awsBin := d.findAWS(d.cfg.AWSCLI)
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)

	st := cloud.AccountStatus{
		CLIInstalled: awsBin != "" && dcBin != "",
		AuthMethod:   rc.authMethod,
		Region:       rc.region,
	}

	switch {
	case awsBin == "" && dcBin == "":
		st.CLIUpgrade = "Install AWS CLI (aws) and AWS Device Connect (devicefarm-connect)"
	case awsBin == "":
		st.CLIUpgrade = "Install AWS CLI (aws)"
	case dcBin == "":
		st.CLIUpgrade = "Install AWS Device Connect (devicefarm-connect) to attach Device Farm devices to adb"
	}

	if awsBin == "" {
		return st
	}
	if err := rc.validate(); err != nil {
		st.LoginError = err.Error()
		return st
	}

	// Check caller identity via AWS STS.
	stsArgs := rc.withProfile("sts", "get-caller-identity", "--output", "json")
	stdout, stderr, err := d.run(ctx, awsBin, stsArgs, nil)
	if err != nil {
		st.LoginError = cliFailure(stdout, stderr, err)
		return st
	}

	var ident struct {
		UserID  string `json:"UserId"`
		Account string `json:"Account"`
		ARN     string `json:"Arn"`
	}
	if err := json.Unmarshal([]byte(stdout), &ident); err != nil {
		st.LoginError = "AWS STS returned an unreadable caller identity"
		return st
	}
	if ident.Account == "" && ident.ARN == "" {
		st.LoginError = "AWS STS returned an empty caller identity"
		return st
	}

	st.SignedIn = true
	st.Org = ident.Account
	st.Email = parseIdentityLabel(ident.ARN, ident.UserID)

	// List Device Farm projects in the configured region.
	scopes := d.listProjectARNs(ctx, awsBin, rc)
	if ValidProjectARN(rc.defaultScope) {
		scopes = prioritizeScope(scopes, rc.defaultScope)
	}
	if len(scopes) > 0 {
		st.Scopes = scopes
	}

	return st
}

// listProjectARNs lists the account's Device Farm projects. AWS CLI v2
// follows the service's pagination itself (there is no --next-token; only
// --starting-token and --max-items, which switch that off), so one call
// returns every page.
func (d *Driver) listProjectARNs(ctx context.Context, awsBin string, rc resolvedConfig) []string {
	args := rc.withProfile("devicefarm", "list-projects", "--region", rc.region, "--output", "json")
	stdout, _, err := d.run(ctx, awsBin, args, nil)
	if err != nil {
		return nil
	}
	var resp struct {
		Projects []struct {
			ARN  string `json:"arn"`
			Name string `json:"name"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		return nil
	}
	var scopes []string
	seen := map[string]bool{}
	for _, p := range resp.Projects {
		if !ValidProjectARN(p.ARN) {
			continue
		}
		arn := canonicalDeviceFarmARN(p.ARN)
		if !seen[arn] {
			seen[arn] = true
			scopes = append(scopes, arn)
		}
	}
	return scopes
}

func prioritizeScope(scopes []string, preferred string) []string {
	if preferred == "" {
		return scopes
	}
	for i, s := range scopes {
		if s == preferred {
			if i == 0 {
				return scopes
			}
			out := make([]string, 0, len(scopes))
			out = append(out, preferred)
			out = append(out, scopes[:i]...)
			out = append(out, scopes[i+1:]...)
			return out
		}
	}
	return append([]string{preferred}, scopes...)
}

// parseIdentityLabel extracts a readable identity label from an AWS STS ARN.
func parseIdentityLabel(arn, userID string) string {
	arn = strings.TrimSpace(arn)
	if arn != "" {
		if idx := strings.LastIndex(arn, "/"); idx >= 0 && idx+1 < len(arn) {
			return arn[idx+1:]
		}
		if idx := strings.LastIndex(arn, ":"); idx >= 0 && idx+1 < len(arn) {
			return arn[idx+1:]
		}
		return arn
	}
	return strings.TrimSpace(userID)
}

// SignIn saves the AWS CLI profile, optional region, and default Device Farm
// project ARN in CredStore. Raw API keys or access keys are rejected to avoid
// storing AWS secrets in loupe.
func (d *Driver) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	if strings.TrimSpace(req.APIKey) != "" || strings.TrimSpace(req.AccessKey) != "" {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: AWS Device Farm authenticates via AWS CLI profiles, not API keys", cloud.ErrBadRequest)
	}

	profile := strings.TrimSpace(req.Profile)
	scope := strings.TrimSpace(req.Scope)
	region := strings.TrimSpace(req.Region)

	if profile != "" && !ValidProfile(profile) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: invalid AWS profile name", cloud.ErrBadRequest)
	}
	if scope != "" && !ValidProjectARN(scope) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: invalid AWS Device Farm project ARN", cloud.ErrBadRequest)
	}
	if region != "" && !ValidRegion(region) {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: invalid AWS region", cloud.ErrBadRequest)
	}

	if profile != "" || scope != "" || region != "" {
		if d.creds == nil {
			return 0, cloud.AccountStatus{}, fmt.Errorf("%w: credential store unavailable", cloud.ErrUnsupported)
		}
		if region == "" {
			region = DefaultRegion
		}
		creds := cloud.Credentials{
			Profile: profile,
			Region:  region,
			Scope:   scope,
		}
		if err := d.creds.Set(ProviderID, creds); err != nil {
			return 0, cloud.AccountStatus{}, fmt.Errorf("save AWS configuration: %w", err)
		}
	}

	return http.StatusOK, d.Account(ctx), nil
}

// SignOut clears the stored AWS profile and default project ARN from CredStore.
func (d *Driver) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	if d.creds != nil {
		if err := d.creds.Delete(ProviderID); err != nil {
			return cloud.AccountStatus{}, fmt.Errorf("clear AWS configuration: %w", err)
		}
	}
	return d.Account(ctx), nil
}

// Catalog lists Android devices with remote access enabled in AWS Device Farm.
// When scope is non-empty it must be a valid Device Farm project ARN and is
// passed via --arn to list devices scoped to that project.
func (d *Driver) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	awsBin := d.findAWS(d.cfg.AWSCLI)
	if awsBin == "" {
		return cloud.Catalog{}, fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}

	rc := d.resolveConfig()
	if err := rc.validate(); err != nil {
		return cloud.Catalog{}, err
	}

	scope = strings.TrimSpace(scope)
	if scope != "" && !ValidProjectARN(scope) {
		return cloud.Catalog{}, fmt.Errorf("%w: invalid AWS Device Farm project ARN", cloud.ErrBadRequest)
	}

	// AWS CLI v2 paginates list-devices itself: one call returns every page.
	args := rc.withProfile("devicefarm", "list-devices", "--region", rc.region, "--output", "json")
	if scope != "" {
		args = append(args, "--arn", scope)
	}
	stdout, stderr, err := d.run(ctx, awsBin, args, nil)
	if err != nil {
		return cloud.Catalog{}, wrapAWSError("list AWS Device Farm devices", stdout, stderr, err)
	}

	var resp struct {
		Devices []struct {
			ARN                 string `json:"arn"`
			Name                string `json:"name"`
			Model               string `json:"model"`
			FormFactor          string `json:"formFactor"`
			Platform            string `json:"platform"`
			OS                  string `json:"os"`
			RemoteAccessEnabled bool   `json:"remoteAccessEnabled"`
			Availability        string `json:"availability"`
		} `json:"devices"`
	}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: parse device catalog: %v", cloud.ErrUpstream, err)
	}

	models := []cloud.CatalogModel{}
	for _, dev := range resp.Devices {
		if !strings.EqualFold(dev.Platform, "ANDROID") || !dev.RemoteAccessEnabled {
			continue
		}
		if !ValidDeviceARN(dev.ARN) {
			continue
		}
		modelName := strings.TrimSpace(dev.Name)
		if modelName == "" {
			modelName = strings.TrimSpace(dev.Model)
		}
		avail := strings.ToUpper(strings.TrimSpace(dev.Availability))
		models = append(models, cloud.CatalogModel{
			ID:         canonicalDeviceFarmARN(dev.ARN),
			Model:      modelName,
			Platform:   "android",
			OSVersion:  strings.TrimSpace(dev.OS),
			Form:       strings.ToLower(strings.TrimSpace(dev.FormFactor)),
			RealDevice: !strings.Contains(strings.ToLower(modelName), "emulator"),
			Available:  avail == "AVAILABLE" || avail == "HIGHLY_AVAILABLE",
		})
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].Available != models[j].Available {
			return models[i].Available
		}
		if models[i].Model != models[j].Model {
			return models[i].Model < models[j].Model
		}
		if models[i].OSVersion != models[j].OSVersion {
			return models[i].OSVersion > models[j].OSVersion
		}
		return models[i].ID < models[j].ID
	})

	return cloud.Catalog{
		Platforms: map[string][]cloud.CatalogModel{"android": models},
		Models:    models,
	}, nil
}

type remoteAccessSession struct {
	ARN     string `json:"arn"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Result  string `json:"result"`
	Message string `json:"message"`
	Device  struct {
		ARN  string `json:"arn"`
		Name string `json:"name"`
		OS   string `json:"os"`
	} `json:"device"`
}

type remoteAccessSessionResp struct {
	RemoteAccessSession remoteAccessSession `json:"remoteAccessSession"`
}

// validateStart checks a start request and returns the project ARN (the
// request's scope, else the stored default) and the device ARN. It runs
// nothing and reserves nothing.
func (d *Driver) validateStart(req cloud.StartRequest, rc resolvedConfig) (scope, deviceARN string, err error) {
	if p := strings.TrimSpace(req.Platform); p != "" && !strings.EqualFold(p, "android") {
		return "", "", fmt.Errorf("%w: AWS Device Farm supports android only, not %q", cloud.ErrBadRequest, p)
	}
	if err := rc.validate(); err != nil {
		return "", "", err
	}
	scope = strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = rc.defaultScope
	}
	if scope == "" {
		return "", "", fmt.Errorf("%w: AWS Device Farm project ARN is required", cloud.ErrBadRequest)
	}
	if !ValidProjectARN(scope) {
		return "", "", fmt.Errorf("%w: invalid AWS Device Farm project ARN", cloud.ErrBadRequest)
	}
	deviceARN = strings.TrimSpace(req.DeviceID)
	if deviceARN == "" {
		return "", "", fmt.Errorf("%w: AWS Device Farm device ARN is required", cloud.ErrBadRequest)
	}
	if !ValidDeviceARN(deviceARN) {
		return "", "", fmt.Errorf("%w: invalid AWS Device Farm device ARN", cloud.ErrBadRequest)
	}
	return scope, deviceARN, nil
}

// Preflight implements cloud.ADBTunnelPreflight: it rejects a start that
// cannot succeed before any session exists. A bad request (platform other
// than android, missing or malformed ARNs) is ErrBadRequest; a missing aws or
// devicefarm-connect binary is ErrNotInstalled.
func (d *Driver) Preflight(ctx context.Context, req cloud.StartRequest) error {
	rc := d.resolveConfig()
	if _, _, err := d.validateStart(req, rc); err != nil {
		return err
	}
	if d.findAWS(d.cfg.AWSCLI) == "" {
		return fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}
	if d.findConnect(d.cfg.DeviceConnectCLI) == "" {
		return fmt.Errorf("%w: devicefarm-connect binary not found", cloud.ErrNotInstalled)
	}
	return d.guardLocalADB(ctx)
}

// guardLocalADB refuses to start a bridge while other adb devices are attached
// to loupe's adb server. The bridge takes the adb port, so those devices would
// vanish from loupe the moment it starts. It passes when a bridge of ours may
// already run (its device list is then the bridge's) and when adb cannot be
// listed: the guard is a courtesy, not a gate on a broken adb.
func (d *Driver) guardLocalADB(ctx context.Context) error {
	if d.bridgeMayRun.Load() {
		return nil
	}
	serials, err := d.localADB(ctx)
	if err != nil || len(serials) == 0 {
		return nil
	}
	return fmt.Errorf("%w (%s): the AWS bridge takes over the adb port and would hide them; disconnect them or release them first",
		ErrLocalADBDevices, strings.Join(serials, ", "))
}

// canonicalDeviceFarmARN normalizes AWS's internal legacy service name
// ("aatp") to "devicefarm" so ARNs returned by create/get/stop/device-list
// compare equal and always pass devicefarm-connect's ARN check.
func canonicalDeviceFarmARN(s string) string {
	s = strings.TrimSpace(s)
	parts := strings.SplitN(s, ":", 6)
	if len(parts) == 6 && parts[0] == "arn" && parts[2] == "aatp" {
		parts[2] = "devicefarm"
		return strings.Join(parts, ":")
	}
	return s
}

// regionFromARN returns the region of a Device Farm ARN
// (arn:<partition>:devicefarm|aatp:<region>:...), or "" when s has none.
func regionFromARN(s string) string {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 6)
	if len(parts) < 6 || parts[0] != "arn" || (parts[2] != "devicefarm" && parts[2] != "aatp") || !ValidRegion(parts[3]) {
		return ""
	}
	return parts[3]
}

// forSession returns rc with the region taken from a session ARN. A session
// lives in the region its ARN names, whatever AWS_REGION says now.
func (rc resolvedConfig) forSession(sessionARN string) resolvedConfig {
	if r := regionFromARN(sessionARN); r != "" {
		rc.region = r
	}
	return rc
}

// Reservation metadata keys. The profile is persisted so a release (including
// an orphan release after a restart) runs with the credentials that created
// the billed session, not whatever profile is configured by then.
const (
	metaRegion  = "region"
	metaProfile = "profile"
)

// reservationMetadata is the metadata a reservation carries. The profile key is
// always written, empty when the session was created with the default
// credential chain, so an empty value differs from a record that predates it.
func reservationMetadata(sessionARN string, rc resolvedConfig) map[string]string {
	return map[string]string{
		metaRegion:  regionFromARN(sessionARN),
		metaProfile: rc.profile,
	}
}

// forReservation returns the configuration a reserved session must be driven
// with: the region its ARN names and the profile it was created under. A
// record without a profile key predates it and falls back to the current one.
func (d *Driver) forReservation(res cloud.TunnelReservation) resolvedConfig {
	rc := d.resolveConfig().forSession(res.SessionID)
	if p, ok := res.Metadata[metaProfile]; ok {
		rc.profile = strings.TrimSpace(p)
		rc.defaultChain = rc.profile == ""
	}
	return rc
}

// Reserve creates an AWS Device Farm remote access session with
// --interaction-mode NO_VIDEO and polls get-remote-access-session until RUNNING.
func (d *Driver) Reserve(ctx context.Context, req cloud.StartRequest) (cloud.TunnelReservation, error) {
	awsBin := d.findAWS(d.cfg.AWSCLI)
	if awsBin == "" {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)
	if dcBin == "" {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: devicefarm-connect binary not found", cloud.ErrNotInstalled)
	}

	rc := d.resolveConfig()
	scope, deviceARN, err := d.validateStart(req, rc)
	if err != nil {
		return cloud.TunnelReservation{}, err
	}

	createArgs := rc.withProfile(
		"devicefarm", "create-remote-access-session",
		"--region", rc.region,
		"--project-arn", scope,
		"--device-arn", deviceARN,
		"--interaction-mode", "NO_VIDEO",
		"--output", "json",
	)
	stdout, stderr, err := d.run(ctx, awsBin, createArgs, nil)
	if err != nil {
		return cloud.TunnelReservation{}, wrapAWSError("create AWS Device Farm session", stdout, stderr, err)
	}

	// Decode the ARN on its own first: it is the one field the release needs,
	// and a surprise in any optional field must not lose a billed session.
	var arnOnly struct {
		RemoteAccessSession struct {
			ARN string `json:"arn"`
		} `json:"remoteAccessSession"`
	}
	if err := json.Unmarshal([]byte(stdout), &arnOnly); err != nil {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: AWS Device Farm returned an unreadable create response", cloud.ErrUpstream)
	}
	sessionARN := canonicalDeviceFarmARN(arnOnly.RemoteAccessSession.ARN)
	if !ValidSessionARN(sessionARN) {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: AWS Device Farm returned an invalid session ARN", cloud.ErrUpstream)
	}
	// The session is billed from here on: persist its ARN before decoding
	// anything else or polling, so a crash, a bad field or a failed poll
	// still leaves a release record. Every failure below returns this
	// reservation so the manager retries the release.
	created0 := cloud.TunnelReservation{
		SessionID:  sessionARN,
		Scope:      scope,
		DeviceKind: "device",
		Model:      strings.TrimSpace(req.Model),
		Metadata:   reservationMetadata(sessionARN, rc),
	}
	if err := cloud.RecordReservation(ctx, created0); err != nil {
		d.bestEffortStop(awsBin, rc, sessionARN)
		return created0, err
	}
	var created remoteAccessSessionResp
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		d.bestEffortStop(awsBin, rc, sessionARN)
		return created0, fmt.Errorf("%w: AWS Device Farm returned an unreadable create response", cloud.ErrUpstream)
	}
	sess := created.RemoteAccessSession
	sess.ARN = sessionARN

	for !strings.EqualFold(sess.Status, "RUNNING") {
		if isTerminalSessionStatus(sess.Status) {
			return created0, fmt.Errorf("%w: remote access session entered %s (%s)", cloud.ErrUpstream, sess.Status, sessionFailureDetail(sess))
		}

		timer := time.NewTimer(d.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			d.bestEffortStop(awsBin, rc, sess.ARN)
			return created0, ctx.Err()
		case <-timer.C:
		}

		src := rc.forSession(sess.ARN)
		getArgs := src.withProfile(
			"devicefarm", "get-remote-access-session",
			"--region", src.region,
			"--arn", sess.ARN,
			"--output", "json",
		)
		gOut, gErrOut, gErr := d.run(ctx, awsBin, getArgs, nil)
		if gErr != nil {
			if ctx.Err() != nil {
				d.bestEffortStop(awsBin, rc, sess.ARN)
				return created0, ctx.Err()
			}
			d.bestEffortStop(awsBin, rc, sess.ARN)
			return created0, wrapAWSError("poll AWS Device Farm session", gOut, gErrOut, gErr)
		}

		var polled remoteAccessSessionResp
		if err := json.Unmarshal([]byte(gOut), &polled); err != nil {
			d.bestEffortStop(awsBin, rc, sess.ARN)
			return created0, fmt.Errorf("%w: AWS Device Farm returned an unreadable session status", cloud.ErrUpstream)
		}
		polledARN := canonicalDeviceFarmARN(polled.RemoteAccessSession.ARN)
		if polledARN != "" && polledARN != sess.ARN {
			d.bestEffortStop(awsBin, rc, sess.ARN)
			return created0, fmt.Errorf("%w: AWS Device Farm returned a different session ARN", cloud.ErrUpstream)
		}
		polled.RemoteAccessSession.ARN = sess.ARN
		sess = polled.RemoteAccessSession
	}

	model := strings.TrimSpace(sess.Device.Name)
	if model == "" {
		model = strings.TrimSpace(req.Model)
	}
	osVer := strings.TrimSpace(sess.Device.OS)
	if osVer == "" {
		osVer = strings.TrimSpace(req.OSVersion)
	}
	meta := reservationMetadata(sess.ARN, rc)

	return cloud.TunnelReservation{
		SessionID:  sess.ARN,
		Model:      model,
		OSVersion:  osVer,
		Scope:      scope,
		DeviceKind: "device",
		Metadata:   meta,
	}, nil
}

func (d *Driver) bestEffortStop(awsBin string, rc resolvedConfig, sessionARN string) {
	if !ValidSessionARN(sessionARN) {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	rc = rc.forSession(sessionARN)
	args := rc.withProfile(
		"devicefarm", "stop-remote-access-session",
		"--region", rc.region,
		"--arn", sessionARN,
		"--output", "json",
	)
	_, _, _ = d.run(stopCtx, awsBin, args, rc.awsEnv())
}

func isTerminalSessionStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "", "PENDING", "PENDING_CONCURRENCY", "PENDING_DEVICE", "PROCESSING", "SCHEDULING", "PREPARING", "RUNNING":
		return false
	default:
		return true
	}
}

func sessionFailureDetail(sess remoteAccessSession) string {
	if msg := strings.TrimSpace(sess.Message); msg != "" {
		return msg
	}
	if res := strings.TrimSpace(sess.Result); res != "" {
		return res
	}
	return "session ended before becoming ready"
}

// Connect attaches the reserved session's device to the local adb endpoint.
//
// `devicefarm-connect device add --session-arn ARN` is one-shot: it starts a
// background bridge when none runs and returns. The device's adb serial comes
// from `device list --json`. The returned handle's Close detaches the device
// again, so a reconnect starts from a clean bridge.
func (d *Driver) Connect(ctx context.Context, res cloud.TunnelReservation) (cloud.TunnelHandle, error) {
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)
	if dcBin == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: devicefarm-connect binary not found", cloud.ErrNotInstalled)
	}

	if !ValidSessionARN(res.SessionID) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid AWS Device Farm session ARN", cloud.ErrBadRequest)
	}

	rc := d.forReservation(res)
	if err := rc.validate(); err != nil {
		return cloud.TunnelHandle{}, err
	}

	d.connectMu.Lock()
	defer d.connectMu.Unlock()

	if err := d.guardLocalADB(ctx); err != nil {
		return cloud.TunnelHandle{}, err
	}
	// From here a bridge may run: tell loupe's adb recovery before `device
	// add` can start one, so it never restarts the adb server under it.
	d.markBridge(true)

	connEnv := d.connectEnv(ctx, rc)
	addCtx, cancel := context.WithTimeout(ctx, d.connectTimeout)
	stdout, stderr, err := d.run(addCtx, dcBin, []string{"device", "add", "--session-arn", res.SessionID}, connEnv)
	cancel()
	if err != nil {
		d.detachLocked(dcBin, rc, res.SessionID)
		if ctx.Err() != nil {
			return cloud.TunnelHandle{}, ctx.Err()
		}
		return cloud.TunnelHandle{}, wrapConnectError("attach AWS Device Farm device", stdout, stderr, err)
	}

	if err := d.checkBridgePort(stdout + "\n" + stderr); err != nil {
		d.detachLocked(dcBin, rc, res.SessionID)
		return cloud.TunnelHandle{}, err
	}

	serial, err := d.waitForSerial(ctx, dcBin, connEnv, res.SessionID)
	if err != nil {
		d.detachLocked(dcBin, rc, res.SessionID)
		return cloud.TunnelHandle{}, err
	}

	if err := d.waitForPresence(ctx, serial); err != nil {
		d.detachLocked(dcBin, rc, res.SessionID)
		return cloud.TunnelHandle{}, err
	}

	sessionARN := res.SessionID
	return cloud.TunnelHandle{
		Serial: serial,
		Close: func() error {
			d.connectMu.Lock()
			defer d.connectMu.Unlock()
			return d.detachLocked(dcBin, rc, sessionARN)
		},
	}, nil
}

// checkBridgePort fails when the bridge says it listens on a port other than
// the one loupe's adb client talks to: the device would be attached but never
// visible. A line without a port (unverified wording) passes.
func (d *Driver) checkBridgePort(output string) error {
	m := reListeningPort.FindStringSubmatch(output)
	if m == nil {
		return nil
	}
	port, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	want := d.adbServerPort()
	if port != want {
		return fmt.Errorf("%w: devicefarm-connect bridge listens on port %d but loupe's adb uses port %d; stop the bridge (devicefarm-connect bridge stop) and retry", cloud.ErrUpstream, port, want)
	}
	return nil
}

// adbServerPort is the adb server port loupe's adb client uses.
func (d *Driver) adbServerPort() int {
	if p, err := strconv.Atoi(strings.TrimSpace(d.getenv("ANDROID_ADB_SERVER_PORT"))); err == nil && p > 0 {
		return p
	}
	return defaultADBPort
}

// attachedDevice is one row of `devicefarm-connect device list --json`.
type attachedDevice struct {
	Serial     string
	SessionARN string
}

// Keys of a device object in `device list --json`, compared after lowercasing
// and dropping "_" and "-". The shape is from the README, not a live account.
var (
	deviceListKey   = "devices"
	deviceSerialKey = []string{"serial", "adbserial"}
	deviceARNKey    = []string{"sessionarn"}
)

func normKey(k string) string {
	k = strings.ToLower(k)
	k = strings.ReplaceAll(k, "_", "")
	return strings.ReplaceAll(k, "-", "")
}

func pickString(m map[string]json.RawMessage, keys []string) string {
	for k, raw := range m {
		nk := normKey(k)
		for _, want := range keys {
			if nk == want {
				var v string
				if json.Unmarshal(raw, &v) == nil {
					return strings.TrimSpace(v)
				}
			}
		}
	}
	return ""
}

// parseDeviceList reads the JSON object `device list --json` prints. Anything
// around the object (a banner line) is ignored.
func parseDeviceList(out string) ([]attachedDevice, error) {
	i, j := strings.Index(out, "{"), strings.LastIndex(out, "}")
	if i < 0 || j < i {
		return nil, fmt.Errorf("no JSON object in device list output")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out[i:j+1]), &top); err != nil {
		return nil, err
	}
	var rows []map[string]json.RawMessage
	found := false
	for k, raw := range top {
		if normKey(k) == deviceListKey {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return nil, fmt.Errorf("device list has a null %q field", deviceListKey)
			}
			if err := json.Unmarshal(raw, &rows); err != nil {
				return nil, err
			}
			found = true
		}
	}
	// A missing field is a bad response, not an empty list: cleanup stops the
	// bridge on an empty list, so a truncated or changed output must not pass.
	if !found {
		return nil, fmt.Errorf("device list has no %q field", deviceListKey)
	}
	devs := make([]attachedDevice, 0, len(rows))
	for _, row := range rows {
		devs = append(devs, attachedDevice{
			Serial:     pickString(row, deviceSerialKey),
			SessionARN: pickString(row, deviceARNKey),
		})
	}
	return devs, nil
}

// serialFor picks the serial of the device attached for sessionARN. A device
// that names another session never matches; a sole device that names none is
// taken as ours.
func serialFor(devs []attachedDevice, sessionARN string) string {
	want := canonicalDeviceFarmARN(sessionARN)
	for _, dev := range devs {
		if canonicalDeviceFarmARN(dev.SessionARN) == want && ValidADBSerial(dev.Serial) {
			return dev.Serial
		}
	}
	if len(devs) == 1 && devs[0].SessionARN == "" && ValidADBSerial(devs[0].Serial) {
		return devs[0].Serial
	}
	return ""
}

// ValidADBSerial reports whether s is safe to hand to `adb -s`: it starts
// alphanumeric (never a flag) and uses a plain charset.
func ValidADBSerial(s string) bool { return validADBSerialRE.MatchString(s) }

// waitForSerial polls `device list --json` until the session's device shows an
// adb serial, the connect timeout passes, or ctx ends.
func (d *Driver) waitForSerial(ctx context.Context, dcBin string, env []string, sessionARN string) (string, error) {
	deadline := time.NewTimer(d.connectTimeout)
	defer deadline.Stop()
	lastProblem := "no device reported for the session"
	for {
		stdout, stderr, err := d.run(ctx, dcBin, []string{"device", "list", "--json"}, env)
		switch {
		case err != nil:
			lastProblem = cliFailure(stdout, stderr, err)
		default:
			devs, perr := parseDeviceList(stdout)
			if perr != nil {
				lastProblem = "unreadable device list: " + perr.Error()
				break
			}
			if serial := serialFor(devs, sessionARN); serial != "" {
				return serial, nil
			}
			lastProblem = "no adb serial reported for the session"
		}
		timer := time.NewTimer(d.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-deadline.C:
			timer.Stop()
			return "", fmt.Errorf("%w: timed out waiting for the Device Farm device to appear in adb: %s", cloud.ErrUpstream, lastProblem)
		case <-timer.C:
		}
	}
}

// waitForPresence waits for loupe's adb tracker to reconnect to the new
// devicefarm-connect bridge and register serial as "device", so the target is
// ready to open as soon as the session transitions to active.
func (d *Driver) waitForPresence(ctx context.Context, serial string) error {
	if d.cfg.Presence == nil {
		return nil
	}
	if d.cfg.Presence(serial) == "device" {
		return nil
	}
	deadline := time.NewTimer(d.connectTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		state := d.cfg.Presence(serial)
		if state == "device" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			if state == "" {
				state = "absent"
			}
			return fmt.Errorf("%w: timed out waiting for loupe adb tracker to see %s (state=%s)", cloud.ErrUpstream, serial, state)
		case <-tick.C:
		}
	}
}

// Markers in devicefarm-connect output meaning there is nothing to detach:
// no bridge runs, or the device is not attached. The wording is unverified,
// so an unmatched error is treated as a real one.
var nothingToDetach = []string{
	"not running",
	"no running bridge",
	"not attached",
	"no device",
	"no attached",
}

func isNothingToDetach(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	for _, m := range nothingToDetach {
		if strings.Contains(combined, m) {
			return true
		}
	}
	return false
}

// bridgeRunning asks `bridge status --json` whether a bridge runs. Unlike
// `device list` it never starts one. Output that does not carry a boolean
// "running" is an error, not an answer.
func (d *Driver) bridgeRunning(ctx context.Context, dcBin string, env []string) (bool, error) {
	stdout, stderr, err := d.run(ctx, dcBin, []string{"bridge", "status", "--json"}, env)
	if err != nil {
		return false, fmt.Errorf("bridge status: %s", cliFailure(stdout, stderr, err))
	}
	i, j := strings.Index(stdout, "{"), strings.LastIndex(stdout, "}")
	if i < 0 || j < i {
		return false, fmt.Errorf("bridge status: no JSON object in output")
	}
	var st struct {
		Running *bool `json:"running"`
	}
	if err := json.Unmarshal([]byte(stdout[i:j+1]), &st); err != nil {
		return false, fmt.Errorf("bridge status: %w", err)
	}
	if st.Running == nil {
		return false, fmt.Errorf("bridge status: no running field")
	}
	return *st.Running, nil
}

// detachLocked detaches sessionARN's device from the bridge and stops the
// bridge when no device remains, so loupe does not leave adb hijacked. The
// caller holds connectMu. It is idempotent: a stopped bridge or an already
// detached device is not an error. It never touches the billed session.
//
// `device list` starts a bridge when none runs, so it only runs once a bridge
// is known to be up: a `device remove` that succeeded, or a `bridge status
// --json` that says running after one that failed. When that cannot be
// established the bridge is left alone (and stays registered with loupe's adb
// recovery) for a retry.
func (d *Driver) detachLocked(dcBin string, rc resolvedConfig, sessionARN string) error {
	ctx, cancel := context.WithTimeout(context.Background(), localCleanupTimeout)
	defer cancel()
	connEnv := d.connectEnv(ctx, rc)

	var firstErr error
	note := func(op, stdout, stderr string, err error) {
		if firstErr == nil {
			firstErr = fmt.Errorf("%w: %s: %s", cloud.ErrUpstream, op, cliFailure(stdout, stderr, err))
		}
	}

	stdout, stderr, err := d.run(ctx, dcBin, []string{"device", "remove", "--session-arn", sessionARN}, connEnv)
	if err != nil {
		if isNothingToDetach(stdout, stderr) && isBridgeDown(stdout, stderr) {
			d.markBridge(false)
			return nil
		}
		// A failed remove proves nothing about the bridge, whatever wording it
		// used. Ask without starting one.
		if !isNothingToDetach(stdout, stderr) {
			note("detach AWS Device Farm device", stdout, stderr, err)
		}
		running, serr := d.bridgeRunning(ctx, dcBin, connEnv)
		if serr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: %v", cloud.ErrUpstream, serr)
			}
			return firstErr
		}
		if !running {
			d.markBridge(false)
			return firstErr
		}
	}

	// The bridge is up. It is shared: stop it only once nothing is attached.
	stdout, stderr, err = d.run(ctx, dcBin, []string{"device", "list", "--json"}, connEnv)
	if err != nil {
		note("list attached devices", stdout, stderr, err)
		return firstErr
	}
	devs, perr := parseDeviceList(stdout)
	if perr != nil {
		note("list attached devices", stdout, stderr, perr)
		return firstErr
	}
	if len(devs) > 0 {
		return firstErr
	}
	stdout, stderr, err = d.run(ctx, dcBin, []string{"bridge", "stop"}, connEnv)
	if err != nil && !isNothingToDetach(stdout, stderr) {
		note("stop devicefarm-connect bridge", stdout, stderr, err)
		return firstErr
	}
	d.markBridge(false)
	return firstErr
}

// isBridgeDown reports whether the output says the bridge is not running.
func isBridgeDown(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	return strings.Contains(combined, "not running") || strings.Contains(combined, "no running bridge")
}

// Release stops the AWS Device Farm remote access session, then detaches its
// device and stops the local bridge. Only the stop ends the billing; the local
// cleanup is best effort and never fails or delays the stop's outcome.
func (d *Driver) Release(ctx context.Context, res cloud.TunnelReservation) error {
	if strings.TrimSpace(res.SessionID) == "" {
		return nil
	}
	if !ValidSessionARN(res.SessionID) {
		return fmt.Errorf("%w: invalid AWS Device Farm session ARN", cloud.ErrBadRequest)
	}
	awsBin := d.findAWS(d.cfg.AWSCLI)
	if awsBin == "" {
		return fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}
	// The session lives in the region its ARN names and was created under the
	// profile it recorded, not the region and profile configured now: an
	// orphan from before a change still releases.
	rc := d.forReservation(res)
	if err := rc.validate(); err != nil {
		return err
	}

	args := rc.withProfile(
		"devicefarm", "stop-remote-access-session",
		"--region", rc.region,
		"--arn", res.SessionID,
		"--output", "json",
	)
	stdout, stderr, stopErr := d.run(ctx, awsBin, args, rc.awsEnv())

	// Local cleanup runs whatever the stop returned: a retry after a failed
	// stop must not leave the bridge holding a dead session.
	if dcBin := d.findConnect(d.cfg.DeviceConnectCLI); dcBin != "" {
		d.connectMu.Lock()
		_ = d.detachLocked(dcBin, rc, res.SessionID)
		d.connectMu.Unlock()
	}

	if stopErr != nil {
		if isAlreadyEndedError(stdout, stderr) {
			return nil
		}
		return wrapAWSError("stop AWS Device Farm session", stdout, stderr, stopErr)
	}
	return nil
}

func isAlreadyEndedError(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	return strings.Contains(combined, "notfoundexception") ||
		strings.Contains(combined, "already stopped") ||
		strings.Contains(combined, "already completed")
}

func isAuthError(stdout, stderr string) bool {
	combined := strings.ToLower(stdout + "\n" + stderr)
	for _, needle := range []string{
		"unable to locate credentials",
		"expiredtoken",
		"token has expired",
		"sso session associated with this profile has expired",
		"error loading sso token",
		"invalidclienttokenid",
		"unrecognizedclientexception",
		"not authorized to perform",
		"the security token included in the request is invalid",
		"failed to retrieve credentials",
		"no valid credential sources",
		"nocredentialproviders",
	} {
		if strings.Contains(combined, needle) {
			return true
		}
	}
	return false
}

func wrapAWSError(op, stdout, stderr string, err error) error {
	msg := cliFailure(stdout, stderr, err)
	if isAuthError(stdout, stderr) {
		return fmt.Errorf("%w: %s: %s", cloud.ErrNotSignedIn, op, msg)
	}
	return fmt.Errorf("%w: %s: %s", cloud.ErrUpstream, op, msg)
}

// wrapConnectError wraps a failed devicefarm-connect call, mapping AWS
// credential problems to ErrNotSignedIn like the aws CLI calls.
func wrapConnectError(op, stdout, stderr string, err error) error {
	return wrapAWSError(op, stdout, stderr, err)
}
