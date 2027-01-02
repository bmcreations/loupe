// Package extmgr installs and runs managed extensions: it resolves a name
// through loupe's index of official extensions (or a --url), fetches and
// builds the repo per loupe port, and supervises the binary as loupe's child.
package extmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/extensions"
	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// IndexEntry is one official extension: where its source lives, the ref
// loupe pins it to, and the port it listens on when that port is free.
type IndexEntry struct {
	URL string `json:"url"`
	// Ref is a full commit SHA or a vX.Y.Z tag.
	Ref string `json:"ref"`
	// Port is 0 for any free port.
	Port int `json:"port,omitempty"`
}

// tagPattern is the tag form an index ref may take besides a commit SHA.
var tagPattern = lazyregexp.New(`^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$`)

// ParseIndex reads an index.json and checks every entry: a valid name, an
// https repo URL, a ref that is a full commit SHA or a vX.Y.Z tag, and a port
// that is 0 or 1024-65535. The index built into loupe and the one fetched
// from loupe's main both go through it.
func ParseIndex(b []byte) (map[string]IndexEntry, error) {
	var idx map[string]IndexEntry
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("index: %w", err)
	}
	if len(idx) == 0 {
		return nil, errors.New("index lists no extensions")
	}
	for _, name := range slices.Sorted(maps.Keys(idx)) {
		e := idx[name]
		if !ValidName(name) {
			return nil, fmt.Errorf("index: %q is not a valid extension name", name)
		}
		if u, err := url.Parse(e.URL); err != nil || u.Scheme != "https" || !validRepoURL(e.URL) {
			return nil, fmt.Errorf("index: %s: url %q is not an https repo URL", name, e.URL)
		}
		if !shaPattern.MatchString(e.Ref) && (!tagPattern.MatchString(e.Ref) || strings.Contains(e.Ref, "..")) {
			return nil, fmt.Errorf("index: %s: ref %q is neither a full commit SHA nor a vX.Y.Z tag", name, e.Ref)
		}
		if e.Port != 0 && (e.Port < 1024 || e.Port > 65535) {
			return nil, fmt.Errorf("index: %s: port %d is outside 1024-65535", name, e.Port)
		}
	}
	return idx, nil
}

var embeddedIndex = sync.OnceValue(func() map[string]IndexEntry {
	idx, err := ParseIndex(extensions.IndexJSON)
	if err != nil {
		panic("extmgr: extensions/index.json: " + err.Error())
	}
	return idx
})

// EmbeddedIndex answers the index built into this loupe, by name.
// Fetcher.Index answers the current one from loupe's main when it can.
func EmbeddedIndex() map[string]IndexEntry { return maps.Clone(embeddedIndex()) }

// DefaultIndexURL is the index on loupe's main branch. Moving a pin there
// reaches every loupe without a release.
const DefaultIndexURL = "https://raw.githubusercontent.com/bmcreations/loupe/main/extensions/index.json"

const (
	indexTimeout  = 5 * time.Second
	maxIndexBytes = 64 << 10
)

// Index answers the index at f.IndexURL and true. loupe's repo is public, so
// the request carries no credentials. When the fetch or ParseIndex fails, it
// logs why and answers EmbeddedIndex and false.
func (f *Fetcher) Index(ctx context.Context) (idx map[string]IndexEntry, remote bool) {
	idx, err := f.remoteIndex(ctx)
	if err != nil {
		if f.Logf != nil {
			f.Logf("extensions: using the index built into loupe: %v", err)
		}
		return EmbeddedIndex(), false
	}
	return idx, true
}

func (f *Fetcher) remoteIndex(ctx context.Context) (map[string]IndexEntry, error) {
	u := f.IndexURL
	if u == "" {
		u = DefaultIndexURL
	}
	ctx, cancel := context.WithTimeout(ctx, indexTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "loupe")
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", u, err)
	}
	if len(b) > maxIndexBytes {
		return nil, fmt.Errorf("%s is over %d KiB", u, maxIndexBytes>>10)
	}
	return ParseIndex(b)
}

// namePattern is the registry's rule for an extension name
// (internal/httpapi/extension.go).
var namePattern = lazyregexp.New(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidName reports whether name can be a managed extension's name: the
// registry's pattern, and not "none", which a launch's with list reserves.
func ValidName(name string) bool { return name != "none" && namePattern.MatchString(name) }

// refPattern bounds what --ref may be. It rules out a leading "-", which git
// would read as an option, and anything with spaces or shell characters.
var refPattern = lazyregexp.New(`^[A-Za-z0-9_.][A-Za-z0-9_./-]{0,199}$`)

// scpPattern is git's scp-like syntax, user@host:path.
var scpPattern = lazyregexp.New(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._~/][A-Za-z0-9._~/-]*$`)

// NameFromURL answers a repo URL's last path element, with a trailing ".git"
// cut and lowercased, or "" when it has none.
func NameFromURL(raw string) string {
	p := raw
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		p = u.Path
	} else if i := strings.LastIndex(p, ":"); i >= 0 {
		p = p[i+1:]
	}
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	return strings.ToLower(strings.TrimSuffix(p, ".git"))
}

// Source is where a managed extension's code comes from.
type Source struct {
	Name string
	URL  string
	// Ref is the ref to resolve: the index's pinned SHA for an official
	// extension with no --ref, the --ref given, or "" for the repo's default
	// branch.
	Ref string
	// Official is true when the source is the index's.
	Official bool
	// Port is the index's port for an official extension, else 0.
	Port int
}

// UnknownError is a name with no --url that the index doesn't list.
type UnknownError struct {
	Name  string
	Names []string
}

func (e *UnknownError) Error() string {
	return fmt.Sprintf("no extension named %q in loupe's index (%s). To install one it doesn't list: loupe ext add [<name>] --url <repo> [--ref <ref>]",
		e.Name, strings.Join(e.Names, ", "))
}

// ResolveSource turns ext add's name, --url and --ref into a Source through
// idx. With no url, name must be in idx. With a url, name defaults to the
// URL's last path element, and a name idx lists is refused unless url is
// idx's own.
func ResolveSource(idx map[string]IndexEntry, name, rawURL, ref string) (Source, error) {
	if ref != "" && (!refPattern.MatchString(ref) || strings.Contains(ref, "..")) {
		return Source{}, fmt.Errorf("ref %q is not a branch, tag or commit name", ref)
	}
	if rawURL == "" {
		if name == "" {
			return Source{}, fmt.Errorf("name an extension, or give its repo with --url")
		}
		if !ValidName(name) {
			return Source{}, badName(name)
		}
		e, ok := idx[name]
		if !ok {
			return Source{}, &UnknownError{Name: name, Names: slices.Sorted(maps.Keys(idx))}
		}
		return official(name, e, ref), nil
	}
	if !validRepoURL(rawURL) {
		return Source{}, fmt.Errorf("--url %q is not a repo URL: use https://, ssh:// or user@host:path, with no password in it (http:// and git:// only for a repo on this Mac)", rawURL)
	}
	if name == "" {
		name = NameFromURL(rawURL)
		if name == "" {
			return Source{}, fmt.Errorf("could not take a name from %s; give one: loupe ext add <name> --url <repo>", rawURL)
		}
	}
	if !ValidName(name) {
		return Source{}, badName(name)
	}
	if e, ok := idx[name]; ok {
		if !sameRepo(rawURL, e.URL) {
			return Source{}, fmt.Errorf("%q is an official extension from %s; install it without --url, or give %s another name", name, e.URL, rawURL)
		}
		return official(name, e, ref), nil
	}
	return Source{Name: name, URL: rawURL, Ref: ref}, nil
}

func official(name string, e IndexEntry, ref string) Source {
	if ref == "" {
		ref = e.Ref
	}
	return Source{Name: name, URL: e.URL, Ref: ref, Official: true, Port: e.Port}
}

func badName(name string) error {
	return fmt.Errorf("extension name %q must match %s and not be \"none\"", name, namePattern)
}

// validRepoURL accepts a network repo URL git can fetch, and nothing git
// could read as an option or a local path.
func validRepoURL(raw string) bool {
	if strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	if scpPattern.MatchString(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || strings.HasPrefix(u.Host, "-") {
		return false
	}
	// The URL is stored, and listed to every paired session.
	if _, ok := u.User.Password(); ok {
		return false
	}
	switch u.Scheme {
	case "https", "ssh":
		return true
	case "http", "git":
		// Unencrypted: anyone on the network path could swap the code.
		return isLoopbackHost(u.Hostname())
	}
	return false
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sameRepo compares two repo URLs, ignoring a trailing ".git" or "/" and the
// case of the scheme and host.
func sameRepo(a, b string) bool { return normalizeRepo(a) == normalizeRepo(b) }

func normalizeRepo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git")
	}
	p := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + p
}
