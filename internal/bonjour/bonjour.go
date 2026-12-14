// Package bonjour advertises _loupe._tcp on the local network while loupe is
// serving HTTPS on a non-loopback address.
package bonjour

import (
	"context"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	ServiceType = "_loupe._tcp"
	Domain      = "local"
	maxNameLen  = 63
	shortIDLen  = 16
)

// Options configures one Bonjour service registration.
type Options struct {
	// Port is the actual bound TCP port to advertise.
	Port int
	// HostID is clipshare.HostID (full hex SHA-256); the first 16 lowercase
	// hex characters are published as the TXT id= key.
	HostID string
	// Instance overrides the Bonjour instance name when non-empty.
	Instance string
	// LocalHost overrides the advisory TXT host=<name>.local value when non-empty.
	LocalHost string
	// Trace records registration start/exit/error events when non-nil.
	Trace func(map[string]any)
}

// ShouldAdvertise reports whether Bonjour advertisement is allowed. It fails
// closed: Bonjour runs only when enabled, TLS is active, and addr is not
// loopback-only.
func ShouldAdvertise(enabled, useTLS bool, addr string) bool {
	return enabled && useTLS && !IsLoopbackAddr(addr)
}

// IsLoopbackAddr reports whether addr binds only a loopback interface.
// An empty host (":18456") or unspecified IP ("0.0.0.0:18456", "[::]:18456")
// binds all interfaces and returns false.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ShortHostID returns the first 16 lowercase hex characters of hostID, or ""
// when hostID does not start with 16 hex characters.
func ShortHostID(hostID string) string {
	s := strings.ToLower(strings.TrimSpace(hostID))
	if len(s) < shortIDLen {
		return ""
	}
	s = s[:shortIDLen]
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

// TruncateUTF8Bytes shortens s to at most maxBytes UTF-8 bytes without
// splitting a multi-byte rune (RFC 6763 instance names are <= 63 bytes).
func TruncateUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := 0
	for i, r := range s {
		rl := utf8.RuneLen(r)
		if i+rl > maxBytes {
			break
		}
		n = i + rl
	}
	return strings.TrimSpace(s[:n])
}

// FormatLocalHost normalizes a local hostname to an RFC 1123 lowercase ASCII
// label with a ".local" suffix, or "" when no valid characters remain.
func FormatLocalHost(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".")
	if strings.HasSuffix(strings.ToLower(s), ".local") {
		s = s[:len(s)-len(".local")]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
		case r == '_' || r == ' ' || r == '.':
			b.WriteByte('-')
		}
	}
	label := strings.Trim(b.String(), "-")
	if len(label) > maxNameLen {
		label = strings.TrimRight(label[:maxNameLen], "-")
	}
	if label == "" {
		return ""
	}
	return label + ".local"
}

// BuildArgs returns the argument list for `dns-sd -R`. TXT records carry only
// schema version v=1, optional 16-hex host id=, and optional .local host=.
func BuildArgs(instance string, port int, hostID, localHost string) []string {
	name := TruncateUTF8Bytes(instance, maxNameLen)
	if name == "" {
		name = "loupe"
	}
	args := []string{"-R", name, ServiceType, Domain, strconv.Itoa(port), "v=1"}
	if id := ShortHostID(hostID); id != "" {
		args = append(args, "id="+id)
	}
	if host := FormatLocalHost(localHost); host != "" {
		args = append(args, "host="+host)
	}
	return args
}

// Registration is a running Bonjour advertisement.
type Registration struct {
	stop func()
	done <-chan struct{}
}

// Stop terminates the advertisement and waits for its child process to exit.
func (r *Registration) Stop() {
	if r != nil && r.stop != nil {
		r.stop()
	}
}

// Done is closed once the advertisement and any child process have exited.
func (r *Registration) Done() <-chan struct{} {
	if r == nil || r.done == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return r.done
}

// Start begins advertising _loupe._tcp until ctx is cancelled or Stop is called.
func Start(ctx context.Context, opts Options) (*Registration, error) {
	if opts.Port <= 0 {
		ch := make(chan struct{})
		close(ch)
		return &Registration{done: ch}, nil
	}
	return startPlatform(ctx, opts)
}
