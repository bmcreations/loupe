// Package awsdf implements the AWS Device Farm Camp 1 (ADB-tunnel) cloud device
// provider for loupe.
//
// It wraps the AWS CLI (`aws devicefarm ...`) for reserving/stopping Android
// remote access sessions and AWS Device Connect (`device-connect`) for
// forwarding the session's ADB socket to a local `localhost:<port>` serial.
package awsdf

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	// ProviderID is the stable identifier registered in cloud.Registry.
	ProviderID = "aws"
	// DefaultRegion is the AWS region hosting AWS Device Farm.
	DefaultRegion = "us-west-2"

	defaultPollInterval   = 2 * time.Second
	defaultConnectTimeout = 30 * time.Second
	cleanupTimeout        = 10 * time.Second
	maxCatalogPages       = 20
	maxProjectPages       = 20
)

var (
	validRegionRE = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)
	// AWS CLI profile names: forbid leading '-' to prevent flag injection and
	// forbid whitespace or shell metacharacters.
	validProfileRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]{0,63}$`)
	// AWS Device Farm project ARN:
	// arn:aws:devicefarm:us-west-2:123456789012:project:<id>
	validProjectARNRE = regexp.MustCompile(`^arn:aws(?:-[a-z0-9-]+)?:devicefarm:[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:[0-9]{12}:project:[A-Za-z0-9_-]{1,128}$`)
	// AWS Device Farm device ARN (public devices have an empty account field "::"):
	// arn:aws:devicefarm:us-west-2::device:<id> or ...:<12-digit-account>:device:<id>
	validDeviceARNRE = regexp.MustCompile(`^arn:aws(?:-[a-z0-9-]+)?:devicefarm:[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:(?:[0-9]{12})?:device:[A-Za-z0-9_-]{1,128}$`)
	// AWS Device Farm remote access session ARN:
	// arn:aws:devicefarm:us-west-2:123456789012:session:<project-id>/<session-id>
	validSessionARNRE = regexp.MustCompile(`^arn:aws(?:-[a-z0-9-]+)?:devicefarm:[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+:[0-9]{12}:(?:session|remote-access-session):[A-Za-z0-9_-]{1,128}(?:/[A-Za-z0-9_-]{1,128})?$`)
	validNextTokenRE  = regexp.MustCompile(`^[^-\s\x00-\x1f][^\s\x00-\x1f]*$`)

	// Tunnel serial pattern emitted by device-connect on stdout/stderr: an
	// explicit loopback host and port. A bare "port N" is never a serial: it
	// matches unrelated messages ("connecting to port 443").
	reTunnelHostPort = regexp.MustCompile(`\b(localhost|127\.0\.0\.1):([0-9]{1,5})\b`)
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

func validNextToken(s string) bool {
	return len(s) > 0 && len(s) <= 4096 && validNextTokenRE.MatchString(s)
}

// ValidEndpoint reports whether s is a safe remote access endpoint URL.
func ValidEndpoint(s string) bool {
	if s == "" || len(s) > 2048 || strings.HasPrefix(s, "-") {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "wss"
}

// Config configures the AWS Device Farm driver and its ADBTunnelManager.
type Config struct {
	Creds            *cloud.CredStore
	StatePath        string
	AWSCLI           string
	DeviceConnectCLI string
	Region           string
	Profile          string
	DefaultScope     string
	Presence         func(id string) string
	EndTarget        func(id, reason string)
	Trace            func(map[string]any)
	Now              func() time.Time

	// Optional overrides for testing; nil uses real CLI discovery and execution.
	RunCLI         RunFunc
	StartTunnel    StartTunnelFunc
	FindAWS        func(override string) string
	FindConnect    func(override string) string
	Getenv         func(string) string
	PollInterval   time.Duration
	ConnectTimeout time.Duration
}

// Driver implements cloud.ADBTunnelDriver and cloud.Authenticator for AWS
// Device Farm.
type Driver struct {
	cfg            Config
	creds          *cloud.CredStore
	run            RunFunc
	startTunnel    StartTunnelFunc
	findAWS        func(override string) string
	findConnect    func(override string) string
	getenv         func(string) string
	pollInterval   time.Duration
	connectTimeout time.Duration
}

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
		startTunnel:    cfg.StartTunnel,
		findAWS:        cfg.FindAWS,
		findConnect:    cfg.FindConnect,
		getenv:         cfg.Getenv,
		pollInterval:   cfg.PollInterval,
		connectTimeout: cfg.ConnectTimeout,
	}
	if d.run == nil {
		d.run = defaultRunCLI
	}
	if d.startTunnel == nil {
		d.startTunnel = defaultStartTunnel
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
	return cloud.NewADBTunnelManager(cloud.ADBTunnelConfig{
		Driver:    drv,
		StatePath: cfg.StatePath,
		Presence:  cfg.Presence,
		EndTarget: cfg.EndTarget,
		Trace:     cfg.Trace,
		Now:       cfg.Now,
	})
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
}

func (d *Driver) resolveConfig() resolvedConfig {
	var stored cloud.Credentials
	if d.creds != nil {
		stored, _ = d.creds.Get(ProviderID)
	}

	rc := resolvedConfig{
		region:     DefaultRegion,
		authMethod: "cli",
	}

	if envProf := strings.TrimSpace(d.getenv("AWS_PROFILE")); envProf != "" {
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

func (rc resolvedConfig) env() []string {
	env := []string{"AWS_REGION=" + rc.region}
	if rc.profile != "" {
		env = append(env, "AWS_PROFILE="+rc.profile)
	}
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
		st.CLIUpgrade = "Install AWS CLI (aws) and AWS Device Connect (device-connect)"
	case awsBin == "":
		st.CLIUpgrade = "Install AWS CLI (aws)"
	case dcBin == "":
		st.CLIUpgrade = "Install AWS Device Connect (device-connect) to tunnel ADB sessions"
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

func (d *Driver) listProjectARNs(ctx context.Context, awsBin string, rc resolvedConfig) []string {
	var scopes []string
	seen := map[string]bool{}
	nextToken := ""

	for page := 0; page < maxProjectPages; page++ {
		args := rc.withProfile("devicefarm", "list-projects", "--region", rc.region, "--output", "json")
		if nextToken != "" {
			if !validNextToken(nextToken) {
				break
			}
			args = append(args, "--next-token", nextToken)
		}
		stdout, _, err := d.run(ctx, awsBin, args, nil)
		if err != nil {
			break
		}
		var resp struct {
			Projects []struct {
				ARN  string `json:"arn"`
				Name string `json:"name"`
			} `json:"projects"`
			NextToken string `json:"nextToken"`
		}
		if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
			break
		}
		for _, p := range resp.Projects {
			if ValidProjectARN(p.ARN) && !seen[p.ARN] {
				seen[p.ARN] = true
				scopes = append(scopes, p.ARN)
			}
		}
		if resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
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

	models := []cloud.CatalogModel{}
	nextToken := ""

	for page := 0; page < maxCatalogPages; page++ {
		args := rc.withProfile("devicefarm", "list-devices", "--region", rc.region, "--output", "json")
		if scope != "" {
			args = append(args, "--arn", scope)
		}
		if nextToken != "" {
			if !validNextToken(nextToken) {
				return cloud.Catalog{}, fmt.Errorf("%w: invalid pagination token from AWS Device Farm", cloud.ErrUpstream)
			}
			args = append(args, "--next-token", nextToken)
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
			NextToken string `json:"nextToken"`
		}
		if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
			return cloud.Catalog{}, fmt.Errorf("%w: parse device catalog: %v", cloud.ErrUpstream, err)
		}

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
				ID:         dev.ARN,
				Model:      modelName,
				Platform:   "android",
				OSVersion:  strings.TrimSpace(dev.OS),
				Form:       strings.ToLower(strings.TrimSpace(dev.FormFactor)),
				RealDevice: true,
				Available:  avail == "AVAILABLE" || avail == "HIGHLY_AVAILABLE",
			})
		}

		if resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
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
	ARN         string `json:"arn"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Result      string `json:"result"`
	Message     string `json:"message"`
	HostAddress string `json:"hostAddress"`
	Endpoint    string `json:"endpoint"`
	Device      struct {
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
// device-connect binary is ErrNotInstalled.
func (d *Driver) Preflight(_ context.Context, req cloud.StartRequest) error {
	rc := d.resolveConfig()
	if _, _, err := d.validateStart(req, rc); err != nil {
		return err
	}
	if d.findAWS(d.cfg.AWSCLI) == "" {
		return fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}
	if d.findConnect(d.cfg.DeviceConnectCLI) == "" {
		return fmt.Errorf("%w: device-connect binary not found", cloud.ErrNotInstalled)
	}
	return nil
}

// regionFromARN returns the region of a Device Farm ARN
// (arn:<partition>:devicefarm:<region>:...), or "" when s has none.
func regionFromARN(s string) string {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 6)
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "devicefarm" || !ValidRegion(parts[3]) {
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

// Reserve creates an AWS Device Farm remote access session with
// --interaction-mode NO_VIDEO and polls get-remote-access-session until RUNNING.
func (d *Driver) Reserve(ctx context.Context, req cloud.StartRequest) (cloud.TunnelReservation, error) {
	awsBin := d.findAWS(d.cfg.AWSCLI)
	if awsBin == "" {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: aws CLI not found", cloud.ErrNotInstalled)
	}
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)
	if dcBin == "" {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: device-connect binary not found", cloud.ErrNotInstalled)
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
	sessionARN := arnOnly.RemoteAccessSession.ARN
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
		Metadata:   map[string]string{"region": regionFromARN(sessionARN)},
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
		if polled.RemoteAccessSession.ARN != "" && polled.RemoteAccessSession.ARN != sess.ARN {
			d.bestEffortStop(awsBin, rc, sess.ARN)
			return created0, fmt.Errorf("%w: AWS Device Farm returned a different session ARN", cloud.ErrUpstream)
		}
		if polled.RemoteAccessSession.ARN == "" {
			polled.RemoteAccessSession.ARN = sess.ARN
		}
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
	meta := map[string]string{"region": regionFromARN(sess.ARN)}
	if sess.HostAddress != "" {
		meta["hostAddress"] = sess.HostAddress
	}
	if sess.Endpoint != "" {
		meta["endpoint"] = sess.Endpoint
	}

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
	_, _, _ = d.run(stopCtx, awsBin, args, nil)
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

// Connect launches `device-connect` for the reserved session, parses the
// forwarded `localhost:<port>` serial from stdout/stderr, and returns a
// TunnelHandle whose Close terminates the subprocess.
func (d *Driver) Connect(ctx context.Context, res cloud.TunnelReservation) (cloud.TunnelHandle, error) {
	dcBin := d.findConnect(d.cfg.DeviceConnectCLI)
	if dcBin == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: device-connect binary not found", cloud.ErrNotInstalled)
	}

	if !ValidSessionARN(res.SessionID) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid AWS Device Farm session ARN", cloud.ErrBadRequest)
	}

	rc := d.resolveConfig().forSession(res.SessionID)
	if err := rc.validate(); err != nil {
		return cloud.TunnelHandle{}, err
	}

	args := []string{
		"--session-arn", res.SessionID,
		"--region", rc.region,
	}
	if rc.profile != "" {
		args = append(args, "--profile", rc.profile)
	}
	if endpoint := strings.TrimSpace(res.Metadata["endpoint"]); endpoint != "" {
		if !ValidEndpoint(endpoint) {
			return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid AWS Device Farm session endpoint", cloud.ErrBadRequest)
		}
		args = append(args, "--endpoint", endpoint)
	}

	proc, err := d.startTunnel(ctx, dcBin, args, rc.env())
	if err != nil {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: start device-connect: %v", cloud.ErrUpstream, err)
	}

	type scanResult struct {
		serial string
		lines  []string
		err    error
	}
	found := make(chan scanResult, 1)

	go func() {
		out := proc.Output()
		if out == nil {
			found <- scanResult{}
			return
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 0, 4096), 256*1024)
		var recent []string
		sent := false
		for sc.Scan() {
			line := sc.Text()
			if !sent {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					recent = append(recent, trimmed)
					if len(recent) > 10 {
						recent = recent[len(recent)-10:]
					}
				}
				if serial := ParseTunnelSerial(line); serial != "" {
					found <- scanResult{serial: serial}
					sent = true
				}
			}
		}
		if !sent {
			found <- scanResult{lines: recent, err: sc.Err()}
		}
	}()

	timer := time.NewTimer(d.connectTimeout)
	defer timer.Stop()

	select {
	case r := <-found:
		if r.serial == "" {
			_ = proc.Close()
			detail := strings.Join(r.lines, "; ")
			if detail == "" && r.err != nil {
				detail = r.err.Error()
			}
			if detail == "" {
				detail = "device-connect exited without reporting an ADB serial"
			}
			return cloud.TunnelHandle{}, fmt.Errorf("%w: %s", cloud.ErrUpstream, detail)
		}
		return cloud.TunnelHandle{
			Serial: r.serial,
			Close:  proc.Close,
		}, nil
	case <-ctx.Done():
		_ = proc.Close()
		return cloud.TunnelHandle{}, ctx.Err()
	case <-timer.C:
		_ = proc.Close()
		return cloud.TunnelHandle{}, fmt.Errorf("%w: timed out waiting for device-connect ADB serial", cloud.ErrUpstream)
	}
}

// ParseTunnelSerial extracts a forwarded local ADB serial (`localhost:<port>`
// or `127.0.0.1:<port>`) from a line printed by device-connect. Only an
// explicit loopback host:port counts; a bare "port N" never does.
func ParseTunnelSerial(line string) string {
	if m := reTunnelHostPort.FindStringSubmatch(line); m != nil {
		if serial := m[1] + ":" + m[2]; ValidTunnelSerial(serial) {
			return serial
		}
	}
	return ""
}

// ValidTunnelSerial reports whether s is a loopback adb serial a tunnel can
// forward to: localhost or 127.0.0.1 with an unprivileged port. Ports below
// 1024 (443, 80, ...) belong to other services, not an ADB forward.
func ValidTunnelSerial(s string) bool {
	host, port, ok := strings.Cut(s, ":")
	if !ok || (host != "localhost" && host != "127.0.0.1") {
		return false
	}
	p, err := strconv.Atoi(port)
	return err == nil && strconv.Itoa(p) == port && p >= 1024 && p <= 65535
}

// Release stops the AWS Device Farm remote access session.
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
	// The session lives in the region its ARN names, not the region
	// configured now: an orphan from before a region change still releases.
	rc := d.resolveConfig().forSession(res.SessionID)
	if err := rc.validate(); err != nil {
		return err
	}

	args := rc.withProfile(
		"devicefarm", "stop-remote-access-session",
		"--region", rc.region,
		"--arn", res.SessionID,
		"--output", "json",
	)
	stdout, stderr, err := d.run(ctx, awsBin, args, nil)
	if err != nil {
		if isAlreadyEndedError(stdout, stderr) {
			return nil
		}
		return wrapAWSError("stop AWS Device Farm session", stdout, stderr, err)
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
