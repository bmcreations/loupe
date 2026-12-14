package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

type fakeSnapTarget struct {
	id   string
	kind string

	mu    sync.Mutex
	snaps map[string]target.SnapshotInfo
	loads []string
}

func (f *fakeSnapTarget) ID() string        { return f.id }
func (f *fakeSnapTarget) Kind() target.Kind { return target.KindEmulator }
func (f *fakeSnapTarget) Label() string     { return f.id }
func (f *fakeSnapTarget) Open(context.Context, target.Options) (target.Stream, error) {
	return nil, nil
}
func (f *fakeSnapTarget) SnapshotKind() string                          { return f.kind }
func (f *fakeSnapTarget) MaxSnapshots() int                             { return 4 }
func (f *fakeSnapTarget) NeedsStreamReset(context.Context, string) bool { return true }

func (f *fakeSnapTarget) ListSnapshots(context.Context) ([]target.SnapshotInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]target.SnapshotInfo, 0, len(f.snaps))
	for _, s := range f.snaps {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeSnapTarget) SaveSnapshot(_ context.Context, name string, opts target.SnapshotSaveOptions) (target.SnapshotSaveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snaps == nil {
		f.snaps = map[string]target.SnapshotInfo{}
	}
	kind := f.kind
	if opts.App != "" {
		kind = target.SnapshotKindApp
	}
	info := target.SnapshotInfo{
		Name:      name,
		Kind:      kind,
		App:       opts.App,
		SizeBytes: 1024,
		CreatedAt: time.Now().UTC(),
	}
	f.snaps[name] = info
	return target.SnapshotSaveResult{Snapshot: info}, nil
}

func (f *fakeSnapTarget) LoadSnapshot(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.snaps[name]; !ok {
		return target.ErrSnapshotNotFound
	}
	f.loads = append(f.loads, name)
	return nil
}

func (f *fakeSnapTarget) DeleteSnapshot(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.snaps[name]; !ok {
		return target.ErrSnapshotNotFound
	}
	delete(f.snaps, name)
	return nil
}

func TestVersionReportsSnapshotsCapability(t *testing.T) {
	mgr := NewManager(target.Options{})
	s := NewServer(mgr, fstest.MapFS{}, nil)
	s.SetVersion("v0.13.0")

	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var got VersionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Capabilities, "snapshots") {
		t.Fatalf("capabilities = %v, want snapshots", got.Capabilities)
	}
}

func TestSnapshotsCRUDAndArbitration(t *testing.T) {
	mgr := NewManager(target.Options{})
	ft := &fakeSnapTarget{id: "avd:test_avd", kind: target.SnapshotKindVM}
	mgr.Register(ft)
	s := NewServer(mgr, fstest.MapFS{}, nil)
	h := s.Handler()

	doReq := func(method, path, body, agent, sess string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer tok")
		if agent != "" {
			r.Header.Set(HeaderAgent, agent)
		}
		if sess != "" {
			r.Header.Set(HeaderSession, sess)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Claim target as agent-a.
	if w := doReq(http.MethodPost, "/api/claims?target=avd:test_avd", "", "agent-a", "sess-a"); w.Code != http.StatusOK {
		t.Fatalf("claim status = %d: %s", w.Code, w.Body.String())
	}

	// Another agent is refused 409 on save.
	if w := doReq(http.MethodPost, "/api/snapshots?target=avd:test_avd", `{"name":"s1"}`, "agent-b", "sess-b"); w.Code != http.StatusConflict {
		t.Fatalf("other agent save status = %d, want 409", w.Code)
	}

	// Reserved name rejected 400.
	if w := doReq(http.MethodPost, "/api/snapshots?target=avd:test_avd", `{"name":"loupe-warm"}`, "agent-a", "sess-a"); w.Code != http.StatusBadRequest {
		t.Fatalf("reserved name status = %d, want 400", w.Code)
	}

	// Save s1 as claiming agent.
	w := doReq(http.MethodPost, "/api/snapshots?target=avd:test_avd", `{"name":"s1"}`, "agent-a", "sess-a")
	if w.Code != http.StatusCreated {
		t.Fatalf("save status = %d: %s", w.Code, w.Body.String())
	}

	// List returns s1.
	w = doReq(http.MethodGet, "/api/snapshots?target=avd:test_avd", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", w.Code, w.Body.String())
	}
	var list SnapshotsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Snapshots) != 1 || list.Snapshots[0].Name != "s1" || list.Kind != target.SnapshotKindVM {
		t.Fatalf("unexpected list: %+v", list)
	}

	// Load s1 succeeds.
	if w := doReq(http.MethodPost, "/api/snapshots/s1/load?target=avd:test_avd", "", "agent-a", "sess-a"); w.Code != http.StatusOK {
		t.Fatalf("load status = %d: %s", w.Code, w.Body.String())
	}

	// Load missing returns 404.
	if w := doReq(http.MethodPost, "/api/snapshots/missing/load?target=avd:test_avd", "", "agent-a", "sess-a"); w.Code != http.StatusNotFound {
		t.Fatalf("load missing status = %d, want 404", w.Code)
	}

	// Delete s1 returns 204.
	if w := doReq(http.MethodDelete, "/api/snapshots/s1?target=avd:test_avd", "", "agent-a", "sess-a"); w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d: %s", w.Code, w.Body.String())
	}
}
