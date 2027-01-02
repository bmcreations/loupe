package mcpserver

import (
	"testing"

	"github.com/bmcreations/loupe/internal/autostart"
)

// TestLoopbackTransportStaysOnLoopback: a transport that verifies no
// certificate never carries the token to another machine.
func TestLoopbackTransportStaysOnLoopback(t *testing.T) {
	for url, want := range map[string]bool{
		"https://localhost:1":        true,
		"https://127.0.0.1:1":        true,
		"https://[::1]:1":            true,
		"https://mac.example.ts.net": false,
		"https://localhost.evil.com": false,
		"https://192.168.1.4:18456":  false,
	} {
		c, err := NewClient(url, "tok", "t")
		if err != nil {
			t.Fatal(err)
		}
		tr := autostart.NewTransport()
		c.UseLoopbackTransport(tr)
		if got := c.http.Transport == tr; got != want {
			t.Errorf("%s: requests use the unverified transport = %v, want %v", url, got, want)
		}
		if got := c.noFollow.Transport == tr; got != want {
			t.Errorf("%s: extension calls use the unverified transport = %v, want %v", url, got, want)
		}
	}
}
