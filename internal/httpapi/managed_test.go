package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/extmgr"
)

// fakeManaged records what the routes ask of it.
type fakeManaged struct {
	mu        sync.Mutex
	adds      []extmgr.AddRequest
	removes   []string
	addErr    error
	removeErr error
	list      []extmgr.Status
}

func (f *fakeManaged) Add(_ context.Context, req extmgr.AddRequest) (extmgr.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds = append(f.adds, req)
	if f.addErr != nil {
		return extmgr.Status{}, f.addErr
	}
	return extmgr.Status{Name: req.Name, Official: true, State: "running", Port: 18492}, nil
}

func (f *fakeManaged) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes = append(f.removes, name)
	return f.removeErr
}

func (f *fakeManaged) List() []extmgr.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.list
}

func (f *fakeManaged) calls() (adds, removes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.adds), len(f.removes)
}

// managedServer is a server with pairing, so a session token can be made,
// and m as its managed extensions.
func managedServer(t *testing.T, m ManagedExtensions) (*Server, http.Handler) {
	t.Helper()
	s, h := pairingServer(t)
	s.exts = newExtensionRegistry()
	s.SetManagedExtensions(m)
	return s, h
}

// realManaged is an extmgr.Manager whose remote index is a server that
// fails, so it uses the index built into loupe and never reaches GitHub.
func realManaged(t *testing.T) *extmgr.Manager {
	t.Helper()
	idx := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(idx.Close)
	dir := t.TempDir()
	m := extmgr.New(extmgr.Config{
		Paths:   extmgr.NewPaths(dir, 1),
		Store:   extmgr.Store{Path: filepath.Join(dir, "managed-extensions.json")},
		Fetcher: &extmgr.Fetcher{IndexURL: idx.URL},
	})
	t.Cleanup(m.Shutdown)
	return m
}

const loopback = "127.0.0.1:5555"

var jsonBody = map[string]string{"Content-Type": "application/json"}

// A page in the person's browser can make a request from loopback, with the
// token cookie, and a proxy on this Mac relays requests from elsewhere: none
// of them may install code.
func TestManagedRoutesRefuseBrowsersAndProxies(t *testing.T) {
	f := &fakeManaged{}
	_, h := managedServer(t, f)
	ok := call{method: http.MethodPost, path: "/api/extensions/managed", body: `{"name":"liveswap"}`,
		auth: master, remote: loopback, header: jsonBody}
	cases := []struct {
		what string
		edit func(c *call)
		want int
	}{
		{"master token as the cookie", func(c *call) {
			c.auth, c.cookie = "", &http.Cookie{Name: tokenCookie, Value: "secret"}
		}, http.StatusForbidden},
		{"master token in ?token=", func(c *call) { c.auth, c.path = "", c.path+"?token=secret" }, http.StatusForbidden},
		{"an Origin", func(c *call) { c.origin = "https://example.com" }, http.StatusForbidden},
		{"a loopback Origin", func(c *call) { c.origin = "https://localhost:18456" }, http.StatusForbidden},
		{"X-Forwarded-For", func(c *call) {
			c.header = map[string]string{"Content-Type": "application/json", "X-Forwarded-For": "100.64.0.7"}
		}, http.StatusForbidden},
		{"Forwarded", func(c *call) {
			c.header = map[string]string{"Content-Type": "application/json", "Forwarded": "for=100.64.0.7"}
		}, http.StatusForbidden},
		{"X-Real-IP", func(c *call) {
			c.header = map[string]string{"Content-Type": "application/json", "X-Real-IP": "100.64.0.7"}
		}, http.StatusForbidden},
		{"Tailscale-User-Login", func(c *call) {
			c.header = map[string]string{"Content-Type": "application/json", "Tailscale-User-Login": "me@example.com"}
		}, http.StatusForbidden},
		{"a text/plain body", func(c *call) { c.header = map[string]string{"Content-Type": "text/plain"} }, http.StatusUnsupportedMediaType},
		{"no Content-Type", func(c *call) { c.header = nil }, http.StatusUnsupportedMediaType},
	}
	for _, c := range cases {
		req := ok
		c.edit(&req)
		if rec := pdo(h, req); rec.Code != c.want {
			t.Errorf("%s: POST = %d %s, want %d", c.what, rec.Code, rec.Body, c.want)
		}
	}
	if adds, _ := f.calls(); adds != 0 {
		t.Fatalf("refused requests reached the manager: %d adds", adds)
	}
	ok.header = map[string]string{"Content-Type": "application/json; charset=utf-8"}
	if rec := pdo(h, ok); rec.Code != http.StatusOK {
		t.Fatalf("POST with the master token = %d %s, want 200", rec.Code, rec.Body)
	}
}

// With -no-auth every caller holds the master token, so any page could
// install code: the routes are off.
func TestManagedRoutesAreOffWithNoAuth(t *testing.T) {
	f := &fakeManaged{}
	s := &Server{exts: newExtensionRegistry()}
	s.SetManagedExtensions(f)
	for _, c := range []call{
		{method: http.MethodPost, path: "/api/extensions/managed", body: `{"name":"liveswap"}`, remote: loopback, header: jsonBody},
		{method: http.MethodPost, path: "/api/extensions/managed", body: `{"name":"liveswap"}`, remote: loopback, origin: "https://example.com",
			header: map[string]string{"Content-Type": "text/plain"}},
		{method: http.MethodDelete, path: "/api/extensions/managed?name=liveswap", remote: loopback},
	} {
		rec := pdo(s.Handler(), c)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s with -no-auth = %d %s, want 403", c.method, rec.Code, rec.Body)
			continue
		}
		if e := decode[ErrorResponse](t, rec); !strings.Contains(e.Error, "-no-auth") {
			t.Errorf("%s error = %q, want it to name -no-auth", c.method, e.Error)
		}
	}
	if adds, removes := f.calls(); adds != 0 || removes != 0 {
		t.Fatalf("requests reached the manager: %d adds, %d removes", adds, removes)
	}
}

func TestManagedRoutesRequireMasterFromLoopback(t *testing.T) {
	f := &fakeManaged{}
	_, h := managedServer(t, f)
	code := mintCode(t, h, master, `{"label":"agent"}`)
	session := "Bearer " + pairBearer(t, h, code.Code).Token

	refused := []struct {
		what, auth, remote string
	}{
		{"session token from loopback", session, loopback},
		{"master token from the tailnet", master, "100.64.0.1:5555"},
		{"master token from the LAN", master, "192.168.1.20:5555"},
	}
	for _, c := range refused {
		for _, req := range []call{
			{method: http.MethodPost, path: "/api/extensions/managed", header: jsonBody, body: `{"name":"liveswap"}`},
			{method: http.MethodDelete, path: "/api/extensions/managed?name=liveswap"},
		} {
			req.auth, req.remote = c.auth, c.remote
			rec := pdo(h, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s = %d %s, want 403", c.what, req.method, rec.Code, rec.Body)
				continue
			}
			if e := decode[ErrorResponse](t, rec); e.Error != "managed extensions take the master token from this machine" {
				t.Errorf("%s: %s error = %q", c.what, req.method, e.Error)
			}
		}
	}
	if adds, removes := f.calls(); adds != 0 || removes != 0 {
		t.Fatalf("refused requests reached the manager: %d adds, %d removes", adds, removes)
	}

	for _, remote := range []string{loopback, "[::1]:5555"} {
		rec := pdo(h, call{method: http.MethodPost, path: "/api/extensions/managed", header: jsonBody, auth: master, remote: remote,
			body: `{"name":"liveswap","ref":"main","env":{"JAVA_HOME":"/jdk"}}`})
		if rec.Code != http.StatusOK {
			t.Fatalf("POST from %s = %d %s, want 200", remote, rec.Code, rec.Body)
		}
		if st := decode[extmgr.Status](t, rec); st.Name != "liveswap" || st.State != "running" {
			t.Errorf("POST from %s answered %+v", remote, st)
		}
		rec = pdo(h, call{method: http.MethodDelete, path: "/api/extensions/managed?name=liveswap", auth: master, remote: remote})
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE from %s = %d %s, want 200", remote, rec.Code, rec.Body)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	want := extmgr.AddRequest{Name: "liveswap", Ref: "main", Env: map[string]string{"JAVA_HOME": "/jdk"}}
	if len(f.adds) != 2 || f.adds[0].Name != want.Name || f.adds[0].Ref != want.Ref || f.adds[0].Env["JAVA_HOME"] != "/jdk" {
		t.Errorf("adds = %+v, want two of %+v", f.adds, want)
	}
	if !slices.Equal(f.removes, []string{"liveswap", "liveswap"}) {
		t.Errorf("removes = %v", f.removes)
	}
}

func TestManagedUnknownNameIs404WithNames(t *testing.T) {
	_, h := managedServer(t, realManaged(t))
	rec := pdo(h, call{method: http.MethodPost, path: "/api/extensions/managed", header: jsonBody, auth: master, remote: loopback,
		body: `{"name":"nosuch"}`})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST = %d %s, want 404", rec.Code, rec.Body)
	}
	e := decode[ErrorResponse](t, rec)
	if !slices.Contains(e.Names, "liveswap") {
		t.Errorf("names = %v, want liveswap among them", e.Names)
	}
	want := (&extmgr.UnknownError{Name: "nosuch", Names: e.Names}).Error()
	if e.Error != want {
		t.Errorf("error = %q, want %q", e.Error, want)
	}
}

func TestManagedEnvOutsideAllowlistIs400(t *testing.T) {
	_, h := managedServer(t, realManaged(t))
	for _, body := range []string{
		`{"name":"liveswap","env":{"HOME":"/x"}}`,
		`{"name":"liveswap","env":{"DYLD_INSERT_LIBRARIES":"/x"}}`,
		`{"name":"Not A Name"}`,
		`{"name":"stub","url":"file:///tmp/stub"}`,
		`{"name":`,
	} {
		rec := pdo(h, call{method: http.MethodPost, path: "/api/extensions/managed", header: jsonBody, auth: master, remote: loopback, body: body})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d %s, want 400", body, rec.Code, rec.Body)
		}
	}
}

func TestManagedAddErrorsMapToStatus(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{
		{&extmgr.RegisteredElsewhereError{Name: "liveswap", URL: "http://127.0.0.1:9"}, http.StatusConflict},
		{extmgr.ErrShutdown, http.StatusServiceUnavailable},
		{context.DeadlineExceeded, http.StatusBadGateway},
	} {
		_, h := managedServer(t, &fakeManaged{addErr: c.err})
		rec := pdo(h, call{method: http.MethodPost, path: "/api/extensions/managed", header: jsonBody, auth: master, remote: loopback,
			body: `{"name":"liveswap"}`})
		if rec.Code != c.want {
			t.Errorf("Add error %v: %d %s, want %d", c.err, rec.Code, rec.Body, c.want)
		}
		if e := decode[ErrorResponse](t, rec); e.Error != c.err.Error() {
			t.Errorf("Add error %v: body error %q", c.err, e.Error)
		}
	}
}

func TestExtensionsListIncludesManaged(t *testing.T) {
	f := &fakeManaged{list: []extmgr.Status{{Name: "liveswap", Official: true, State: "running", Port: 18492}}}
	s, h := managedServer(t, f)
	if _, err := s.exts.register(ExtensionRequest{Name: "liveswap", URL: "http://127.0.0.1:18492"}); err != nil {
		t.Fatal(err)
	}
	// Any token reads the list; only the routes that change it are gated.
	rec := pdo(h, call{method: http.MethodGet, path: "/api/extensions", auth: master})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	got := decode[ExtensionsResponse](t, rec)
	if len(got.Extensions) != 1 || got.Extensions[0].Name != "liveswap" {
		t.Errorf("extensions = %+v", got.Extensions)
	}
	if len(got.Managed) != 1 || got.Managed[0].Name != "liveswap" || got.Managed[0].Port != 18492 {
		t.Errorf("managed = %+v", got.Managed)
	}

	// A server with no manager, and one managing nothing, leave managed out.
	for _, s := range []*Server{extServer(), func() *Server { s, _ := managedServer(t, &fakeManaged{}); return s }()} {
		rec := extDo(s, http.MethodGet, "/api/extensions", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET = %d %s", rec.Code, rec.Body)
		}
		if _, ok := decode[map[string]any](t, rec)["managed"]; ok {
			t.Errorf("managed present with nothing managed: %s", rec.Body)
		}
	}
}

func TestManagedDeleteNotManagedIs404(t *testing.T) {
	_, h := managedServer(t, realManaged(t))
	rec := pdo(h, call{method: http.MethodDelete, path: "/api/extensions/managed?name=liveswap", auth: master, remote: loopback})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE = %d %s, want 404", rec.Code, rec.Body)
	}
	if e := decode[ErrorResponse](t, rec); e.Error != extmgr.ErrNotManaged.Error() {
		t.Errorf("error = %q", e.Error)
	}
}

func TestManagedRoutesWithoutAManagerAre503(t *testing.T) {
	s := extServer()
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := httptest.NewRequest(method, "/api/extensions/managed?name=liveswap", nil)
		req.Header.Set("Authorization", "Bearer secret")
		req.RemoteAddr = loopback
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d %s, want 503", method, rec.Code, rec.Body)
		}
	}
}

func TestRegisteredExtensionsAndDrop(t *testing.T) {
	s := extServer()
	if _, err := s.exts.register(ExtensionRequest{Name: "liveswap", URL: "http://127.0.0.1:18492/"}); err != nil {
		t.Fatal(err)
	}
	if got := s.RegisteredExtensions(); len(got) != 1 || got["liveswap"] != "http://127.0.0.1:18492/" {
		t.Fatalf("RegisteredExtensions = %v", got)
	}
	s.DropExtension("liveswap")
	if got := s.RegisteredExtensions(); len(got) != 0 {
		t.Fatalf("after DropExtension: %v", got)
	}
}
