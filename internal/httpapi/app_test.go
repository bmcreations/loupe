package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// appTarget is a stubTarget that also reports a foreground app, mirroring
// framedTarget's shape in frame_test.go: the interface-having and
// interface-lacking cases are the same underlying stub, present or absent.
type appTarget struct {
	stubTarget
	app *target.App
	err error
}

func (a *appTarget) ID() string    { return "app-target" }
func (a *appTarget) Label() string { return "app-target" }

func (a *appTarget) ForegroundApp(context.Context) (*target.App, error) {
	if a.err != nil {
		return nil, a.err
	}
	return a.app, nil
}

func appServer(t *testing.T, tgt target.Target) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(tgt)
	return &Server{mgr: m}
}

func TestHandleAppReturnsTheForegroundApp(t *testing.T) {
	s := appServer(t, &appTarget{app: &target.App{
		Package: "com.android.settings", Activity: "com.android.settings.homepage.SettingsHomepageActivity",
		VersionName: "17", VersionCode: 37, PID: 28446,
		APKPath: "/system_ext/priv-app/SettingsGoogle/SettingsGoogle.apk",
	}})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?target=app-target", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var got target.App
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Package != "com.android.settings" || got.VersionCode != 37 {
		t.Errorf("got %+v", got)
	}
}

// A target without AppInfo -- synthetic, in production -- answers 501 rather
// than a broken response, the same as Inspector and Screenshotter.
func TestHandleAppReturns501WithoutTheInterface(t *testing.T) {
	s := appServer(t, &stubTarget{})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?target=stub", nil))

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body: %s", w.Code, w.Body.String())
	}
}

func TestHandleAppReturns502WhenTheCallFails(t *testing.T) {
	s := appServer(t, &appTarget{err: errors.New("dumpsys: device offline")})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?target=app-target", nil))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body: %s", w.Code, w.Body.String())
	}
}

func TestHandleAppReturns400WithNoTarget(t *testing.T) {
	s := appServer(t, &stubTarget{})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app", nil))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestHandleAppReturns404ForAnUnknownTarget(t *testing.T) {
	s := appServer(t, &stubTarget{})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?target=missing", nil))

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

// item 12: /api/app accepts GET only.
func TestHandleAppRejectsOtherMethods(t *testing.T) {
	s := appServer(t, &appTarget{app: &target.App{Package: "com.android.settings"}})

	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodPost, "/api/app?target=app-target", nil))

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405; body: %s", w.Code, w.Body.String())
	}
}

// pidTarget answers ?package=<name> from a fixed table, failing the way the real
// targets do for a bad name or an app with no process.
type pidTarget struct {
	stubTarget
	pids map[string]int
	err  error
	asks []string
}

func (p *pidTarget) ID() string    { return "pid-target" }
func (p *pidTarget) Label() string { return "pid-target" }

func (p *pidTarget) AppPID(_ context.Context, app string) (int, error) {
	p.asks = append(p.asks, app)
	if p.err != nil {
		return 0, p.err
	}
	if app == "not a name" {
		return 0, target.ErrBadLaunchName
	}
	pid, ok := p.pids[app]
	if !ok {
		return 0, target.ErrAppNotRunning
	}
	return pid, nil
}

func getAppPID(t *testing.T, s *Server, query string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?"+query, nil))
	return w
}

// No claim is held here: reading a pid is a read, like the foreground app.
func TestHandleAppReturnsANamedAppsPID(t *testing.T) {
	tgt := &pidTarget{pids: map[string]int{"com.apple.Preferences": 4242}}
	s := appServer(t, tgt)

	w := getAppPID(t, s, "target=pid-target&package=com.apple.Preferences")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var got AppPIDResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != (AppPIDResponse{Package: "com.apple.Preferences", PID: 4242}) {
		t.Errorf("got %+v", got)
	}
}

func TestHandleAppNamedAppNotRunningIs409(t *testing.T) {
	s := appServer(t, &pidTarget{})

	w := getAppPID(t, s, "target=pid-target&package=com.example.gone")

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	var got ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Code != ErrCodeAppNotRunning {
		t.Errorf("code = %q, want %q", got.Code, ErrCodeAppNotRunning)
	}
}

func TestHandleAppNamedAppBadNameIs400(t *testing.T) {
	s := appServer(t, &pidTarget{})

	w := getAppPID(t, s, "target=pid-target&package=not+a+name")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
}

func TestHandleAppNamedAppLookupFailureIs502(t *testing.T) {
	s := appServer(t, &pidTarget{err: errors.New("launchctl list: exit status 1")})

	w := getAppPID(t, s, "target=pid-target&package=com.apple.Preferences")

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body: %s", w.Code, w.Body.String())
	}
}

// A target that reports a foreground app but cannot look up a pid answers
// 501 for ?package= rather than falling back to the foreground app.
func TestHandleAppNamedAppWithoutTheInterfaceIs501(t *testing.T) {
	s := appServer(t, &appTarget{app: &target.App{Package: "com.android.settings", PID: 1}})

	w := getAppPID(t, s, "target=app-target&package=com.android.settings")

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body: %s", w.Code, w.Body.String())
	}
}

// An apksim simulator up with no app running reports an empty App: 200
// with both required fields empty, not an error.
func TestHandleAppIdleIsAnEmptyApp(t *testing.T) {
	s := appServer(t, &appTarget{app: &target.App{}})
	w := httptest.NewRecorder()
	s.handleApp(w, httptest.NewRequest(http.MethodGet, "/api/app?target=app-target", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"package":"","activity":""}` {
		t.Errorf("body = %s", got)
	}
}

func TestHandleAppsReturns501WithoutTheInterface(t *testing.T) {
	s := appServer(t, &stubTarget{})
	w := httptest.NewRecorder()
	s.handleApps(w, httptest.NewRequest(http.MethodGet, "/api/apps?target=stub", nil))
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body: %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleApps(w, httptest.NewRequest(http.MethodPost, "/api/apps?target=stub", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status = %d, want 405", w.Code)
	}
}
