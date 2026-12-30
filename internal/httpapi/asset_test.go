package httpapi

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/web"
)

func TestClientAssetCache(t *testing.T) {
	s := NewServer(NewManager(target.Options{}), web.FS, nil)
	s.SetToken("spare")
	h := s.Handler()
	stamp := "?b=" + s.Build()
	app := "/app.js" + stamp
	const immutable = "private, max-age=31536000, immutable"
	const noStore = "no-store, no-cache, must-revalidate, max-age=0"
	for _, tc := range []struct {
		method, url, extra string
		status             int
		cache              string
	}{
		{"GET", app, "", 200, immutable},
		{"HEAD", app, "", 200, immutable},
		{"GET", "/style.css" + stamp, "", 200, immutable},
		{"GET", "/toast.js" + stamp, "", 200, immutable},
		{"GET", "/" + stamp, "", 200, noStore},
		{"GET", "/index.html" + stamp, "", 200, noStore},
		{"GET", manifestPath + stamp, "", 200, noStore},
		{"GET", "/icon.svg" + stamp, "", 200, noStore},
		{"GET", "/icon-192.png" + stamp, "", 200, noStore},
		{"GET", "/app.js", "", 200, noStore},
		{"GET", "/app.js?b=old", "", 200, noStore},
		{"GET", app + "&b=old", "", 200, noStore},
		{"GET", app + "&token=spare", "", 200, noStore},
		{"HEAD", app + "&token=spare", "anonymous", 200, noStore},
		{"GET", app + "&token=spare", "anonymous", 303, noStore},
		{"GET", app, "anonymous", 401, noStore},
		{"GET", "/missing.js" + stamp, "", 404, noStore},
		{"GET", app, "If-None-Match: *", 304, noStore},
		{"GET", app, "If-Match: \"old\"", 412, noStore},
		{"GET", app, "Range: bytes=1-3", 206, noStore},
		{"GET", "/style.css" + stamp, "Range: bytes=99999999-", 416, noStore},
		{"GET", "/icon-192.png" + stamp, "Range: bytes=1-3", 206, noStore},
		{"GET", "/icon-192.png" + stamp, "Range: bytes=99999999-", 416, noStore},
	} {
		t.Run(tc.method+" "+tc.url+" "+tc.extra, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.url, nil)
			if tc.extra != "anonymous" {
				r.Header.Set("Authorization", "Bearer spare")
			}
			if k, v, ok := strings.Cut(tc.extra, ": "); ok {
				r.Header.Set(k, v)
			}
			r.Header.Set("Accept-Encoding", "gzip")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			res := w.Result()
			if res.StatusCode != tc.status || res.Header.Get("Cache-Control") != tc.cache {
				t.Errorf("got %d %v, want %d %q", res.StatusCode, res.Header, tc.status, tc.cache)
			}
			if tc.cache == immutable && (res.Header.Get("Pragma") != "" || res.Header.Get("Expires") != "") {
				t.Error("conflicting cache headers")
			}
			if (tc.status != 200 || strings.Contains(tc.url, ".png") || strings.HasPrefix(tc.url, manifestPath)) && res.Header.Get("Content-Encoding") != "" {
				t.Error("unexpected encoding")
			}
			if tc.status == 206 && (w.Body.String() != served(t, s, tc.url)[1:4] || res.ContentLength != 3) {
				t.Error("wrong range")
			}
		})
	}
}

func TestClientAssetEncoding(t *testing.T) {
	s := NewServer(NewManager(target.Options{}), web.FS, nil)
	for _, path := range []string{"/", "/index.html", "/app.js", "/style.css", "/toast.js", "/icon.svg"} {
		t.Run(path, func(t *testing.T) {
			request := func(method, accept string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, nil)
				if accept != "" {
					r.Header.Set("Accept-Encoding", accept)
				}
				w := httptest.NewRecorder()
				s.handleRoot(w, r)
				if w.Code != 200 || w.Result().Header.Get("Vary") != "Accept-Encoding" {
					t.Fatalf("%s: %d %v", accept, w.Code, w.Header())
				}
				if method == "GET" && w.Result().ContentLength != int64(w.Body.Len()) {
					t.Error("wrong length")
				}
				return w
			}
			plain := request("GET", "")
			for _, accept := range []string{"gzip;q=0", "*;q=1, gzip; q=0.00", "br, notgzip", "identity"} {
				w := request("GET", accept)
				if w.Header().Get("Content-Encoding") != "" || !bytes.Equal(w.Body.Bytes(), plain.Body.Bytes()) {
					t.Errorf("encoded for %q", accept)
				}
			}
			for _, accept := range []string{"gzip", "br, GZip; q=0.5", "*"} {
				w := request("GET", accept)
				if w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Type") != plain.Header().Get("Content-Type") {
					t.Fatalf("%q: %v", accept, w.Header())
				}
				head := request("HEAD", accept)
				if head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) || head.Header().Get("Content-Encoding") != "gzip" {
					t.Error("HEAD differs from GET")
				}
				zr, err := gzip.NewReader(w.Body)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(zr)
				zr.Close()
				if err != nil || !bytes.Equal(body, plain.Body.Bytes()) {
					t.Errorf("gzip mismatch: %v", err)
				}
			}
		})
	}
}

func TestClientBuildCoversEachFile(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("page")}}
	names := append([]string{"app.js", "style.css"}, clientModules...)
	for _, name := range names {
		files[name] = &fstest.MapFile{Data: []byte(name)}
	}
	build, _, _ := stampIndex(files)
	for _, name := range names {
		files[name].Data[0]++
		if changed, _, _ := stampIndex(files); changed == build {
			t.Errorf("build ignores %s", name)
		}
		files[name].Data[0]--
	}
	// Moving bytes across a file boundary must invalidate both URLs.
	files["app.js"].Data = []byte("app.jss")
	files["style.css"].Data = []byte("tyle.css")
	if changed, _, _ := stampIndex(files); changed == build {
		t.Error("build ignores file boundaries")
	}
}

// A share listener removes ?token= before forwarding the request. The
// response still goes back to the original URL in the visitor's browser.
func TestBoundClientAssetIsNotStored(t *testing.T) {
	f := newShareFixture(t)
	share := f.create(t, `{"target":"dev","agent":true}`)
	f.s.build = "current"
	f.s.assets = map[string]clientAsset{"/app.js": {plain: []byte("app"), stamped: true}}
	rec := pdo(f.h, call{method: "GET", path: "/app.js?b=current&token=secret", auth: "Bearer " + share.AgentToken, header: map[string]string{HeaderShare: share.ID}})
	if rec.Code != 200 || !strings.Contains(rec.Result().Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("bound asset: %d %v", rec.Code, rec.Header())
	}
}

func TestClientAssetSnapshot(t *testing.T) {
	files := fstest.MapFS{
		"index.html": {Data: []byte(`<link href="/style.css">`)},
		"style.css":  {Data: []byte("body{}")},
		"extra.js":   {Data: []byte("extra")},
	}
	s := NewServer(NewManager(target.Options{}), files, nil)
	stamp := "?b=" + s.Build()
	if !strings.Contains(served(t, s, "/"), "/style.css"+stamp) {
		t.Fatal("stylesheet URL lacks build stamp")
	}
	files["style.css"].Data = []byte("changed")
	if got := served(t, s, "/style.css"+stamp); got != "body{}" {
		t.Errorf("served %q under the original stamp", got)
	}
	// An embedded script outside clientModules can be compressed but is
	// not part of the build, even when the caller supplies a matching stamp.
	// Mark the cached gzip header's modification time. Recompressing the
	// file on each request would lose the marker.
	cached := s.assets["/extra.js"].gzip
	if len(cached) < 10 {
		t.Fatal("missing gzip header")
	}
	cached[4] = 1
	r := httptest.NewRequest("GET", "/extra.js"+stamp, nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	s.handleRoot(w, r)
	if w.Code != 200 || !strings.Contains(w.Result().Header.Get("Cache-Control"), "no-store") || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("extra.js: %d %v", w.Code, w.Header())
	}
	if !bytes.Equal(w.Body.Bytes(), cached) {
		t.Error("response did not use the cached gzip bytes")
	}
}
