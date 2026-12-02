package main

import "testing"

func TestLoopbackOnly(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:18472": true,
		"127.0.0.2:18472": true,
		"[::1]:18472":     true,
		"localhost:18472": true,
		"LOCALHOST:18472": true,
		// No host is every interface.
		":8080":           false,
		":18470":          false,
		"0.0.0.0:18470":   false,
		"[::]:18470":      false,
		"100.64.0.10:80":  false,
		"mac.local:18470": false,
		"not an address":  false,
	}
	for addr, want := range cases {
		if got := loopbackOnly(addr); got != want {
			t.Errorf("loopbackOnly(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestSelfURL(t *testing.T) {
	cases := []struct {
		addr string
		tls  bool
		want string
	}{
		{":18456", true, "https://localhost:18456"},
		{":18456", false, "http://127.0.0.1:18456"},
		{"0.0.0.0:8080", false, "http://127.0.0.1:8080"},
		{"[::]:8080", true, "https://localhost:8080"},
		{"127.0.0.1:18556", false, "http://127.0.0.1:18556"},
		{"127.0.0.1:18556", true, "https://localhost:18556"},
		{"localhost:8080", false, "http://127.0.0.1:8080"},
		{"[::1]:8080", false, "http://[::1]:8080"},
		{"[::1]:8080", true, "https://localhost:8080"},
		// Bound to one interface, loupe answers only there.
		{"192.168.1.5:8080", true, "https://192.168.1.5:8080"},
		{"192.168.1.5:8080", false, "http://192.168.1.5:8080"},
		{"[fd7a:115c:a1e0::1]:8080", true, "https://[fd7a:115c:a1e0::1]:8080"},
		{"mac.local:8443", true, "https://mac.local:8443"},
	}
	for _, c := range cases {
		if got := selfURL(c.addr, c.tls); got != c.want {
			t.Errorf("selfURL(%q, tls %v) = %q, want %q", c.addr, c.tls, got, c.want)
		}
	}
}

func TestPlainHTTPRefusal(t *testing.T) {
	cases := []struct {
		addr          string
		tls, insecure bool
		refused       bool
	}{
		{":8080", false, false, true},
		{":8080", false, true, false},
		{":8080", true, false, false},
		{"127.0.0.1:18472", false, false, false},
		{"0.0.0.0:18470", false, false, true},
	}
	for _, c := range cases {
		err := checkPlainHTTP(c.addr, c.tls, c.insecure)
		if (err != nil) != c.refused {
			t.Errorf("checkPlainHTTP(%q, tls=%v, insecure=%v) = %v, want refused=%v",
				c.addr, c.tls, c.insecure, err, c.refused)
		}
	}
}
