package cloud

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// ---- Child process environment ----

var childEnvKeys = map[string]bool{
	"PATH": true, "HOME": true, "TMPDIR": true, "LANG": true, "USER": true, "LOGNAME": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true, "all_proxy": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	// Windows needs these to start most programs at all.
	"SystemRoot": true, "SYSTEMROOT": true, "USERPROFILE": true, "APPDATA": true,
	"LOCALAPPDATA": true, "TEMP": true, "TMP": true, "ComSpec": true, "PATHEXT": true,
}

// ChildEnv builds a minimal environment for a provider CLI: PATH, HOME,
// TMPDIR, locale and proxy settings from loupe's own environment, the
// variables whose names start with one of prefixes (that provider's own
// settings), and extra KEY=VALUE entries, which win. Other providers'
// credentials and unrelated secrets in loupe's environment are not passed.
func ChildEnv(prefixes []string, extra ...string) []string {
	return childEnv(os.Environ(), prefixes, extra...)
}

func childEnv(base []string, prefixes []string, extra ...string) []string {
	override := map[string]bool{}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			override[k] = true
		}
	}
	out := make([]string, 0, 16+len(extra))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || override[k] {
			continue
		}
		keep := childEnvKeys[k] || strings.HasPrefix(k, "LC_")
		for _, p := range prefixes {
			if p != "" && strings.HasPrefix(k, p) {
				keep = true
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return append(out, extra...)
}

// ---- Outbound credentialed connections ----

// OriginPolicy names the hosts a provider's credentials may be sent to.
// A host matches when it equals a suffix or ends with "." + suffix.
type OriginPolicy struct {
	Suffixes []string
	// AllowLoopback admits http/ws to 127.0.0.1, ::1 and localhost. Tests
	// set it; production code never does.
	AllowLoopback bool
}

// Check returns an ErrBadRequest error unless raw is https/wss to an
// approved host, or (with AllowLoopback) http/ws to a loopback host.
func (p OriginPolicy) Check(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: refusing to send credentials to an unparsable URL", ErrBadRequest)
	}
	return p.checkURL(u)
}

func (p OriginPolicy) checkURL(u *url.URL) error {
	host := strings.ToLower(u.Hostname())
	switch u.Scheme {
	case "https", "wss":
		if p.hostAllowed(host) || (p.AllowLoopback && isLoopbackHost(host)) {
			return nil
		}
	case "http", "ws":
		if p.AllowLoopback && isLoopbackHost(host) {
			return nil
		}
	}
	return fmt.Errorf("%w: refusing to send credentials to %s://%s: not an approved provider origin", ErrBadRequest, u.Scheme, host)
}

func (p OriginPolicy) hostAllowed(host string) bool {
	for _, s := range p.Suffixes {
		s = strings.ToLower(s)
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// SafeHTTPClient returns a client with TLS verification on (Go's default)
// that refuses any redirect that changes host, downgrades the scheme, or
// leaves the policy.
func (p OriginPolicy) SafeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: p.CheckRedirect}
}

// CheckRedirect is an http.Client.CheckRedirect for credentialed clients.
func (p OriginPolicy) CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	prev := via[len(via)-1].URL
	if !strings.EqualFold(req.URL.Hostname(), prev.Hostname()) {
		return fmt.Errorf("refusing redirect to a different host")
	}
	if secureScheme(prev.Scheme) && !secureScheme(req.URL.Scheme) {
		return fmt.Errorf("refusing redirect from %s to %s", prev.Scheme, req.URL.Scheme)
	}
	return p.checkURL(req.URL)
}

func secureScheme(s string) bool { return s == "https" || s == "wss" }

// ---- Diagnostics ----

const maxDiagLen = 240

var (
	authHeaderRE = lazyregexp.New(`(?i)(authorization|proxy-authorization|x-api-key|api[-_]?key|access[-_]?key|token|password|secret)(["']?\s*[:=]\s*["']?)(bearer\s+|basic\s+|token\s+|digest\s+)?[^\s"',;&]+`)
	bearerRE     = lazyregexp.New(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
)

// Sanitize returns s clipped to a bounded length with control characters
// replaced, every non-empty secret redacted (also in its base64 and
// user:key Basic-auth forms), and Authorization or token-like header text
// masked. Use it on anything from a CLI or an upstream body before it
// reaches an error, state file, trace or HTTP response.
func Sanitize(s string, secrets ...string) string {
	s = redactSecretsIn(s, secrets...)
	s = authHeaderRE.ReplaceAllString(s, "$1$2[redacted]")
	s = bearerRE.ReplaceAllString(s, "$1 [redacted]")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > maxDiagLen {
		cut := maxDiagLen
		for cut > 0 && (s[cut]&0xC0) == 0x80 {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// SanitizeCreds is Sanitize with every secret in c, including the
// base64 of username:accessKey that Basic auth sends.
func SanitizeCreds(s string, c Credentials) string {
	return Sanitize(s, c.APIKey, c.AccessKey, basicPair(c.Username, c.AccessKey))
}

func basicPair(user, key string) string {
	if user == "" || key == "" {
		return ""
	}
	return user + ":" + key
}

func redactSecretsIn(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) < 4 {
			continue
		}
		for _, form := range []string{
			sec,
			url.QueryEscape(sec),
			base64.StdEncoding.EncodeToString([]byte(sec)),
			base64.RawStdEncoding.EncodeToString([]byte(sec)),
			base64.URLEncoding.EncodeToString([]byte(sec)),
		} {
			if form != "" {
				s = strings.ReplaceAll(s, form, "[redacted]")
			}
		}
	}
	return s
}

// SanitizeErr replaces err's text with Sanitize(err.Error()) while keeping
// errors.Is and errors.As matches (sentinels, StatusError codes) on the
// original chain. Only Error() is ever shown.
func SanitizeErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	return &sanitizedErr{msg: Sanitize(err.Error(), secrets...), orig: err}
}

type sanitizedErr struct {
	msg  string
	orig error
}

func (e *sanitizedErr) Error() string { return e.msg }
func (e *sanitizedErr) Unwrap() error { return e.orig }
