package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target/ios"
)

const demoPlist = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.example.demo</string></dict></plist>`

// demoApp builds a small simulator bundle: Info.plist, an executable, a
// framework file and a relative symlink beside it, as a built .app has.
func demoApp(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "Demo.app")
	if err := os.MkdirAll(filepath.Join(app, "Frameworks", "A"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"Info.plist": 0o644, "Demo": 0o755, "Frameworks/A/lib": 0o644} {
		body := []byte(name)
		if name == "Info.plist" {
			body = []byte(demoPlist)
		}
		if err := os.WriteFile(filepath.Join(app, filepath.FromSlash(name)), body, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("lib", filepath.Join(app, "Frameworks", "A", "cur")); err != nil {
		t.Fatal(err)
	}
	return app
}

// unpack runs the server's own unpack on an uploaded body.
func unpack(t *testing.T, body []byte) (string, error) {
	t.Helper()
	dir := t.TempDir()
	archive := filepath.Join(dir, "upload.zip")
	if err := os.WriteFile(archive, body, 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	return ios.UnpackApp(archive, out)
}

// The tool zips a .app directory itself, so an agent passes the build
// product as Xcode leaves it, and the server unpacks it as it unpacks a zip
// from Finder.
func TestInstallZipsAnAppDirectoryForASimulator(t *testing.T) {
	app := demoApp(t)
	var body []byte
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/install" {
			return false
		}
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"package":"com.example.demo"}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "install", map[string]any{"target": "sim:ABC", "paths": []string{app + "/"}})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	got := fake.requests()
	if len(got) != 1 || !strings.HasPrefix(got[0], "POST /api/install?") || !strings.Contains(got[0], "target=sim%3AABC") {
		t.Fatalf("requests %v; want one POST /api/install for sim:ABC and no claim", got)
	}
	if ct := fake.heads[0].Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type %q", ct)
	}
	if !strings.Contains(text(res), "com.example.demo") {
		t.Errorf("result %q does not carry the bundle ID", text(res))
	}

	root, err := unpack(t, body)
	if err != nil {
		t.Fatalf("UnpackApp: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "Info.plist")); string(b) != demoPlist {
		t.Errorf("Info.plist %q", b)
	}
	if fi, err := os.Stat(filepath.Join(root, "Demo")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("Demo: %v %v; want mode 0755", fi, err)
	}
	if link, err := os.Readlink(filepath.Join(root, "Frameworks", "A", "cur")); err != nil || link != "lib" {
		t.Errorf("cur -> %q (%v); want lib", link, err)
	}
}

// An .ipa is already the archive the server takes: it goes up as the one
// file of a multipart body, byte for byte.
func TestInstallSendsAnIPAUnchanged(t *testing.T) {
	ipa := filepath.Join(t.TempDir(), "a.ipa")
	want := []byte("PK\x03\x04 an ipa")
	if err := os.WriteFile(ipa, want, 0o644); err != nil {
		t.Fatal(err)
	}
	var parts [][]byte
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Errorf("Content-Type: %v", err)
			return false
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			parts = append(parts, b)
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "install", map[string]any{"target": "ios:UDID", "paths": []string{ipa}})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	if len(parts) != 1 || !bytes.Equal(parts[0], want) {
		t.Errorf("parts %q; want the one .ipa unchanged", parts)
	}
}

func TestInstallingAnAppWithLaunchClaimsThenInstalls(t *testing.T) {
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "install", map[string]any{"target": "sim:ABC", "paths": []string{demoApp(t)}, "launch": true})
	if res.IsError {
		t.Fatalf("result %s", text(res))
	}
	got := fake.requests()
	if len(got) != 2 || !strings.HasPrefix(got[0], "POST /api/claims") ||
		!strings.HasPrefix(got[1], "POST /api/install?") || !strings.Contains(got[1], "launch=1") {
		t.Errorf("requests %v; want a claim, then POST /api/install with launch=1", got)
	}
}

// A build that cannot go to the target is refused before anything is zipped
// or sent, with what to pass instead.
func TestInstallRefusesAMismatchBeforeUploading(t *testing.T) {
	app := demoApp(t)
	fileApp := filepath.Join(t.TempDir(), "File.app")
	if err := os.WriteFile(fileApp, []byte("not a bundle"), 0o644); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(t.TempDir(), "Bare.app")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		target    string
		paths     []string
		downgrade bool
		want      string
	}{
		{"app and a second path", "sim:X", []string{app, "b.ipa"}, false, "a .app is the whole install; got 2 paths"},
		{"app on an AVD", "avd:P", []string{app}, false, `target "avd:P" is Android: pass APK(s) or an .aab`},
		{"ipa on an AVD", "avd:P", []string{"a.ipa"}, false, `target "avd:P" is Android: pass APK(s) or an .aab, not a.ipa`},
		{"ipa on an apksim simulator", "apksim:pixel", []string{"a.ipa"}, false, `target "apksim:pixel" is Android: pass APK(s) or an .aab, not a.ipa`},
		{"apk on a simulator", "sim:X", []string{"a.apk"}, false, `target "sim:X" is iOS: pass one .app directory, .ipa or zipped .app, not a.apk`},
		{"aab on an iPhone", "ios:X", []string{"a.aab"}, false, `target "ios:X" is iOS`},
		{"apk on a peer's simulator", "mac2/sim:X", []string{"a.apk"}, false, `target "mac2/sim:X" is iOS`},
		{"app with downgrade", "sim:X", []string{app}, true, "downgrade is Android only (adb install -d). Drop it"},
		{"app that is a file", "sim:X", []string{fileApp}, false, "is not a directory: pass the .app bundle, an .ipa, or a .zip of the .app"},
		{"app without Info.plist", "sim:X", []string{bare}, false, "has no Info.plist: not a built .app bundle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLoupe{}
			cs, stop := connect(t, fake)
			defer stop()
			args := map[string]any{"target": tc.target, "paths": tc.paths}
			if tc.downgrade {
				args["downgrade"] = true
			}
			res := call(t, cs, "install", args)
			if !res.IsError || !strings.Contains(text(res), tc.want) {
				t.Errorf("result %v %q; want an error containing %q", res.IsError, text(res), tc.want)
			}
			if got := fake.requests(); len(got) != 0 {
				t.Errorf("requests %v; want none", got)
			}
		})
	}
}

func TestInstallRefusesAnAppOverTheUploadLimit(t *testing.T) {
	was := maxAppZipBytes
	maxAppZipBytes = 64
	t.Cleanup(func() { maxAppZipBytes = was })
	app := demoApp(t)
	noise := make([]byte, 4096)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "noise"), noise, 0o644); err != nil {
		t.Fatal(err)
	}
	fake := &fakeLoupe{}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "install", map[string]any{"target": "sim:X", "paths": []string{app}})
	if !res.IsError || !strings.Contains(text(res), "zips to over 64 bytes, the /api/install limit") {
		t.Errorf("result %v %q; want the upload limit named", res.IsError, text(res))
	}
	if got := fake.requests(); len(got) != 0 {
		t.Errorf("requests %v; want none", got)
	}
}

// A link out of the bundle is zipped as the link, never as the file it
// points at, and the server refuses it.
func TestZipAppStoresALinkThatLeavesTheBundleAsALink(t *testing.T) {
	app := demoApp(t)
	if err := os.Symlink("/etc/hosts", filepath.Join(app, "evil")); err != nil {
		t.Fatal(err)
	}
	body, err := zipApp(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range zr.File {
		if f.Name != "Demo.app/evil" {
			continue
		}
		found = true
		if f.Mode()&os.ModeSymlink == 0 {
			t.Errorf("mode %v; want a symlink", f.Mode())
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if string(b) != "/etc/hosts" {
			t.Errorf("body %q; want the link text", b)
		}
	}
	if !found {
		t.Fatal("no Demo.app/evil entry")
	}
	if _, err := unpack(t, body); err == nil {
		t.Error("UnpackApp took a link that leaves the bundle")
	}
}
