// Package saucelabs implements the Sauce Labs Real Device Cloud provider
// (Camp 1: ADB-tunnel) for loupe.
//
// It authenticates against the Sauce Labs Real Device Cloud (RDC) REST API
// using HTTP Basic Auth, lists real Android devices, reserves Virtual USB /
// Real Device Access sessions, and tunnels each reserved device to a local ADB
// serial via Sauce Labs' `access-api-connect` CLI so internal/target/android
// streams and controls it like any local device.
//
// Android only. `access-api-connect` can also forward an iOS device through
// usbmuxd, but that takes over /var/run/usbmuxd and needs root, which loupe does
// not run as. The CLI listens on a fixed 127.0.0.1:7001 and never runs
// `adb connect`, so loupe runs it and allows one Sauce session per host (see the
// constants in cli.go).
package saucelabs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	// ProviderID is the stable registry identifier for Sauce Labs.
	ProviderID = "saucelabs"

	// Loupe's region names are the REST API host labels. The CLI spells them
	// US, US_EAST and EU (cliRegions), and those spellings are accepted as
	// input too.
	//
	// RegionUSWest1 is the US West Sauce Labs data center (default).
	RegionUSWest1 = "us-west-1"
	// RegionUSEast4 is the US East Sauce Labs data center.
	RegionUSEast4 = "us-east-4"
	// RegionEUCentral1 is the EU Central Sauce Labs data center.
	RegionEUCentral1 = "eu-central-1"

	// DefaultRegion is used when no region is explicitly configured.
	DefaultRegion = RegionUSWest1

	// Environment variable names consulted before the 0600 credential store.
	EnvUsername  = "SAUCE_USERNAME"
	EnvAccessKey = "SAUCE_ACCESS_KEY"
	EnvRegion    = "SAUCE_REGION"
	// EnvAPIURL overrides the CLI's region. Loupe never forwards it.
	EnvAPIURL = "SAUCE_API_URL"

	// CLIBinaryName is the Sauce Labs Real Device Access tunnel CLI.
	CLIBinaryName = "access-api-connect"

	defaultHTTPTimeout  = 30 * time.Second
	defaultPollInterval = 2 * time.Second
	maxResponseBytes    = 8 << 20
)

var (
	supportedRegions = []string{RegionUSWest1, RegionUSEast4, RegionEUCentral1}

	regionAPIBaseURLs = map[string]string{
		RegionUSWest1:    "https://api.us-west-1.saucelabs.com",
		RegionUSEast4:    "https://api.us-east-4.saucelabs.com",
		RegionEUCentral1: "https://api.eu-central-1.saucelabs.com",
	}

	// cliRegions maps a loupe region to the only SAUCE_REGION values
	// access-api-connect accepts (access-api-connect --help).
	cliRegions = map[string]string{
		RegionUSWest1:    "US",
		RegionUSEast4:    "US_EAST",
		RegionEUCentral1: "EU",
	}

	// regionAliases are the CLI's spellings, lowercased, accepted as input so
	// a SAUCE_REGION set up for the real CLI works unchanged.
	regionAliases = map[string]string{
		"us":      RegionUSWest1,
		"us_east": RegionUSEast4,
		"eu":      RegionEUCentral1,
	}

	// regionViewerBaseURLs: the us-east-4 host is UNVERIFIED (not seen in the
	// CLI or in a live account); an unknown region falls back to the default.
	regionViewerBaseURLs = map[string]string{
		RegionUSWest1:    "https://app.saucelabs.com",
		RegionUSEast4:    "https://app.us-east-4.saucelabs.com",
		RegionEUCentral1: "https://app.eu-central-1.saucelabs.com",
	}
)

// Compile-time interface assertions.
var (
	_ cloud.ADBTunnelDriver    = (*Driver)(nil)
	_ cloud.Authenticator      = (*Driver)(nil)
	_ cloud.ADBTunnelPreflight = (*Driver)(nil)
)

// NormalizeRegion trims and lowercases region, defaulting empty input to
// DefaultRegion ("us-west-1"), maps the CLI's spellings (US, US_EAST, EU) to
// loupe's, and rejects unknown regions with cloud.ErrBadRequest.
func NormalizeRegion(region string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(region))
	if r == "" {
		return DefaultRegion, nil
	}
	if a, ok := regionAliases[r]; ok {
		r = a
	}
	if _, ok := regionAPIBaseURLs[r]; !ok {
		return "", fmt.Errorf("%w: unsupported Sauce Labs region %q (supported: %s)",
			cloud.ErrBadRequest, region, strings.Join(supportedRegions, ", "))
	}
	return r, nil
}

// BaseURLForRegion maps a Sauce Labs region to its REST API base URL.
// Empty region defaults to "us-west-1". Invalid regions return cloud.ErrBadRequest.
func BaseURLForRegion(region string) (string, error) {
	r, err := NormalizeRegion(region)
	if err != nil {
		return "", err
	}
	return regionAPIBaseURLs[r], nil
}

func viewerBaseURLForRegion(region string) string {
	if u, ok := regionViewerBaseURLs[region]; ok {
		return u
	}
	return regionViewerBaseURLs[DefaultRegion]
}

// Config configures the Sauce Labs ADB-tunnel driver and manager.
type Config struct {
	// Creds stores API credentials on disk with mode 0600.
	Creds *cloud.CredStore
	// StatePath persists active reservations across loupe restarts.
	StatePath string
	// CLIBin optionally overrides the path to the access-api-connect binary.
	CLIBin string
	// ADBBin optionally overrides the path to adb, which Connect runs to
	// `adb connect` the tunnel (the CLI does not).
	ADBBin string
	// Presence reports adb's state for a serial ("device", "offline", "missing", "").
	Presence func(id string) string
	// EndTarget closes any open loupe session and removes the target row.
	EndTarget func(id, reason string)
	// Trace records structured cloud lifecycle events.
	Trace func(map[string]any)
	// Now overrides the clock for tests.
	Now func() time.Time

	// Injectable hooks for tests (production defaults are used when nil).
	Transport   http.RoundTripper
	StartTunnel TunnelStarter
	FindCLI     func(override string) string
	FindADB     func(override string) string
	RunADB      ADBRunner
	// ProbePort reports whether the tunnel's fixed address can be bound.
	ProbePort    func(addr string) error
	Getenv       func(string) string
	PollInterval time.Duration
	// ReadyGrace and ADBRetryDelay shorten the Connect waits in tests.
	ReadyGrace    time.Duration
	StartTimeout  time.Duration
	ADBRetryDelay time.Duration
}

// Driver implements cloud.ADBTunnelDriver and cloud.Authenticator for Sauce Labs.
type Driver struct {
	creds        *cloud.CredStore
	cliBin       string
	adbBin       string
	httpClient   *http.Client
	startTunnel  TunnelStarter
	findCLI      func(override string) string
	findADB      func(override string) string
	runADB       ADBRunner
	probePort    func(addr string) error
	getenv       func(string) string
	pollInterval time.Duration

	readyGrace    time.Duration
	startTimeout  time.Duration
	adbRetryDelay time.Duration
}

// NewDriver constructs a Sauce Labs ADB-tunnel driver.
func NewDriver(cfg Config) *Driver {
	transport := cfg.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	startFn := cfg.StartTunnel
	if startFn == nil {
		startFn = defaultStartTunnel
	}
	findFn := cfg.FindCLI
	if findFn == nil {
		findFn = FindCLI
	}
	getenvFn := cfg.Getenv
	if getenvFn == nil {
		getenvFn = os.Getenv
	}
	findADBFn := cfg.FindADB
	if findADBFn == nil {
		findADBFn = FindADB
	}
	runADBFn := cfg.RunADB
	if runADBFn == nil {
		runADBFn = defaultRunADB
	}
	probeFn := cfg.ProbePort
	if probeFn == nil {
		probeFn = probeTunnelPort
	}
	grace := cfg.ReadyGrace
	if grace <= 0 {
		grace = defaultReadyGrace
	}
	startTimeout := cfg.StartTimeout
	if startTimeout <= 0 {
		startTimeout = defaultStartTimeout
	}
	adbRetry := cfg.ADBRetryDelay
	if adbRetry <= 0 {
		adbRetry = defaultADBRetry
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	return &Driver{
		creds:        cfg.Creds,
		cliBin:       cfg.CLIBin,
		adbBin:       cfg.ADBBin,
		httpClient:   &http.Client{Transport: transport, Timeout: defaultHTTPTimeout, CheckRedirect: apiOrigins.CheckRedirect},
		startTunnel:  startFn,
		findCLI:      findFn,
		findADB:      findADBFn,
		runADB:       runADBFn,
		probePort:    probeFn,
		getenv:       getenvFn,
		pollInterval: poll,

		readyGrace:    grace,
		startTimeout:  startTimeout,
		adbRetryDelay: adbRetry,
	}
}

// NewProvider constructs a Sauce Labs cloud.Provider backed by cloud.ADBTunnelManager.
//
// The manager is capped at one session whatever LOUPE_CLOUD_MAX_SESSIONS says:
// access-api-connect listens on a fixed port with no flag to change it, so a
// second tunnel on the same host cannot start.
func NewProvider(cfg Config) (*cloud.ADBTunnelManager, error) {
	drv := NewDriver(cfg)
	return cloud.NewADBTunnelManager(cloud.ADBTunnelConfig{
		Driver:    drv,
		StatePath: cfg.StatePath,
		Presence:  cfg.Presence,
		EndTarget: cfg.EndTarget,
		Trace:     cfg.Trace,
		Now:       cfg.Now,

		MaxSessions: 1,
	})
}

// Meta describes the Sauce Labs provider's capabilities.
func (d *Driver) Meta() cloud.ProviderMeta {
	regions := append([]string(nil), supportedRegions...)
	return cloud.ProviderMeta{
		ID:           ProviderID,
		Experimental: true,
		Label:        "Sauce Labs",
		Kind:         cloud.KindADBTunnel,
		Platforms:    []string{"android"},
		AuthModes:    []cloud.AuthMode{cloud.AuthAPIKey},
		Regions:      regions,
	}
}

func (d *Driver) envCreds() cloud.Credentials {
	u := strings.TrimSpace(d.getenv(EnvUsername))
	k := strings.TrimSpace(d.getenv(EnvAccessKey))
	if u == "" || k == "" {
		return cloud.Credentials{}
	}
	r := strings.TrimSpace(d.getenv(EnvRegion))
	if r == "" {
		r = DefaultRegion
	}
	return cloud.Credentials{
		Username:  u,
		AccessKey: k,
		Region:    r,
	}
}

type resolvedAuth struct {
	username  string
	accessKey string
	region    string
	source    string // "env", "stored", or ""
}

func (d *Driver) resolveAuth() (resolvedAuth, error) {
	c, src := d.creds.Resolve(ProviderID, d.envCreds)
	if src == "" || strings.TrimSpace(c.Username) == "" || strings.TrimSpace(c.AccessKey) == "" {
		return resolvedAuth{}, nil
	}
	region, err := NormalizeRegion(c.Region)
	if err != nil {
		return resolvedAuth{
			username:  strings.TrimSpace(c.Username),
			accessKey: strings.TrimSpace(c.AccessKey),
			region:    strings.TrimSpace(c.Region),
			source:    src,
		}, err
	}
	return resolvedAuth{
		username:  strings.TrimSpace(c.Username),
		accessKey: strings.TrimSpace(c.AccessKey),
		region:    region,
		source:    src,
	}, nil
}

// Account reports CLI installation and sign-in status without exposing secrets.
func (d *Driver) Account(_ context.Context) cloud.AccountStatus {
	cliInstalled := d.findCLI(d.cliBin) != ""
	auth, err := d.resolveAuth()
	status := cloud.AccountStatus{
		CLIInstalled: cliInstalled,
	}
	if auth.source != "" && err == nil {
		status.SignedIn = true
		status.Email = auth.username
		status.Region = auth.region
		status.AuthMethod = auth.source
		return status
	}
	if r, rerr := NormalizeRegion(d.getenv(EnvRegion)); rerr == nil {
		status.Region = r
	} else {
		status.Region = DefaultRegion
	}
	if err != nil {
		status.LoginError = err.Error()
	}
	return status
}

// SignIn validates Sauce Labs credentials against the regional API and saves
// them in the 0600 credential store.
func (d *Driver) SignIn(ctx context.Context, req cloud.SignInRequest) (int, cloud.AccountStatus, error) {
	username := strings.TrimSpace(req.Username)
	accessKey := strings.TrimSpace(req.AccessKey)
	if username == "" || accessKey == "" {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: username and accessKey are required", cloud.ErrBadRequest)
	}
	region, err := NormalizeRegion(req.Region)
	if err != nil {
		return 0, cloud.AccountStatus{}, err
	}
	baseURL, err := BaseURLForRegion(region)
	if err != nil {
		return 0, cloud.AccountStatus{}, err
	}

	auth := resolvedAuth{
		username:  username,
		accessKey: accessKey,
		region:    region,
	}
	if _, err := d.doRequest(ctx, auth, http.MethodGet, baseURL+"/v1/rdc/devices/available", nil); err != nil {
		return 0, cloud.AccountStatus{}, err
	}

	if d.creds == nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("%w: credential store unavailable", cloud.ErrUnsupported)
	}
	if err := d.creds.Set(ProviderID, cloud.Credentials{
		Username:  username,
		AccessKey: accessKey,
		Region:    region,
	}); err != nil {
		return 0, cloud.AccountStatus{}, fmt.Errorf("save Sauce Labs credentials: %w", err)
	}

	return http.StatusOK, d.Account(ctx), nil
}

// SignOut removes stored Sauce Labs credentials from the credential store.
func (d *Driver) SignOut(ctx context.Context) (cloud.AccountStatus, error) {
	if err := d.creds.Delete(ProviderID); err != nil {
		return cloud.AccountStatus{}, fmt.Errorf("delete Sauce Labs credentials: %w", err)
	}
	return d.Account(ctx), nil
}

type rdcDevice struct {
	ID           string   `json:"id"`
	DescriptorID string   `json:"descriptorId,omitempty"`
	Name         string   `json:"name"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"osVersion"`
	APILevel     int      `json:"apiLevel"`
	IsTablet     bool     `json:"isTablet"`
	Manufacturer []string `json:"manufacturer,omitempty"`
	Available    bool     `json:"available,omitempty"`
}

func (dev rdcDevice) deviceID() string {
	if dev.ID != "" {
		return dev.ID
	}
	return dev.DescriptorID
}

// Catalog fetches real Android devices from Sauce Labs RDC and annotates their
// current availability.
func (d *Driver) Catalog(ctx context.Context, scope string) (cloud.Catalog, error) {
	auth, err := d.requireAuth()
	if err != nil {
		return cloud.Catalog{}, err
	}
	region, baseURL, err := resolveRegionURL(scope, auth.region)
	if err != nil {
		return cloud.Catalog{}, err
	}
	_ = region

	rawDevices, err := d.doRequest(ctx, auth, http.MethodGet, baseURL+"/v1/rdc/devices", nil)
	if err != nil {
		return cloud.Catalog{}, err
	}
	var devices []rdcDevice
	if err := json.Unmarshal(rawDevices, &devices); err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: decode Sauce Labs device catalog: %v", cloud.ErrUpstream, err)
	}

	rawAvail, err := d.doRequest(ctx, auth, http.MethodGet, baseURL+"/v1/rdc/devices/available", nil)
	if err != nil {
		return cloud.Catalog{}, err
	}
	availIDs, err := parseAvailableDeviceIDs(rawAvail)
	if err != nil {
		return cloud.Catalog{}, fmt.Errorf("%w: decode Sauce Labs available devices: %v", cloud.ErrUpstream, err)
	}

	models := make([]cloud.CatalogModel, 0, len(devices))
	for _, dev := range devices {
		if !strings.EqualFold(strings.TrimSpace(dev.OS), "android") {
			continue
		}
		id := dev.deviceID()
		name := strings.TrimSpace(dev.Name)
		if name == "" {
			name = id
		}
		form := "phone"
		if dev.IsTablet {
			form = "tablet"
		}
		models = append(models, cloud.CatalogModel{
			ID:         id,
			Model:      name,
			Platform:   "android",
			OSVersion:  strings.TrimSpace(dev.OSVersion),
			API:        dev.APILevel,
			Form:       form,
			RealDevice: true,
			Available:  availIDs[id],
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
		Platforms: map[string][]cloud.CatalogModel{
			"android": models,
		},
		Models: models,
	}, nil
}

func parseAvailableDeviceIDs(raw []byte) (map[string]bool, error) {
	trimmed := bytes.TrimSpace(raw)
	out := map[string]bool{}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return out, nil
	}

	// Standard Sauce Labs response: JSON array of device descriptor ID strings.
	var ids []string
	if err := json.Unmarshal(trimmed, &ids); err == nil {
		for _, id := range ids {
			if id != "" {
				out[id] = true
			}
		}
		return out, nil
	}

	// Fallback: JSON array of device objects.
	var devs []rdcDevice
	if err := json.Unmarshal(trimmed, &devs); err == nil {
		for _, dev := range devs {
			if id := dev.deviceID(); id != "" {
				out[id] = true
			}
		}
		return out, nil
	}

	return nil, errors.New("unexpected available-devices JSON shape")
}

type createSessionRequest struct {
	Device *sessionDeviceSelector `json:"device,omitempty"`
}

type sessionDeviceSelector struct {
	DeviceID        string `json:"deviceId,omitempty"`
	DeviceName      string `json:"deviceName,omitempty"`
	PlatformName    string `json:"platformName"`
	PlatformVersion string `json:"platformVersion,omitempty"`
}

type rdcSession struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
	Message    string `json:"message,omitempty"`
	ViewerURL  string `json:"viewerUrl,omitempty"`
	URL        string `json:"url,omitempty"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
	DeviceName string `json:"deviceName,omitempty"`
	OSVersion  string `json:"osVersion,omitempty"`
	Device     *struct {
		ID        string `json:"id,omitempty"`
		Name      string `json:"name,omitempty"`
		OS        string `json:"os,omitempty"`
		OSVersion string `json:"osVersion,omitempty"`
	} `json:"device,omitempty"`
}

// Preflight checks a start's prerequisites before anything is reserved: the
// request is valid, the access-api-connect CLI is installed, and credentials
// resolve. It makes no network call and creates no session.
func (d *Driver) Preflight(_ context.Context, req cloud.StartRequest) error {
	if p := strings.TrimSpace(req.Platform); p != "" && !strings.EqualFold(p, "android") {
		return fmt.Errorf("%w: Sauce Labs ADB-tunnel provider only supports android (got %q)", cloud.ErrBadRequest, req.Platform)
	}
	if s := strings.TrimSpace(req.Scope); s != "" {
		if _, err := NormalizeRegion(s); err != nil {
			return err
		}
	}
	if d.findCLI(d.cliBin) == "" {
		return fmt.Errorf("%w: %s CLI not found", cloud.ErrNotInstalled, CLIBinaryName)
	}
	if d.findADB(d.adbBin) == "" {
		return fmt.Errorf("%w: adb not found (needed to connect the Sauce Labs tunnel)", cloud.ErrNotInstalled)
	}
	auth, err := d.requireAuth()
	if err != nil {
		return err
	}
	if _, _, err := resolveRegionURL(req.Scope, auth.region); err != nil {
		return err
	}
	// The CLI's port is fixed, so a holder (a stale tunnel, another tool) makes
	// the start fail after a paid session is reserved. Say so before that.
	if err := d.probePort(net.JoinHostPort(TunnelHost, strconv.Itoa(TunnelPort))); err != nil {
		return fmt.Errorf("%w: %s:%d is in use, and %s listens only there, so one Sauce Labs session per host: %s",
			cloud.ErrBusy, TunnelHost, TunnelPort, CLIBinaryName, err)
	}
	return nil
}

// Reserve creates a Sauce Labs Real Device Access / Virtual USB session and
// polls until it reaches the ACTIVE state.
func (d *Driver) Reserve(ctx context.Context, req cloud.StartRequest) (cloud.TunnelReservation, error) {
	auth, err := d.requireAuth()
	if err != nil {
		return cloud.TunnelReservation{}, err
	}
	if p := strings.TrimSpace(req.Platform); p != "" && !strings.EqualFold(p, "android") {
		return cloud.TunnelReservation{}, fmt.Errorf("%w: Sauce Labs ADB-tunnel provider only supports android (got %q)", cloud.ErrBadRequest, req.Platform)
	}
	region, baseURL, err := resolveRegionURL(req.Scope, auth.region)
	if err != nil {
		return cloud.TunnelReservation{}, err
	}

	payload := createSessionRequest{
		Device: &sessionDeviceSelector{
			DeviceID:        strings.TrimSpace(req.DeviceID),
			DeviceName:      strings.TrimSpace(req.Model),
			PlatformName:    "Android",
			PlatformVersion: strings.TrimSpace(req.OSVersion),
		},
	}

	raw, err := d.doRequest(ctx, auth, http.MethodPost, baseURL+"/v1/rdc/sessions", payload)
	if err != nil {
		return cloud.TunnelReservation{}, err
	}
	// The ID is read on its own first: a session that exists upstream must be
	// recorded for release even when another field in the response (expiresAt,
	// device) does not decode.
	var idOnly struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &idOnly); err != nil || !validSessionID(idOnly.ID) {
		if err != nil {
			return cloud.TunnelReservation{}, fmt.Errorf("%w: unreadable Sauce Labs session response", cloud.ErrUpstream)
		}
		return cloud.TunnelReservation{}, fmt.Errorf("%w: Sauce Labs returned an invalid session id", cloud.ErrUpstream)
	}
	var sess rdcSession
	decodeErr := json.Unmarshal(raw, &sess)
	sess.ID = idOnly.ID

	// The session exists upstream from here on: every failure returns created
	// so the manager keeps a release record, and the ID never changes.
	createdID := sess.ID
	created := cloud.TunnelReservation{
		SessionID:  createdID,
		Model:      req.Model,
		Scope:      region,
		DeviceKind: "device",
		Metadata:   map[string]string{"region": region, "account": auth.username},
	}
	sessURL := baseURL + "/v1/rdc/sessions/" + url.PathEscape(createdID)
	fail := func(err error) (cloud.TunnelReservation, error) {
		d.cleanupSessionBestEffort(auth, sessURL)
		return created, err
	}
	if err := cloud.RecordReservation(ctx, created); err != nil {
		return fail(err)
	}
	if decodeErr != nil {
		return fail(fmt.Errorf("%w: unreadable Sauce Labs session response", cloud.ErrUpstream))
	}
	for {
		state := strings.ToUpper(strings.TrimSpace(sess.State))
		if state == "ACTIVE" {
			break
		}
		if isTerminalFailureState(state) {
			detail := auth.sanitize(firstNonEmpty(sess.Error, sess.Message))
			if detail != "" {
				return created, fmt.Errorf("%w: Sauce Labs session %s ended in state %s: %s",
					cloud.ErrUpstream, createdID, auth.sanitize(state), detail)
			}
			return created, fmt.Errorf("%w: Sauce Labs session %s ended in state %s",
				cloud.ErrUpstream, createdID, auth.sanitize(state))
		}

		timer := time.NewTimer(d.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fail(ctx.Err())
		case <-timer.C:
		}

		raw, err = d.doRequest(ctx, auth, http.MethodGet, sessURL, nil)
		if err != nil {
			return fail(err)
		}
		var next rdcSession
		if err := json.Unmarshal(raw, &next); err != nil {
			return fail(fmt.Errorf("%w: unreadable Sauce Labs session status", cloud.ErrUpstream))
		}
		if next.ID != "" && next.ID != createdID {
			return fail(fmt.Errorf("%w: Sauce Labs status returned a different session id", cloud.ErrUpstream))
		}
		next.ID = createdID
		sess = next
	}

	model := req.Model
	osVer := req.OSVersion
	var deviceID string
	if sess.Device != nil {
		model = firstNonEmpty(sess.Device.Name, sess.DeviceName, model, sess.Device.ID, req.DeviceID)
		osVer = firstNonEmpty(sess.Device.OSVersion, sess.OSVersion, osVer)
		deviceID = sess.Device.ID
	} else {
		model = firstNonEmpty(sess.DeviceName, model, req.DeviceID)
		osVer = firstNonEmpty(sess.OSVersion, osVer)
	}

	viewerURL := firstNonEmpty(sess.ViewerURL, sess.URL)
	if viewerURL == "" {
		viewerURL = fmt.Sprintf("%s/live/web/testing/device/%s", viewerBaseURLForRegion(region), url.PathEscape(sess.ID))
	}

	var expiresAt time.Time
	if s := strings.TrimSpace(sess.ExpiresAt); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			expiresAt = t.UTC()
		}
	}

	meta := map[string]string{"region": region, "account": auth.username}
	if deviceID != "" {
		meta["deviceId"] = deviceID
	}

	return cloud.TunnelReservation{
		SessionID:  sess.ID,
		Model:      model,
		OSVersion:  osVer,
		Scope:      region,
		DeviceKind: "device",
		ExpiresAt:  expiresAt,
		ViewerURL:  viewerURL,
		Metadata:   meta,
	}, nil
}

func (d *Driver) cleanupSessionBestEffort(auth resolvedAuth, sessURL string) {
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = d.doRequest(cctx, auth, http.MethodDelete, sessURL, nil)
}

func isTerminalFailureState(state string) bool {
	switch state {
	case "ERROR", "FAILED", "CLOSED", "ENDED", "CANCELLED", "CANCELED", "EXPIRED", "TIMEOUT":
		return true
	default:
		return false
	}
}

// Connect launches `access-api-connect <sessionId>` with credentials passed
// strictly via subprocess environment variables (never on argv), waits for it to
// be ready, and runs `adb connect` for its fixed local address, which the CLI
// does not do itself. The returned serial is exactly the string given to adb.
func (d *Driver) Connect(ctx context.Context, res cloud.TunnelReservation) (cloud.TunnelHandle, error) {
	if !validSessionID(res.SessionID) {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: invalid sessionId", cloud.ErrBadRequest)
	}
	auth, err := d.requireAuth()
	if err != nil {
		return cloud.TunnelHandle{}, err
	}
	region, _, err := resolveRegionURL(reservationRegion(res), auth.region)
	if err != nil {
		return cloud.TunnelHandle{}, err
	}

	bin := d.findCLI(d.cliBin)
	if bin == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: %s CLI not found", cloud.ErrNotInstalled, CLIBinaryName)
	}
	adb := d.findADB(d.adbBin)
	if adb == "" {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: adb not found (needed to connect the Sauce Labs tunnel)", cloud.ErrNotInstalled)
	}

	// The session id is the one positional argument and must come last: Go's
	// flag package stops parsing at the first non-flag. Credentials go in the
	// environment, never on argv.
	args := []string{res.SessionID}
	env := buildTunnelEnv(cloud.ChildEnv([]string{"SAUCE_"}), auth.username, auth.accessKey, cliRegions[region])

	proc, err := d.startTunnel(ctx, bin, args, env)
	if err != nil {
		return cloud.TunnelHandle{}, fmt.Errorf("%w: start %s: %s",
			cloud.ErrUpstream, CLIBinaryName, auth.sanitize(err.Error()))
	}

	port, lastLine, scanErr := waitForTunnel(ctx, proc, d.readyGrace, d.startTimeout)
	if port == 0 {
		if proc.Close != nil {
			_ = proc.Close()
		}
		if ctx.Err() != nil {
			return cloud.TunnelHandle{}, ctx.Err()
		}
		msg := auth.sanitize(firstNonEmpty(lastLine, errString(scanErr)))
		if msg == "" {
			msg = CLIBinaryName + " exited before it was ready"
		}
		return cloud.TunnelHandle{}, fmt.Errorf("%w: %s", cloud.ErrUpstream, msg)
	}

	serial := net.JoinHostPort(TunnelHost, strconv.Itoa(port))
	if err := d.adbConnect(ctx, adb, serial); err != nil {
		if proc.Close != nil {
			_ = proc.Close()
		}
		if ctx.Err() != nil {
			return cloud.TunnelHandle{}, ctx.Err()
		}
		return cloud.TunnelHandle{}, fmt.Errorf("%w: %s", cloud.ErrUpstream, auth.sanitize(err.Error()))
	}

	closeFn := func() error {
		d.adbDisconnect(adb, serial)
		if proc.Close != nil {
			return proc.Close()
		}
		return nil
	}
	return cloud.TunnelHandle{Serial: serial, Close: closeFn}, nil
}

// Release terminates the remote Sauce Labs RDC session.
func (d *Driver) Release(ctx context.Context, res cloud.TunnelReservation) error {
	if !validSessionID(res.SessionID) {
		return fmt.Errorf("%w: invalid sessionId", cloud.ErrBadRequest)
	}
	auth, err := d.requireAuth()
	if err != nil {
		return err
	}
	if owner := strings.TrimSpace(res.Metadata["account"]); owner != "" && owner != auth.username {
		// A 404 from another account says nothing about this session.
		return fmt.Errorf("%w: Sauce Labs session %s belongs to account %s; sign in as that account to release it",
			cloud.ErrConflict, res.SessionID, owner)
	}
	_, baseURL, err := resolveRegionURL(reservationRegion(res), auth.region)
	if err != nil {
		return err
	}

	sessURL := baseURL + "/v1/rdc/sessions/" + url.PathEscape(res.SessionID)
	if err := apiOrigins.Check(sessURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, sessURL, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(auth.username, auth.accessKey)
	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: Sauce Labs release request failed: %s",
			cloud.ErrUpstream, auth.sanitize(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		// Session already closed or expired upstream.
		return nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return cloud.Errorf(http.StatusUnauthorized, "Sauce Labs authentication failed")
	default:
		return formatUpstreamError("release session", resp.StatusCode, body, auth)
	}
}

func (d *Driver) requireAuth() (resolvedAuth, error) {
	auth, err := d.resolveAuth()
	if err != nil {
		return resolvedAuth{}, err
	}
	if auth.source == "" {
		return resolvedAuth{}, cloud.ErrNotSignedIn
	}
	return auth, nil
}

func (d *Driver) doRequest(ctx context.Context, auth resolvedAuth, method, endpoint string, payload any) ([]byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	if err := apiOrigins.Check(endpoint); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(auth.username, auth.accessKey)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: Sauce Labs API request failed: %s",
			cloud.ErrUpstream, auth.sanitize(err.Error()))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read Sauce Labs API response: %s",
			cloud.ErrUpstream, auth.sanitize(err.Error()))
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return body, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, cloud.Errorf(http.StatusUnauthorized, "Sauce Labs authentication failed")
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: Sauce Labs resource not found", cloud.ErrNotFound)
	case resp.StatusCode == http.StatusBadRequest:
		return nil, fmt.Errorf("%w: %s", cloud.ErrBadRequest, extractErrorSnippet(body, auth))
	case resp.StatusCode == http.StatusConflict:
		return nil, fmt.Errorf("%w: %s", cloud.ErrConflict, extractErrorSnippet(body, auth))
	default:
		return nil, formatUpstreamError(method, resp.StatusCode, body, auth)
	}
}

func formatUpstreamError(op string, status int, body []byte, auth resolvedAuth) error {
	snippet := extractErrorSnippet(body, auth)
	if snippet != "" {
		return fmt.Errorf("%w: Sauce Labs %s returned HTTP %d: %s", cloud.ErrUpstream, op, status, snippet)
	}
	return fmt.Errorf("%w: Sauce Labs %s returned HTTP %d", cloud.ErrUpstream, op, status)
}

func extractErrorSnippet(body []byte, auth resolvedAuth) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Detail  string `json:"detail"`
		Title   string `json:"title"`
	}
	var msg string
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		msg = firstNonEmpty(obj.Message, obj.Error, obj.Detail, obj.Title)
	}
	if msg == "" {
		msg = string(trimmed)
	}
	return auth.sanitize(strings.Join(strings.Fields(msg), " "))
}

// apiOrigins is where Sauce Labs credentials may be sent.
var apiOrigins = cloud.OriginPolicy{Suffixes: []string{"saucelabs.com"}}

// sanitize bounds s and redacts the access key, including its Basic form.
func (a resolvedAuth) sanitize(s string) string {
	return cloud.Sanitize(s, a.accessKey, a.username+":"+a.accessKey)
}

func resolveRegionURL(override, fallback string) (string, string, error) {
	region := strings.TrimSpace(override)
	if region == "" {
		region = fallback
	}
	norm, err := NormalizeRegion(region)
	if err != nil {
		return "", "", err
	}
	return norm, regionAPIBaseURLs[norm], nil
}

func reservationRegion(res cloud.TunnelReservation) string {
	if res.Metadata != nil {
		if r := strings.TrimSpace(res.Metadata["region"]); r != "" {
			return r
		}
	}
	return strings.TrimSpace(res.Scope)
}

func validSessionID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.HasPrefix(id, "-") {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
