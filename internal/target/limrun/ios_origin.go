package limrun

import (
	"fmt"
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

// socketURLFrom is a Limrun WebSocket URL with its scheme moved to wss (ws for
// plain http, used by tests) and its query and fragment dropped, so the
// credential is added by the dialer and never read from a stored URL. Empty
// when u is not an http(s)/ws(s) URL with a host.
func socketURLFrom(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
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
	return u.String()
}

// instanceOrigin builds the policy the control token is dialed under. The
// token goes only to a host that is both a Limrun vendor host (streamOrigins:
// limrun.com, .app, .net, .dev and their subdomains) and the instance's own
// apiUrl host: the policy it returns names exactly that host, so a redirect
// to a sibling is refused too.
//
// The apiUrl comes from the CLI's JSON for the instance, which is data from
// the network, so it cannot widen the set of hosts the token may reach: a
// foreign public name, an IP literal, userinfo, or plain http/ws (loopback
// only when streamOrigins allows it, which only tests set) is refused here,
// before anything is dialed. A real apiUrl host outside those suffixes has
// not been observed (no account was available); it fails closed and the
// suffix list is the place to extend.
func instanceOrigin(endpoint string) (cloud.OriginPolicy, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return cloud.OriginPolicy{}, fmt.Errorf("%w: unparsable iOS control endpoint", cloud.ErrBadRequest)
	}
	pol := cloud.OriginPolicy{AllowLoopback: streamOrigins.AllowLoopback}
	if u.User != nil {
		return pol, fmt.Errorf("%w: iOS control endpoint carries userinfo", cloud.ErrBadRequest)
	}
	// The vendor allowlist: https/wss to a Limrun host, or loopback in tests.
	if err := streamOrigins.Check(endpoint); err != nil {
		return pol, err
	}
	pol.Suffixes = []string{strings.ToLower(u.Hostname())}
	return pol, pol.Check(endpoint)
}
