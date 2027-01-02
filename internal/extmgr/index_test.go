package extmgr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/extensions"
)

func TestIndexIsValid(t *testing.T) {
	idx, err := ParseIndex(extensions.IndexJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := idx["liveswap"]; !ok {
		t.Fatalf("index %v lacks liveswap", idx)
	}
}

func TestParseIndex(t *testing.T) {
	const sha = "8b7ff962b53fa53fd6248df2396143a45680e604"
	entry := func(url, ref string, port int) string {
		return fmt.Sprintf(`{"x": {"url": %q, "ref": %q, "port": %d}}`, url, ref, port)
	}
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"sha", entry("https://github.com/me/x", sha, 18492), true},
		{"tag", entry("https://github.com/me/x", "v0.1.0", 18492), true},
		{"prerelease tag", entry("https://github.com/me/x", "v1.2.3-rc.1", 18492), true},
		{"no port", `{"x": {"url": "https://github.com/me/x", "ref": "v0.1.0"}}`, true},
		{"branch", entry("https://github.com/me/x", "main", 18492), false},
		{"short sha", entry("https://github.com/me/x", sha[:12], 18492), false},
		{"http url", entry("http://github.com/me/x", sha, 18492), false},
		{"ssh url", entry("ssh://git@github.com/me/x", sha, 18492), false},
		{"port too big", entry("https://github.com/me/x", sha, 70000), false},
		{"privileged port", entry("https://github.com/me/x", sha, 80), false},
		{"negative port", entry("https://github.com/me/x", sha, -1), false},
		{"bad name", `{"Bad_Name": {"url": "https://github.com/me/x", "ref": "v0.1.0"}}`, false},
		{"none", `{"none": {"url": "https://github.com/me/x", "ref": "v0.1.0"}}`, false},
		{"null entry", `{"x": null}`, false},
		{"empty", `{}`, false},
		{"not json", `<html>`, false},
	}
	for _, c := range cases {
		idx, err := ParseIndex([]byte(c.in))
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: ParseIndex(%s) = %v, want an error", c.name, c.in, idx)
		}
	}
}

func TestFetcherIndexRemote(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		fmt.Fprint(w, `{"liveswap": {"url": "https://github.com/bmcreations/liveswap", "ref": "v0.2.0"}}`)
	}))
	defer srv.Close()
	f := &Fetcher{HTTP: srv.Client(), IndexURL: srv.URL + "/index.json"}
	idx, remote := f.Index(context.Background())
	if !remote || idx["liveswap"].Ref != "v0.2.0" || idx["liveswap"].Port != 0 {
		t.Fatalf("Index = %v, %v; want the served index", idx, remote)
	}
	if len(auth) != 1 || auth[0] != "" {
		t.Fatalf("Authorization headers %q, want one empty", auth)
	}
}

func TestFetcherIndexFallsBack(t *testing.T) {
	big := `{"x": {"url": "https://github.com/me/x", "ref": "v0.1.0", "pad": "` + strings.Repeat("a", 64<<10) + `"}}`
	for name, h := range map[string]http.HandlerFunc{
		"500": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 500) },
		"invalid": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"x": {"url": "http://x/y", "ref": "main"}}`)
		},
		"too big": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, big) },
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			var mu sync.Mutex
			var logs []string
			f := &Fetcher{HTTP: srv.Client(), IndexURL: srv.URL, Logf: func(format string, a ...any) {
				mu.Lock()
				logs = append(logs, fmt.Sprintf(format, a...))
				mu.Unlock()
			}}
			idx, remote := f.Index(context.Background())
			if remote || idx["liveswap"] != EmbeddedIndex()["liveswap"] {
				t.Fatalf("Index = %v, %v; want the embedded index", idx, remote)
			}
			if len(logs) != 1 || !strings.Contains(logs[0], "built into loupe") {
				t.Fatalf("logs %q, want one saying why", logs)
			}
		})
	}
}

func TestResolveSourceOfficial(t *testing.T) {
	want := EmbeddedIndex()["liveswap"]
	src, err := ResolveSource(EmbeddedIndex(), "liveswap", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !src.Official || src.Name != "liveswap" || src.URL != want.URL || src.Ref != want.Ref || src.Port != 18492 {
		t.Fatalf("ResolveSource(liveswap) = %+v", src)
	}
	src, err = ResolveSource(EmbeddedIndex(), "liveswap", "", "main")
	if err != nil {
		t.Fatal(err)
	}
	if !src.Official || src.Ref != "main" || src.Port != 18492 {
		t.Fatalf("ResolveSource(liveswap, ref main) = %+v", src)
	}
}

func TestResolveSourceSlipway(t *testing.T) {
	got, err := ResolveSource(EmbeddedIndex(), "slipway", "", "")
	if err != nil {
		t.Fatal(err)
	}
	want := Source{
		Name:     "slipway",
		URL:      "https://github.com/bmcreations/slipway",
		Ref:      "0aa21739c9c546596d5601a5cf48ba9aef7dccc3",
		Official: true,
		Port:     18470,
	}
	if got != want {
		t.Fatalf("ResolveSource(slipway) = %+v, want %+v", got, want)
	}
}

func TestResolveSourceUnknown(t *testing.T) {
	_, err := ResolveSource(EmbeddedIndex(), "nope", "", "")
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
	idx := map[string]IndexEntry{
		"beta":  {URL: "https://github.com/me/beta", Ref: "v1.0.0"},
		"alpha": {URL: "https://github.com/me/alpha", Ref: "v1.0.0"},
	}
	_, err = ResolveSource(idx, "liveswap", "", "")
	if !errors.As(err, &unknown) || strings.Join(unknown.Names, ",") != "alpha,beta" {
		t.Fatalf("err = %v, want an UnknownError naming the given index's alpha,beta", err)
	}
}

func TestResolveSourceURL(t *testing.T) {
	src, err := ResolveSource(EmbeddedIndex(), "", "https://github.com/me/Foo-Ext.git", "")
	if err != nil {
		t.Fatal(err)
	}
	if src.Name != "foo-ext" || src.Official || src.Port != 0 || src.URL != "https://github.com/me/Foo-Ext.git" || src.Ref != "" {
		t.Fatalf("ResolveSource(url) = %+v", src)
	}
	src, err = ResolveSource(EmbeddedIndex(), "mine", "https://example.com/me/foo", "v1.2")
	if err != nil {
		t.Fatal(err)
	}
	if src.Name != "mine" || src.Official || src.Ref != "v1.2" {
		t.Fatalf("ResolveSource(mine, url, v1.2) = %+v", src)
	}
}

func TestResolveSourceURLIndexNameClash(t *testing.T) {
	official := EmbeddedIndex()["liveswap"].URL
	_, err := ResolveSource(EmbeddedIndex(), "liveswap", "https://github.com/me/liveswap", "")
	if err == nil || !strings.Contains(err.Error(), official) {
		t.Fatalf("err = %v, want one naming %s", err, official)
	}
	for _, u := range []string{
		"https://github.com/bmcreations/liveswap",
		"https://GitHub.com/bmcreations/liveswap.git",
		"https://github.com/bmcreations/liveswap/",
	} {
		src, err := ResolveSource(EmbeddedIndex(), "liveswap", u, "")
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		if !src.Official || src.Port != 18492 || src.Ref != EmbeddedIndex()["liveswap"].Ref {
			t.Fatalf("%s: %+v, want the official entry", u, src)
		}
	}
	// The name comes from the URL too.
	if _, err := ResolveSource(EmbeddedIndex(), "", "https://github.com/me/liveswap.git", ""); err == nil {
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
		if src, err := ResolveSource(EmbeddedIndex(), c.name, c.url, ""); err == nil {
			t.Errorf("ResolveSource(%q, %q) = %+v, want an error", c.name, c.url, src)
		}
	}
}

func TestResolveSourceRefusesOptionLikeInput(t *testing.T) {
	cases := []struct{ name, url, ref string }{
		{"x", "--upload-pack=touch /tmp/pwned", ""},
		{"x", "file:///etc", ""},
		{"x", "https://me:glpat-secret@gitlab.example/me/x", ""},
		{"x", "http://example.com/me/x", ""},
		{"x", "git://example.com/me/x", ""},
		{"x", "https://github.com/me/x", "--output=/tmp/x"},
		{"x", "https://github.com/me/x", "a..b"},
		{"liveswap", "", "-x"},
	}
	for _, c := range cases {
		if src, err := ResolveSource(EmbeddedIndex(), c.name, c.url, c.ref); err == nil {
			t.Errorf("ResolveSource(%q, %q, %q) = %+v, want an error", c.name, c.url, c.ref, src)
		}
	}
}

func TestResolveSourceTakesPlainTextOnlyFromThisMac(t *testing.T) {
	for _, u := range []string{
		"git://127.0.0.1:19418/stub",
		"http://localhost:8080/me/stub.git",
		"ssh://git@example.com/me/stub",
		"git@example.com:me/stub.git",
		"https://token@example.com/me/stub",
	} {
		if _, err := ResolveSource(EmbeddedIndex(), "", u, ""); err != nil {
			t.Errorf("ResolveSource(%q) = %v, want it accepted", u, err)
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
