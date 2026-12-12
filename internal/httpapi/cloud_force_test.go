package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target"
)

// abandonStub adds cloud.Abandoner to the demo provider.
type abandonStub struct {
	*stubCloudProvider
	warning string
	err     error
	calls   []string
	// hook, when set, runs inside Abandon with its context.
	hook func(ctx context.Context)
}

func (a *abandonStub) Abandon(ctx context.Context, id string) ([]cloud.Session, string, error) {
	a.calls = append(a.calls, id)
	if a.hook != nil {
		a.hook(ctx)
	}
	return nil, a.warning, a.err
}

func forceHandler(p cloud.Provider) http.Handler {
	s := NewServer(NewManager(target.DefaultOptions()), fstest.MapFS{}, nil)
	reg := cloud.NewRegistry()
	reg.Register(p)
	s.SetCloudRegistry(reg)
	return s.Handler()
}

func demoStub() *stubCloudProvider {
	return &stubCloudProvider{meta: cloud.ProviderMeta{
		ID: "demo", Label: "Demo Cloud", Kind: cloud.KindADBTunnel,
		Platforms: []string{"android"}, AuthModes: []cloud.AuthMode{cloud.AuthAPIKey},
	}}
}

func TestCloudDeleteForce(t *testing.T) {
	t.Run("unsupported provider gets 501", func(t *testing.T) {
		h := forceHandler(demoStub())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1&force=true", ""))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("warning is returned", func(t *testing.T) {
		ab := &abandonStub{stubCloudProvider: demoStub(), warning: "may still be billed"}
		h := forceHandler(ab)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1&force=true", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var resp CloudSessionsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Warning != "may still be billed" || resp.Sessions == nil {
			t.Fatalf("resp = %+v", resp)
		}
		if len(ab.calls) != 1 || ab.calls[0] != "k1" {
			t.Fatalf("Abandon calls = %v", ab.calls)
		}
	})
	t.Run("target param is accepted", func(t *testing.T) {
		ab := &abandonStub{stubCloudProvider: demoStub()}
		h := forceHandler(ab)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?target=serial-1&force=true", ""))
		if rec.Code != http.StatusOK || len(ab.calls) != 1 || ab.calls[0] != "serial-1" {
			t.Fatalf("status = %d, calls = %v", rec.Code, ab.calls)
		}
		if strings.Contains(rec.Body.String(), `"warning"`) {
			t.Fatalf("empty warning serialised: %s", rec.Body.String())
		}
	})
	t.Run("errors map to HTTP status", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			want int
		}{
			{cloud.ErrNotFound, http.StatusNotFound},
			{cloud.ErrConflict, http.StatusConflict},
		} {
			h := forceHandler(&abandonStub{stubCloudProvider: demoStub(), err: tc.err})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1&force=true", ""))
			if rec.Code != tc.want {
				t.Errorf("%v: status = %d, want %d", tc.err, rec.Code, tc.want)
			}
		}
	})
	t.Run("without force the normal Stop runs", func(t *testing.T) {
		stub := demoStub()
		stub.sessions = []cloud.Session{{Key: "k1", Provider: "demo", State: cloud.StateActive}}
		ab := &abandonStub{stubCloudProvider: stub}
		h := forceHandler(ab)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1", ""))
		if rec.Code != http.StatusOK || len(ab.calls) != 0 {
			t.Fatalf("status = %d, Abandon calls = %v", rec.Code, ab.calls)
		}
	})
}

// Every provider's force gets a context that a cancelled request does not
// cancel, with a deadline, so a release in flight runs to its answer.
func TestCloudDeleteForceDetachesFromTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var during error
	var hasDeadline bool
	ab := &abandonStub{stubCloudProvider: demoStub(), hook: func(c context.Context) {
		cancel()
		during = c.Err()
		_, hasDeadline = c.Deadline()
	}}
	rec := httptest.NewRecorder()
	forceHandler(ab).ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/demo/sessions?key=k1&force=true", "").WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if during != nil {
		t.Errorf("Abandon's context ended with the request: %v", during)
	}
	if !hasDeadline {
		t.Error("Abandon's context has no deadline")
	}
}
