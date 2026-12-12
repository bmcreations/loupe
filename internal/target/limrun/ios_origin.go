package limrun

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/bmcreations/loupe/internal/cloud"
)

// signalingURLFrom is the iOS control socket for an instance: status.apiUrl
// with its scheme moved to wss (ws for http) and "/signaling" appended, as the
// Limrun SDK builds it. The token is not part of the URL here; DialWSConn adds
// it as the `token` query parameter. Empty when apiURL is empty or unusable.
func signalingURLFrom(apiURL string) string {
	u, err := url.Parse(strings.TrimSpace(apiURL))
	if err != nil || u.Host == "" {
		return ""
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return ""
	}
	u.RawQuery, u.Fragment = "", ""
	return u.JoinPath("signaling").String()
}

// notPublicSuffixes are name endings that never belong to Limrun's cloud, so
// an apiUrl pointing at one is refused before the control token goes anywhere.
var notPublicSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home.arpa", ".corp", ".intranet"}

// instanceOrigin builds the policy the control token is dialed under: exactly
// the host of this instance's own apiUrl, nothing wider.
//
// The host comes from the CLI's own JSON for the instance (status.apiUrl) and
// is not a fixed Limrun suffix because the real apiUrl hosts have not been
// observed from a live account. What it must be is a public DNS name over
// TLS: no userinfo, no IP literal, one label is not enough, and none of the
// private-network endings. Loopback is admitted only when streamOrigins allows
// it, which only tests set.
func instanceOrigin(endpoint string) (cloud.OriginPolicy, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return cloud.OriginPolicy{}, fmt.Errorf("%w: unparsable iOS control endpoint", cloud.ErrBadRequest)
	}
	host := strings.ToLower(u.Hostname())
	pol := cloud.OriginPolicy{AllowLoopback: streamOrigins.AllowLoopback}
	if u.User != nil {
		return pol, fmt.Errorf("%w: iOS control endpoint carries userinfo", cloud.ErrBadRequest)
	}
	if streamOrigins.AllowLoopback && isLoopback(host) {
		pol.Suffixes = []string{host}
		return pol, pol.Check(endpoint)
	}
	switch {
	case host == "" || net.ParseIP(host) != nil:
		return pol, fmt.Errorf("%w: iOS control endpoint host is not a DNS name", cloud.ErrBadRequest)
	case !strings.Contains(host, "."):
		return pol, fmt.Errorf("%w: iOS control endpoint host %q is a single label", cloud.ErrBadRequest, host)
	}
	for _, s := range notPublicSuffixes {
		if strings.HasSuffix(host, s) {
			return pol, fmt.Errorf("%w: iOS control endpoint host %q is not a public name", cloud.ErrBadRequest, host)
		}
	}
	pol.Suffixes = []string{host}
	// Check enforces https/wss.
	return pol, pol.Check(endpoint)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
