package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

type stubCloudProvider struct {
	meta        cloud.ProviderMeta
	acct        cloud.AccountStatus
	catalog     cloud.Catalog
	sessions    []cloud.Session
	decorations []cloud.TargetDecoration
	stopped     bool
	relayTarget string
}

func (p *stubCloudProvider) Meta() cloud.ProviderMeta { return p.meta }
func (p *stubCloudProvider) Account(context.Context) cloud.AccountStatus {
	return p.acct
}
func (p *stubCloudProvider) Catalog(context.Context, string) (cloud.Catalog, error) {
	return p.catalog, nil
}
func (p *stubCloudProvider) Sessions(context.Context, bool) ([]cloud.Session, error) {
	return p.sessions, nil
}
func (p *stubCloudProvider) Start(_ context.Context, req cloud.StartRequest) (cloud.StartResponse, error) {
	p.sessions = append(p.sessions, cloud.Session{
		Key:       "k1",
		Provider:  p.meta.ID,
		Platform:  req.Platform,
		Model:     req.Model,
		State:     cloud.StateStarting,
		StartedAt: time.Now().UTC(),
	})
	return cloud.StartResponse{Key: "k1"}, nil
}
func (p *stubCloudProvider) Stop(_ context.Context, key string) ([]cloud.Session, error) {
	if key == "" {
		return nil, cloud.ErrBadRequest
	}
	var next []cloud.Session
	found := false
	for _, s := range p.sessions {
		if s.Key == key || s.Target == key {
			found = true
			continue
		}
		next = append(next, s)
	}
	if !found {
		return nil, cloud.ErrNotFound
	}
	p.sessions = next
	return p.sessions, nil
}
func (p *stubCloudProvider) Decorations() []cloud.TargetDecoration { return p.decorations }
func (p *stubCloudProvider) Watch(context.Context)                 {}
func (p *stubCloudProvider) StopAll(context.Context)               { p.stopped = true }
func (p *stubCloudProvider) NeedsReverseRelay(id string) bool {
	return p.relayTarget != "" && id == p.relayTarget
}

func TestCloudRoutesProvidersSessionsCatalogAccountAndUnsupported(t *testing.T) {
	mgr := NewManager(target.DefaultOptions())
	s := NewServer(mgr, fstest.MapFS{}, nil)
	reg := cloud.NewRegistry()
	stub := &stubCloudProvider{
		meta: cloud.ProviderMeta{
			ID:        "demo",
			Label:     "Demo Cloud",
			Kind:      cloud.KindADBTunnel,
			Platforms: []string{"android"},
			AuthModes: []cloud.AuthMode{cloud.AuthAPIKey},
		},
		acct: cloud.AccountStatus{CLIInstalled: true, SignedIn: true, AuthMethod: "stored"},
		catalog: cloud.Catalog{
			Models: []cloud.CatalogModel{{ID: "px9", Model: "Pixel 9", Platform: "android", Available: true}},
		},
		decorations: []cloud.TargetDecoration{{
			Placeholder: &cloud.PlaceholderRow{
				ID:     "demo-starting:k1",
				Kind:   "device",
				Label:  "Pixel 9",
				State:  cloud.StateStarting,
				Reason: "Reserving…",
				OS:     "android",
			},
			Info: cloud.Info{Provider: "demo", Key: "k1"},
		}},
		relayTarget: "localhost:5599",
	}
	reg.Register(stub)
	s.SetCloudRegistry(reg)
	h := s.Handler()

	// GET /api/cloud/providers
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cloud/providers", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("providers status = %d: %s", rec.Code, rec.Body.String())
	}
	var provs CloudProvidersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &provs); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	if len(provs.Providers) != 1 || provs.Providers[0].ID != "demo" {
		t.Fatalf("providers = %+v", provs.Providers)
	}

	// Unknown provider returns 404.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cloud/missing/sessions", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown provider status = %d, want 404", rec.Code)
	}

	// POST /api/cloud/demo/sessions -> 202
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, cloudJSONRequest(http.MethodPost, "/api/cloud/demo/sessions",
		`{"platform":"android","model":"Pixel 9"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start status = %d: %s", rec.Code, rec.Body.String())
	}

	// GET /api/cloud/demo/sessions -> 1 session
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cloud/demo/sessions", nil))
	var list CloudSessionsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Sessions) != 1 || list.Sessions[0].Key != "k1" {
		t.Fatalf("sessions = %+v", list.Sessions)
	}

	// GET /api/targets includes placeholder decorated with Cloud info.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/targets", nil))
	var targets []TargetInfo
	_ = json.Unmarshal(rec.Body.Bytes(), &targets)
	found := false
	for _, row := range targets {
		if row.ID == "demo-starting:k1" && row.Cloud != nil && row.Cloud.Provider == "demo" && row.Transport == "cloud" {
			found = true
		}
	}
	if !found {
		t.Fatalf("targets missing decorated cloud placeholder: %+v", targets)
	}

	// Unsupported optional capabilities return 501.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/cloud/demo/sessions/extend", `{"key":"k1","minutes":10}`},
		{http.MethodGet, "/api/cloud/demo/billing", ""},
		{http.MethodPost, "/api/cloud/demo/cli", ""},
		{http.MethodPost, "/api/cloud/demo/account", `{}`},
		{http.MethodDelete, "/api/cloud/demo/account", ""},
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, cloudJSONRequest(tc.method, tc.path, tc.body))
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s %s status = %d, want 501", tc.method, tc.path, rec.Code)
		}
	}

	// DELETE /api/cloud/demo/sessions?key=k1 -> 200
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", rec.Code, rec.Body.String())
	}

	// NeedsReverseRelay + StopBilledCloud delegate cleanly.
	if !reg.NeedsReverseRelay("localhost:5599") {
		t.Fatalf("expected NeedsReverseRelay true")
	}
	StopBilledCloud(context.Background(), reg)
	if !stub.stopped {
		t.Fatalf("expected StopBilledCloud to call StopAll")
	}
}

// cloudJSONRequest is a request as a well-behaved client sends it under
// -no-auth: JSON content type, no Origin.
func cloudJSONRequest(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// Under -no-auth, /api/cloud/* refuses foreign origins and non-JSON writes;
// with a token, the token decides as before.
func TestCloudNoAuthGuard(t *testing.T) {
	newHandler := func(token string) http.Handler {
		s := NewServer(NewManager(target.DefaultOptions()), fstest.MapFS{}, nil)
		s.SetToken(token)
		reg := cloud.NewRegistry()
		reg.Register(&stubCloudProvider{meta: cloud.ProviderMeta{ID: "demo", Label: "Demo", Kind: cloud.KindADBTunnel}})
		s.SetCloudRegistry(reg)
		return s.Handler()
	}
	const body = `{"platform":"android"}`
	cases := []struct {
		name   string
		token  string
		method string
		ctype  string
		origin string
		bearer string
		want   int
	}{
		{"json same-host", "", http.MethodPost, "application/json; charset=utf-8", "http://example.com", "", http.StatusAccepted},
		{"no origin", "", http.MethodPost, "application/json", "", "", http.StatusAccepted},
		{"form post", "", http.MethodPost, "application/x-www-form-urlencoded", "", "", http.StatusUnsupportedMediaType},
		{"text/plain post", "", http.MethodPost, "text/plain", "", "", http.StatusUnsupportedMediaType},
		{"no content type delete", "", http.MethodDelete, "", "", "", http.StatusUnsupportedMediaType},
		{"foreign origin", "", http.MethodPost, "application/json", "https://evil.example", "", http.StatusForbidden},
		{"foreign origin get", "", http.MethodGet, "", "https://evil.example", "", http.StatusForbidden},
		{"other port", "", http.MethodPost, "application/json", "http://example.com:8080", "", http.StatusForbidden},
		{"token auth unchanged", "tok", http.MethodPost, "text/plain", "", "tok", http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/cloud/demo/sessions", strings.NewReader(body))
			if tc.method == http.MethodDelete {
				req = httptest.NewRequest(tc.method, "/api/cloud/demo/sessions?key=k1", nil)
			}
			if tc.ctype != "" {
				req.Header.Set("Content-Type", tc.ctype)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			rec := httptest.NewRecorder()
			newHandler(tc.token).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// Error bodies carry no secret forms or control characters.
func TestWriteCloudErrorSanitizes(t *testing.T) {
	rec := httptest.NewRecorder()
	writeCloudError(rec, fmt.Errorf("%w: upstream said Authorization: Bearer abcdefghijk\x1b[0m", cloud.ErrUpstream))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
	if b := rec.Body.String(); strings.Contains(b, "abcdefghijk") || strings.Contains(b, "\\u001b") {
		t.Fatalf("body not sanitized: %s", b)
	}
}

func TestSharedTargetsExcludeOtherCloudPlaceholders(t *testing.T) {
	f := newShareFixture(t)
	reg := cloud.NewRegistry()
	reg.Register(&stubCloudProvider{
		meta: cloud.ProviderMeta{ID: "demo"},
		decorations: []cloud.TargetDecoration{
			{MatchTargetID: "dev", Info: cloud.Info{Provider: "demo", Key: "active"}},
			{Placeholder: &cloud.PlaceholderRow{ID: "pending", State: cloud.StateStarting},
				Info: cloud.Info{Provider: "demo", Key: "pending"}},
		},
	})
	f.s.SetCloudRegistry(reg)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	for _, path := range []string{"/api/targets", "/api/targets?local=1"} {
		rows := decode[[]TargetInfo](t, pdo(f.h, call{method: http.MethodGet, path: path, auth: "Bearer " + sh.AgentToken}))
		if len(rows) != 1 || rows[0].ID != "dev" || rows[0].Cloud == nil || rows[0].Cloud.Provider != "demo" {
			t.Errorf("shared %s = %+v, want only dev with its cloud provider", path, rows)
		}
	}
}

func TestCloudRegistryAutoRegistersFirebaseAndRevyl(t *testing.T) {
	mgr := NewManager(target.DefaultOptions())
	s := NewServer(mgr, fstest.MapFS{}, nil)
	rd := NewRemoteDevices(func() string { return "" }, nil, nil)
	rv := NewRevylDevices(func() string { return "" }, "", nil, nil, nil)
	s.SetRemoteDevices(rd)
	s.SetRevylDevices(rv)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cloud/providers", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var provs CloudProvidersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &provs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(provs.Providers) != 2 || provs.Providers[0].ID != "firebase" || provs.Providers[1].ID != "revyl" {
		t.Fatalf("providers = %+v, want [firebase, revyl]", provs.Providers)
	}
}

// The revyl install script gets the base environment and REVYL_* only, so
// another provider's key never reaches it.
func TestRevylInstallerEnvDropsForeignSecrets(t *testing.T) {
	t.Setenv("SAUCE_ACCESS_KEY", "foreign-secret-value")
	t.Setenv("REVYL_API_KEY", "revyl-key")
	env := strings.Join((&RevylInstaller{Home: t.TempDir()}).env(), "\n")
	if strings.Contains(env, "foreign-secret-value") {
		t.Fatal("foreign credential reached the install script")
	}
	if !strings.Contains(env, "REVYL_API_KEY=revyl-key") || !strings.Contains(env, "REVYL_NO_MODIFY_PATH=1") {
		t.Fatalf("missing REVYL_ vars: %s", env)
	}
}
