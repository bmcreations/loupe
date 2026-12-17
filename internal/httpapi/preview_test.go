package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
	"github.com/bmcreations/loupe/internal/trace"
)

const previewID = apksim.Prefix + "demo"

// previewFake is an apksim simulator: Boot brings adbd up with a new boot
// sequence, Launch starts the engine and draws the app's window, and Stop
// takes both down.
type previewFake struct {
	*lifeTarget
	mu         sync.Mutex
	up         bool
	seq        uint64
	pid, pids  int
	win        target.AppWindow
	tree       *target.Node
	fatal      bool
	installErr error
	launchErr  error
	// onInstall runs inside Install, onBoot inside Boot, and onPIDs once
	// inside the next EnginePIDs.
	onInstall func(ctx context.Context) error
	onBoot    func(ctx context.Context) error
	onPIDs    func()
	onInspect func()
	boots     atomic.Int32
	installs  atomic.Int32
	launches  atomic.Int32
	windows   atomic.Int32
	inspects  atomic.Int32
}

func (f *previewFake) Boot(ctx context.Context) error {
	f.boots.Add(1)
	f.mu.Lock()
	hook := f.onBoot
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	err := f.lifeTarget.Boot(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && !f.up {
		f.up, f.seq = true, f.seq+1
	}
	return err
}

func (f *previewFake) Stop(ctx context.Context) error {
	err := f.lifeTarget.Stop(ctx)
	f.mu.Lock()
	f.up, f.pid = false, 0
	f.mu.Unlock()
	return err
}

func (f *previewFake) BootsOnOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.up
}

func (f *previewFake) BootSeq() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq
}

func (f *previewFake) EnginePIDs() ([]int, error) {
	f.mu.Lock()
	hook := f.onPIDs
	f.onPIDs = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pid == 0 {
		return nil, nil
	}
	return []int{f.pid}, nil
}

func (f *previewFake) EngineUp() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pid != 0
}

func (f *previewFake) AppWindow(_ context.Context, pkg string) (target.AppWindow, error) {
	f.windows.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if pkg != "com.example.app" {
		return target.AppWindow{}, nil
	}
	return f.win, nil
}

func (f *previewFake) FatalLogged(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fatal, nil
}

func (f *previewFake) Inspect(context.Context) (*target.UI, error) {
	f.inspects.Add(1)
	f.mu.Lock()
	hook := f.onInspect
	f.onInspect = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &target.UI{Root: f.tree}, nil
}

func (f *previewFake) Install(ctx context.Context, _ []string, _ target.InstallOptions) (*target.InstallResult, error) {
	f.installs.Add(1)
	f.mu.Lock()
	hook := f.onInstall
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	return &target.InstallResult{}, f.installErr
}

func (f *previewFake) Launch(context.Context, string, string) (*target.LaunchResult, error) {
	f.launches.Add(1)
	if f.launchErr != nil {
		return nil, f.launchErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pid == 0 {
		f.pids++
		f.pid = 1000 + f.pids
	}
	f.win = target.AppWindow{Shown: true, DrawsFinished: 1}
	f.tree = &target.Node{Text: "Hello preview", Bounds: [4]int{0, 0, 100, 100}}
	return &target.LaunchResult{}, nil
}

func (f *previewFake) CheckLaunch(string, string) error { return nil }

func (f *previewFake) set(fn func(*previewFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// newPreviewServer serves one previewFake that is up with an old build's
// engine running, on a fake clock that each sleep moves forward.
func newPreviewServer(t *testing.T, tw *trace.Writer) (*Server, *previewFake) {
	t.Helper()
	m := NewManager(target.Options{})
	m.SetTrace(tw)
	f := &previewFake{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: previewID}}, up: true, seq: 1, pid: 900}
	m.Register(f)
	s := &Server{mgr: m, trace: tw}
	m.SetOnUnregister(s.previews.drop)
	var clock atomic.Int64
	s.previews.now = func() time.Time { return time.Unix(0, clock.Load()) }
	s.previews.sleep = func(ctx context.Context, d time.Duration) error {
		clock.Add(int64(d))
		return ctx.Err()
	}
	s.previews.alive = func(pid int) bool {
		pids, _ := f.EnginePIDs()
		return len(pids) == 1 && pids[0] == pid
	}
	t.Cleanup(m.Shutdown)
	return s, f
}

func startPreview(t *testing.T, s *Server, id string) PreviewStartResponse {
	t.Helper()
	w := doRecord(s, http.MethodPost, "/api/preview/start?target="+id, nil)
	var out PreviewStartResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || !strings.HasPrefix(out.Ticket, "pv_") {
		t.Fatalf("start = %d %s", w.Code, w.Body.String())
	}
	return out
}

func previewBody(name string) (io.Reader, string) {
	var b strings.Builder
	mw := multipart.NewWriter(&b)
	fw, _ := mw.CreateFormFile("apk", "app-debug.apk")
	io.WriteString(fw, apk+name)
	mw.Close()
	return strings.NewReader(b.String()), mw.FormDataContentType()
}

func postPreview(s *Server, ticket, apk, extra string) *httptest.ResponseRecorder {
	body, ct := previewBody(apk)
	r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+ticket+extra, body)
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func previewStatusOf(t *testing.T, s *Server, query string) PreviewStatus {
	t.Helper()
	w := doRecord(s, http.MethodGet, "/api/preview?target="+previewID+query, nil)
	var out PreviewStatus
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	return out
}

func decodeFail(t *testing.T, w *httptest.ResponseRecorder) PreviewFailed {
	t.Helper()
	var out PreviewFailed
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body.String(), err)
	}
	return out
}

// guardArmed reports whether the reopen guard refuses a new session.
func guardArmed(t *testing.T, s *Server) bool {
	t.Helper()
	_, err := s.mgr.Acquire(t.Context(), previewID)
	if err == nil {
		s.mgr.Release(previewID)
	}
	return errors.Is(err, ErrJustShutDown)
}

func TestPreviewTicketRules(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	other := &previewFake{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: apksim.Prefix + "other"}}, up: true, seq: 1}
	s.mgr.Register(other)
	s.mgr.Register(&lifeTarget{describingTarget: describingTarget{id: "avd:a"}})

	if w := doRecord(s, http.MethodPost, "/api/preview/start?target=avd:a", nil); w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), ErrCodePreviewUnsupported) {
		t.Errorf("start on an AVD = %d %s", w.Code, w.Body.String())
	}
	if w := postPreview(s, "", "apk", ""); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), ErrCodeTicketRequired) {
		t.Errorf("no ticket = %d %s", w.Code, w.Body.String())
	}
	if w := postPreview(s, "pv_never", "apk", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), ErrCodeTicketUnknown) {
		t.Errorf("unknown ticket = %d %s", w.Code, w.Body.String())
	}
	elsewhere := startPreview(t, s, other.id)
	if w := postPreview(s, elsewhere.Ticket, "apk", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), ErrCodeTicketUnknown) {
		t.Errorf("another target's ticket = %d %s", w.Code, w.Body.String())
	}
	first := startPreview(t, s, previewID)
	for _, e := range []string{"&expect=", "&expect=" + strings.Repeat("x", previewExpectMax+1)} {
		if w := postPreview(s, first.Ticket, "apk", e); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), ErrCodeExpectInvalid) {
			t.Errorf("%q = %d %s", e[:min(len(e), 12)], w.Code, w.Body.String())
		}
	}
	second := startPreview(t, s, previewID)
	if second.Start != first.Start+1 || second.Prewarm != "running" {
		t.Errorf("second start = %+v after %+v", second, first)
	}
	w := postPreview(s, first.Ticket, "apk", "")
	if f := decodeFail(t, w); w.Code != http.StatusConflict || f.Code != ErrCodeSuperseded || f.Start != first.Start || f.LatestStart != second.Start {
		t.Errorf("old ticket = %d %+v", w.Code, f)
	}
	if got := previewStatusOf(t, s, ""); got.State != "none" || got.LatestStart != second.Start {
		t.Errorf("refusals changed the record: %+v", got)
	}
}

// TestPreviewOldTicketsStaySuperseded posts the first of 66 tickets: it is
// superseded however many starts came after it.
func TestPreviewOldTicketsStaySuperseded(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	first := startPreview(t, s, previewID)
	var last PreviewStartResponse
	for range 65 {
		last = startPreview(t, s, previewID)
	}
	w := postPreview(s, first.Ticket, "apk", "")
	if f := decodeFail(t, w); w.Code != http.StatusConflict || f.Code != ErrCodeSuperseded || f.Start != first.Start || f.LatestStart != last.Start {
		t.Errorf("first of 66 = %d %s", w.Code, w.Body)
	}
	// A ticket that is not one loupe signed stays unknown.
	flip := "0"
	if strings.HasSuffix(first.Ticket, "0") {
		flip = "1"
	}
	forged := first.Ticket[:len(first.Ticket)-1] + flip
	if w := postPreview(s, forged, "apk", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), ErrCodeTicketUnknown) {
		t.Errorf("altered ticket = %d %s", w.Code, w.Body)
	}
}

func TestPreviewRestartsTheEngineAndVerifies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s, f := newPreviewServer(t, tw)
	tk := startPreview(t, s, previewID)
	w := postPreview(s, tk.Ticket, "build-a", "&expect=Hello")
	tw.Close()
	var ok PreviewReady
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil {
		t.Fatalf("preview = %d %s", w.Code, w.Body.String())
	}
	if !ok.Restarted || ok.Reused || ok.Readiness != "text" || ok.Package != "com.example.app" || len(ok.SHA256) != 64 {
		t.Errorf("answer = %+v", ok)
	}
	// 250 ms of holding at 25 ms is 11 passing samples.
	if ok.Samples < 11 {
		t.Errorf("samples = %d; want the 250 ms hold", ok.Samples)
	}
	if f.stops.Load() != 1 || f.installs.Load() != 1 || f.launches.Load() != 1 {
		t.Errorf("stops %d installs %d launches %d", f.stops.Load(), f.installs.Load(), f.launches.Load())
	}
	if guardArmed(t, s) || s.previews.preparing(previewID) {
		t.Error("the guard or the preparing flag outlived the run")
	}
	st := previewStatusOf(t, s, "&sha256="+strings.ToUpper(ok.SHA256)+"&expect=Hello")
	if st.State != "ready" || st.Match == nil || !*st.Match || st.Start != tk.Start {
		t.Errorf("GET = %+v", st)
	}
	var actions []string
	for _, rec := range readTraceLines(t, path) {
		if a, _ := rec["action"].(string); strings.HasPrefix(a, "preview") {
			actions = append(actions, a)
			if rec["action"] == "preview" && (rec["outcome"] != "ready" || rec["settledMs"] == nil || rec["samples"] == nil) {
				t.Errorf("preview record = %v", rec)
			}
		}
	}
	raw, _ := json.Marshal(readTraceLines(t, path))
	if strings.Join(actions, ",") != "preview-start,preview" || strings.Contains(string(raw), tk.Ticket) || strings.Contains(string(raw), "Hello preview") {
		t.Errorf("trace = %s", raw)
	}
}

func TestPreviewPrewarmedSimulatorIsNotStopped(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	f.set(func(f *previewFake) { f.up, f.pid = false, 0 })
	tk := startPreview(t, s, previewID)
	if tk.Prewarm != "booting" {
		t.Fatalf("prewarm = %q", tk.Prewarm)
	}
	for deadline := time.Now().Add(5 * time.Second); f.BootSeq() != 2; {
		if time.Now().After(deadline) {
			t.Fatal("the prewarm never booted")
		}
		time.Sleep(time.Millisecond)
	}
	w := postPreview(s, tk.Ticket, "build-a", "")
	var ok PreviewReady
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil || ok.Restarted || ok.Readiness != "auto" {
		t.Fatalf("preview = %d %s", w.Code, w.Body.String())
	}
	if f.stops.Load() != 0 || f.BootSeq() != 2 {
		t.Errorf("stops %d seq %d; want the prewarmed boot used as is", f.stops.Load(), f.BootSeq())
	}
	// A failed record names no engine either, so the next build on the
	// same engine-free simulator is not a restart.
	f.set(func(f *previewFake) { f.pid, f.launchErr = 0, errors.New("no launch") })
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-b", ""); w.Code == http.StatusOK {
		t.Fatalf("failed launch = %d %s", w.Code, w.Body.String())
	}
	f.set(func(f *previewFake) { f.pid, f.launchErr = 0, nil })
	ok = PreviewReady{}
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil || ok.Restarted {
		t.Errorf("after a failed run = %d %s", w.Code, w.Body.String())
	}
}

func TestPreviewReusesTheSameBuild(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK {
		t.Fatalf("first = %d %s", w.Code, w.Body.String())
	}
	tk := startPreview(t, s, previewID)
	w := postPreview(s, tk.Ticket, "build-a", "")
	var ok PreviewReady
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil || !ok.Reused || ok.Samples != 1 || ok.Start != tk.Start {
		t.Fatalf("same build = %d %s", w.Code, w.Body.String())
	}
	if f.installs.Load() != 1 || f.stops.Load() != 1 {
		t.Errorf("reuse installed or stopped: installs %d stops %d", f.installs.Load(), f.stops.Load())
	}
	// Text the screen does not hold is no reuse: the run restarts and then
	// answers expectMissing.
	w = postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "&expect=Nope")
	if fl := decodeFail(t, w); w.Code != http.StatusGatewayTimeout || fl.Code != ErrCodeExpectMissing || f.stops.Load() != 2 || f.installs.Load() != 2 {
		t.Errorf("reuse with missing text = %d %+v, stops %d installs %d", w.Code, fl, f.stops.Load(), f.installs.Load())
	}
	if w = postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK || f.installs.Load() != 3 {
		t.Fatalf("after the failure = %d %s", w.Code, w.Body.String())
	}
	// A dead engine is not reused: the app went Back and its engine exited
	// on its own. GET answers unconfirmed, and the POST starts a new engine
	// with nothing to stop, which still counts as a restart.
	f.set(func(f *previewFake) { f.pid = 0 })
	if st := previewStatusOf(t, s, ""); st.State != "unconfirmed" {
		t.Errorf("GET after the engine went = %+v", st)
	}
	stops := f.stops.Load()
	w = postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	ok = PreviewReady{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil || ok.Reused || !ok.Restarted || f.installs.Load() != 4 || f.stops.Load() != stops {
		t.Errorf("after the engine went = %d %s, stops %d", w.Code, w.Body.String(), f.stops.Load()-stops)
	}
}

func TestPreviewStageInstallAndLaunchFailures(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	body, ct := previewBody("x")
	r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&ticket="+startPreview(t, s, previewID).Ticket, body)
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if fl := decodeFail(t, w); w.Code != http.StatusUnprocessableEntity || fl.Stage != "stage" {
		t.Errorf("unreadable package = %d %+v", w.Code, fl)
	}
	if st := previewStatusOf(t, s, ""); st.State != "none" || f.stops.Load() != 0 {
		t.Errorf("a stage failure changed something: %+v stops %d", st, f.stops.Load())
	}

	f.installErr = &target.InstallError{Code: "INSTALL_FAILED_VERSION_DOWNGRADE", Reason: "older version"}
	w = postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	if fl := decodeFail(t, w); w.Code != http.StatusUnprocessableEntity || fl.Stage != "install" || fl.Code != "INSTALL_FAILED_VERSION_DOWNGRADE" {
		t.Errorf("refused install = %d %+v", w.Code, fl)
	}
	if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Stage != "install" {
		t.Errorf("record after the refusal = %+v", st)
	}

	f.installErr, f.launchErr = nil, errors.New("am start failed")
	tk := startPreview(t, s, previewID)
	w = postPreview(s, tk.Ticket, "build-a", "")
	if fl := decodeFail(t, w); w.Code != http.StatusBadGateway || fl.Stage != "launch" {
		t.Errorf("launch failure = %d %+v", w.Code, fl)
	}
	if guardArmed(t, s) || s.previews.preparing(previewID) {
		t.Error("a failed run left the guard or the flag")
	}

	// The same ticket may post again after a failure.
	f.set(func(f *previewFake) { f.launchErr = nil })
	if w = postPreview(s, tk.Ticket, "build-a", ""); w.Code != http.StatusOK {
		t.Errorf("retry under the same ticket = %d %s", w.Code, w.Body.String())
	}
}

// TestPreviewNewerTicketAtEveryStage issues a newer ticket at each
// checkpoint. The run answers superseded, and the record is the old one
// before step 4 and failed after it.
func TestPreviewNewerTicketAtEveryStage(t *testing.T) {
	for _, stage := range []string{"reuse", "stop", "boot", "install", "launch", "ready", "publish"} {
		t.Run(stage, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			if stage == "reuse" {
				if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK {
					t.Fatalf("first = %d", w.Code)
				}
			}
			fired := false
			s.previews.step = func(id, at string) {
				if at == stage && !fired {
					fired = true
					startPreview(t, s, id)
				}
			}
			w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-b", "")
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded || fl.LatestStart != fl.Start+1 {
				t.Fatalf("= %d %s", w.Code, w.Body.String())
			}
			st := previewStatusOf(t, s, "")
			want := "failed"
			if stage == "reuse" {
				want = "ready"
			} else if stage == "stop" {
				want = "none"
			}
			if st.State != want {
				t.Errorf("record = %+v; want %s", st, want)
			}
			if guardArmed(t, s) || s.previews.preparing(previewID) {
				t.Error("the guard or the flag outlived the run")
			}
			_ = f
		})
	}
}

// TestPreviewOlderRunFinishingLastChangesNothing uploads an older build
// slowly, so it finishes after the newer one is ready.
func TestPreviewOlderRunFinishingLastChangesNothing(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	old := startPreview(t, s, previewID)
	full, ct := previewBody("build-a")
	pr, pw := io.Pipe()
	done := make(chan *httptest.ResponseRecorder)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+old.Ticket, pr)
		r.Header.Set("Content-Type", ct)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		done <- w
	}()
	io.CopyN(pw, full, 10)
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-b", ""); w.Code != http.StatusOK {
		t.Fatalf("newer = %d %s", w.Code, w.Body.String())
	}
	ready := previewStatusOf(t, s, "")
	io.Copy(pw, full)
	pw.Close()
	w := <-done
	if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded {
		t.Errorf("older = %d %s", w.Code, w.Body.String())
	}
	if after := previewStatusOf(t, s, ""); after.State != "ready" || after.SHA256 != ready.SHA256 || after.Start != ready.Start {
		t.Errorf("record = %+v; want %+v", after, ready)
	}
}

// TestPreviewHandsTheGuardToTheWaitingRun supersedes a run while the newer
// one waits for the target: the guard stays armed between the two.
func TestPreviewHandsTheGuardToTheWaitingRun(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	newer := make(chan string)
	entered := make(chan struct{})
	var reuses atomic.Int32
	var handed, armed bool
	s.previews.step = func(id, at string) {
		switch {
		case at == "install" && reuses.Load() == 1:
			newer <- startPreview(t, s, id).Ticket
			// Let the newer POST register and block on the lock.
			<-entered
			time.Sleep(50 * time.Millisecond)
		case at == "reuse" && reuses.Add(1) == 2:
			handed, armed = s.previews.preparing(id), guardArmed(t, s)
		}
	}
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "") }()
	var ticket string
	select {
	case ticket = <-newer:
	case w := <-first:
		t.Fatalf("older ended before the install = %d %s", w.Code, w.Body.String())
	}
	second := make(chan *httptest.ResponseRecorder)
	go func() {
		close(entered)
		second <- postPreview(s, ticket, "build-b", "")
	}()
	if w := <-first; w.Code != http.StatusConflict {
		t.Fatalf("older = %d %s", w.Code, w.Body.String())
	}
	if w := <-second; w.Code != http.StatusOK {
		t.Fatalf("newer = %d %s", w.Code, w.Body.String())
	}
	if !handed || !armed {
		t.Errorf("between the runs: preparing %v, guard %v; want both kept", handed, armed)
	}
	if guardArmed(t, s) || s.previews.preparing(previewID) {
		t.Error("the guard outlived the newer run")
	}
}

func TestPreviewRefusalsStopTheRun(t *testing.T) {
	cases := []struct {
		name, stage, want string
		refuse            func(*Server)
	}{
		{"claim before step 4", "reuse", "none", func(s *Server) { s.claims.take(previewID, "codex", "other", "") }},
		{"claim after step 4", "install", "failed", func(s *Server) { s.claims.take(previewID, "codex", "other", "") }},
		{"hands off after step 4", "launch", "failed", func(s *Server) { s.claims.setHandsOff(previewID, true) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			f.set(func(f *previewFake) { f.pid = 0 }) // prewarmed: the install is the first change
			s.claims = newClaimBook(nil)
			s.previews.step = func(_, at string) {
				if at == c.stage {
					c.refuse(s)
				}
			}
			w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
			if w.Code != http.StatusConflict {
				t.Fatalf("= %d %s", w.Code, w.Body.String())
			}
			if st := previewStatusOf(t, s, ""); st.State != c.want {
				t.Errorf("record = %+v; want %s", st, c.want)
			}
			if guardArmed(t, s) || s.previews.preparing(previewID) {
				t.Error("the guard or the flag outlived the run")
			}
		})
	}
}

// A preview waits out the human hold like any driving call; the hold
// itself is covered with the other arbitrated actions.
func TestPreviewIsHeld(t *testing.T) {
	if !arbitrated("preview") || !held("preview") {
		t.Error("preview skips the claims or the human hold")
	}
}

// TestPreviewYieldsToAPersonsShutdown shuts the simulator down mid-run. The
// shutdown goes ahead, keeps its own guard, and the run ends with shutdown.
func TestPreviewYieldsToAPersonsShutdown(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	var boot, shut *httptest.ResponseRecorder
	s.previews.step = func(_, at string) {
		if at == "launch" && shut == nil {
			boot = doRecord(s, http.MethodPost, "/api/devices/boot?target="+previewID, nil)
			s.explicitStart(httptest.NewRequest(http.MethodGet, "/ws?start=1&target="+previewID, nil), previewID)
			if !guardArmed(t, s) {
				t.Error("start=1 lifted the guard while a preview prepared")
			}
			start := doRecord(s, http.MethodPost, "/api/preview/start?target="+previewID, nil)
			if !strings.Contains(start.Body.String(), `"prewarm":"skipped"`) {
				t.Errorf("start during a run = %s", start.Body.String())
			}
			shut = doRecord(s, http.MethodPost, "/api/devices/shutdown?target="+previewID, nil)
		}
	}
	w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	if boot.Code != http.StatusConflict {
		t.Errorf("boot during a run = %d %s", boot.Code, boot.Body.String())
	}
	if shut.Code != http.StatusOK || f.stops.Load() != 2 {
		t.Errorf("shutdown during a run = %d, stops %d", shut.Code, f.stops.Load())
	}
	if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded && fl.Code != ErrCodeShutdown {
		t.Errorf("run = %d %s", w.Code, w.Body.String())
	}
	if !guardArmed(t, s) {
		t.Error("the run lifted the guard the shutdown armed")
	}
}

func TestPreviewStatusStates(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	if st := previewStatusOf(t, s, ""); st.State != "none" {
		t.Fatalf("before = %+v", st)
	}
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK {
		t.Fatalf("preview = %d", w.Code)
	}
	if st := previewStatusOf(t, s, "&expect=Nope"); st.State != "unconfirmed" {
		t.Errorf("missing text = %+v", st)
	}
	inspects, windows := f.inspects.Load(), f.windows.Load()
	if st := previewStatusOf(t, s, "&sha256=00"); st.State != "ready" || st.Match == nil || *st.Match {
		t.Errorf("other hash = %+v", st)
	}
	if f.inspects.Load() != inspects+1 || f.windows.Load() != windows {
		t.Errorf("a GET read %d trees and %d windows; want one tree", f.inspects.Load()-inspects, f.windows.Load()-windows)
	}
	f.set(func(f *previewFake) { f.pid = 0 })
	if st := previewStatusOf(t, s, ""); st.State != "unconfirmed" {
		t.Errorf("dead engine = %+v", st)
	}
	f.set(func(f *previewFake) { f.pid = 1001; f.seq++ })
	if st := previewStatusOf(t, s, ""); st.State != "stale" || st.StaleBy != "shutdown" {
		t.Errorf("new boot = %+v", st)
	}
	f.set(func(f *previewFake) { f.seq-- })
	s.previews.stale(previewID, "launch", "com.example.app")
	if st := previewStatusOf(t, s, ""); st.State != "ready" {
		t.Errorf("relaunch of the same app = %+v", st)
	}
	s.previews.stale(previewID, "install", "")
	if st := previewStatusOf(t, s, ""); st.State != "stale" || st.StaleBy != "install" {
		t.Errorf("outside install = %+v", st)
	}
}

func TestPreviewStatusLongPoll(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	before := previewStatusOf(t, s, "")
	go func() {
		time.Sleep(20 * time.Millisecond)
		startPreview(t, s, previewID)
	}()
	began := time.Now()
	after := previewStatusOf(t, s, "&wait=5000&seq="+jsonNumber(before.Seq))
	if after.Seq <= before.Seq || after.LatestStart != 1 || time.Since(began) > 4*time.Second {
		t.Errorf("long-poll = %+v after %+v", after, before)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest(http.MethodGet, "/api/preview?target="+previewID+"&wait=5000&seq="+jsonNumber(after.Seq), nil).WithContext(ctx)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Body.Len() != 0 {
		t.Errorf("a gone caller got %s", w.Body.String())
	}
}

func jsonNumber(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestPreviewShareScope(t *testing.T) {
	if perm, ok := scopedRoute(http.MethodGet, "/api/preview"); !ok || perm != pairing.PermView {
		t.Errorf("GET = %q %v", perm, ok)
	}
	for _, p := range []string{"/api/preview", "/api/preview/start"} {
		if _, ok := scopedRoute(http.MethodPost, p); ok {
			t.Errorf("a share guest may POST %s", p)
		}
	}
	if !scopedTargetRoute("/api/preview") {
		t.Error("GET /api/preview is not bound to the share's target")
	}
}

// TestPreviewLeavesNoStagedFiles runs a preview to each end and checks the
// staged upload is gone and the guard cleared every time.
func TestPreviewLeavesNoStagedFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cases := []struct {
		name string
		at   func(s *Server, f *previewFake, cancel func())
		code int
	}{
		{"ready", nil, http.StatusOK},
		{"install failed", func(_ *Server, f *previewFake, _ func()) {
			f.set(func(f *previewFake) { f.installErr = errors.New("adb went away") })
		}, http.StatusBadGateway},
		{"superseded", func(s *Server, _ *previewFake, _ func()) { startPreview(t, s, previewID) }, http.StatusConflict},
		{"canceled", func(_ *Server, _ *previewFake, cancel func()) { cancel() }, http.StatusConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.at != nil {
				s.previews.step = func(_, at string) {
					if at == "install" {
						c.at(s, f, cancel)
					}
				}
			}
			body, ct := previewBody("build-a")
			r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+startPreview(t, s, previewID).Ticket, body).WithContext(ctx)
			r.Header.Set("Content-Type", ct)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != c.code {
				t.Errorf("= %d %s", w.Code, w.Body.String())
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Errorf("staged files left: %v", left)
			}
			if guardArmed(t, s) || s.previews.preparing(previewID) {
				t.Error("the guard or the flag outlived the run")
			}
		})
	}
}

// TestPreviewScopedLongPollEndsWithTheShare holds a share guest's long-poll
// and ends the share under it, by a revoke and by the deadline.
func TestPreviewScopedLongPollEndsWithTheShare(t *testing.T) {
	for _, end := range []string{"revoke", "deadline"} {
		t.Run(end, func(t *testing.T) {
			sf := newShareFixture(t)
			sf.s.mgr.Register(&previewFake{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: previewID}}, up: true, seq: 1, pid: 900})
			body := `{"target":"` + previewID + `","perm":"view","agent":true}`
			if end == "deadline" {
				body = `{"target":"` + previewID + `","perm":"view","agent":true,"ttlSeconds":1}`
			}
			sh := sf.create(t, body)
			auth := "Bearer " + sh.AgentToken
			for _, c := range []call{
				{method: http.MethodPost, path: "/api/preview/start?target=" + previewID},
				{method: http.MethodPost, path: "/api/preview?target=" + previewID + "&ticket=pv_x"},
				{method: http.MethodGet, path: "/api/preview?target=dev"},
			} {
				c.auth = auth
				if rec := pdo(sf.h, c); rec.Code != http.StatusForbidden {
					t.Errorf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
				}
			}
			first := pdo(sf.h, call{method: http.MethodGet, path: "/api/preview?target=" + previewID, auth: auth})
			var cur PreviewStatus
			if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &cur) != nil {
				t.Fatalf("scoped GET: %d %s", first.Code, first.Body)
			}
			done := make(chan *httptest.ResponseRecorder)
			go func() {
				done <- pdo(sf.h, call{method: http.MethodGet, path: fmt.Sprintf("/api/preview?target=%s&seq=%d&wait=25s", previewID, cur.Seq), auth: auth})
			}()
			began := time.Now()
			if end == "revoke" {
				time.Sleep(50 * time.Millisecond)
				if rec := pdo(sf.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
					t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
				}
			}
			select {
			case rec := <-done:
				if strings.Contains(rec.Body.String(), `"state"`) {
					t.Errorf("an ended share got preview state: %s", rec.Body)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the long-poll outlived its share")
			}
			if d := time.Since(began); d > 3*time.Second {
				t.Errorf("the long-poll ended %v after it began", d)
			}
		})
	}
}

// TestPreviewScopedReadEndsWithTheShareDuringTheTreeRead revokes a guest's
// share while its GET reads the tree. The GET must not answer the state.
func TestPreviewScopedReadEndsWithTheShareDuringTheTreeRead(t *testing.T) {
	sf := newShareFixture(t)
	f := &previewFake{lifeTarget: &lifeTarget{describingTarget: describingTarget{id: previewID}}, up: true, seq: 1, pid: 900}
	f.tree = &target.Node{Text: "Hello preview", Bounds: [4]int{0, 0, 100, 100}}
	sf.s.mgr.Register(f)
	sf.s.previews.alive = func(pid int) bool { return pid == 900 }
	sf.s.previews.mu.Lock()
	sf.s.previews.stateLocked(previewID).rec = previewRecord{state: "ready", bootSeq: 1, pid: 900}
	sf.s.previews.mu.Unlock()
	sh := sf.create(t, `{"target":"`+previewID+`","perm":"view","agent":true}`)
	auth := "Bearer " + sh.AgentToken
	if rec := pdo(sf.h, call{method: http.MethodGet, path: "/api/preview?target=" + previewID, auth: auth}); !strings.Contains(rec.Body.String(), `"state":"ready"`) {
		t.Fatalf("scoped GET before the revoke = %d %s", rec.Code, rec.Body)
	}
	f.set(func(f *previewFake) {
		f.onInspect = func() {
			if rec := pdo(sf.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
				t.Errorf("revoke: %d %s", rec.Code, rec.Body)
			}
		}
	})
	rec := pdo(sf.h, call{method: http.MethodGet, path: "/api/preview?target=" + previewID, auth: auth})
	f.set(func(f *previewFake) {
		if f.onInspect != nil {
			t.Fatal("the GET never read the tree")
		}
	})
	if strings.Contains(rec.Body.String(), `"state"`) {
		t.Errorf("a share that ended during the tree read got preview state: %d %s", rec.Code, rec.Body)
	}
}

func TestPreviewUnregisterForgetsTickets(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	tk := startPreview(t, s, previewID)
	s.mgr.Unregister(previewID)
	s.mgr.Register(f)
	if w := postPreview(s, tk.Ticket, "build-a", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), ErrCodeTicketUnknown) {
		t.Errorf("ticket after a delete = %d %s", w.Code, w.Body.String())
	}
}

// scriptProbe plays one sample per step of its script.
type scriptProbe struct {
	steps []scriptStep
	i     int
	clock *time.Duration
}

type scriptStep struct {
	pid   int
	win   target.AppWindow
	shown bool
	text  string
	fatal bool
	// logErr and treeErr fail the log and tree reads.
	logErr, treeErr bool
	// delay is how long the step's tree read takes.
	delay time.Duration
	// others are engines the process table lists beside pid.
	others []int
}

func (p *scriptProbe) cur() scriptStep { return p.steps[min(p.i, len(p.steps)-1)] }
func (p *scriptProbe) BootSeq() uint64 { return 1 }
func (p *scriptProbe) EngineUp() bool  { return p.cur().pid != 0 }
func (p *scriptProbe) EnginePIDs() ([]int, error) {
	if p.cur().pid == 0 {
		return nil, nil
	}
	return append([]int{p.cur().pid}, p.cur().others...), nil
}
func (p *scriptProbe) AppWindow(context.Context, string) (target.AppWindow, error) {
	return p.cur().win, nil
}
func (p *scriptProbe) FatalLogged(context.Context) (bool, error) {
	if p.cur().logErr {
		return false, errors.New("logcat failed")
	}
	return p.cur().fatal, nil
}
func (p *scriptProbe) Inspect(context.Context) (*target.UI, error) {
	c := p.cur()
	*p.clock += c.delay
	if c.treeErr {
		p.i++
		return nil, errors.New("dump failed")
	}
	n := &target.Node{Text: c.text}
	if c.shown {
		n.Bounds = [4]int{0, 0, 10, 10}
	}
	p.i++
	return &target.UI{Root: n}, nil
}

func runSampler(steps []scriptStep, expect *string) sampleResult {
	return runSamplerFor(steps, expect, time.Second)
}

func runSamplerFor(steps []scriptStep, expect *string, deadline time.Duration) sampleResult {
	var clock time.Duration
	p := &scriptProbe{steps: steps, clock: &clock}
	probe := previewProbe{PreviewHost: p, Inspector: p, alive: func(pid int) bool { return p.cur().pid == pid }}
	return sampleReadiness(context.Background(), probe, sampleOpts{
		pkg: "com.example.app", expect: expect, deadline: deadline,
		now:   func() time.Time { return time.Unix(0, int64(clock)) },
		sleep: func(context.Context, time.Duration) error { clock += previewInterval; return nil },
		check: func() *previewFail { return nil },
	})
}

func TestPreviewSampler(t *testing.T) {
	drawn := scriptStep{pid: 7, win: target.AppWindow{Shown: true, DrawsFinished: 1}, shown: true, text: "Hi"}
	undrawn := scriptStep{pid: 7, win: target.AppWindow{Shown: true}, shown: true}
	hi, bye := "Hi", "Bye"
	t.Run("undrawn then drawn settles", func(t *testing.T) {
		r := runSampler([]scriptStep{undrawn, undrawn, drawn}, nil)
		if r.fail != nil || r.firstDrawn != 2*previewInterval || r.settled != r.firstDrawn+previewHold {
			t.Errorf("%+v", r)
		}
	})
	fails := []struct {
		name   string
		steps  []scriptStep
		expect *string
		code   string
	}{
		{"never drawn", []scriptStep{undrawn}, nil, ErrCodeNotReady},
		{"window not shown", []scriptStep{{pid: 7, win: target.AppWindow{DrawsFinished: 3}, shown: true}}, nil, ErrCodeNotReady},
		{"empty tree", []scriptStep{{pid: 7, win: drawn.win}}, nil, ErrCodeNotReady},
		{"no engine", []scriptStep{{}}, nil, ErrCodeNotReady},
		{"two engines then", []scriptStep{drawn, {pid: 8, win: drawn.win, shown: true}}, nil, ErrCodeEngineExited},
		{"fatal", []scriptStep{drawn, drawn, {pid: 7, win: drawn.win, shown: true, fatal: true}}, nil, ErrCodeCrashed},
		{"expect missing", []scriptStep{drawn}, &bye, ErrCodeExpectMissing},
		{"one pass, then the deadline", []scriptStep{drawn, undrawn}, nil, ErrCodeNotReady},
		{"fatal before a draw", []scriptStep{{pid: 7, win: undrawn.win, shown: true, fatal: true}}, nil, ErrCodeCrashed},
		{"every log read fails", []scriptStep{{pid: 7, win: drawn.win, shown: true, logErr: true}}, nil, ErrCodeNotReady},
	}
	for _, c := range fails {
		t.Run(c.name, func(t *testing.T) {
			r := runSampler(c.steps, c.expect)
			if r.fail == nil || r.fail.resp.Code != c.code || r.fail.stage != "ready" || r.fail.signals == nil {
				t.Errorf("fail = %+v", r.fail)
			}
		})
	}
	t.Run("the deciding log read fails", func(t *testing.T) {
		// The sample that would settle cannot read the log; the next one
		// can, and settles the hold that kept running.
		failing := drawn
		failing.logErr = true
		steps := []scriptStep{drawn}
		for range previewHold / previewInterval {
			steps = append(steps, drawn)
		}
		steps = append(steps, failing, drawn)
		r := runSampler(steps, nil)
		if r.fail != nil || r.settled != previewHold+previewInterval {
			t.Errorf("settled %v, fail %+v", r.settled, r.fail)
		}
	})
	t.Run("fatal while the tree cannot be read", func(t *testing.T) {
		// The periodic log check does not wait on a tree read.
		r := runSampler([]scriptStep{{pid: 7, treeErr: true, fatal: true}}, nil)
		if r.fail == nil || r.fail.resp.Code != ErrCodeCrashed || r.samples != 1 {
			t.Errorf("samples %d, fail %+v", r.samples, r.fail)
		}
	})
	t.Run("a hold that ends past the deadline", func(t *testing.T) {
		r := runSamplerFor([]scriptStep{drawn}, nil, previewHold-time.Millisecond)
		if r.fail == nil || r.fail.resp.Code != ErrCodeNotReady {
			t.Errorf("settled %v, fail %+v", r.settled, r.fail)
		}
		if r := runSamplerFor([]scriptStep{drawn}, nil, previewHold); r.fail != nil || r.settled != previewHold {
			t.Errorf("at the deadline: settled %v, fail %+v", r.settled, r.fail)
		}
	})
	t.Run("the hold starts when the first pass is read", func(t *testing.T) {
		slow := drawn
		slow.delay = 300 * time.Millisecond
		r := runSampler([]scriptStep{slow, drawn}, nil)
		if r.fail != nil || r.firstDrawn != slow.delay || r.settled != slow.delay+previewHold {
			t.Errorf("firstDrawn %v, settled %v, fail %+v", r.firstDrawn, r.settled, r.fail)
		}
	})
	t.Run("expect missing needs the rest of the rule held", func(t *testing.T) {
		// The app draws only on the last sample before the deadline.
		var steps []scriptStep
		for range time.Second/previewInterval - 1 {
			steps = append(steps, undrawn)
		}
		steps = append(steps, drawn)
		r := runSampler(steps, &bye)
		if r.fail == nil || r.fail.resp.Code != ErrCodeNotReady {
			t.Errorf("fail = %+v", r.fail)
		}
	})
	t.Run("expect found", func(t *testing.T) {
		if r := runSampler([]scriptStep{drawn}, &hi); r.fail != nil || r.expectAt != 0 {
			t.Errorf("%+v", r)
		}
	})
	t.Run("falling draws restart the hold", func(t *testing.T) {
		more := drawn
		more.win.DrawsFinished = 5
		steps := []scriptStep{more, more, more, drawn}
		r := runSampler(steps, nil)
		if r.fail != nil || r.settled != 3*previewInterval+previewHold {
			t.Errorf("settled %v", r.settled)
		}
	})
}

// TestPreviewSamplerExpectMissing pins when a deadline blames the caller's
// text: only after the rest of the rule held for 250 ms inside the deadline,
// on one engine, with a clean log read, and a clean read at the deadline.
// scriptProbe moves to the next step in Inspect, so the log reads a sample
// makes after its tree read, and the read at the deadline, see the next step.
func TestPreviewSamplerExpectMissing(t *testing.T) {
	drawn := scriptStep{pid: 7, win: target.AppWindow{Shown: true, DrawsFinished: 1}, shown: true, text: "Hi"}
	bye := "Bye"
	// repeat is n copies of s.
	repeat := func(s scriptStep, n int) []scriptStep {
		out := make([]scriptStep, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	// The hold completes on sample hold, the first to begin 250 ms after
	// sample 0. The last sample of a 1 s deadline is sample last.
	hold := int(previewHold / previewInterval)
	last := int(time.Second / previewInterval)
	logErr, fatal, slow := drawn, drawn, drawn
	logErr.logErr, fatal.fatal, slow.delay = true, true, 10*time.Millisecond
	twoEngines := drawn
	twoEngines.others = []int{8}

	cases := []struct {
		name     string
		steps    []scriptStep
		deadline time.Duration
		code     string
	}{
		{"the hold completes after a 249 ms deadline", []scriptStep{drawn}, previewHold - time.Millisecond, ErrCodeNotReady},
		{"the hold completes at a 250 ms deadline", []scriptStep{drawn}, previewHold, ErrCodeExpectMissing},
		{"the deciding reads end past the deadline", append(repeat(drawn, hold), slow, drawn), previewHold + 5*time.Millisecond, ErrCodeNotReady},
		{"every log read fails", []scriptStep{logErr}, time.Second, ErrCodeNotReady},
		{"the deciding log read fails once", append(repeat(drawn, hold+1), logErr, drawn), time.Second, ErrCodeExpectMissing},
		{"the read at the deadline fails", append(repeat(drawn, last+1), logErr), time.Second, ErrCodeNotReady},
		{"a second engine is listed", []scriptStep{drawn, twoEngines}, time.Second, ErrCodeNotReady},
		{"a fatal line at the deadline", append(repeat(drawn, last+1), fatal), time.Second, ErrCodeCrashed},
		{"clean reads for 1 s", []scriptStep{drawn}, time.Second, ErrCodeExpectMissing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := runSamplerFor(c.steps, &bye, c.deadline)
			if r.fail == nil || r.fail.resp.Code != c.code || r.fail.stage != "ready" || r.fail.signals == nil {
				t.Fatalf("samples %d, fail %+v", r.samples, r.fail)
			}
			want := http.StatusGatewayTimeout
			if c.code == ErrCodeCrashed {
				want = http.StatusBadGateway
			}
			if r.fail.status != want {
				t.Errorf("status %d, want %d", r.fail.status, want)
			}
		})
	}
}

func TestPreviewHeadIsARead(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	ticket := startPreview(t, s, previewID).Ticket
	if w := postPreview(s, ticket, "apk-1", ""); w.Code != http.StatusOK {
		t.Fatalf("prepare: %d %s", w.Code, w.Body)
	}
	installs, seq := f.installs.Load(), s.previews.byID[previewID].seq
	body, ct := previewBody("apk-2")
	r := httptest.NewRequest(http.MethodHead, "/api/preview?target="+previewID+"&ticket="+ticket+"&package=com.example.app", body)
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("HEAD: %d", w.Code)
	}
	s.previews.mu.Lock()
	st := s.previews.byID[previewID]
	got, runs := st.seq, len(st.runs)
	s.previews.mu.Unlock()
	if f.installs.Load() != installs || got != seq || runs != 0 {
		t.Errorf("HEAD changed the preview: installs %d -> %d, seq %d -> %d, runs %d", installs, f.installs.Load(), seq, got, runs)
	}
}

// postPreviewParts posts one APK part per content, the first as the base,
// with ?package=com.example.app.
func postPreviewParts(s *Server, ticket string, parts ...string) *httptest.ResponseRecorder {
	var b strings.Builder
	mw := multipart.NewWriter(&b)
	for i, part := range parts {
		fw, _ := mw.CreateFormFile("apk", fmt.Sprintf("part%d.apk", i))
		io.WriteString(fw, apk+part)
	}
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+ticket, strings.NewReader(b.String()))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// TestPreviewPackageFromEveryPart has aapt2 refuse one part. ?package= stands
// in only when aapt2 is missing, so the run fails before it touches the
// prepared build.
func TestPreviewPackageFromEveryPart(t *testing.T) {
	aapt2 := filepath.Join(t.TempDir(), "aapt2")
	script := "#!/bin/sh\nif grep -q truncated \"$3\"; then echo 'not a zip' >&2; exit 1; fi\n" +
		"if grep -q other \"$3\"; then echo com.example.other; exit 0; fi\necho com.example.app\n"
	if err := os.WriteFile(aapt2, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		parts []string
	}{
		{"a truncated APK with package=", []string{"truncated"}},
		{"a truncated split", []string{"base-2", "split-truncated"}},
		{"a split of another package", []string{"base-2", "split-other"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			s.SetAAPT2(aapt2)
			if w := postPreview(s, startPreview(t, s, previewID).Ticket, "apk-1", ""); w.Code != http.StatusOK {
				t.Fatalf("prepare: %d %s", w.Code, w.Body)
			}
			stops, installs := f.stops.Load(), f.installs.Load()
			w := postPreviewParts(s, startPreview(t, s, previewID).Ticket, c.parts...)
			var fl PreviewFailed
			json.Unmarshal(w.Body.Bytes(), &fl)
			if w.Code != http.StatusUnprocessableEntity || fl.Stage != "stage" {
				t.Errorf("= %d %s", w.Code, w.Body)
			}
			if st := previewStatusOf(t, s, ""); st.State != "ready" || f.stops.Load() != stops || f.installs.Load() != installs {
				t.Errorf("record %q, stops %d -> %d, installs %d -> %d", st.State, stops, f.stops.Load(), installs, f.installs.Load())
			}
		})
	}
}

// TestPreviewReuseReadinessIsThisCalls reuses a build verified with text
// without expect: the answer is auto, and the record keeps text.
func TestPreviewReuseReadinessIsThisCalls(t *testing.T) {
	s, _ := newPreviewServer(t, nil)
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "&expect=Hello"); w.Code != http.StatusOK {
		t.Fatalf("first = %d %s", w.Code, w.Body)
	}
	var ok PreviewReady
	w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ok) != nil || !ok.Reused || ok.Readiness != "auto" {
		t.Errorf("reuse without expect = %d %s", w.Code, w.Body)
	}
	if st := previewStatusOf(t, s, ""); st.Readiness != "text" {
		t.Errorf("record readiness %q, want text", st.Readiness)
	}
}

// postPreviewRaw posts apk under query, with no package= added.
func postPreviewRaw(s *Server, query, apk string) *httptest.ResponseRecorder {
	body, ct := previewBody(apk)
	r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+query, body)
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// waitInstall makes Install block until its context ends, and returns a
// channel closed when it is entered.
func waitInstall(f *previewFake) chan struct{} {
	installing := make(chan struct{})
	var once sync.Once
	f.set(func(f *previewFake) {
		f.onInstall = func(ctx context.Context) error {
			once.Do(func() { close(installing) })
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
				return errors.New("the install was never canceled")
			}
		}
	})
	return installing
}

// TestPreviewSameTicketRetryLeavesTheRunAlone posts a ticket a second time
// while its first POST installs. The retry fails at staging, and the first
// run keeps its guard and can still be superseded at once.
func TestPreviewSameTicketRetryLeavesTheRunAlone(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	installing := waitInstall(f)
	tk := startPreview(t, s, previewID)
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- postPreview(s, tk.Ticket, "build-a", "") }()
	<-installing
	if w := postPreviewRaw(s, "&ticket="+tk.Ticket, "x"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("retry = %d %s", w.Code, w.Body.String())
	}
	if !guardArmed(t, s) || !s.previews.preparing(previewID) {
		t.Error("the retry's failure lifted the first run's guard")
	}
	began := time.Now()
	startPreview(t, s, previewID)
	w := <-first
	if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded || time.Since(began) > time.Second {
		t.Errorf("first after a newer start = %d %+v after %v", w.Code, fl, time.Since(began))
	}
}

// TestPreviewDuringTheEngineScan issues a newer ticket, or takes a claim,
// while the run reads the process table. The run must not go on to stop or
// boot the simulator.
func TestPreviewDuringTheEngineScan(t *testing.T) {
	cases := []struct {
		name, code string
		act        func(t *testing.T, s *Server)
	}{
		{"newer ticket", ErrCodeSuperseded, func(t *testing.T, s *Server) { startPreview(t, s, previewID) }},
		{"claim", ErrCodeClaimed, func(_ *testing.T, s *Server) { s.claims.take(previewID, "codex", "other", "") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			s.claims = newClaimBook(nil)
			f.set(func(f *previewFake) { f.onPIDs = func() { c.act(t, s) } })
			w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != c.code {
				t.Errorf("= %d %s; want 409 %s", w.Code, w.Body.String(), c.code)
			}
			if f.stops.Load() != 0 || f.boots.Load() != 0 {
				t.Errorf("stops %d boots %d after the scan lost the run", f.stops.Load(), f.boots.Load())
			}
			if guardArmed(t, s) || s.previews.preparing(previewID) {
				t.Error("the guard or the flag outlived the run")
			}
		})
	}
}

// TestPreviewAfterAPersonsShutdown shuts the simulator down after the run's
// point of no return, and nothing else happens: no newer ticket. A shutdown
// leaves the boot sequence as it was, so the run must notice it some other
// way, must not boot the simulator again, and must leave the guard.
func TestPreviewAfterAPersonsShutdown(t *testing.T) {
	cases := []struct {
		name   string
		pid    int
		during func(f *previewFake, shut func())
	}{
		{"at the boot checkpoint", 0, nil},
		{"during the engine scan", 900, func(f *previewFake, shut func()) { f.onPIDs = shut }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			var shut *httptest.ResponseRecorder
			do := func() { shut = doRecord(s, http.MethodPost, "/api/devices/shutdown?target="+previewID, nil) }
			f.set(func(f *previewFake) {
				f.pid = c.pid
				if c.during != nil {
					c.during(f, do)
				}
			})
			if c.during == nil {
				s.previews.step = func(_, at string) {
					if at == "boot" && shut == nil {
						do()
					}
				}
			}
			w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
			if shut == nil || shut.Code != http.StatusOK {
				t.Fatalf("shutdown = %v", shut)
			}
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeShutdown {
				t.Errorf("run = %d %s; want 409 shutdown", w.Code, w.Body.String())
			}
			if f.boots.Load() != 0 {
				t.Errorf("boots %d after the person's shutdown", f.boots.Load())
			}
			if !guardArmed(t, s) {
				t.Error("the run lifted the guard the shutdown armed")
			}
		})
	}
}

// TestPreviewShutdownDuringTheBoot shuts the target down while the run's Boot
// waits, then lets Boot fail as apksim's does when its engine is stopped. The
// run answers 409 shutdown at stage boot, with or without an engine of its
// own to stop first, and takes no step after it. A boot that fails with no
// shutdown still answers 502 with no code.
func TestPreviewShutdownDuringTheBoot(t *testing.T) {
	for _, pid := range []int{0, 900} {
		t.Run(fmt.Sprintf("engine %d", pid), func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			entered, shutDone := make(chan struct{}), make(chan struct{})
			f.set(func(f *previewFake) {
				f.pid = pid
				f.onBoot = func(ctx context.Context) error {
					// The engine is starting, so the shutdown route takes it.
					f.mu.Lock()
					f.up = true
					f.mu.Unlock()
					close(entered)
					select {
					case <-shutDone:
						return errors.New("apksim " + previewID + ": stopped while booting")
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(3 * time.Second):
						return errors.New("the shutdown never came")
					}
				}
			})
			ticket := startPreview(t, s, previewID).Ticket
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- postPreview(s, ticket, "build-a", "") }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("the run never booted")
			}
			gen := s.mgr.lifeGen(previewID)
			shut := doRecord(s, http.MethodPost, "/api/devices/shutdown?target="+previewID, nil)
			close(shutDone)
			w := <-done
			if shut.Code != http.StatusOK || s.mgr.lifeGen(previewID) != gen+1 {
				t.Fatalf("shutdown = %d %s, lifeGen %d after %d", shut.Code, shut.Body.String(), s.mgr.lifeGen(previewID), gen)
			}
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeShutdown || fl.Stage != "boot" {
				t.Errorf("run = %d %s; want 409 shutdown at stage boot", w.Code, w.Body.String())
			}
			if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Stage != "boot" || st.Code != ErrCodeShutdown {
				t.Errorf("record = %+v; want failed at boot with code shutdown", st)
			}
			if f.boots.Load() != 1 || f.installs.Load() != 0 || f.launches.Load() != 0 {
				t.Errorf("boots %d installs %d launches %d; want the one boot and nothing after", f.boots.Load(), f.installs.Load(), f.launches.Load())
			}
			if !guardArmed(t, s) {
				t.Error("the run lifted the guard the shutdown armed")
			}
		})
	}
	t.Run("boot error alone", func(t *testing.T) {
		s, f := newPreviewServer(t, nil)
		f.set(func(f *previewFake) {
			f.onBoot = func(context.Context) error { return errors.New("the system image is still downloading") }
		})
		w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
		if fl := decodeFail(t, w); w.Code != http.StatusBadGateway || fl.Code != "" || fl.Stage != "boot" {
			t.Errorf("run = %d %s; want 502 at stage boot with no code", w.Code, w.Body.String())
		}
		if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Stage != "boot" || st.Code != "" {
			t.Errorf("record = %+v; want failed at boot with no code", st)
		}
	})
}

// holdInstall makes Install signal entered, wait for release and then fail as
// apksim's install did when a shutdown killed it (starts 3 and 5 of the
// shutdown-live check), whatever its context.
func holdInstall(f *previewFake) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	f.set(func(f *previewFake) {
		f.onInstall = func(context.Context) error {
			close(entered)
			select {
			case <-release:
			case <-time.After(3 * time.Second):
			}
			return &target.InstallError{Code: "INSTALL_FAILED_INTERNAL_ERROR", Reason: "droidsim install exit -15"}
		}
	})
	return entered, release
}

// TestPreviewShutdownDuringTheInstall shuts the target down through the
// route while the run's Install waits, then lets Install fail as apksim's
// does when its engine is killed. The run answers 409 shutdown at stage
// install, with or without an engine of its own to stop first, and also
// when the installer fails before the shutdown has returned. It takes no
// step after it, and the shutdown's guard stays armed. The controls: an
// engine that exits on its own still answers the package manager's code,
// and a newer ticket or the client going away still names the failure.
func TestPreviewShutdownDuringTheInstall(t *testing.T) {
	shutdown := func(s *Server) *httptest.ResponseRecorder {
		return doRecord(s, http.MethodPost, "/api/devices/shutdown?target="+previewID, nil)
	}
	installing := func(t *testing.T, entered chan struct{}) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("the run never installed")
		}
	}
	for _, c := range []struct {
		name string
		pid  int
		// stopping makes the installer fail while the shutdown's Stop waits.
		stopping bool
	}{
		{"engine 0", 0, false},
		{"engine 900", 900, false},
		{"shutdown still stopping", 900, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, f := newPreviewServer(t, nil)
			f.set(func(f *previewFake) { f.pid = c.pid })
			entered, release := holdInstall(f)
			ticket := startPreview(t, s, previewID).Ticket
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- postPreview(s, ticket, "build-a", "") }()
			installing(t, entered)
			boots, stops, gen := f.boots.Load(), f.stops.Load(), s.mgr.lifeGen(previewID)
			var shut, w *httptest.ResponseRecorder
			if c.stopping {
				f.lifeTarget.entered, f.lifeTarget.holdStop = make(chan struct{}), make(chan struct{})
				shutDone := make(chan struct{})
				go func() { shut = shutdown(s); close(shutDone) }()
				<-f.lifeTarget.entered
				close(release)
				w = <-done
				if !guardArmed(t, s) {
					t.Error("the run lifted the guard while the shutdown was stopping")
				}
				close(f.lifeTarget.holdStop)
				<-shutDone
			} else {
				shut = shutdown(s)
				close(release)
				w = <-done
			}
			if shut.Code != http.StatusOK || s.mgr.lifeGen(previewID) != gen+1 {
				t.Fatalf("shutdown = %d %s, lifeGen %d after %d", shut.Code, shut.Body.String(), s.mgr.lifeGen(previewID), gen)
			}
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeShutdown || fl.Stage != "install" {
				t.Errorf("run = %d %s; want 409 shutdown at stage install", w.Code, w.Body.String())
			}
			if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Stage != "install" || st.Code != ErrCodeShutdown {
				t.Errorf("record = %+v; want failed at install with code shutdown", st)
			}
			if f.boots.Load() != boots || f.stops.Load() != stops+1 || f.installs.Load() != 1 || f.launches.Load() != 0 {
				t.Errorf("boots %d (was %d) stops %d (was %d) installs %d launches %d; want only the shutdown's stop after the install",
					f.boots.Load(), boots, f.stops.Load(), stops, f.installs.Load(), f.launches.Load())
			}
			if !guardArmed(t, s) {
				t.Error("the run lifted the guard the shutdown armed")
			}
		})
	}
	t.Run("simulator exited alone", func(t *testing.T) {
		s, f := newPreviewServer(t, nil)
		entered, release := holdInstall(f)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "") }()
		installing(t, entered)
		// The engine leaves with no shutdown: no run, so no boot sequence.
		f.set(func(f *previewFake) { f.up, f.pid, f.seq = false, 0, 0 })
		close(release)
		w := <-done
		if fl := decodeFail(t, w); w.Code != http.StatusUnprocessableEntity || fl.Code != "INSTALL_FAILED_INTERNAL_ERROR" || fl.Stage != "install" {
			t.Errorf("run = %d %s; want 422 with the package manager's code", w.Code, w.Body.String())
		}
		if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Stage != "install" || st.Code != "INSTALL_FAILED_INTERNAL_ERROR" {
			t.Errorf("record = %+v; want failed at install with the package manager's code", st)
		}
	})
	t.Run("newer ticket first", func(t *testing.T) {
		s, f := newPreviewServer(t, nil)
		entered, release := holdInstall(f)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "") }()
		installing(t, entered)
		startPreview(t, s, previewID)
		if shut := shutdown(s); shut.Code != http.StatusOK {
			t.Fatalf("shutdown = %d %s", shut.Code, shut.Body.String())
		}
		close(release)
		if w := <-done; decodeFail(t, w).Code != ErrCodeSuperseded || w.Code != http.StatusConflict {
			t.Errorf("run = %d %s; want 409 superseded", w.Code, w.Body.String())
		}
	})
	t.Run("client gone first", func(t *testing.T) {
		s, f := newPreviewServer(t, nil)
		entered, release := holdInstall(f)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body, ct := previewBody("build-a")
		r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+startPreview(t, s, previewID).Ticket, body).WithContext(ctx)
		r.Header.Set("Content-Type", ct)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			done <- w
		}()
		installing(t, entered)
		cancel()
		if shut := shutdown(s); shut.Code != http.StatusOK {
			t.Fatalf("shutdown = %d %s", shut.Code, shut.Body.String())
		}
		close(release)
		if w := <-done; decodeFail(t, w).Code != ErrCodeCanceled {
			t.Errorf("run = %d %s; want canceled", w.Code, w.Body.String())
		}
		if st := previewStatusOf(t, s, ""); st.State != "failed" || st.Code != ErrCodeCanceled {
			t.Errorf("record = %+v; want failed with code canceled", st)
		}
	})
}

// TestPreviewLeavesAShutdownsGuard starts the run while a shutdown is still
// running. The run fails, and the guard that shutdown armed is still there.
func TestPreviewLeavesAShutdownsGuard(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	s.previews.step = func(_, at string) {
		if at == "stop" && s.mgr.lifeBegin(previewID) {
			s.mgr.EndSession(previewID, "shutDown")
		}
	}
	defer s.mgr.lifeEnd(previewID)
	w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeShutdown {
		t.Errorf("run = %d %s; want 409 shutdown", w.Code, w.Body.String())
	}
	if f.stops.Load() != 0 || f.boots.Load() != 0 {
		t.Errorf("stops %d boots %d", f.stops.Load(), f.boots.Load())
	}
	if !guardArmed(t, s) {
		t.Error("the run lifted the guard the shutdown armed")
	}
}

// blockUntil waits for ctx to end, or fails after 3s: the run never let go.
func blockUntil(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return errors.New("never canceled")
	}
}

// postStalled posts ticket with only the first bytes of the body written,
// and returns the writer and the response once the handler returns.
func postStalled(s *Server, ticket string) (*io.PipeWriter, chan *httptest.ResponseRecorder) {
	full, ct := previewBody("build-stalled")
	pr, pw := io.Pipe()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/api/preview?target="+previewID+"&package=com.example.app&ticket="+ticket, pr)
		r.Header.Set("Content-Type", ct)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		done <- w
	}()
	io.CopyN(pw, full, 10)
	return pw, done
}

// TestPreviewSupersedesAStalledUpload issues a newer ticket while an upload
// has stopped half way. The run answers 409 without the rest of the body,
// and leaves no staged files.
func TestPreviewSupersedesAStalledUpload(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	s, _ := newPreviewServer(t, nil)
	pw, done := postStalled(s, startPreview(t, s, previewID).Ticket)
	defer pw.Close()
	startPreview(t, s, previewID)
	select {
	case w := <-done:
		if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded {
			t.Errorf("stalled = %d %s", w.Code, w.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stalled upload outlived a newer ticket")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("staged files left: %v", left)
	}
}

// TestPreviewStalledUploadGetsNoGuard supersedes a run that is installing
// while the newer ticket's upload has stopped half way. The guard is not
// handed to a run that may never finish staging.
func TestPreviewStalledUploadGetsNoGuard(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	installing := waitInstall(f)
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "") }()
	<-installing
	pw, done := postStalled(s, startPreview(t, s, previewID).Ticket)
	if w := <-first; w.Code != http.StatusConflict {
		t.Fatalf("older = %d %s", w.Code, w.Body.String())
	}
	if guardArmed(t, s) || s.previews.preparing(previewID) {
		t.Error("a stalled upload kept the guard")
	}
	pw.CloseWithError(errors.New("client went away"))
	<-done
}

// TestPreviewCancelsTheBoot issues a newer ticket while the run boots.
func TestPreviewCancelsTheBoot(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	f.set(func(f *previewFake) {
		f.onBoot = func(ctx context.Context) error {
			startPreview(t, s, previewID)
			return blockUntil(ctx)
		}
	})
	began := time.Now()
	w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
	if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded || time.Since(began) > time.Second {
		t.Errorf("= %d %s after %v", w.Code, w.Body.String(), time.Since(began))
	}
}

// TestPreviewCancelsTheAAPT2Read issues a newer ticket while aapt2 reads the
// package: the run is superseded, not a 422 for an unreadable APK.
func TestPreviewCancelsTheAAPT2Read(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "reading")
	aapt2 := filepath.Join(dir, "aapt2")
	if err := os.WriteFile(aapt2, []byte("#!/bin/sh\ntouch "+mark+"\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := newPreviewServer(t, nil)
	s.SetAAPT2(aapt2)
	tk := startPreview(t, s, previewID)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postPreviewRaw(s, "&ticket="+tk.Ticket, "build-a") }()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("aapt2 never ran")
		}
	}
	startPreview(t, s, previewID)
	select {
	case w := <-done:
		if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeSuperseded {
			t.Errorf("= %d %s", w.Code, w.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the aapt2 read outlived a newer ticket")
	}
}

// outsideInstall installs a build through /api/install, not the preview.
func outsideInstall(t *testing.T, s *Server) {
	body, ct := previewBody("build-outside")
	r := httptest.NewRequest(http.MethodPost, "/api/install?target="+previewID+"&package=com.example.app", body)
	r.Header.Set("Content-Type", ct)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("outside install = %d %s", w.Code, w.Body.String())
	}
}

// outsideLaunch launches the package through /api/input.
func outsideLaunch(t *testing.T, s *Server) {
	r := httptest.NewRequest(http.MethodPost, "/api/input?target="+previewID, strings.NewReader(`{"action":"launch","package":"com.example.app"}`))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("outside launch = %d %s", w.Code, w.Body.String())
	}
}

// TestPreviewOutsideChanges runs an ordinary install or launch through its
// handler while a preview is under way. The run must not publish a build it
// cannot vouch for, and must not cover the stale mark with ready.
func TestPreviewOutsideChanges(t *testing.T) {
	cases := []struct {
		name, stage string
		reuse       bool
		act         func(t *testing.T, s *Server)
		want        string
	}{
		{"install after the run installed", "launch", false, outsideInstall, "failed"},
		{"launch before the run installed", "install", false, outsideLaunch, "failed"},
		{"install while reuse samples", "publish", true, outsideInstall, "stale"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newPreviewServer(t, nil)
			if c.reuse {
				if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK {
					t.Fatalf("first = %d %s", w.Code, w.Body.String())
				}
			}
			done := false
			s.previews.step = func(_, at string) {
				if at == c.stage && !done {
					done = true
					c.act(t, s)
				}
			}
			w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", "")
			if !done {
				t.Fatal("the outside change never ran")
			}
			if fl := decodeFail(t, w); w.Code != http.StatusConflict || fl.Code != ErrCodeStale {
				t.Errorf("= %d %s; want 409 stale", w.Code, w.Body.String())
			}
			if st := previewStatusOf(t, s, ""); st.State != c.want {
				t.Errorf("record = %+v; want %s", st, c.want)
			}
			if guardArmed(t, s) || s.previews.preparing(previewID) {
				t.Error("the guard or the flag outlived the run")
			}
		})
	}
}

// TestPreviewStatusAfterAnOutsideInstall installs through /api/install while
// GET reads the tree. The GET must not answer ready for the replaced build.
func TestPreviewStatusAfterAnOutsideInstall(t *testing.T) {
	s, f := newPreviewServer(t, nil)
	if w := postPreview(s, startPreview(t, s, previewID).Ticket, "build-a", ""); w.Code != http.StatusOK {
		t.Fatalf("preview = %d", w.Code)
	}
	f.set(func(f *previewFake) { f.onInspect = func() { outsideInstall(t, s) } })
	if st := previewStatusOf(t, s, ""); st.State != "stale" || st.StaleBy != "install" {
		t.Errorf("GET across an install = %+v; want stale by install", st)
	}
}
