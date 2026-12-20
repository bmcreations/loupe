// Package quicdial dials QUIC servers. Every QUIC client in this repo dials
// through DialAddr.
package quicdial

import (
	"context"
	"crypto/tls"
	"net"

	"github.com/quic-go/quic-go"
)

// DialAddr is quic.DialAddr, except that an IPv4 server is dialled from an
// IPv4 socket. quic.DialAddr binds a dual-stack wildcard socket, and macOS
// will give that socket a port number a 127.0.0.1 socket already holds; the
// kernel then delivers the server's replies to the other socket and the
// handshake times out. Any other server goes to quic.DialAddr unchanged.
//
// The signature is quic.DialAddr's, so it also fits http3.Transport.Dial and
// webtransport.Transport.DialAddr.
func DialAddr(ctx context.Context, hostport string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	raddr, err := net.ResolveUDPAddr("udp", hostport)
	if err != nil {
		return nil, err
	}
	if raddr.IP.To4() == nil {
		return quic.DialAddr(ctx, hostport, tlsCfg, cfg)
	}
	pc, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	return dialOn(ctx, pc, raddr, tlsConfig(hostport, tlsCfg), cfg)
}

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
