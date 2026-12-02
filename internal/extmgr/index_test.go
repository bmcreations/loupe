package extmgr

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var fortyHex = regexp.MustCompile(`^[0-9a-f]{40}$`)

func TestIndexIsValid(t *testing.T) {
	idx := Index()
	if len(idx) == 0 {
		t.Fatal("index is empty")
	}
	for name, e := range idx {
		if !ValidName(name) {
			t.Errorf("%q: not a valid extension name", name)
		}
		u, err := url.Parse(e.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("%q: url %q is not https", name, e.URL)
		}
		if !fortyHex.MatchString(e.Ref) {
			t.Errorf("%q: ref %q is not a full commit SHA", name, e.Ref)
		}
		if e.Port < 1024 || e.Port > 65535 {
			t.Errorf("%q: port %d is outside 1024-65535", name, e.Port)
		}
	}
	names := IndexNames()
	if len(names) != len(idx) {
		t.Fatalf("IndexNames() = %v, want %d names", names, len(idx))
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("IndexNames() = %v, not sorted", names)
		}
	}
}

func TestResolveSourceOfficial(t *testing.T) {
	want := Index()["liveswap"]
	src, err := ResolveSource("liveswap", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !src.Official || src.Name != "liveswap" || src.URL != want.URL || src.Ref != want.Ref || src.Port != 18492 {
		t.Fatalf("ResolveSource(liveswap) = %+v", src)
	}
	src, err = ResolveSource("liveswap", "", "main")
	if err != nil {
		t.Fatal(err)
	}
	if !src.Official || src.Ref != "main" || src.Port != 18492 {
		t.Fatalf("ResolveSource(liveswap, ref main) = %+v", src)
	}
}

func TestResolveSourceUnknown(t *testing.T) {
	_, err := ResolveSource("nope", "", "")
	var unknown *UnknownError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want *UnknownError", err)
	}
	if unknown.Name != "nope" {
		t.Fatalf("UnknownError.Name = %q", unknown.Name)
	}
	msg := err.Error()
	for _, want := range []string{`"nope"`, "liveswap", "--url"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

func TestResolveSourceURL(t *testing.T) {
	src, err := ResolveSource("", "https://github.com/me/Foo-Ext.git", "")
	if err != nil {
		t.Fatal(err)
	}
	if src.Name != "foo-ext" || src.Official || src.Port != 0 || src.URL != "https://github.com/me/Foo-Ext.git" || src.Ref != "" {
		t.Fatalf("ResolveSource(url) = %+v", src)
	}
	src, err = ResolveSource("mine", "https://example.com/me/foo", "v1.2")
	if err != nil {
		t.Fatal(err)
	}
	if src.Name != "mine" || src.Official || src.Ref != "v1.2" {
		t.Fatalf("ResolveSource(mine, url, v1.2) = %+v", src)
	}
}

func TestResolveSourceURLIndexNameClash(t *testing.T) {
	official := Index()["liveswap"].URL
	_, err := ResolveSource("liveswap", "https://github.com/me/liveswap", "")
	if err == nil || !strings.Contains(err.Error(), official) {
		t.Fatalf("err = %v, want one naming %s", err, official)
	}
	for _, u := range []string{
		"https://github.com/bmcreations/liveswap",
		"https://GitHub.com/bmcreations/liveswap.git",
		"https://github.com/bmcreations/liveswap/",
	} {
		src, err := ResolveSource("liveswap", u, "")
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		if !src.Official || src.Port != 18492 || src.Ref != Index()["liveswap"].Ref {
			t.Fatalf("%s: %+v, want the official entry", u, src)
		}
	}
	// The name comes from the URL too.
	if _, err := ResolveSource("", "https://github.com/me/liveswap.git", ""); err == nil {
		t.Fatal("a URL named like an index entry, not the index's URL, was accepted")
	}
}

func TestResolveSourceBadNames(t *testing.T) {
	cases := []struct{ name, url string }{
		{"none", ""},
		{"none", "https://github.com/me/none"},
		{"", "https://github.com/me/none"},
		{"Bad_Name", ""},
		{"Bad_Name", "https://github.com/me/x"},
		{strings.Repeat("a", 33), "https://github.com/me/x"},
		{"", "https://example.com/"},
		{"", ""},
	}
	for _, c := range cases {
		if src, err := ResolveSource(c.name, c.url, ""); err == nil {
			t.Errorf("ResolveSource(%q, %q) = %+v, want an error", c.name, c.url, src)
		}
	}
}

func TestResolveSourceRefusesOptionLikeInput(t *testing.T) {
	cases := []struct{ name, url, ref string }{
		{"x", "--upload-pack=touch /tmp/pwned", ""},
		{"x", "file:///etc", ""},
		{"x", "https://github.com/me/x", "--output=/tmp/x"},
		{"x", "https://github.com/me/x", "a..b"},
		{"liveswap", "", "-x"},
	}
	for _, c := range cases {
		if src, err := ResolveSource(c.name, c.url, c.ref); err == nil {
			t.Errorf("ResolveSource(%q, %q, %q) = %+v, want an error", c.name, c.url, c.ref, src)
		}
	}
}

func TestNameFromURL(t *testing.T) {
	cases := map[string]string{
		"https://github.com/me/Foo-Ext.git": "foo-ext",
		"https://github.com/me/foo/":        "foo",
		"git@github.com:me/Bar.git":         "bar",
		"ssh://git@host/me/baz":             "baz",
		"https://example.com/":              "",
	}
	for in, want := range cases {
		if got := NameFromURL(in); got != want {
			t.Errorf("NameFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}
