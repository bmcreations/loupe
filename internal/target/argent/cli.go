// Package argent implements the Camp 2 custom cloud device provider for
// Software Mansion's Argent Cloud, driven through its `argent-cloud` CLI
// (also installed as `sim-remote`). It exposes a leased remote iOS simulator
// as a loupe target with screenshots, taps, swipes and simctl actions.
//
// An Argent target is control-only. The CLI streams video over MoQ, which loupe
// has no client for, so Open answers ErrControlOnly and ControlOnly reports it.
// It also has no text or key input and no accessibility dump: those surfaces
// answer with a clear error instead of a guessed command. See docs in the repo for the contract
// this package was written against (argent-cloud 1.8.0 --help).
package argent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

const (
	// ProviderID is the stable cloud registry identifier for Argent Cloud.
	ProviderID = "argent"

	// EnvAPIKey is the environment variable carrying the Argent Cloud API key.
	// It is always passed to subprocesses via Cmd.Env, never argv.
	EnvAPIKey = "ARGENT_CLOUD_API_KEY"

	// EnvAPIKeyLegacy and EnvAPIKeyRouter are the sim-remote and sim-router
	// names for the same key. They are read when EnvAPIKey is unset and set
	// alongside it for `login`, so an inherited value of either cannot outrank
	// the key loupe resolved.
	EnvAPIKeyLegacy = "SIM_REMOTE_API_KEY"
	EnvAPIKeyRouter = "SIM_ROUTER_API_KEY"
)

// envPrefixes are the variable families the CLI reads: ARGENT_CLOUD_URL and
// ARGENT_CLOUD_API_KEY, plus the SIM_REMOTE_* and SIM_ROUTER_* names it still
// accepts (SIM_ROUTER_URL points it at another router).
var envPrefixes = []string{"ARGENT_", "SIM_REMOTE_", "SIM_ROUTER_"}

// keyEnvNames are the variables that carry the API key.
var keyEnvNames = []string{EnvAPIKey, EnvAPIKeyLegacy, EnvAPIKeyRouter}

// RunCLIFunc executes the argent (or sim-remote) CLI binary with extra
// environment variables (such as ARGENT_CLOUD_API_KEY) and arguments.
type RunCLIFunc func(ctx context.Context, bin string, env []string, args ...string) (stdout, stderr []byte, err error)

// cliNames lists the binaries that front Argent Cloud, most specific first:
// argent-cloud, then sim-remote, the name it was released under before.
// The generic `argent` binary is a different tool and is never used.
var cliNames = []string{"argent-cloud", "sim-remote"}

// FindCLI locates the Argent Cloud CLI binary. It checks override first,
// then PATH for each of cliNames in order, then the usual install
// directories that launchd's minimal PATH does not include. Returns "" if no
// binary is found.
func FindCLI(override string) string {
	var cands []string
	if override != "" {
		cands = append(cands, override)
	}
	for _, name := range cliNames {
		if p, err := exec.LookPath(name); err == nil {
			cands = append(cands, p)
		}
	}
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, ".argent", "bin"),
			filepath.Join(home, ".local", "bin"),
		)
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	for _, name := range cliNames {
		for _, d := range dirs {
			cands = append(cands, filepath.Join(d, name))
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

func defaultRunCLI(ctx context.Context, bin string, extraEnv []string, args ...string) ([]byte, []byte, error) {
	if bin == "" {
		return nil, nil, cloud.ErrNotInstalled
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	env := append([]string{"NO_COLOR=1"}, extraEnv...)
	// A minimal environment: PATH, HOME, proxies and the CLI's own variable
	// families only, so no other provider's secrets reach it.
	cmd.Env = mergeEnv(cloud.ChildEnv(envPrefixes), env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// mergeEnv overlays overrides onto base, replacing any existing variable with
// the same key so a caller-supplied ARGENT_CLOUD_API_KEY takes precedence over
// an inherited environment value.
func mergeEnv(base, overrides []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys[k] = struct{}{}
		}
	}
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, drop := overrideKeys[k]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}

func envCreds() cloud.Credentials {
	for _, name := range keyEnvNames {
		if key := strings.TrimSpace(os.Getenv(name)); key != "" {
			return cloud.Credentials{APIKey: key}
		}
	}
	return cloud.Credentials{}
}

// Input validators. Every identifier or user-supplied parameter reaching the
// argent CLI passes one of these checks first.
var (
	udidRE      = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	leaseIDRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	bundleIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,254}$`)
	modelRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._()+/-]{0,127}$`)
	osVersionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$`)
	bearerRE    = regexp.MustCompile(`(?i)\bBearer\s+\S+`)
	envKeyRE    = regexp.MustCompile(`(ARGENT_CLOUD_API_KEY|SIM_REMOTE_API_KEY|SIM_ROUTER_API_KEY|ARGENT_CLOUD_ID_TOKEN)=\S+`)
	rawURLRE    = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+`)
)

// ValidUDID reports whether s is a canonical CoreSimulator UUID.
func ValidUDID(s string) bool {
	return udidRE.MatchString(s)
}

// ValidLeaseID reports whether s is a safe Argent Cloud lease identifier.
func ValidLeaseID(s string) bool {
	return leaseIDRE.MatchString(s) && !strings.Contains(s, "..")
}

// ValidBundleID reports whether s is a valid Apple bundle identifier.
func ValidBundleID(s string) bool {
	return bundleIDRE.MatchString(s) && !strings.Contains(s, "..")
}

// ValidPath reports whether p is a safe host file path to pass to simctl
// install: non-empty, valid UTF-8, no control characters, and never starting
// with "-" so it cannot be interpreted as a CLI flag.
func ValidPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.HasPrefix(p, "-") || !utf8.ValidString(p) {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ValidModel reports whether s is a safe device model selector.
func ValidModel(s string) bool {
	return modelRE.MatchString(s) && !strings.Contains(s, "..")
}

// ValidOSVersion reports whether s is a safe iOS version selector.
func ValidOSVersion(s string) bool {
	return osVersionRE.MatchString(s)
}

// ValidAPIKey reports whether key is a syntactically valid API key: non-empty,
// bounded length, printable non-whitespace ASCII.
func ValidAPIKey(key string) bool {
	if key == "" || len(key) > 512 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// redactSecrets scrubs API keys, bearer tokens, env assignments, and raw URLs
// (which may carry query tokens) from error text before it can reach API
// responses or traces.
func redactSecrets(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	msg = envKeyRE.ReplaceAllString(msg, "$1=<redacted>")
	msg = bearerRE.ReplaceAllString(msg, "Bearer <redacted>")
	msg = rawURLRE.ReplaceAllStringFunc(msg, func(u string) string {
		return target.RedactURL(u)
	})
	return msg
}

func cliError(verb string, stderr []byte, err error, secrets ...string) error {
	msg := strings.TrimSpace(string(stderr))
	if msg != "" {
		// Take the last non-empty line, or the whole stderr if short.
		lines := strings.Split(msg, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" {
				msg = l
				break
			}
		}
		msg = cloud.Sanitize(redactSecrets(msg, secrets...), secrets...)
		return fmt.Errorf("argent %s: %s", verb, msg)
	}
	if err == nil {
		return fmt.Errorf("argent %s: unknown error", verb)
	}
	clean := cloud.Sanitize(redactSecrets(err.Error(), secrets...), secrets...)
	if clean != err.Error() {
		return fmt.Errorf("argent %s: %s", verb, clean)
	}
	return fmt.Errorf("argent %s: %w", verb, err)
}

func looksLikeAuthError(stderr []byte, err error) bool {
	var b strings.Builder
	b.Write(stderr)
	if err != nil {
		b.WriteByte(' ')
		b.WriteString(err.Error())
	}
	s := strings.ToLower(b.String())
	for _, needle := range []string{
		"unauthorized",
		"not signed in",
		"not logged in",
		"log in",
		"login required",
		"not authenticated",
		"authentication required",
		"missing api key",
		"invalid api key",
		"argent_cloud_api_key",
		"401",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// simulator is one entry of the remote machine's `simctl list devices -j`.
type simulator struct {
	UDID       string
	Name       string
	State      string
	OSVersion  string
	DeviceType string
}

// parseSimulators parses `simctl list devices -j` into the available iOS
// simulators on the leased machine, in a stable order.
func parseSimulators(raw []byte) ([]simulator, error) {
	var doc struct {
		Devices map[string][]struct {
			UDID         string `json:"udid"`
			Name         string `json:"name"`
			State        string `json:"state"`
			IsAvailable  *bool  `json:"isAvailable"`
			Availability string `json:"availability"`
			DeviceType   string `json:"deviceTypeIdentifier"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse simctl devices: %w", err)
	}
	if doc.Devices == nil {
		return nil, errors.New("parse simctl devices: missing devices map")
	}
	var out []simulator
	for runtime, devs := range doc.Devices {
		version, ok := parseIOSRuntimeVersion(runtime)
		if !ok {
			continue
		}
		for _, d := range devs {
			if d.IsAvailable != nil && !*d.IsAvailable {
				continue
			}
			if strings.Contains(strings.ToLower(d.Availability), "unavailable") {
				continue
			}
			name := strings.TrimSpace(d.Name)
			if name == "" || !ValidUDID(d.UDID) {
				continue
			}
			out = append(out, simulator{UDID: d.UDID, Name: name, State: d.State, OSVersion: version, DeviceType: d.DeviceType})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OSVersion != out[j].OSVersion {
			return out[i].OSVersion > out[j].OSVersion
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].UDID < out[j].UDID
	})
	return out, nil
}

// pickSimulator chooses the simulator on the leased machine that matches the
// request. acquire takes no selectors, so model, OS and UDID are matched here,
// after the lease. With no selector a booted simulator wins, then an iPhone.
func pickSimulator(sims []simulator, model, osVersion, udid string) (simulator, error) {
	osWant := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(osVersion), "iOS"))
	var match []simulator
	for _, s := range sims {
		if udid != "" && !strings.EqualFold(s.UDID, udid) {
			continue
		}
		if model != "" && !strings.EqualFold(s.Name, model) {
			continue
		}
		if osWant != "" && s.OSVersion != osWant && !strings.HasPrefix(s.OSVersion, osWant+".") {
			continue
		}
		match = append(match, s)
	}
	if len(match) == 0 {
		return simulator{}, errors.New("no simulator on the leased machine matches the requested model, OS version or UDID")
	}
	rank := func(s simulator) int {
		r := 0
		if s.State == "Booted" {
			r += 2
		}
		if inferForm(s.Name, s.DeviceType) == "phone" {
			r++
		}
		return r
	}
	best := match[0]
	for _, s := range match[1:] {
		if rank(s) > rank(best) {
			best = s
		}
	}
	return best, nil
}

// parseIOSRuntimeVersion extracts an iOS version from either a CoreSimulator
// identifier ("com.apple.CoreSimulator.SimRuntime.iOS-18-2") or a display name
// ("iOS 18.2"). Non-iOS runtimes (watchOS, tvOS, visionOS) return ok=false.
func parseIOSRuntimeVersion(runtime string) (string, bool) {
	const corePrefix = "com.apple.CoreSimulator.SimRuntime.iOS-"
	if strings.HasPrefix(runtime, corePrefix) {
		suffix := strings.TrimPrefix(runtime, corePrefix)
		parts := strings.Split(suffix, "-")
		n := 0
		for n < len(parts) && allDigits(parts[n]) {
			n++
		}
		if n == 0 {
			return strings.ReplaceAll(suffix, "-", "."), true
		}
		return strings.Join(parts[:n], "."), true
	}
	if strings.HasPrefix(runtime, "iOS ") {
		v := strings.TrimSpace(strings.TrimPrefix(runtime, "iOS "))
		if v != "" {
			return v, true
		}
	}
	return "", false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func inferForm(model, deviceType string) string {
	if strings.Contains(deviceType, ".iPad") || strings.Contains(strings.ToLower(model), "ipad") {
		return "tablet"
	}
	return "phone"
}
