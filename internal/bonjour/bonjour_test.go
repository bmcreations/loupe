package bonjour

import (
	"slices"
	"strings"
	"testing"
)

func TestShouldAdvertiseGating(t *testing.T) {
	cases := []struct {
		name    string
		enabled bool
		useTLS  bool
		addr    string
		want    bool
	}{
		{"wildcard tls enabled", true, true, ":18456", true},
		{"ipv4 wildcard tls enabled", true, true, "0.0.0.0:18456", true},
		{"ipv6 wildcard tls enabled", true, true, "[::]:18456", true},
		{"lan ip tls enabled", true, true, "192.168.1.10:18456", true},
		{"disabled by flag", false, true, ":18456", false},
		{"plain http insecure", true, false, ":18456", false},
		{"loopback ipv4", true, true, "127.0.0.1:18456", false},
		{"loopback ipv6", true, true, "[::1]:18456", false},
		{"loopback localhost", true, true, "localhost:18456", false},
		{"malformed addr fails closed", true, true, "not-an-addr", false},
	}
	for _, c := range cases {
		if got := ShouldAdvertise(c.enabled, c.useTLS, c.addr); got != c.want {
			t.Errorf("%s: ShouldAdvertise(%v, %v, %q) = %v, want %v", c.name, c.enabled, c.useTLS, c.addr, got, c.want)
		}
	}
}

func TestBuildArgsFormatAndPrivacy(t *testing.T) {
	fullID := "0123456789ABCDEFabcdef01234567890123456789abcdef0123456789abcdef"
	got := BuildArgs("Brandon's MacBook Pro", 18456, fullID, "Brandons-MacBook-Pro.local")
	want := []string{
		"-R",
		"Brandon's MacBook Pro",
		"_loupe._tcp",
		"local",
		"18456",
		"v=1",
		"id=0123456789abcdef",
		"host=brandons-macbook-pro.local",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("BuildArgs =\n  %q\nwant:\n  %q", got, want)
	}
	// TXT records start at index 5 and must only contain v=, id=, host=.
	for _, txt := range got[5:] {
		k, _, ok := strings.Cut(txt, "=")
		if !ok || (k != "v" && k != "id" && k != "host") {
			t.Errorf("unexpected TXT entry %q", txt)
		}
		if k == "fp" || k == "token" || k == "code" {
			t.Errorf("forbidden TXT key %q", txt)
		}
	}
}

func TestTruncateUTF8BytesRespectsRunes(t *testing.T) {
	// 20 three-byte runes = 60 bytes; 22 = 66 bytes -> truncated to 63 bytes (21 runes = 63 bytes).
	s := strings.Repeat("あ", 22)
	got := TruncateUTF8Bytes(s, 63)
	if len(got) != 63 {
		t.Fatalf("len = %d, want 63", len(got))
	}
	// 62 bytes max -> 20 runes = 60 bytes, never splitting a 3-byte rune.
	got2 := TruncateUTF8Bytes(s, 62)
	if len(got2) != 60 {
		t.Fatalf("len = %d, want 60", len(got2))
	}
}

func TestShortHostIDValidation(t *testing.T) {
	if got := ShortHostID("ABCDEF0123456789ffff"); got != "abcdef0123456789" {
		t.Errorf("got %q", got)
	}
	if got := ShortHostID("short"); got != "" {
		t.Errorf("short id = %q, want empty", got)
	}
	if got := ShortHostID("zzzzzzzzzzzzzzzzzzzz"); got != "" {
		t.Errorf("non-hex id = %q, want empty", got)
	}
}
