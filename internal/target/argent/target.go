package argent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// Lease describes an Android emulator or a simulator on a leased iOS machine.
type Lease struct {
	LeaseID    string    `json:"leaseId"`
	InstanceID string    `json:"instanceId,omitempty"`
	Device     string    `json:"device,omitempty"`
	Form       string    `json:"form,omitempty"`
	UDID       string    `json:"udid,omitempty"`
	Model      string    `json:"model,omitempty"`
	OSVersion  string    `json:"osVersion,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt,omitempty"`
}

// Target is one leased Argent Cloud iOS simulator exposed as a loupe target.
// Every operation goes through the argent-cloud CLI.
type Target struct {
	lease  Lease
	runCLI func(ctx context.Context, extraEnv []string, args ...string) ([]byte, []byte, error)
	apiKey func() string
	trace  func(map[string]any)
	now    func() time.Time

	mu sync.Mutex
	// closed is set once the lease is released: no stream opens after that.
	closed bool
	// width and height are the simulator's pixel size, read from a screenshot.
	// The CLI takes tap and swipe coordinates as fractions of it.
	width, height int
}

var (
	_ target.Target        = (*Target)(nil)
	_ target.Describer     = (*Target)(nil)
	_ target.Actuator      = (*Target)(nil)
	_ target.ScreenSizer   = (*Target)(nil)
	_ target.Screenshotter = (*Target)(nil)
	_ target.AppInstaller  = (*Target)(nil)
	_ target.Launcher      = (*Target)(nil)
	_ target.URLOpener     = (*Target)(nil)
	_ target.Terminator    = (*Target)(nil)
)

// ID implements target.Target.
func (t *Target) ID() string { return ProviderID + ":" + t.lease.LeaseID }

// Kind implements target.Target.
func (t *Target) Kind() target.Kind { return target.KindCloud }

// Label implements target.Target.
func (t *Target) Label() string {
	return controlOnlyLabel(t.lease.Model)
}

// controlOnlyLabel names an Argent device for a picker. The suffix says up
// front that there is no live video, so nobody opens it expecting one.
func controlOnlyLabel(model string) string {
	if model != "" {
		return "Argent " + model + " (control only)"
	}
	return "Argent iOS (control only)"
}

// Lease returns a snapshot of the underlying Argent Cloud lease metadata.
func (t *Target) Lease() Lease { return t.lease }

// Describe implements target.Describer.
func (t *Target) Describe(_ context.Context) (target.Description, error) {
	return target.Description{
		Form:      inferForm(t.lease.Model, ""),
		OS:        "ios",
		OSVersion: t.lease.OSVersion,
		Transport: "cloud",
	}, nil
}

// ErrControlOnly is what Open answers. Argent Cloud streams a simulator's
// screen over MoQ (Media over QUIC on WebTransport) and loupe has no MoQ client,
// so an Argent target is control-only: it has no live video, and taps, swipes,
// screenshots and simctl actions still work through the CLI. Callers can test
// for it with errors.Is, or ask the target with ControlOnly.
var ErrControlOnly = errors.New("argent: control only: Argent Cloud streams over MoQ and loupe has no MoQ client, so there is no live video; taps, swipes, screenshots and app actions still work")

// ControlOnlyReason is the note an active Argent session carries.
const ControlOnlyReason = "Control only: no live video (Argent streams over MoQ)"

// ControlOnly reports that the target has no live video. It is the capability
// a viewer can check before offering to open a stream.
func (t *Target) ControlOnly() bool { return true }

// Open implements target.Target. It never opens a stream and makes no CLI call:
// the answer does not depend on the device, so it is the same typed error for
// every live target, and a released one says so instead.
func (t *Target) Open(_ context.Context, _ target.Options) (target.Stream, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return nil, errors.New("argent: device was released")
	}
	return nil, ErrControlOnly
}

// markClosed stops the target from opening anything once its lease is gone.
func (t *Target) markClosed() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}

func (t *Target) requireUDID() (string, error) {
	if !ValidUDID(t.lease.UDID) {
		return "", fmt.Errorf("argent: invalid simulator UDID %q", t.lease.UDID)
	}
	return t.lease.UDID, nil
}

func (t *Target) currentAPIKey() string {
	if t.apiKey != nil {
		return t.apiKey()
	}
	return ""
}

// ScreenSize implements target.ScreenSizer. The CLI reports no size, so it is
// read once from a screenshot's PNG header and kept.
func (t *Target) ScreenSize(ctx context.Context) (int, int, error) {
	t.mu.Lock()
	w, h := t.width, t.height
	t.mu.Unlock()
	if w > 0 && h > 0 {
		return w, h, nil
	}
	if _, err := t.Screenshot(ctx); err != nil {
		return 0, 0, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.width <= 0 || t.height <= 0 {
		return 0, 0, errors.New("argent screen size: empty dimensions")
	}
	return t.width, t.height, nil
}

// frac formats v/size as the fraction the CLI's input commands take: clamped
// to 0..1, fixed-point (never an exponent, never a leading minus that would
// read as a flag).
func frac(v, size int) string {
	f := float64(v) / float64(size)
	if f < 0 {
		f = 0
	}
	if f > 1 {
		f = 1
	}
	return strconv.FormatFloat(f, 'f', 5, 64)
}

// Tap implements target.Actuator via `input tap <udid> <x> <y>` with x and y
// as fractions of the screen.
func (t *Target) Tap(ctx context.Context, x, y int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	w, h, err := t.ScreenSize(ctx)
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil, "input", "tap", udid, frac(x, w), frac(y, h))
	if err != nil {
		return cliError("input tap", stderr, err, t.currentAPIKey())
	}
	return nil
}

// maxSwipeMS is the longest swipe the CLI accepts.
const maxSwipeMS = 10000

// Swipe implements target.Actuator via
// `input swipe <udid> <fx> <fy> <tx> <ty> --duration-ms <ms>`.
func (t *Target) Swipe(ctx context.Context, x1, y1, x2, y2, ms int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ms <= 0 {
		ms = 300
	}
	ms = min(ms, maxSwipeMS)
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	w, h, err := t.ScreenSize(ctx)
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil,
		"input", "swipe", udid,
		frac(x1, w), frac(y1, h), frac(x2, w), frac(y2, h),
		"--duration-ms", strconv.Itoa(ms),
	)
	if err != nil {
		return cliError("input swipe", stderr, err, t.currentAPIKey())
	}
	return nil
}

// unsupportedErr is an operation argent-cloud has no command for. It matches
// target.ErrNoControl, so callers that branch on a target that takes no such
// input treat it the same way.
type unsupportedErr string

func (e unsupportedErr) Error() string   { return string(e) }
func (unsupportedErr) Is(err error) bool { return err == target.ErrNoControl }

const (
	errNoText = unsupportedErr("argent: the argent-cloud CLI cannot type text; its input command has only tap, swipe, custom, pinch and rotate")
	errNoKey  = unsupportedErr("argent: the argent-cloud CLI cannot press keys; its input command has only tap, swipe, custom, pinch and rotate")
)

// TypeText implements target.Actuator. argent-cloud has no text input.
func (t *Target) TypeText(ctx context.Context, s string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	return errNoText
}

// PressKey implements target.Actuator. argent-cloud has no key input.
func (t *Target) PressKey(ctx context.Context, _ int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errNoKey
}

// Screenshot implements target.Screenshotter. The CLI handles the screenshot
// subcommand of `simctl io` itself, so it takes a local file path; "-" is not
// documented. The image is written to a temporary directory and read back.
func (t *Target) Screenshot(ctx context.Context) ([]byte, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "loupe-argent-")
	if err != nil {
		return nil, fmt.Errorf("argent screenshot: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "screen.png")
	_, stderr, err := t.runCLI(ctx, nil, "simctl", "io", udid, "screenshot", path)
	if err != nil {
		return nil, cliError("simctl io screenshot", stderr, err, t.currentAPIKey())
	}
	out, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("argent simctl io screenshot: no image written")
	}
	if !bytes.HasPrefix(out, target.PNGMagic) {
		return nil, fmt.Errorf("argent simctl io screenshot: output is not PNG (%d bytes)", len(out))
	}
	if cfg, err := png.DecodeConfig(bytes.NewReader(out)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		t.mu.Lock()
		t.width, t.height = cfg.Width, cfg.Height
		t.mu.Unlock()
	}
	return out, nil
}

// InstallApp implements target.AppInstaller via
// `argent-cloud simctl install <udid> <path>`.
func (t *Target) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	if !ValidPath(archive) {
		return nil, fmt.Errorf("argent simctl install: invalid archive path")
	}
	out, stderr, err := t.runCLI(ctx, nil, "simctl", "install", udid, archive)
	text := strings.TrimSpace(redactSecrets(string(out), t.currentAPIKey()))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("argent simctl install: %w", ctx.Err())
		}
		errOut := strings.TrimSpace(redactSecrets(string(stderr), t.currentAPIKey()))
		if errOut == "" {
			errOut = text
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || errOut != "" {
			return nil, &target.InstallError{
				Code:   "simctlInstall",
				Reason: firstUsefulLine(errOut),
				Output: errOut,
			}
		}
		return nil, cliError("simctl install", stderr, err, t.currentAPIKey())
	}
	var meta struct {
		BundleID string `json:"bundleId"`
		Bundle   string `json:"bundle_id"`
	}
	bundleID := ""
	if json.Unmarshal(out, &meta) == nil {
		if meta.BundleID != "" {
			bundleID = meta.BundleID
		} else {
			bundleID = meta.Bundle
		}
	}
	return &target.AppInstallResult{BundleID: bundleID, Output: text}, nil
}

// CheckLaunch implements target.Launcher.
func (t *Target) CheckLaunch(app, activity string) error {
	if !ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	if activity != "" {
		return fmt.Errorf("%w: an iOS app has no activity", target.ErrBadLaunchName)
	}
	return nil
}

// Launch implements target.Launcher via
// `argent-cloud simctl launch <udid> <bundleID>`.
func (t *Target) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	out, stderr, err := t.runCLI(ctx, nil, "simctl", "launch", udid, app)
	if err != nil {
		combined := strings.ToLower(string(stderr) + " " + string(out))
		if strings.Contains(combined, "not installed") ||
			strings.Contains(combined, "found nothing to launch") ||
			strings.Contains(combined, "fbsopenapplicationerrordomain") {
			return nil, fmt.Errorf("%w: %s", target.ErrAppNotInstalled, app)
		}
		return nil, cliError("simctl launch", stderr, err, t.currentAPIKey())
	}
	return &target.LaunchResult{PID: parseSimctlLaunchPID(string(out), app)}, nil
}

// CheckURL implements target.URLOpener.
func (t *Target) CheckURL(u string) error { return target.CheckURL(u) }

// OpenURL implements target.URLOpener via
// `argent-cloud simctl openurl <udid> <url>`.
func (t *Target) OpenURL(ctx context.Context, u string) (*target.LaunchResult, error) {
	if err := target.CheckURL(u); err != nil {
		return nil, err
	}
	udid, err := t.requireUDID()
	if err != nil {
		return nil, err
	}
	_, stderr, err := t.runCLI(ctx, nil, "simctl", "openurl", udid, u)
	if err != nil {
		var exitErr *exec.ExitError
		lower := strings.ToLower(string(stderr))
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 115) ||
			strings.Contains(lower, "lsapplicationworkspaceerrordomain") ||
			strings.Contains(lower, "no application") {
			return nil, fmt.Errorf("%w: %s", target.ErrNoURLHandler, target.RedactURL(u))
		}
		return nil, target.RedactErr(cliError("simctl openurl", stderr, err, t.currentAPIKey()), u)
	}
	return &target.LaunchResult{}, nil
}

// Terminate implements target.Terminator via
// `argent-cloud simctl terminate <udid> <bundleID>`.
func (t *Target) Terminate(ctx context.Context, app string) error {
	if !ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	udid, err := t.requireUDID()
	if err != nil {
		return err
	}
	_, stderr, err := t.runCLI(ctx, nil, "simctl", "terminate", udid, app)
	if err != nil {
		return cliError("simctl terminate", stderr, err, t.currentAPIKey())
	}
	return nil
}

// parseSimctlLaunchPID parses `<bundleID>: <pid>` printed by `simctl launch`.
func parseSimctlLaunchPID(out, app string) int {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, app+":"); ok {
			if pid, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && pid > 0 {
				return pid
			}
		}
		// Also accept JSON {"pid": 1234} if the CLI wraps simctl output.
		if strings.HasPrefix(line, "{") {
			var doc struct {
				PID int `json:"pid"`
			}
			if json.Unmarshal([]byte(line), &doc) == nil && doc.PID > 0 {
				return doc.PID
			}
		}
	}
	return 0
}

func firstUsefulLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "An error was encountered") && i+1 < len(lines) {
			return strings.TrimSpace(lines[i+1])
		}
	}
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
