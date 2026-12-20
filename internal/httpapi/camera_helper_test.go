//go:build !windows

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/camfeed"
)

func postCameraHelper(t *testing.T, s *Server, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/camera/helper", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestCameraHelperNeedsTheToken(t *testing.T) {
	t.Cleanup(camfeed.Unregister)
	s := &Server{}
	s.SetToken("secret")
	rec := postCameraHelper(t, s, "", `{"path": "/Applications/Handset.app/Contents/Helpers/loupe-camfeed"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d without a token; want 401", rec.Code)
	}
	if camfeed.Registered() != "" {
		t.Fatal("a request without the token registered a helper")
	}
}

func TestCameraHelperRefusesABadBody(t *testing.T) {
	t.Cleanup(camfeed.Unregister)
	s := &Server{token: "secret"}
	for _, body := range []string{``, `{}`, `{"path": ""}`, `not json`} {
		if rec := postCameraHelper(t, s, "secret", body); rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: status %d; want 400", body, rec.Code)
		}
	}
}

func TestCameraHelperRefusesWhatIsNotAHelperFile(t *testing.T) {
	t.Cleanup(camfeed.Unregister)
	s := &Server{token: "secret"}
	other := filepath.Join(t.TempDir(), "camfeed")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"loupe-camfeed", other, filepath.Join(t.TempDir(), "loupe-camfeed")} {
		body, _ := json.Marshal(CameraHelperRequest{Path: path})
		rec := postCameraHelper(t, s, "secret", string(body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("path %q: status %d; want 400: %s", path, rec.Code, rec.Body)
		}
	}
	if camfeed.Registered() != "" {
		t.Fatal("a refused path was registered")
	}
}

// A file named loupe-camfeed that Handset's team did not sign is refused with
// 422, through the real codesign check.
func TestCameraHelperRefusesAnUnsignedHelper(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS only")
	}
	t.Cleanup(camfeed.Unregister)
	s := &Server{token: "secret"}
	script := filepath.Join(t.TempDir(), "loupe-camfeed")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ready\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(CameraHelperRequest{Path: script})
	rec := postCameraHelper(t, s, "secret", string(body))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d; want 422: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), camfeed.HelperIdentifier) {
		t.Errorf("error %s does not name the identifier it wants", rec.Body)
	}
	if camfeed.Registered() != "" {
		t.Fatal("an unsigned helper was registered")
	}
}

// Handset's installed helper registers, where Handset is installed, and
// DELETE forgets it.
func TestCameraHelperRegistersHandsetsHelper(t *testing.T) {
	const installed = "/Applications/Handset.app/Contents/Helpers/loupe-camfeed"
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS only")
	}
	if _, err := os.Stat(installed); err != nil {
		t.Skip("Handset is not installed")
	}
	t.Cleanup(camfeed.Unregister)
	s := &Server{token: "secret"}
	body, _ := json.Marshal(CameraHelperRequest{Path: installed})
	rec := postCameraHelper(t, s, "secret", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got CameraHelperResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || got.Path != installed || camfeed.Registered() != installed {
		t.Fatalf("response %+v, registered %q; want %s", got, camfeed.Registered(), installed)
	}

	del := httptest.NewRecorder()
	delReq := httptest.NewRequest(http.MethodDelete, "/api/camera/helper", nil)
	delReq.Header.Set("Authorization", "Bearer secret")
	s.Handler().ServeHTTP(del, delReq)
	if del.Code != http.StatusOK {
		t.Fatalf("DELETE status %d: %s", del.Code, del.Body)
	}
	if camfeed.Registered() != "" {
		t.Fatal("DELETE left the helper registered")
	}
}

// stubCameraHelper counts the calls a request makes to Register and
// Unregister, and keeps the real registration untouched.
func stubCameraHelper(t *testing.T) (registers, unregisters *int) {
	t.Helper()
	registers, unregisters = new(int), new(int)
	oldReg, oldUnreg := registerCameraHelper, unregisterCameraHelper
	registerCameraHelper = func(string) error { *registers++; return nil }
	unregisterCameraHelper = func() { *unregisters++ }
	t.Cleanup(func() { registerCameraHelper, unregisterCameraHelper = oldReg, oldUnreg })
	return registers, unregisters
}

// Only loupe's own token as a Bearer sets or clears the helper. Every other
// credential the API takes, and a loupe with -no-auth, is refused before the
// body is read or the registration is touched.
func TestCameraHelperTakesOnlyTheTokenAsBearer(t *testing.T) {
	f := newShareFixture(t)
	sess := pairBearer(t, f.h, mintCode(t, f.h, master, `{}`).Code)
	paired := pdo(f.h, call{method: http.MethodPost, path: "/api/pair", body: `{"code":"` + mintCode(t, f.h, master, `{}`).Code + `","kind":"browser"}`})
	var sessCookie *http.Cookie
	for _, c := range paired.Result().Cookies() {
		if c.Name == sessionCookie {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatalf("browser pairing set no session cookie: %d %s", paired.Code, paired.Body)
	}
	sh := f.create(t, `{"target":"dev","agent":true}`)
	noAuth := (&Server{}).Handler()

	cases := []struct {
		name string
		h    http.Handler
		c    call
		want int
	}{
		{name: "master bearer", h: f.h, c: call{auth: master}, want: http.StatusOK},
		{name: "no credential", h: f.h, c: call{}, want: http.StatusUnauthorized},
		{name: "wrong bearer", h: f.h, c: call{auth: "Bearer not-the-token"}, want: http.StatusUnauthorized},
		{name: "master cookie", h: f.h, c: call{cookie: &http.Cookie{Name: tokenCookie, Value: "secret"}}, want: http.StatusForbidden},
		{name: "master as ?token=", h: f.h, c: call{path: "/api/camera/helper?token=secret"}, want: http.StatusForbidden},
		{name: "session bearer", h: f.h, c: call{auth: "Bearer " + sess.Token}, want: http.StatusForbidden},
		{name: "session cookie", h: f.h, c: call{cookie: sessCookie}, want: http.StatusForbidden},
		{name: "share through its listener", h: f.h, c: call{auth: "Bearer " + sh.AgentToken, header: map[string]string{HeaderShare: sh.ID}}, want: http.StatusForbidden},
		{name: "-no-auth, no credential", h: noAuth, c: call{}, want: http.StatusForbidden},
		{name: "-no-auth, a bearer", h: noAuth, c: call{auth: master}, want: http.StatusForbidden},
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		for _, tc := range cases {
			t.Run(method+" "+tc.name, func(t *testing.T) {
				registers, unregisters := stubCameraHelper(t)
				c := tc.c
				c.method = method
				if c.path == "" {
					c.path = "/api/camera/helper"
				}
				if method == http.MethodPost {
					c.body = `{"path": "/Applications/Handset.app/Contents/Helpers/loupe-camfeed"}`
				}
				rec := pdo(tc.h, c)
				if rec.Code != tc.want {
					t.Fatalf("status %d %s; want %d", rec.Code, rec.Body, tc.want)
				}
				calls := *registers + *unregisters
				if tc.want == http.StatusOK {
					if (method == http.MethodPost && *registers != 1) || (method == http.MethodDelete && *unregisters != 1) || calls != 1 {
						t.Fatalf("accepted %s made %d Register and %d Unregister calls", method, *registers, *unregisters)
					}
					return
				}
				if calls != 0 {
					t.Fatalf("refused %s reached the registration (%d Register, %d Unregister)", method, *registers, *unregisters)
				}
				if rec.Code == http.StatusForbidden && !isOutsideScope(rec) && !strings.Contains(rec.Body.String(), "loupe's own token") {
					t.Errorf("403 body %s does not say what credential the route takes", rec.Body)
				}
			})
		}
	}
}
