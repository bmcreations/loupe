// Package quicdial dials QUIC servers. Every QUIC client in this repo dials
// through DialAddr.
package quicdial

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/quic-go/quic-go"
)

// attemptDelay is how long an address has to answer before the next one is
// tried beside it. One that fails sooner is not waited for.
const attemptDelay = 250 * time.Millisecond

// DialAddr is quic.DialAddr with two differences.
//
// It tries every address the host name has, IPv4 first, and returns the first
// connection to complete its handshake. quic.DialAddr picks one address and
// fails with it, and a Mac cabled to another Mac has several, not all of which
// need be reachable.
//
// It dials from a socket of the address's own family. quic.DialAddr binds a
// dual-stack wildcard socket, and macOS will give that socket a port number a
// 127.0.0.1 socket already holds; the kernel then delivers the server's replies
// to the other socket and the handshake times out.
//
// The signature is quic.DialAddr's, so it also fits http3.Transport.Dial and
// webtransport.Transport.DialAddr.
func DialAddr(ctx context.Context, hostport string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	host, service, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return quic.DialAddr(ctx, hostport, tlsCfg, cfg)
	}
	port, err := net.DefaultResolver.LookupPort(ctx, "udp", service)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	return dialAny(ctx, host, order(ips, uint16(port)), tlsConfig(hostport, tlsCfg), cfg)
}

// order returns ips on port in the order to try them: IPv4 then IPv6, each as
// the resolver sorted them, without repeats.
func order(ips []netip.Addr, port uint16) []netip.AddrPort {
	var v4, v6 []netip.AddrPort
	seen := make(map[netip.Addr]bool, len(ips))
	for _, ip := range ips {
		ip = ip.Unmap()
		if seen[ip] {
			continue
		}
		seen[ip] = true
		if ip.Is4() {
			v4 = append(v4, netip.AddrPortFrom(ip, port))
		} else {
			v6 = append(v6, netip.AddrPortFrom(ip, port))
		}
	}
	return append(v4, v6...)
}

// dialAny dials addrs in order and returns the first connection made. The next
// address starts when one fails or attemptDelay passes, whichever is first.
func dialAny(ctx context.Context, host string, addrs []netip.AddrPort, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	if len(addrs) == 1 {
		return dialOne(ctx, addrs[0], tlsCfg, cfg)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		i    int
		conn *quic.Conn
		err  error
	}
	results := make(chan result)
	errs := make([]error, len(addrs))
	started, pending := 0, 0
	delay := time.NewTimer(attemptDelay)
	defer delay.Stop()
	start := func() {
		if started == len(addrs) || ctx.Err() != nil {
			return
		}
		i := started
		started++
		pending++
		delay.Reset(attemptDelay)
		go func() {
			conn, err := dialOne(ctx, addrs[i], tlsCfg, cfg)
			results <- result{i, conn, err}
		}()
	}
	for start(); pending > 0; {
		select {
		case <-delay.C:
			start()
		case r := <-results:
			pending--
			if r.err == nil {
				// The others are cancelled on return. One that had
				// already connected is closed here instead of leaking.
				go func(n int) {
					for ; n > 0; n-- {
						if late := <-results; late.conn != nil {
							_ = late.conn.CloseWithError(0, "")
						}
					}
				}(pending)
				return r.conn, nil
			}
			errs[r.i] = r.err
			start()
		}
	}
	return nil, &addrsError{host: host, addrs: addrs[:started], errs: errs[:started]}
}

func dialOne(ctx context.Context, addr netip.AddrPort, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	network := "udp6"
	if addr.Addr().Is4() {
		network = "udp4"
	}
	pc, err := net.ListenUDP(network, nil)
	if err != nil {
		return nil, err
	}
	return dialOn(ctx, pc, net.UDPAddrFromAddrPort(addr), tlsCfg, cfg)
}

// addrsError is every address of a host failing.
type addrsError struct {
	host  string
	addrs []netip.AddrPort
	errs  []error
}

func (e *addrsError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "no address of %s connected", e.host)
	sep := ": "
	for i, err := range e.errs {
		// An OpError repeats both addresses; the cause is enough here.
		var op *net.OpError
		if errors.As(err, &op) && op.Err != nil {
			err = op.Err
		}
		fmt.Fprintf(&b, "%s%s: %v", sep, e.addrs[i].Addr(), err)
		sep = "; "
	}
	return b.String()
}

func (e *addrsError) Unwrap() []error { return e.errs }

// dialOn dials raddr from pc and owns pc from the call on: it closes pc when
// the dial fails, and otherwise when the connection ends. quic.Dial's
// transport closes itself with its one connection but leaves a socket it was
// handed open.
func dialOn(ctx context.Context, pc *net.UDPConn, raddr *net.UDPAddr, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	conn, err := quic.Dial(ctx, pc, raddr, tlsCfg, cfg)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	context.AfterFunc(conn.Context(), func() { _ = pc.Close() })
	return conn, nil
}

// tlsConfig returns cfg with ServerName set to hostport's host when cfg has
// none. quic.DialAddr takes the name from the address it is given; quic.Dial
// has only the resolved IP. cfg itself is never modified.
func tlsConfig(hostport string, cfg *tls.Config) *tls.Config {
	if cfg == nil || cfg.ServerName != "" {
		return cfg
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return cfg
	}
	cfg = cfg.Clone()
	cfg.ServerName = host
	return cfg
}
