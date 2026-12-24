// Package cloud defines the shared contract, registry, credential storage,
// crash-safe session persistence, and ADB-tunnel lifecycle manager for cloud
// device providers in loupe.
//
// Providers fall into two camps:
//   - ADB-tunnel providers (Firebase, AWS Device Farm, BrowserStack, Sauce Labs,
//     Limrun Android), which reserve a remote device and expose it as a local
//     adb serial handled by internal/target/android.
//   - Custom cloud targets (Revyl, Limrun iOS, Argent Cloud), which implement
//     target.Target and target.Stream directly.
//
// Hybrid providers (such as Limrun) combine both under one provider ID.
package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// ProviderKind describes how a provider delivers devices to loupe.
type ProviderKind string

const (
	KindADBTunnel ProviderKind = "adb-tunnel"
	KindCustom    ProviderKind = "custom"
	KindHybrid    ProviderKind = "hybrid"
)

// AuthMode describes how a person signs into a cloud provider through loupe.
type AuthMode string

const (
	AuthDeviceCode AuthMode = "deviceCode" // browser approval URL + optional user code
	AuthAPIKey     AuthMode = "apiKey"     // API key / username+accessKey stored in 0600 credentials file or env
	AuthCLI        AuthMode = "cli"        // provider CLI auth (e.g. aws sso login, android auth login, lim login)
)

// Session state constants shared across cloud providers.
const (
	StateStarting = "starting"
	StateActive   = "active"
	StateStopping = "stopping"
	StateFailed   = "failed"
	StateEnded    = "ended"
)

// ProviderMeta advertises a registered provider and its capabilities to clients
// (such as Handset) via GET /api/cloud/providers.
type ProviderMeta struct {
	Experimental    bool         `json:"experimental,omitempty"`
	ID              string       `json:"id"`
	Label           string       `json:"label"`
	Kind            ProviderKind `json:"kind"`
	Platforms       []string     `json:"platforms"`
	AuthModes       []AuthMode   `json:"authModes"`
	CanInstallCLI   bool         `json:"canInstallCLI,omitempty"`
	SupportsExtend  bool         `json:"supportsExtend,omitempty"`
	SupportsBilling bool         `json:"supportsBilling,omitempty"`
	SupportsAdopt   bool         `json:"supportsAdopt,omitempty"`
	ScopeLabel      string       `json:"scopeLabel,omitempty"`
	Regions         []string     `json:"regions,omitempty"`
}

// Info marks a row in GET /api/targets as owned by a cloud device provider.
type Info struct {
	Provider  string `json:"provider"`
	Key       string `json:"key"`
	SessionID string `json:"sessionId,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	CanExtend bool   `json:"canExtend,omitempty"`
	ViewerURL string `json:"viewerUrl,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

// Session is one cloud device session or reservation tracked by a provider.
type Session struct {
	Key            string    `json:"key"`
	Provider       string    `json:"provider"`
	SessionID      string    `json:"sessionId,omitempty"`
	Target         string    `json:"target,omitempty"`
	Platform       string    `json:"platform"`
	Model          string    `json:"model,omitempty"`
	OSVersion      string    `json:"osVersion,omitempty"`
	Scope          string    `json:"scope,omitempty"`
	State          string    `json:"state"`
	Reason         string    `json:"reason,omitempty"`
	Error          string    `json:"error,omitempty"`
	StopError      string    `json:"stopError,omitempty"`
	Adopted        bool      `json:"adopted,omitempty"`
	CanExtend      bool      `json:"canExtend,omitempty"`
	ViewerURL      string    `json:"viewerUrl,omitempty"`
	StartedAt      time.Time `json:"startedAt"`
	ExpiresAt      string    `json:"expiresAt,omitempty"`
	IdleTimeoutSec int       `json:"idleTimeoutSec,omitempty"`
}

// StartRequest is POST /api/cloud/{provider}/sessions.
type StartRequest struct {
	Platform  string `json:"platform,omitempty"`
	Model     string `json:"model,omitempty"`
	OSVersion string `json:"osVersion,omitempty"`
	DeviceID  string `json:"deviceId,omitempty"`
	API       int    `json:"api,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

// StartResponse is POST /api/cloud/{provider}/sessions's 202 body.
type StartResponse struct {
	Key string `json:"key"`
}

// ExtendRequest is POST /api/cloud/{provider}/sessions/extend.
type ExtendRequest struct {
	Key     string `json:"key"`
	Minutes int    `json:"minutes"`
}

// AccountStatus is GET /api/cloud/{provider}/account. Secrets never appear here.
type AccountStatus struct {
	CLIInstalled    bool     `json:"cliInstalled"`
	CanInstallCLI   bool     `json:"canInstallCLI,omitempty"`
	CLIInstalling   bool     `json:"cliInstalling,omitempty"`
	CLIInstallError string   `json:"cliInstallError,omitempty"`
	CLIVersion      string   `json:"cliVersion,omitempty"`
	CLITooOld       bool     `json:"cliTooOld,omitempty"`
	MinCLIVersion   string   `json:"minCLIVersion,omitempty"`
	CLIUpgrade      string   `json:"cliUpgrade,omitempty"`
	SignedIn        bool     `json:"signedIn"`
	Email           string   `json:"email,omitempty"`
	Org             string   `json:"org,omitempty"`
	AuthMethod      string   `json:"authMethod,omitempty"`
	SigningIn       bool     `json:"signingIn,omitempty"`
	LoginURL        string   `json:"loginURL,omitempty"`
	LoginCode       string   `json:"loginCode,omitempty"`
	LoginError      string   `json:"loginError,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
	Region          string   `json:"region,omitempty"`
}

// SignInRequest is POST /api/cloud/{provider}/account. Callers may leave the
// body empty for browser/device-code login, or supply credentials for API-key
// providers. Values here must never be logged or traced.
type SignInRequest struct {
	APIKey    string `json:"apiKey,omitempty"`
	Username  string `json:"username,omitempty"`
	AccessKey string `json:"accessKey,omitempty"`
	Region    string `json:"region,omitempty"`
	Profile   string `json:"profile,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

// CatalogModel is one startable device configuration offered by a provider.
type CatalogModel struct {
	ID         string `json:"id,omitempty"`
	Model      string `json:"model"`
	Platform   string `json:"platform"`
	OSVersion  string `json:"osVersion,omitempty"`
	API        int    `json:"api,omitempty"`
	Form       string `json:"form,omitempty"`
	RealDevice bool   `json:"realDevice,omitempty"`
	Available  bool   `json:"available"`
}

// Catalog is GET /api/cloud/{provider}/catalog.
type Catalog struct {
	Platforms map[string][]CatalogModel `json:"platforms,omitempty"`
	Models    []CatalogModel            `json:"models"`
}

// PlatformMinutes is remaining free minutes for one platform.
type PlatformMinutes struct {
	Remaining int `json:"remaining"`
	Limit     int `json:"limit"`
	Used      int `json:"used"`
}

// BillingStatus is GET /api/cloud/{provider}/billing.
type BillingStatus struct {
	Plan         string                     `json:"plan,omitempty"`
	PlanName     string                     `json:"planName,omitempty"`
	PeriodEnd    string                     `json:"periodEnd,omitempty"`
	FreeMinutes  map[string]PlatformMinutes `json:"freeMinutes,omitempty"`
	USDPerMinute map[string]float64         `json:"usdPerMinute,omitempty"`
	BillingURL   string                     `json:"billingURL,omitempty"`
	Summary      string                     `json:"summary,omitempty"`
}

// PlaceholderRow describes a synthetic row in GET /api/targets for a cloud
// session that is still starting/reserving and has no live target yet.
type PlaceholderRow struct {
	ID        string
	Kind      string
	Label     string
	State     string
	Reason    string
	OS        string
	OSVersion string
}

// TargetDecoration attaches Cloud metadata to an existing target row (when
// MatchTargetID matches) or appends Placeholder while the device is starting.
type TargetDecoration struct {
	MatchTargetID string
	Placeholder   *PlaceholderRow
	Info          Info
}

// Provider is the core contract every cloud device provider implements.
type Provider interface {
	Meta() ProviderMeta
	Account(ctx context.Context) AccountStatus
	Catalog(ctx context.Context, scope string) (Catalog, error)
	Sessions(ctx context.Context, sync bool) ([]Session, error)
	Start(ctx context.Context, req StartRequest) (StartResponse, error)
	Stop(ctx context.Context, keyOrTarget string) ([]Session, error)
	Decorations() []TargetDecoration
	Watch(ctx context.Context)
	StopAll(ctx context.Context)
}

// Extender is implemented by providers whose timed sessions can be extended.
type Extender interface {
	Extend(ctx context.Context, req ExtendRequest) ([]Session, error)
}

// Abandoner is implemented by providers that can drop a Stopping session
// whose release keeps failing (DELETE ...?force=true). It tries the
// release once, then drops the record and returns a warning if the remote
// session may still be billed.
type Abandoner interface {
	Abandon(ctx context.Context, keyOrTarget string) (sessions []Session, warning string, err error)
}

// Biller is implemented by providers that expose plan/quota/billing status.
type Biller interface {
	Billing(ctx context.Context, fresh bool) (BillingStatus, error)
}

// CLIInstaller is implemented by providers whose CLI loupe can install or
// upgrade on request.
type CLIInstaller interface {
	InstallCLI(ctx context.Context) (AccountStatus, error)
}

// Authenticator is implemented by providers that support sign-in and sign-out
// through POST/DELETE /api/cloud/{provider}/account.
type Authenticator interface {
	SignIn(ctx context.Context, req SignInRequest) (status int, acct AccountStatus, err error)
	SignOut(ctx context.Context) (AccountStatus, error)
}

// ReverseRelayChecker is implemented by ADB-tunnel providers whose adb proxy
// blocks apps from connecting to `adb reverse` sockets (e.g. Firebase Device
// Streaming), so loupe uses loupe-relay instead.
type ReverseRelayChecker interface {
	NeedsReverseRelay(targetID string) bool
}

// Sentinel errors mapped centrally by httpapi/cloud.go to HTTP status codes.
var (
	ErrNotInstalled = errors.New("provider CLI is not installed")
	ErrNotSignedIn  = errors.New("not signed in to provider")
	ErrBusy         = errors.New("another device operation is in progress")
	ErrNotFound     = errors.New("cloud session not found")
	ErrConflict     = errors.New("conflict with current session state")
	ErrBadRequest   = errors.New("invalid request")
	ErrUnsupported  = errors.New("unsupported")
	ErrUpstream     = errors.New("upstream provider error")
	// ErrUnavailable means the provider cannot take requests right now: it
	// is not configured, its API is down, or a prerequisite other than the
	// CLI is missing. Maps to 503.
	ErrUnavailable = errors.New("provider unavailable")
)

// isTypedErr reports whether err already carries an HTTP mapping: a
// StatusError or one of the sentinels above.
func isTypedErr(err error) bool {
	var se *StatusError
	if errors.As(err, &se) && se.Code > 0 {
		return true
	}
	for _, s := range []error{ErrNotInstalled, ErrNotSignedIn, ErrBusy, ErrNotFound, ErrConflict, ErrBadRequest, ErrUnsupported, ErrUpstream, ErrUnavailable} {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

// StatusError attaches an explicit HTTP status code to an error when the
// default sentinel mapping is not specific enough.
type StatusError struct {
	Code int
	Err  error
}

func (e *StatusError) Error() string { return e.Err.Error() }
func (e *StatusError) Unwrap() error { return e.Err }

// Errorf wraps an error with an explicit HTTP status code.
func Errorf(code int, format string, args ...any) error {
	return &StatusError{Code: code, Err: fmt.Errorf(format, args...)}
}

// HTTPStatus maps a provider error to an HTTP status code.
func HTTPStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var se *StatusError
	if errors.As(err, &se) && se.Code > 0 {
		return se.Code
	}
	switch {
	case errors.Is(err, ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrBusy), errors.Is(err, ErrConflict), errors.Is(err, ErrNotSignedIn):
		return http.StatusConflict
	case errors.Is(err, ErrUnsupported):
		return http.StatusNotImplemented
	case errors.Is(err, ErrNotInstalled), errors.Is(err, ErrUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrUpstream):
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}

// EnvMaxSessions overrides the per-provider cap on open cloud sessions.
const EnvMaxSessions = "LOUPE_CLOUD_MAX_SESSIONS"

// MaxFailedKept is how many failed session rows a provider keeps.
const MaxFailedKept = 20

// MaxSessions returns the per-provider cap on starting, active and stopping
// sessions: LOUPE_CLOUD_MAX_SESSIONS when it is a positive integer, else 3.
func MaxSessions() int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvMaxSessions))); err == nil && v > 0 {
		return v
	}
	return 3
}

type recorderKey struct{}

// WithReservationRecorder attaches fn to ctx. ADBTunnelManager attaches one
// to the ctx it passes to ADBTunnelDriver.Reserve and to
// ADBTunnelReconnector.Reconnect.
func WithReservationRecorder(ctx context.Context, fn func(TunnelReservation) error) context.Context {
	return context.WithValue(ctx, recorderKey{}, fn)
}

// RecordReservation persists res through the recorder in ctx, if any. A
// driver calls it the moment the provider hands back a remote session ID,
// before any readiness polling, in Reserve and in Reconnect when it creates
// a replacement session. From then on the manager owns the release: if the
// call later fails, times out or is cancelled by Stop or shutdown, the
// manager still releases the recorded session (and a crash leaves it in the
// state file, reaped as an orphan on the next start).
//
// On an error the driver must stop and return res together with the error,
// so the manager releases the session. Without a recorder in ctx it is a
// no-op returning nil, so drivers can call it unconditionally.
func RecordReservation(ctx context.Context, res TunnelReservation) error {
	if fn, ok := ctx.Value(recorderKey{}).(func(TunnelReservation) error); ok && fn != nil {
		return fn(res)
	}
	return nil
}
