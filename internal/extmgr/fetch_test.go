package extmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

// fakeTools stands in for LookPath and Run, and records every Run.
type fakeTools struct {
	mu    sync.Mutex
	have  map[string]bool // tools LookPath finds, by name
	calls []fakeCall
	// reply answers a Run; nil answers empty output and no error.
	reply func(c fakeCall) ([]byte, error)
}

type fakeCall struct {
	Dir  string
	Env  []string
	Name string // the tool's base name
	Args []string
}

func (f *fakeTools) lookPath(file string) (string, error) {
	if f.have[file] {
		return "/fake/bin/" + file, nil
	}
	return "", errors.New("not found")
}

func (f *fakeTools) run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	c := fakeCall{Dir: dir, Env: env, Name: filepath.Base(name), Args: args}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.reply == nil {
		return nil, nil
	}
	return f.reply(c)
}

func (f *fakeTools) recorded() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeTools) fetcher(srv *httptest.Server) *Fetcher {
	fe := &Fetcher{LookPath: f.lookPath, Run: f.run}
	if srv != nil {
		fe.HTTP = srv.Client()
		fe.APIBase = srv.URL
	}
	return fe
}

func TestResolveFullSHAMakesNoRequest(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	tools := &fakeTools{have: map[string]bool{"gh": true, "git": true}}
	sha, err := tools.fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/repo", Ref: testSHA})
	if err != nil || sha != testSHA {
		t.Fatalf("Resolve = %q, %v", sha, err)
	}
	if hits != 0 || len(tools.recorded()) != 0 {
		t.Fatalf("made %d requests and %d runs, want none", hits, len(tools.recorded()))
	}
}

func TestResolveGitHubUnauthenticated(t *testing.T) {
	var gotPath, gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotAccept = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Accept")
		w.Write([]byte(testSHA))
	}))
	defer srv.Close()
	tools := &fakeTools{}
	sha, err := tools.fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/repo.git"})
	if err != nil || sha != testSHA {
		t.Fatalf("Resolve = %q, %v", sha, err)
	}
	if gotPath != "/repos/me/repo/commits/HEAD" || gotAuth != "" || gotAccept != "application/vnd.github.sha" {
		t.Fatalf("request path %q, auth %q, accept %q", gotPath, gotAuth, gotAccept)
	}
	_, err = tools.fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/repo", Ref: "feature/x"})
	if err != nil || gotPath != "/repos/me/repo/commits/feature/x" {
		t.Fatalf("Resolve(feature/x): path %q, %v", gotPath, err)
	}
}

func TestResolveRejectsNonSHABody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>not a sha</html>"))
	}))
	defer srv.Close()
	if sha, err := (&fakeTools{}).fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/repo"}); err == nil {
		t.Fatalf("Resolve = %q, want an error", sha)
	}
}

func TestResolveFallsBackToGhToken(t *testing.T) {
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(testSHA + "\n"))
	}))
	defer srv.Close()
	tools := &fakeTools{have: map[string]bool{"gh": true}, reply: func(c fakeCall) ([]byte, error) {
		if c.Name == "gh" && slices.Equal(c.Args, []string{"auth", "token", "--hostname", "github.com"}) {
			return []byte("tok\n"), nil
		}
		return nil, errors.New("unexpected")
	}}
	sha, err := tools.fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/private"})
	if err != nil || sha != testSHA {
		t.Fatalf("Resolve = %q, %v", sha, err)
	}
	if !slices.Equal(auths, []string{"", "Bearer tok"}) {
		t.Fatalf("Authorization headers %q, want none then the gh token", auths)
	}
}

func TestResolvePrivateWithoutCredentialsNamesFixes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer srv.Close()
	tools := &fakeTools{have: map[string]bool{"git": true}, reply: func(c fakeCall) ([]byte, error) {
		return []byte("fatal: could not read Username"), errors.New("exit status 128")
	}}
	_, err := tools.fetcher(srv).Resolve(context.Background(), Source{URL: "https://github.com/me/private"})
	if err == nil {
		t.Fatal("Resolve succeeded")
	}
	for _, want := range []string{"https://github.com/me/private", "gh auth login", "make the repo public", "gh is not on the PATH"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	calls := tools.recorded()
	if len(calls) != 1 || calls[0].Name != "git" || !slices.Equal(calls[0].Args, []string{"ls-remote", "https://github.com/me/private", "HEAD"}) {
		t.Fatalf("runs %+v, want one git ls-remote", calls)
	}
}

func TestResolveGitLsRemote(t *testing.T) {
	tools := &fakeTools{have: map[string]bool{"git": true}, reply: func(c fakeCall) ([]byte, error) {
		return []byte("1111111111111111111111111111111111111111\trefs/tags/v1\n" + testSHA + "\trefs/tags/v1^{}\n"), nil
	}}
	sha, err := tools.fetcher(nil).Resolve(context.Background(), Source{URL: "https://gitlab.example.com/me/repo", Ref: "v1"})
	if err != nil || sha != testSHA {
		t.Fatalf("Resolve = %q, %v; want the peeled tag's commit", sha, err)
	}
	tools.reply = func(c fakeCall) ([]byte, error) { return nil, nil }
	if _, err := tools.fetcher(nil).Resolve(context.Background(), Source{URL: "https://gitlab.example.com/me/repo", Ref: "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("Resolve of a missing ref: %v", err)
	}
}

func TestToolsGetLoupeEnvWithCapturedOverlay(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	t.Setenv("PATH", "/server/bin")
	tools := &fakeTools{have: map[string]bool{"git": true}, reply: func(c fakeCall) ([]byte, error) {
		return []byte(testSHA + "\tHEAD\n"), nil
	}}
	f := tools.fetcher(nil)
	f.Env = []string{"PATH=/captured/bin"}
	if _, err := f.Resolve(context.Background(), Source{URL: "https://gitlab.example.com/me/repo"}); err != nil {
		t.Fatal(err)
	}
	env := tools.recorded()[0].Env
	for _, want := range []string{"HOME=/home/tester", "PATH=/captured/bin", "GIT_TERMINAL_PROMPT=0"} {
		if !slices.Contains(env, want) {
			t.Errorf("git's env lacks %q: %q", want, env)
		}
	}
	if slices.Contains(env, "PATH=/server/bin") {
		t.Errorf("git's env kept the server's PATH alongside the captured one")
	}
}

func TestFindPrefersCapturedPath(t *testing.T) {
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := &fakeTools{have: map[string]bool{"gh": true}}
	f := tools.fetcher(nil)
	f.Env = []string{"PATH=relative:" + dir}
	if got, err := f.find("gh"); err != nil || got != gh {
		t.Fatalf("find(gh) = %q, %v; want %q", got, err, gh)
	}
	if got, err := f.find("git"); err == nil {
		t.Fatalf("find(git) = %q, want not found", got)
	}
}

// tarEntry is one entry of a test tarball.
type tarEntry struct {
	hdr  tar.Header
	body string
}

func makeTarball(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// paxGlobal is the entry GitHub puts first in every tarball.
var paxGlobal = tarEntry{hdr: tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": testSHA}}}

func tarballServer(t *testing.T, tarball []byte) (*httptest.Server, *[]string) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Write(tarball)
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func TestFetchTarballExtractsStrippedTree(t *testing.T) {
	tb := makeTarball(t,
		paxGlobal,
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: "owner-repo-abc/", Mode: 0o775}},
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "owner-repo-abc/main.go", Mode: 0o664}, body: "package main\n"},
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "owner-repo-abc/sub/build.sh", Mode: 0o775}, body: "#!/bin/sh\n"},
	)
	srv, paths := tarballServer(t, tb)
	dest := filepath.Join(t.TempDir(), "src")
	if err := (&fakeTools{}).fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/owner/repo"}, testSHA, dest); err != nil {
		t.Fatal(err)
	}
	if want := "/repos/owner/repo/tarball/" + testSHA; len(*paths) != 1 || (*paths)[0] != want {
		t.Fatalf("requests %q, want %q", *paths, want)
	}
	b, err := os.ReadFile(filepath.Join(dest, "main.go"))
	if err != nil || string(b) != "package main\n" {
		t.Fatalf("main.go = %q, %v", b, err)
	}
	for file, mode := range map[string]os.FileMode{"main.go": 0o644, "sub/build.sh": 0o755} {
		fi, err := os.Stat(filepath.Join(dest, file))
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: mode %v, %v; want %v", file, fi.Mode().Perm(), err, mode)
		}
	}
	for _, gone := range []string{"owner-repo-abc", "pax_global_header"} {
		if _, err := os.Stat(filepath.Join(dest, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists in dest", gone)
		}
	}
	assertOnly(t, filepath.Dir(dest), "src")
}

func TestFetchReplacesAnExistingDest(t *testing.T) {
	tb := makeTarball(t, paxGlobal, tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/new.go", Mode: 0o644}, body: "x"})
	srv, _ := tarballServer(t, tb)
	dest := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "old.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (&fakeTools{}).fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/o/r"}, testSHA, dest); err != nil {
		t.Fatal(err)
	}
	assertOnly(t, dest, "new.go")
}

func TestFetchTarballRejectsUnsafeEntries(t *testing.T) {
	cases := map[string]tarEntry{
		"parent":   {hdr: tar.Header{Typeflag: tar.TypeReg, Name: "../evil", Mode: 0o644}, body: "x"},
		"nested":   {hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/../../evil", Mode: 0o644}, body: "x"},
		"absolute": {hdr: tar.Header{Typeflag: tar.TypeReg, Name: "/abs", Mode: 0o644}, body: "x"},
		"symlink":  {hdr: tar.Header{Typeflag: tar.TypeSymlink, Name: "r-abc/link", Linkname: "/etc/passwd"}},
		"hardlink": {hdr: tar.Header{Typeflag: tar.TypeLink, Name: "r-abc/link", Linkname: "r-abc/main.go"}},
		"fifo":     {hdr: tar.Header{Typeflag: tar.TypeFifo, Name: "r-abc/fifo"}},
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			tb := makeTarball(t,
				paxGlobal,
				tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/main.go", Mode: 0o644}, body: "package main\n"},
				bad,
			)
			srv, _ := tarballServer(t, tb)
			parent := filepath.Join(t.TempDir(), "a", "b")
			dest := filepath.Join(parent, "src")
			err := (&fakeTools{}).fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/o/r"}, testSHA, dest)
			if err == nil {
				t.Fatal("Fetch succeeded")
			}
			t.Log(err)
			assertOnly(t, parent)
			assertOnly(t, filepath.Dir(parent), "b")
		})
	}
}

func TestFetchTarballSizeCap(t *testing.T) {
	old := maxExtractBytes
	maxExtractBytes = 10
	t.Cleanup(func() { maxExtractBytes = old })
	tb := makeTarball(t,
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/a", Mode: 0o644}, body: "123456"},
		tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/b", Mode: 0o644}, body: "123456"},
	)
	srv, _ := tarballServer(t, tb)
	parent := t.TempDir()
	err := (&fakeTools{}).fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/o/r"}, testSHA, filepath.Join(parent, "src"))
	if err == nil {
		t.Fatal("Fetch of an oversized tarball succeeded")
	}
	assertOnly(t, parent)
}

func TestFetchTarballEntryCap(t *testing.T) {
	old := maxExtractEntries
	maxExtractEntries = 2
	t.Cleanup(func() { maxExtractEntries = old })
	entries := []tarEntry{
		{hdr: tar.Header{Typeflag: tar.TypeDir, Name: "r-abc/", Mode: 0o755}},
		{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/a", Mode: 0o644}, body: "1"},
	}
	fetch := func(tb []byte) error {
		srv, _ := tarballServer(t, tb)
		parent := t.TempDir()
		err := (&fakeTools{}).fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/o/r"}, testSHA, filepath.Join(parent, "src"))
		if err != nil {
			assertOnly(t, parent)
		}
		return err
	}
	if err := fetch(makeTarball(t, entries...)); err != nil {
		t.Fatalf("Fetch of %d entries with a cap of 2: %v", len(entries), err)
	}
	entries = append(entries, tarEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "r-abc/b", Mode: 0o644}, body: "2"})
	if err := fetch(makeTarball(t, entries...)); err == nil || !strings.Contains(err.Error(), "more than 2") {
		t.Fatalf("Fetch of %d entries with a cap of 2 = %v, want a refusal", len(entries), err)
	}
}

func TestStatusErrLeavesOutTheQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/repos/o/r?access_token=hunter2")
	if err != nil {
		t.Fatal(err)
	}
	msg := statusErr(resp).Error()
	if strings.Contains(msg, "hunter2") || !strings.Contains(msg, "/repos/o/r") {
		t.Fatalf("statusErr = %q, want the path without the query", msg)
	}
}

func TestFetchOtherHostUsesGit(t *testing.T) {
	tools := &fakeTools{have: map[string]bool{"git": true}}
	dest := filepath.Join(t.TempDir(), "src")
	url := "https://gitlab.example.com/me/repo"
	if err := tools.fetcher(nil).Fetch(context.Background(), Source{URL: url}, testSHA, dest); err != nil {
		t.Fatal(err)
	}
	calls := tools.recorded()
	want := [][]string{{"init"}, {"fetch", "--depth", "1", url, testSHA}, {"checkout", "FETCH_HEAD"}}
	if len(calls) != len(want) {
		t.Fatalf("runs %+v, want %q", calls, want)
	}
	for i, c := range calls {
		if c.Name != "git" || !slices.Equal(c.Args, want[i]) {
			t.Errorf("run %d: %s %q, want git %q", i, c.Name, c.Args, want[i])
		}
		if !strings.HasPrefix(c.Dir, dest+".tmp-") {
			t.Errorf("run %d in %q, want the temporary dest", i, c.Dir)
		}
	}
	if fi, err := os.Stat(dest); err != nil || !fi.IsDir() {
		t.Fatalf("dest after git fetch: %v", err)
	}
	assertOnly(t, filepath.Dir(dest), "src")
}

func TestFetchOtherHostNamesMissingGit(t *testing.T) {
	parent := t.TempDir()
	err := (&fakeTools{}).fetcher(nil).Fetch(context.Background(), Source{URL: "https://gitlab.example.com/me/repo"}, testSHA, filepath.Join(parent, "src"))
	if err == nil || !strings.Contains(err.Error(), "git") {
		t.Fatalf("Fetch without git: %v", err)
	}
	assertOnly(t, parent)
}

func TestFetchGitHubFallsBackToGit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer srv.Close()
	tools := &fakeTools{have: map[string]bool{"git": true}}
	dest := filepath.Join(t.TempDir(), "src")
	if err := tools.fetcher(srv).Fetch(context.Background(), Source{URL: "https://github.com/me/private"}, testSHA, dest); err != nil {
		t.Fatal(err)
	}
	if calls := tools.recorded(); len(calls) != 3 || !slices.Equal(calls[1].Args, []string{"fetch", "--depth", "1", "https://github.com/me/private", testSHA}) {
		t.Fatalf("runs %+v, want git init, fetch, checkout", calls)
	}
}

// assertOnly fails unless dir holds exactly names.
func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range ents {
		got = append(got, e.Name())
	}
	slices.Sort(names)
	if !slices.Equal(got, names) {
		t.Fatalf("%s holds %q, want %q", dir, got, names)
	}
}
