package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestPhoneURLUsesTheCertificatesName(t *testing.T) {
	cert := &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"mac.example.ts.net"}}}
	ips := []string{"https://localhost:18456", "https://100.1.2.3:18456"}
	cases := []struct {
		name   string
		cert   *tls.Certificate
		useTLS bool
		token  string
		want   string
	}{
		{"cert name", cert, true, "abc", "https://mac.example.ts.net:18456/?token=abc"},
		{"no token", cert, true, "", "https://mac.example.ts.net:18456/"},
		{"local before localhost", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"macbook.local", "localhost"}}}, true, "abc", "https://macbook.local:18456/?token=abc"},
		{"skips localhost", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"localhost", "macbook.local"}}}, true, "abc", "https://macbook.local:18456/?token=abc"},
		{"skips wildcard and subdomain localhost", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"*.local", "foo.localhost", "macbook.local"}}}, true, "abc", "https://macbook.local:18456/?token=abc"},
		{"localhost only no ip", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"localhost"}}}, true, "abc", ""},
		{"localhost with loopback ip only", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}}}, true, "abc", ""},
		{"falls back to non-loopback ip", &tls.Certificate{Leaf: &x509.Certificate{DNSNames: []string{"localhost", "*.local"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.168.1.42")}}}, true, "abc", "https://192.168.1.42:18456/?token=abc"},
		{"falls back to non-loopback ipv6", &tls.Certificate{Leaf: &x509.Certificate{IPAddresses: []net.IP{net.ParseIP("::1"), net.ParseIP("fd00::1")}}}, true, "", "https://[fd00::1]:18456/"},
		// An IP would fail the certificate check on the phone, so nothing.
		{"cert without a name", &tls.Certificate{Leaf: &x509.Certificate{}}, true, "abc", ""},
		{"cert failed to load", nil, true, "abc", ""},
		{"plain http", nil, false, "abc", "https://100.1.2.3:18456/?token=abc"},
	}
	for _, c := range cases {
		if got := phoneURL(c.cert, c.useTLS, ":18456", c.token, ips); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if got := phoneURL(nil, false, ":18456", "", ips[:1]); got != "" {
		t.Errorf("localhost only: got %q, want nothing", got)
	}
}

func TestPhoneURLParsesNilLeaf(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "macbook.local"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost", "macbook.local"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	if cert.Leaf != nil {
		t.Fatal("expected nil Leaf")
	}
	got := phoneURL(cert, true, ":18456", "tok", nil)
	want := "https://macbook.local:18456/?token=tok"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestBannerQRFitsTheAgentLogTail(t *testing.T) {
	u := "https://my-mac.tailnet-0000.ts.net:18456/?token=" + strings.Repeat("f", 64)
	code, err := bannerQR(u)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(code, "\n"); lines > 30 {
		t.Errorf("QR is %d lines; make agent-log shows 40 in all", lines)
	}
	if strings.Contains(code, "\x1b") {
		t.Error("QR carries an escape sequence; loupe-run.log is plain text")
	}
}
