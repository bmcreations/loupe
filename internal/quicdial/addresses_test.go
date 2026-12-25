package quicdial

import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// unsendable is an address a send to fails at once, as one macOS or the
// routing table refuses does.
var unsendable = netip.MustParseAddrPort("127.0.0.1:0")

// silent is an address that takes packets and never answers.
func silent(t *testing.T) netip.AddrPort {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr).AddrPort()
}

func addrPort(a net.Addr) netip.AddrPort {
	ap := a.(*net.UDPAddr).AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

func TestAnAddressThatRefusesIsSkipped(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	want := addrPort(ln.Addr())
	start := time.Now()
	c, err := dialAny(ctx5(t), "peer", []netip.AddrPort{unsendable, unsendable, unsendable, want}, insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if got := addrPort(c.RemoteAddr()); got != want {
		t.Fatalf("connected to %v, want %v", got, want)
	}
	// A refusal moves on at once: three waits of attemptDelay would show.
	if d := time.Since(start); d >= 3*attemptDelay {
		t.Fatalf("took %v, so a refusal waited out attemptDelay", d)
	}
}

func TestAnAddressThatIsSilentIsNotWaitedOut(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	want := addrPort(ln.Addr())
	start := time.Now()
	c, err := dialAny(ctx5(t), "peer", []netip.AddrPort{silent(t), want}, insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if got := addrPort(c.RemoteAddr()); got != want {
		t.Fatalf("connected to %v, want %v", got, want)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestIPv6IsTriedWhenIPv4Refuses(t *testing.T) {
	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	probe.Close()
	ln, _ := listen(t, "[::1]:0")
	want := addrPort(ln.Addr())
	c, err := dialAny(ctx5(t), "peer", []netip.AddrPort{unsendable, want}, insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if got := addrPort(c.RemoteAddr()); got != want {
		t.Fatalf("connected to %v, want %v", got, want)
	}
}

func TestTheFirstAddressWinsWhenItAnswers(t *testing.T) {
	first, _ := listen(t, "127.0.0.1:0")
	second, _ := listen(t, "127.0.0.1:0")
	c, err := dialAny(ctx5(t), "peer", []netip.AddrPort{addrPort(first.Addr()), addrPort(second.Addr())}, insecure(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if got := addrPort(c.RemoteAddr()); got != addrPort(first.Addr()) {
		t.Fatalf("connected to %v, want the first, %v", got, first.Addr())
	}
}

func TestEveryAddressFailingNamesEachOne(t *testing.T) {
	ln, _ := listen(t, "127.0.0.1:0")
	wrong := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"not-" + alpn}}
	c, err := dialAny(ctx5(t), "peer", []netip.AddrPort{unsendable, addrPort(ln.Addr())}, wrong, nil)
	if err == nil {
		c.CloseWithError(0, "")
		t.Fatal("dial succeeded")
	}
	t.Log(err)
	for _, want := range []string{"peer", unsendable.Addr().String(), "no application protocol"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not mention %q", err, want)
		}
	}
}

func TestTheDialContextEndsTheAttempts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	c, err := dialAny(ctx, "peer", []netip.AddrPort{silent(t), silent(t), silent(t), silent(t)}, insecure(), nil)
	if err == nil {
		c.CloseWithError(0, "")
		t.Fatal("dial succeeded")
	}
	if ctx.Err() == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("returned %v after %v", err, time.Since(start))
	}
}

func TestAddressesPutIPv4First(t *testing.T) {
	ip := netip.MustParseAddr
	got := order([]netip.Addr{ip("fe80::1%en6"), ip("::ffff:169.254.81.57"), ip("2001:db8::1"), ip("192.168.1.64"), ip("169.254.81.57")}, 7)
	want := []string{"169.254.81.57:7", "192.168.1.64:7", "[fe80::1%en6]:7", "[2001:db8::1]:7"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
