package extmgr

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// RunFunc runs a command in dir with env and answers its combined output.
type RunFunc func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)

// Fetcher resolves a Source's ref to a commit and fetches that commit's tree.
type Fetcher struct {
	// HTTP talks to the GitHub API; nil means defaultHTTP.
	HTTP *http.Client
	// APIBase is the GitHub API's root; "" means https://api.github.com.
	APIBase string
	// LookPath finds gh and git when the captured PATH doesn't have them;
	// nil means exec.LookPath.
	LookPath func(file string) (string, error)
	// Run runs gh and git; nil runs them with os/exec.
	Run RunFunc
	// Env is the environment captured from the CLI, as K=V. Its PATH is
	// searched first for gh and git, and it overlays loupe's environment
	// for both.
	Env []string
	// IndexURL is where Index reads the current index; "" means
	// DefaultIndexURL.
	IndexURL string
	// Logf, when set, says why Index fell back to the embedded index.
	Logf func(format string, a ...any)
}

// maxExtractBytes caps the bytes a tarball may unpack to, and
// maxExtractEntries the files and directories. Tests lower them.
var (
	maxExtractBytes   int64 = 200 << 20
	maxExtractEntries       = 100_000
)

// defaultHTTP is the client a Fetcher with no HTTP uses. A server that
// accepts the connection and then says nothing fails the fetch within a
// minute, and no download holds ext add open past fetchTimeout.
var defaultHTTP = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t, Timeout: fetchTimeout}
}()

const fetchTimeout = 10 * time.Minute

func (f *Fetcher) client() *http.Client {
	if f.HTTP != nil {
		return f.HTTP
	}
	return defaultHTTP
}

var shaPattern = lazyregexp.New(`^[0-9a-f]{40}$`)

// githubPart is what an owner or repo name may hold.
var githubPart = lazyregexp.New(`^[A-Za-z0-9._-]+$`)

// errNeedAuth is GitHub refusing a request with and without gh's token, as
// it does for a private repo; the caller falls back to git.
var errNeedAuth = errors.New("github refused the request")

// Resolve answers the commit src.Ref names, or the default branch's head
// when it is "". A full SHA is answered as is, with no request.
func (f *Fetcher) Resolve(ctx context.Context, src Source) (string, error) {
	if err := checkSource(src); err != nil {
		return "", err
	}
	if shaPattern.MatchString(src.Ref) {
		return src.Ref, nil
	}
	ref := src.Ref
	if ref == "" {
		ref = "HEAD"
	}
	if owner, repo, ok := githubRepo(src.URL); ok {
		var missing []string
		resp, err := f.githubGet(ctx, "/repos/"+owner+"/"+repo+"/commits/"+escapeRef(ref), "application/vnd.github.sha", &missing)
		if err == nil {
			defer resp.Body.Close()
			b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if err != nil {
				return "", fmt.Errorf("resolve %s at %s: %w", src.URL, ref, err)
			}
			sha := strings.TrimSpace(string(b))
			if !shaPattern.MatchString(sha) {
				return "", fmt.Errorf("resolve %s at %s: GitHub answered %q, not a commit SHA", src.URL, ref, snippet(b))
			}
			return sha, nil
		}
		if !errors.Is(err, errNeedAuth) {
			return "", err
		}
		git, err := f.find("git")
		if err != nil {
			return "", privateErr(src.URL, append(missing, "git"))
		}
		out, err := f.run(ctx, "", f.gitEnv(), git, "ls-remote", src.URL, ref)
		if err != nil {
			return "", privateErr(src.URL, missing)
		}
		return pickRef(out, src.URL, ref)
	}
	git, err := f.find("git")
	if err != nil {
		return "", fmt.Errorf("loupe needs git to read %s, and git is not on the PATH", src.URL)
	}
	out, err := f.run(ctx, "", f.gitEnv(), git, "ls-remote", src.URL, ref)
	if err != nil {
		return "", fmt.Errorf("could not read %s with git: %v: %s", src.URL, err, lastLines(out, 10))
	}
	return pickRef(out, src.URL, ref)
}

// Fetch writes the tree at commit sha into dest, replacing what is there.
// It writes beside dest first and renames, so dest is whole or absent.
func (f *Fetcher) Fetch(ctx context.Context, src Source, sha, dest string) error {
	if err := checkSource(src); err != nil {
		return err
	}
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("commit %q is not a full SHA", sha)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp-" + randomSuffix()
	if err := f.fetchInto(ctx, src, sha, tmp); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.RemoveAll(dest); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	return nil
}

func (f *Fetcher) fetchInto(ctx context.Context, src Source, sha, dir string) error {
	owner, repo, ok := githubRepo(src.URL)
	if !ok {
		return f.gitFetch(ctx, src.URL, sha, dir, nil, false)
	}
	var missing []string
	resp, err := f.githubGet(ctx, "/repos/"+owner+"/"+repo+"/tarball/"+sha, "", &missing)
	if err == nil {
		defer resp.Body.Close()
		if err := extractTarball(resp.Body, dir); err != nil {
			return fmt.Errorf("unpack %s at %s: %w", src.URL, sha[:12], err)
		}
		return nil
	}
	if !errors.Is(err, errNeedAuth) {
		return err
	}
	return f.gitFetch(ctx, src.URL, sha, dir, missing, true)
}

// gitFetch fetches one commit into dir with git, through the user's
// credential helper. github says a failure may mean a private GitHub repo.
func (f *Fetcher) gitFetch(ctx context.Context, repoURL, sha, dir string, missing []string, github bool) error {
	git, err := f.find("git")
	if err != nil {
		if github {
			return privateErr(repoURL, append(missing, "git"))
		}
		return fmt.Errorf("loupe needs git to fetch %s, and git is not on the PATH", repoURL)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	env := f.gitEnv()
	for _, args := range [][]string{{"init"}, {"fetch", "--depth", "1", repoURL, sha}, {"checkout", "FETCH_HEAD"}} {
		out, err := f.run(ctx, dir, env, git, args...)
		if err == nil {
			continue
		}
		if github && args[0] == "fetch" {
			return privateErr(repoURL, missing)
		}
		return fmt.Errorf("git %s for %s: %v: %s", args[0], repoURL, err, lastLines(out, 10))
	}
	return nil
}

// githubGet GETs path from the API with no auth, then with gh's token when
// the first answer is one a private repo gets. A tool it needed and could
// not find is added to missing.
func (f *Fetcher) githubGet(ctx context.Context, path, accept string, missing *[]string) (*http.Response, error) {
	resp, err := f.get(ctx, path, accept, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	if !refusedForAuth(resp.StatusCode) {
		return nil, statusErr(resp)
	}
	resp.Body.Close()
	token := f.ghToken(ctx, missing)
	if token == "" {
		return nil, errNeedAuth
	}
	resp, err = f.get(ctx, path, accept, token)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	if !refusedForAuth(resp.StatusCode) {
		return nil, statusErr(resp)
	}
	resp.Body.Close()
	return nil, errNeedAuth
}

func (f *Fetcher) get(ctx context.Context, path, accept, token string) (*http.Response, error) {
	base := strings.TrimRight(f.APIBase, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "loupe")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return f.client().Do(req)
}

// refusedForAuth is a status GitHub answers for a private repo without the
// right token, or for an unauthenticated client over its rate limit.
func refusedForAuth(code int) bool {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return true
	}
	return false
}

func statusErr(resp *http.Response) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	// The error reaches the CLI and the log; a query may carry a token.
	u := *resp.Request.URL
	u.RawQuery = ""
	return fmt.Errorf("GET %s: %s: %s", u.Redacted(), resp.Status, snippet(b))
}

// ghToken answers `gh auth token` for github.com, or "" when gh is missing or
// logged out. Without --hostname, gh answers the token of whichever host
// GH_HOST names.
func (f *Fetcher) ghToken(ctx context.Context, missing *[]string) string {
	gh, err := f.find("gh")
	if err != nil {
		*missing = append(*missing, "gh")
		return ""
	}
	out, err := f.run(ctx, "", f.toolEnv(), gh, "auth", "token", "--hostname", "github.com")
	if err != nil {
		return ""
	}
	token := strings.TrimSpace(string(out))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	return token
}

func privateErr(repoURL string, missing []string) error {
	msg := fmt.Sprintf("could not read %s: the repo may be private. Run \"gh auth login\", set up git credentials for github.com, or make the repo public", repoURL)
	switch len(missing) {
	case 0:
	case 1:
		msg += fmt.Sprintf(" (%s is not on the PATH)", missing[0])
	default:
		msg += fmt.Sprintf(" (%s are not on the PATH)", strings.Join(missing, " and "))
	}
	return errors.New(msg)
}

// pickRef answers the commit `git ls-remote` printed for ref: the ref
// itself (HEAD or a full ref name), then a branch, then a tag's commit.
func pickRef(out []byte, repoURL, ref string) (string, error) {
	refs := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && shaPattern.MatchString(fields[0]) {
			refs[fields[1]] = fields[0]
		}
	}
	for _, name := range []string{ref, "refs/heads/" + ref, "refs/tags/" + ref + "^{}", "refs/tags/" + ref} {
		if sha, ok := refs[name]; ok {
			return sha, nil
		}
	}
	return "", fmt.Errorf("no ref %q in %s", ref, repoURL)
}

// githubRepo answers the owner and repo of an https github.com URL.
func githubRepo(raw string) (owner, repo string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", "", false
	}
	if host := strings.ToLower(u.Hostname()); host != "github.com" && host != "www.github.com" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	owner, repo = parts[0], strings.TrimSuffix(parts[1], ".git")
	if !githubPart.MatchString(owner) || !githubPart.MatchString(repo) {
		return "", "", false
	}
	return owner, repo, true
}

func escapeRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// checkSource refuses a URL or ref that ResolveSource would have, so a
// Fetcher never hands git something it could read as an option.
func checkSource(src Source) error {
	if !validRepoURL(src.URL) {
		return fmt.Errorf("%q is not a repo URL", src.URL)
	}
	if src.Ref != "" && (!refPattern.MatchString(src.Ref) || strings.Contains(src.Ref, "..")) {
		return fmt.Errorf("ref %q is not a branch, tag or commit name", src.Ref)
	}
	return nil
}

// extractTarball unpacks a gzipped tarball into dest, dropping each entry's
// first path element. It takes regular files and directories only, refuses
// any entry that would land outside dest, and stops past maxExtractBytes or
// maxExtractEntries.
func extractTarball(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var total int64
	for entries := 0; ; entries++ {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if entries >= maxExtractEntries {
			return fmt.Errorf("the repo has more than %d files and directories", maxExtractEntries)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			// GitHub puts the commit in a pax global header first.
			continue
		}
		rel, err := strippedPath(h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if rel != "" {
				if err := os.MkdirAll(filepath.Join(dest, rel), 0o755); err != nil {
					return err
				}
			}
		case tar.TypeReg:
			if rel == "" {
				return fmt.Errorf("entry %q is a file outside the repo's directory", h.Name)
			}
			n, err := writeFile(filepath.Join(dest, rel), tr, h.Mode, maxExtractBytes-total)
			total += n
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("entry %q is not a regular file or directory", h.Name)
		}
	}
}

// strippedPath answers name without its first element, as a local path, or
// "" for the top directory itself.
func strippedPath(name string) (string, error) {
	bad := fmt.Errorf("entry %q points outside the repo", name)
	if name == "" || strings.HasPrefix(name, "/") {
		return "", bad
	}
	parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
	for _, p := range parts {
		if p == ".." {
			return "", bad
		}
	}
	if len(parts) < 2 {
		return "", nil
	}
	rel := path.Join(parts[1:]...)
	if rel == "." || rel == "" {
		return "", nil
	}
	if !filepath.IsLocal(rel) {
		return "", bad
	}
	return filepath.FromSlash(rel), nil
}

// writeFile copies r into a new file at dst, mode 0755 when the entry has
// any execute bit and 0644 otherwise, and fails past budget bytes.
func writeFile(dst string, r io.Reader, mode int64, budget int64) (int64, error) {
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(r, budget+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > budget {
		return n, fmt.Errorf("the repo unpacks to more than %d MB", maxExtractBytes>>20)
	}
	return n, os.Chmod(dst, perm)
}

// find answers the path of tool: on the captured PATH first, then through
// LookPath. Relative PATH entries are skipped.
func (f *Fetcher) find(tool string) (string, error) {
	for _, dir := range filepath.SplitList(envValue(f.Env, "PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, tool)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	look := f.LookPath
	if look == nil {
		look = exec.LookPath
	}
	return look(tool)
}

func (f *Fetcher) run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	run := f.Run
	if run == nil {
		run = defaultRun
	}
	return run(ctx, dir, env, name, args...)
}

// toolEnv is loupe's environment overlaid with the captured one.
func (f *Fetcher) toolEnv() []string { return overlayEnv(os.Environ(), f.Env) }

// gitEnv is toolEnv with git's terminal prompt off, so a missing credential
// fails instead of waiting on a terminal nobody is watching.
func (f *Fetcher) gitEnv() []string {
	return overlayEnv(os.Environ(), f.Env, []string{"GIT_TERMINAL_PROMPT=0"})
}

func defaultRun(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	return cmd.CombinedOutput()
}

// overlayEnv answers base with each later list's K=V replacing base's K, in
// base's order, and new keys appended.
func overlayEnv(base []string, overlays ...[]string) []string {
	out := make([]string, 0, len(base))
	at := map[string]int{}
	add := func(kv string) {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			return
		}
		if i, seen := at[k]; seen {
			out[i] = kv
			return
		}
		at[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		add(kv)
	}
	for _, o := range overlays {
		for _, kv := range o {
			add(kv)
		}
	}
	return out
}

// envValue answers K's value in env, the last one when K repeats.
func envValue(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

func randomSuffix() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// lastLines answers out's last n lines, trimmed.
func lastLines(out []byte, n int) string {
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
