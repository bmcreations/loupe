package main

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/url"
	"strings"

	qrcode "github.com/skip2/go-qrcode"
)

// phoneURL is the one link a phone can open: its host is a name the TLS
// certificate covers, because the banner's other links are localhost and
// interface IPs, and a phone that scans an IP gets a certificate error.
// Without TLS any reachable address will do, so it falls back to the first
// advertised one that is not localhost. It returns "" when nothing fits,
// and the banner then prints no code rather than a wrong one.
func phoneURL(cert *tls.Certificate, useTLS bool, addr, token string, advertised []string) string {
	port := addr
	if _, p, err := net.SplitHostPort(addr); err == nil {
		port = p
	} else if i := strings.LastIndex(addr, ":"); i >= 0 {
		port = addr[i+1:]
	}
	var u string
	switch {
	case useTLS:
		host := certReachableHost(cert, advertised)
		if host == "" {
			return ""
		}
		u = "https://" + net.JoinHostPort(host, port) + "/"
	default:
		for _, a := range advertised {
			if !strings.Contains(a, "://localhost:") {
				u = a + "/"
				break
			}
		}
		if u == "" {
			return ""
		}
	}
	if token != "" {
		u += "?token=" + url.QueryEscape(token)
	}
	return u
}

// certReachableHost picks the first reachable host from cert's leaf SANs: the
// first non-loopback, non-wildcard DNSName, falling back to the first
// currently advertised non-loopback, non-unspecified IP covered by
// leaf.IPAddresses. It parses cert.Certificate[0] if cert.Leaf is nil.
func certReachableHost(cert *tls.Certificate, advertised []string) string {
	if cert == nil {
		return ""
	}
	leaf := cert.Leaf
	if leaf == nil && len(cert.Certificate) > 0 {
		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return ""
		}
		leaf = parsed
	}
	if leaf == nil {
		return ""
	}
	for _, name := range leaf.DNSNames {
		if isReachableDNSName(name) {
			return name
		}
	}
	for _, raw := range advertised {
		parsed, err := url.Parse(raw)
		if err != nil {
			continue
		}
		ip := net.ParseIP(parsed.Hostname())
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		for _, sanIP := range leaf.IPAddresses {
			if sanIP != nil && sanIP.Equal(ip) {
				return ip.String()
			}
		}
	}
	return ""
}

func isReachableDNSName(name string) bool {
	if name == "" || strings.HasPrefix(name, "*.") {
		return false
	}
	lower := strings.TrimSuffix(strings.ToLower(name), ".")
	if lower == "" || lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return false
	}
	return true
}

// bannerQR draws u as a QR code in half blocks, two modules to a line, so a
// version 6 code with its quiet zone is about 25 lines and stays inside
// `make agent-log`'s 40. ECC L keeps the version, and so the module count,
// as low as the URL allows. Plain Unicode only: loupe-run.log is read as text.
func bannerQR(u string) (string, error) {
	q, err := qrcode.New(u, qrcode.Low)
	if err != nil {
		return "", err
	}
	return q.ToSmallString(false), nil
}
