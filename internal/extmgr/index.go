// Package extmgr installs and runs managed extensions: it resolves a name
// through loupe's embedded index (or a --url), fetches and builds the repo
// per loupe port, and supervises the binary as loupe's child.
package extmgr

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

//go:embed index.json
var indexJSON []byte

// IndexEntry is one official extension: where its source lives, the commit
// loupe pins it to, and the port it listens on when that port is free.
type IndexEntry struct {
	URL  string `json:"url"`
	Ref  string `json:"ref"`
	Port int    `json:"port"`
}

var parsedIndex = sync.OnceValue(func() map[string]IndexEntry {
	var idx map[string]IndexEntry
	if err := json.Unmarshal(indexJSON, &idx); err != nil {
		panic("extmgr: index.json: " + err.Error())
	}
	return idx
})

// Index answers loupe's index of official extensions, by name.
func Index() map[string]IndexEntry { return maps.Clone(parsedIndex()) }

// IndexNames answers the index's names, sorted.
func IndexNames() []string { return slices.Sorted(maps.Keys(parsedIndex())) }

// namePattern is the registry's rule for an extension name
// (internal/httpapi/extension.go).
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidName reports whether name can be a managed extension's name: the
// registry's pattern, and not "none", which a launch's with list reserves.
func ValidName(name string) bool { return name != "none" && namePattern.MatchString(name) }

// refPattern bounds what --ref may be. It rules out a leading "-", which git
// would read as an option, and anything with spaces or shell characters.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_./-]{0,199}$`)

// scpPattern is git's scp-like syntax, user@host:path.
var scpPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._~/][A-Za-z0-9._~/-]*$`)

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

// ResolveSource turns ext add's name, --url and --ref into a Source. With no
// url, name must be in the index. With a url, name defaults to the URL's last
// path element, and a name the index lists is refused unless url is the
// index's own.
func ResolveSource(name, rawURL, ref string) (Source, error) {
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
		e, ok := Index()[name]
		if !ok {
			return Source{}, &UnknownError{Name: name, Names: IndexNames()}
		}
		return official(name, e, ref), nil
	}
	if !validRepoURL(rawURL) {
		return Source{}, fmt.Errorf("--url %q is not a repo URL: use https://, http://, ssh:// or git://, or user@host:path", rawURL)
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
	if e, ok := Index()[name]; ok {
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
	switch u.Scheme {
	case "https", "http", "ssh", "git":
		return true
	}
	return false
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
