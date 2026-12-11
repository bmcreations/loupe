package quicdial

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

const alpn = "quicdial-test"

func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func listen(t *testing.T, addr string) (*quic.Listener, *x509.CertPool) {
	t.Helper()
	cert, pool := testCert(t)
	ln, err := quic.ListenAddr(addr, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}}, nil)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept(context.Background())
			if err != nil {
				return
			}
			go func() { <-c.Context().Done() }()
		}
	}()
	return ln, pool
}

func insecure() *tls.Config { return &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpn}} }

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestIPv4ServerIsDialledFromAnIPv4Socket(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	c, err := DialAddr(ctx5(t), ln.Addr().String(), insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	t.Logf("DialAddr local %v", c.LocalAddr())
	if c.LocalAddr().(*net.UDPAddr).IP.To4() == nil {
		t.Fatalf("local %v is not IPv4", c.LocalAddr())
	}
}

func TestHostNameIsVerifiedAsTheServerName(t *testing.T) {
	ln, pool := listen(t, "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	c, err := DialAddr(ctx5(t), net.JoinHostPort("localhost", port), &tls.Config{RootCAs: pool, NextProtos: []string{alpn}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if got := c.ConnectionState().TLS.ServerName; got != "localhost" {
		t.Fatalf("ServerName %q", got)
	}
	if c.LocalAddr().(*net.UDPAddr).IP.To4() == nil {
		t.Fatalf("local %v is not IPv4", c.LocalAddr())
	}
	// control: without the name the same dial fails verification
	pc, _ := net.ListenUDP("udp4", nil)
	raddr, _ := net.ResolveUDPAddr("udp", net.JoinHostPort("localhost", port))
	if c2, err := dialOn(ctx5(t), pc, raddr, &tls.Config{RootCAs: pool, NextProtos: []string{alpn}}, nil); err == nil {
		c2.CloseWithError(0, "")
		t.Fatal("dial without the host name verified")
	} else {
		t.Logf("control: %v", err)
	}
}

func closed(pc *net.UDPConn) bool {
	return errors.Is(pc.SetReadDeadline(time.Time{}), net.ErrClosed)
}

func TestSocketIsClosedWhenTheConnectionCloses(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	c, err := dialOn(ctx5(t), pc, ln.Addr().(*net.UDPAddr), insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if closed(pc) {
		t.Fatal("socket closed while the connection is open")
	}
	c.CloseWithError(0, "")
	deadline := time.Now().Add(5 * time.Second)
	for !closed(pc) {
		if time.Now().After(deadline) {
			t.Fatal("socket still open 5s after the connection closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	re, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
	if err != nil {
		t.Logf("rebind (informational): %v", err)
	} else {
		re.Close()
	}
}

func TestSocketIsClosedWhenTheDialFails(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := dialOn(ctx5(t), pc, ln.Addr().(*net.UDPAddr), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"not-" + alpn}}, nil)
	if err == nil {
		c.CloseWithError(0, "")
		t.Fatal("dial with the wrong ALPN succeeded")
	}
	if !closed(pc) {
		t.Fatal("socket left open after a failed dial")
	}
}

func TestIPv6ServerStillConnects(t *testing.T) {
	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	probe.Close()
	ln, _ := listen(t, "[::1]:0")
	c, err := DialAddr(ctx5(t), ln.Addr().String(), insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	t.Logf("v6 local %v", c.LocalAddr())
}

func TestTLSConfigNamesTheServer(t *testing.T) {
	empty := &tls.Config{NextProtos: []string{"h3"}}
	got := tlsConfig("localhost:443", empty)
	if got.ServerName != "localhost" || empty.ServerName != "" {
		t.Fatalf("got %q, caller %q", got.ServerName, empty.ServerName)
	}
	if len(got.NextProtos) != 1 || got.NextProtos[0] != "h3" {
		t.Fatalf("NextProtos %v", got.NextProtos)
	}
	if got := tlsConfig("[::1]:443", empty); got.ServerName != "::1" {
		t.Fatalf("v6 %q", got.ServerName)
	}
	preset := &tls.Config{ServerName: "loupe.example"}
	if got := tlsConfig("localhost:443", preset); got != preset {
		t.Fatal("preset config was cloned or changed")
	}
}

func TestSocketOutlivesTheDialContext(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c, err := dialOn(ctx, pc, ln.Addr().(*net.UDPAddr), insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	cancel()
	time.Sleep(100 * time.Millisecond)
	if closed(pc) {
		t.Fatal("socket closed when the dial context ended")
	}
	s, err := c.OpenStreamSync(ctx5(t))
	if err != nil {
		t.Fatalf("connection unusable after the dial context ended: %v", err)
	}
	if _, err := s.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
}
