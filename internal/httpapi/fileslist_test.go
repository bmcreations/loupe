package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// dirListTarget is a pullTarget that also lists folders.
type dirListTarget struct {
	pullTarget
	listings map[string]*target.DeviceListing
}

func (l *dirListTarget) ListDeviceDir(_ context.Context, app, p string) (*target.DeviceListing, error) {
	if lst, ok := l.listings[p]; ok {
		cp := *lst
		cp.Entries = append([]target.DeviceEntry(nil), lst.Entries...)
		return &cp, nil
	}
	if _, ok := l.files[p]; ok {
		return nil, fmt.Errorf("%w: %s is a regular file", target.ErrNotAFolder, p)
	}
	return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
}

func newDirListTarget() *dirListTarget {
	return &dirListTarget{
		pullTarget: pullTarget{androidTarget: androidTarget{id: "ph"}, files: map[string]string{"/media/pkg/a": "x"}},
		listings: map[string]*target.DeviceListing{"/media/pkg": {
			Path: "/media/pkg",
			Entries: []target.DeviceEntry{
				{Name: "c.trace", Type: "file", Size: 3, Modified: 30},
				{Name: "a", Type: "file", Size: 1, Modified: 10},
				{Name: "sub", Type: "dir", Size: 4096, Modified: 20},
			},
			Skipped: 2,
		}},
	}
}

func newDirListServer(t *testing.T, l *dirListTarget) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(l)
	return &Server{mgr: m, token: "secret", claims: newClaimBook(nil)}
}

func TestFilesListsAFolder(t *testing.T) {
	s := newDirListServer(t, newDirListTarget())
	w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	var got FilesListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := FilesListResponse{Path: "/media/pkg", Total: 3, Skipped: 2, Entries: []FilesEntry{
		{Name: "a", Type: "file", Size: 1, Modified: 10},
		{Name: "c.trace", Type: "file", Size: 3, Modified: 30},
		{Name: "sub", Type: "dir", Size: 4096, Modified: 20},
	}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("listing = %+v\nwant %+v", got, want)
	}

	w = serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1&limit=2", "", nil)
	got = FilesListResponse{}
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || len(got.Entries) != 2 || got.Entries[1].Name != "c.trace" || !got.Truncated || got.Total != 3 {
		t.Errorf("limit=2: %d %+v; want a, c.trace, truncated, total 3", w.Code, got)
	}
}

// An empty folder answers [], not null.
func TestFilesListsAnEmptyFolder(t *testing.T) {
	l := newDirListTarget()
	l.listings["/media/empty"] = &target.DeviceListing{Path: "/media/empty"}
	w := serveOn(newDirListServer(t, l), http.MethodGet, "/api/files?target=ph&path=/media/empty&list=1", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"entries":[]`) {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}

func TestFilesListRefusals(t *testing.T) {
	s := newDirListServer(t, newDirListTarget())
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"path=/media/pkg&list=1&limit=0", http.StatusBadRequest},
		{"path=/media/pkg&list=1&limit=5001", http.StatusBadRequest},
		{"path=/media/pkg&list=1&limit=x", http.StatusBadRequest},
		{"path=/media/pkg/a&list=1", http.StatusBadRequest},
		{"path=/media/gone&list=1", http.StatusNotFound},
		{"path=/etc&list=1", http.StatusBadRequest},
		{"path=/media/pkg&list=1&limit=5000", http.StatusOK},
	} {
		if w := serveOn(s, http.MethodGet, "/api/files?target=ph&"+tc.query, "", nil); w.Code != tc.want {
			t.Errorf("%s: status = %d %s; want %d", tc.query, w.Code, w.Body, tc.want)
		}
	}
}

// A target that pulls but does not list answers 501 for list=1 only.
func TestFilesListUnsupportedTarget(t *testing.T) {
	s := newPullServer(t, &pullTarget{androidTarget: androidTarget{id: "ph"}, files: map[string]string{"/media/pkg/a": "x"}})
	if w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", nil); w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg/a", "", nil); w.Code != http.StatusOK {
		t.Fatalf("pull = %d: %s", w.Code, w.Body)
	}
}

func TestFilesListFollowsClaims(t *testing.T) {
	s := newDirListServer(t, newDirListTarget())
	holder := map[string]string{HeaderAgent: "a", HeaderSession: "1"}
	other := map[string]string{HeaderAgent: "b", HeaderSession: "2"}
	if rec := claimReq(s, http.MethodPost, "target=ph", "", holder); rec.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", rec.Code, rec.Body)
	}
	const url = "/api/files?target=ph&path=/media/pkg&list=1"
	if w := serveOn(s, http.MethodGet, url, "", other); w.Code != http.StatusConflict || decodeErr(t, w).Code != ErrCodeClaimed {
		t.Fatalf("other agent = %d %s; want 409 claimedBy", w.Code, w.Body)
	}
	if w := serveOn(s, http.MethodGet, url, "", holder); w.Code != http.StatusOK {
		t.Fatalf("holder = %d %s", w.Code, w.Body)
	}
	if err := s.claims.setHandsOff("ph", true); err != nil {
		t.Fatal(err)
	}
	if w := serveOn(s, http.MethodGet, url, "", holder); w.Code != http.StatusConflict || decodeErr(t, w).Code != ErrCodeHandsOff {
		t.Fatalf("holder on hands-off = %d %s; want 409 handsOff", w.Code, w.Body)
	}
}

// A person at the phone does not hold a listing off, as for a pull.
func TestFilesListPassesTheHumanHold(t *testing.T) {
	l := newDirListTarget()
	s := newDirListServer(t, l)
	sess, err := s.mgr.Acquire(t.Context(), "ph")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	id, _ := sess.AddViewer()
	_ = sess.ViewerTouch(id, session.TouchEvent{Action: 0, PointerID: 1})
	_ = sess.ViewerTouch(id, session.TouchEvent{Action: 1, PointerID: 1})
	r := httptest.NewRequest(http.MethodPost, "/api/input?target=ph", nil)
	if s.mayAct(r, "ph", "tap", s.inputCaller(r, "ph")) == nil {
		t.Fatal("a tap goes ahead; the viewer does not hold the target")
	}
	if w := serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", nil); w.Code != http.StatusOK {
		t.Fatalf("status = %d %s; want 200 while a viewer holds the target", w.Code, w.Body)
	}
}

// Every listing is traced as a pull with list and entries, refusals
// included.
func TestFilesListTraces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newDirListServer(t, newDirListTarget())
	s.trace = tw
	serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", nil)
	serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg/a&list=1", "", nil)
	serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1&limit=0", "", nil)
	holder := map[string]string{HeaderAgent: "a", HeaderSession: "1"}
	if rec := claimReq(s, http.MethodPost, "target=ph", "", holder); rec.Code != http.StatusOK {
		t.Fatalf("claim = %d %s", rec.Code, rec.Body)
	}
	serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", map[string]string{HeaderAgent: "b", HeaderSession: "2"})
	if err := s.claims.setHandsOff("ph", true); err != nil {
		t.Fatal(err)
	}
	serveOn(s, http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", "", holder)
	tw.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec["action"] == "pull" {
			recs = append(recs, rec)
		}
	}
	if len(recs) != 5 {
		t.Fatalf("pull records = %d; want 5:\n%s", len(recs), raw)
	}
	for i, rec := range recs {
		if rec["list"] != true {
			t.Errorf("record %d has no list: %v", i, rec)
		}
	}
	if recs[0]["entries"] != float64(3) || recs[0]["err"] != nil {
		t.Errorf("listing record = %v; want entries 3, no err", recs[0])
	}
	if recs[1]["err"] == nil || recs[2]["err"] == nil {
		t.Errorf("refusals not traced with err: %v / %v", recs[1], recs[2])
	}
	// Arbitration traces its own refusals; they still say what was asked.
	for i, code := range map[int]string{3: ErrCodeClaimed, 4: ErrCodeHandsOff} {
		if rec := recs[i]; rec["refused"] != code || rec["path"] != "/media/pkg" || rec["package"] != "" {
			t.Errorf("record %d = %v; want refused %s with the path and package", i, rec, code)
		}
	}
}

func TestFilesListNeedsTheToken(t *testing.T) {
	s := newDirListServer(t, newDirListTarget())
	r := httptest.NewRequest(http.MethodGet, "/api/files?target=ph&path=/media/pkg&list=1", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d; want 401", w.Code)
	}
}
