package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// Spans are consecutive offsets from the handler's start, so no millisecond is
// counted twice or lost between them.
func TestInstallClockSpansAddUp(t *testing.T) {
	began := time.Unix(100, 0)
	at := func(d time.Duration) time.Time { return began.Add(d) }
	c := installClock{
		began:     began,
		staged:    at(1500 * time.Microsecond),
		unpacked:  at(41700 * time.Microsecond),
		installed: at(1200 * time.Millisecond),
	}
	got := c.spans("sim:x", at(1203*time.Millisecond), at(1400900*time.Microsecond))
	want := InstallSpans{StageMs: 1, UnpackMs: 40, InstallMs: 1159, GapMs: 3, LaunchMs: 197}
	if *got != want {
		t.Errorf("spans = %+v, want %+v", *got, want)
	}
}

// slowIOSTarget takes a known time to install.
type slowIOSTarget struct {
	iosTarget
}

func (f *slowIOSTarget) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	time.Sleep(60 * time.Millisecond)
	return &target.AppInstallResult{BundleID: "dev.bmcreations.handset", Unpack: 20 * time.Millisecond}, nil
}

func TestInstallReportsSpansAndTracesTheRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(target.Options{})
	m.Register(&slowIOSTarget{iosTarget{id: "ios:phone"}})
	s := &Server{mgr: m, token: "secret", trace: tw}
	r := httptest.NewRequest(http.MethodPost, "/api/install?target=ios:phone&timings=1", strings.NewReader(ipa))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	tw.Close()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var resp InstallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	sp := resp.Spans
	if sp == nil {
		t.Fatalf("no spans in %s", w.Body)
	}
	if sp.UnpackMs != 20 || sp.InstallMs < 40 || sp.LaunchMs != 0 {
		t.Errorf("spans = %+v; want unpack 20, install at least 40, launch 0", *sp)
	}
	if got := sp.StageMs + sp.UnpackMs + sp.InstallMs; got != resp.TookMs {
		t.Errorf("stage+unpack+install = %d, tookMs = %d", got, resp.TookMs)
	}

	for _, rec := range readTraceLines(t, path) {
		if rec["kind"] != "request" {
			continue
		}
		if rec["path"] != "/api/install" || rec["method"] != "POST" || rec["status"] != float64(200) || rec["target"] != nil {
			t.Errorf("request record = %v", rec)
		}
		if took, _ := rec["tookMs"].(float64); int64(took) < resp.TookMs {
			t.Errorf("request tookMs = %v, under the install's %d", rec["tookMs"], resp.TookMs)
		}
		if _, err := time.Parse(time.RFC3339Nano, rec["start"].(string)); err != nil {
			t.Errorf("start: %v", err)
		}
		return
	}
	t.Error("no request record in the trace")
}

// wsx.Upgrade asserts http.Hijacker on the writer it is given, so a stream is
// handed the server's own.
func TestTraceRequestLeavesStreamsUnwrapped(t *testing.T) {
	s := &Server{}
	upgrade := httptest.NewRequest(http.MethodGet, "/api/hardware", nil)
	upgrade.Header.Set("Upgrade", "websocket")
	for _, r := range []*http.Request{upgrade, httptest.NewRequest(http.MethodConnect, "/api/x", nil)} {
		w := httptest.NewRecorder()
		s.traceRequest(r.URL.Path, w, r, func(got http.ResponseWriter) {
			if got != http.ResponseWriter(w) {
				t.Errorf("%s: writer was wrapped as %T", r.Method, got)
			}
		})
	}
}
