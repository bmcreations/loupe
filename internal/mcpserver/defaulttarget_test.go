package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// targetsFake answers /api/targets with rows and every other route with ok.
func targetsFake(rows string) *fakeLoupe {
	return &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/targets" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, rows)
		return true
	}}
}

// uiTarget is the ?target= the ui tool sent, or "" if it sent no /api/ui.
func uiTarget(f *fakeLoupe) string {
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "GET /api/ui?") {
			i := strings.Index(r, "target=")
			if i < 0 {
				return ""
			}
			v := r[i+len("target="):]
			if j := strings.IndexByte(v, '&'); j >= 0 {
				v = v[:j]
			}
			if u, err := url.QueryUnescape(v); err == nil {
				v = u
			}
			return v
		}
	}
	return ""
}

func TestMissingTargetDrivesTheOneRunningDevice(t *testing.T) {
	f := targetsFake(`[{"id":"SM02","state":"device","available":true},
		{"id":"avd:Pixel_9","available":true},
		{"id":"ios:0000","state":"missing","available":false}]`)
	cs, stop := connect(t, f)
	defer stop()
	res := call(t, cs, "ui", map[string]any{"interactive": true})
	if res.IsError {
		t.Fatalf("ui: %s", text(res))
	}
	if got := uiTarget(f); got != "SM02" {
		t.Fatalf("ui drove %q, want SM02; requests %v", got, f.requests())
	}
}

func TestMissingTargetWithSeveralRunningSaysSo(t *testing.T) {
	f := targetsFake(`[{"id":"SM02","state":"device","available":true},
		{"id":"sim:A","state":"device","available":true}]`)
	cs, stop := connect(t, f)
	defer stop()
	res := call(t, cs, "ui", nil)
	if !res.IsError || !strings.Contains(text(res), "2 devices are running") {
		t.Fatalf("want an error naming 2 running devices, got error=%v %q", res.IsError, text(res))
	}
	if got := uiTarget(f); got != "" {
		t.Fatalf("ui reached the server with target %q", got)
	}
}

func TestMissingTargetCountsPhoneThatNeedsCableForVideo(t *testing.T) {
	m := httpapi.NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	m.SyncIOSDevices([]ios.DeviceInfo{{UDID: "phone", OSVersion: "26.6", Transport: "localNetwork"}})
	phone := m.Targets(t.Context())[0]
	sim := httpapi.TargetInfo{ID: "sim:A", State: "device", Available: true}
	stale := phone
	stale.ID, stale.Server, stale.Reason = "peer/"+phone.ID, "peer", httpapi.ErrCodeServerDown
	for _, tc := range []struct {
		name string
		rows []httpapi.TargetInfo
		want string
	}{
		{"alone", []httpapi.TargetInfo{phone}, phone.ID},
		{"with simulator", []httpapi.TargetInfo{phone, sim}, ""},
		{"unreachable peer", []httpapi.TargetInfo{stale, sim}, sim.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := json.Marshal(tc.rows)
			if err != nil {
				t.Fatal(err)
			}
			f := targetsFake(string(rows))
			cs, stop := connect(t, f)
			defer stop()
			res := call(t, cs, "screenshot", nil)
			want := []string{"GET /api/targets"}
			if tc.want != "" {
				want = append(want, "GET /api/screenshot?target="+url.QueryEscape(tc.want))
				if res.IsError {
					t.Errorf("screenshot: %s", text(res))
				}
			} else if !res.IsError || !strings.Contains(text(res), "2 devices are running") {
				t.Errorf("want ambiguous target, got %q", text(res))
			}
			if got := f.requests(); !slices.Equal(got, want) {
				t.Fatalf("requests %v, want %v", got, want)
			}
		})
	}
}

func TestGivenTargetIsLeftAlone(t *testing.T) {
	f := targetsFake(`[]`)
	cs, stop := connect(t, f)
	defer stop()
	call(t, cs, "ui", map[string]any{"target": "sim:B"})
	if got := uiTarget(f); got != "sim:B" {
		t.Fatalf("ui drove %q, want sim:B", got)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "GET /api/targets") {
			t.Fatalf("listed targets for a call that named one: %v", f.requests())
		}
	}
}

func TestFlagTargetWinsWithoutListing(t *testing.T) {
	f := targetsFake(`[{"id":"SM02","state":"device","available":true},
		{"id":"sim:A","state":"device","available":true}]`)
	ts := httptest.NewServer(f)
	defer ts.Close()
	c, err := NewClient(ts.URL, "tok", "claude")
	if err != nil {
		t.Fatal(err)
	}
	c.noPush = true
	c.SetDefaultTarget("sim:A")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, c, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	call(t, cs, "ui", nil)
	cs.Close()
	cancel()
	<-done
	if got := uiTarget(f); got != "sim:A" {
		t.Fatalf("ui drove %q, want sim:A", got)
	}
}

// TestToolsWithoutATargetGetNoDefault: a tool whose input has no target field
// must be in noDefaultTarget. Otherwise the middleware lists targets before
// every call, fails it when no lone device is up, and adds a field the tool
// does not take.
func TestToolsWithoutATargetGetNoDefault(t *testing.T) {
	cs, stop := connect(t, &fakeLoupe{})
	defer stop()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		b, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatalf("%s: input schema %s: %v", tl.Name, b, err)
		}
		if _, ok := s.Properties["target"]; !ok && !noDefaultTarget[tl.Name] {
			t.Errorf("%s takes no target but is not in noDefaultTarget", tl.Name)
		}
	}
}

func TestTargetsToolGetsNoDefault(t *testing.T) {
	f := targetsFake(`[{"id":"SM02","state":"device","available":true}]`)
	cs, stop := connect(t, f)
	defer stop()
	if res := call(t, cs, "flags", nil); res.IsError {
		t.Fatalf("flags: %s", text(res))
	}
	for _, r := range f.requests() {
		if strings.Contains(r, "target=SM02") {
			t.Fatalf("flags got a default target: %v", f.requests())
		}
	}
}
