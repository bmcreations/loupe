package ios

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

type zipEntry struct {
	name string
	body string
	mode os.FileMode
}

func writeZip(t *testing.T, entries []zipEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestUnpackIOSAppIPA(t *testing.T) {
	p := writeZip(t, []zipEntry{
		{name: "Payload/Handset.app/Info.plist", body: "plist"},
		{name: "Payload/Handset.app/Handset", body: "bin", mode: 0o755},
		{name: "Payload/Handset.app/Frameworks/A.framework/A", body: "a", mode: 0o755},
		{name: "Payload/Handset.app/Current", body: "Frameworks", mode: os.ModeSymlink | 0o777},
		{name: "Symbols/x", body: "skipped"},
		{name: "iTunesMetadata.plist", body: "skipped"},
	})
	dir := t.TempDir()
	app, err := UnpackApp(p, dir)
	if err != nil {
		t.Fatal(err)
	}
	if app != filepath.Join(dir, "Handset.app") {
		t.Fatalf("app = %s", app)
	}
	st, err := os.Stat(filepath.Join(app, "Handset"))
	if err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("main binary lost its executable bit: %v %v", st, err)
	}
	if l, err := os.Readlink(filepath.Join(app, "Current")); err != nil || l != "Frameworks" {
		t.Fatalf("symlink = %q, %v", l, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Symbols")); !os.IsNotExist(err) {
		t.Fatal("unpacked an entry outside the bundle")
	}
}

// Finder's Compress puts the bundle at the top and its resource forks
// under __MACOSX.
func TestUnpackIOSAppZippedApp(t *testing.T) {
	p := writeZip(t, []zipEntry{
		{name: "Handset.app/", mode: os.ModeDir | 0o755},
		{name: "Handset.app/Info.plist", body: "plist"},
		{name: "__MACOSX/Handset.app/._Info.plist", body: "fork"},
	})
	app, err := UnpackApp(p, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(app) != "Handset.app" {
		t.Fatalf("app = %s", app)
	}
}

func TestUnpackIOSAppRefuses(t *testing.T) {
	notZip := filepath.Join(t.TempDir(), "x.ipa")
	os.WriteFile(notZip, []byte("PK\x03\x04 but not really"), 0o644)
	cases := map[string]struct {
		path string
		want string
	}{
		"not a zip":       {notZip, "not a zip"},
		"no app":          {writeZip(t, []zipEntry{{name: "readme.txt", body: "x"}}), "no .app"},
		"two apps":        {writeZip(t, []zipEntry{{name: "Payload/A.app/Info.plist"}, {name: "Payload/B.app/Info.plist"}}), "more than one app"},
		"no Info.plist":   {writeZip(t, []zipEntry{{name: "Payload/A.app/A", body: "bin"}}), "no Info.plist"},
		"escape":          {writeZip(t, []zipEntry{{name: "Payload/A.app/../../evil", body: "x"}, {name: "Payload/A.app/Info.plist"}}), "outside the bundle"},
		"absolute link":   {writeZip(t, []zipEntry{{name: "Payload/A.app/Info.plist"}, {name: "Payload/A.app/l", body: "/etc/passwd", mode: os.ModeSymlink | 0o777}}), "points out"},
		"link climbs out": {writeZip(t, []zipEntry{{name: "Payload/A.app/Info.plist"}, {name: "Payload/A.app/l", body: "../../x", mode: os.ModeSymlink | 0o777}}), "points out"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := UnpackApp(c.path, t.TempDir())
			if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want ErrNotIOSApp with %q", err, c.want)
			}
		})
	}
}

// The JSON is devicectl 651.32's, for a bundle with no CFBundleName, run
// against an iPhone 16 Pro on iOS 27.
func TestParseDevicectlInstall(t *testing.T) {
	b, err := os.ReadFile("testdata/devicectl-install-invalid-bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	ie, ok := parseDevicectlInstall(b)
	if !ok {
		t.Fatal("no error object read")
	}
	if ie.Code != "com.apple.dt.CoreDeviceError 3000" {
		t.Errorf("Code = %q, want the innermost error", ie.Code)
	}
	for _, want := range []string{"Failed to install the app on the device.", "is not a valid bundle", "CFBundleName"} {
		if !strings.Contains(ie.Reason, want) {
			t.Errorf("Reason %q lacks %q", ie.Reason, want)
		}
	}
	if _, ok := parseDevicectlInstall([]byte(`{"info":{"outcome":"success"}}`)); ok {
		t.Error("a success read as a refusal")
	}
}

func TestIOSDeviceInstallApp(t *testing.T) {
	defer func(f func(context.Context, string) (string, error)) { appBundleID = f }(appBundleID)
	appBundleID = func(context.Context, string) (string, error) { return "dev.bmcreations.handset", nil }
	defer func(f func(context.Context, string, string, string) ([]byte, error)) { devicectlInstall = f }(devicectlInstall)

	d := &Device{info: DeviceInfo{UDID: "00008140-0004583C22D8801C"}}
	p := writeZip(t, []zipEntry{{name: "Payload/Handset.app/Info.plist", body: "plist"}})

	var gotDevice, gotApp string
	devicectlInstall = func(_ context.Context, device, app, js string) ([]byte, error) {
		gotDevice, gotApp = device, app
		if _, err := os.Stat(filepath.Join(app, "Info.plist")); err != nil {
			t.Errorf("app not unpacked when devicectl ran: %v", err)
		}
		return nil, nil
	}
	res, err := d.InstallApp(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.BundleID != "dev.bmcreations.handset" || gotDevice != d.device() || filepath.Base(gotApp) != "Handset.app" {
		t.Fatalf("res = %+v, device %q, app %q", res, gotDevice, gotApp)
	}

	fixture, _ := os.ReadFile("testdata/devicectl-install-invalid-bundle.json")
	devicectlInstall = func(_ context.Context, _, _, js string) ([]byte, error) {
		os.WriteFile(js, fixture, 0o644)
		return []byte("ERROR: Failed to install the app on the device."), errors.New("exit status 1")
	}
	_, err = d.InstallApp(context.Background(), p)
	if ie, ok := target.IsInstallRefused(err); !ok || ie.Code != "com.apple.dt.CoreDeviceError 3000" {
		t.Fatalf("err = %v, want an InstallError", err)
	}

	devicectlInstall = func(context.Context, string, string, string) ([]byte, error) {
		return []byte("xcrun: error: unable to find utility"), errors.New("exit status 72")
	}
	_, err = d.InstallApp(context.Background(), p)
	if _, ok := target.IsInstallRefused(err); ok || err == nil {
		t.Fatalf("a devicectl that never ran read as a refusal: %v", err)
	}
}

func TestSimctlReason(t *testing.T) {
	out := "An error was encountered processing the command (domain=IXUserPresentableErrorDomain, code=1):\nThis app could not be installed at this time.\nUnderlying error..."
	if got := simctlReason(out); got != "This app could not be installed at this time." {
		t.Fatalf("got %q", got)
	}
}

// appleDoubleZip is Tiny.app with a notification extension, zipped with
// plain `ditto -c -k --keepParent`: a ._ file beside every file and
// folder that has extended attributes, including PlugIns/._Probe.appex,
// which simctl reads as an extension of its own.
func appleDoubleZip(t *testing.T, prefix string) string {
	t.Helper()
	var entries []zipEntry
	for _, e := range []zipEntry{
		{name: "Tiny.app/", mode: os.ModeDir | 0o755},
		{name: "Tiny.app/_CodeSignature/", mode: os.ModeDir | 0o755},
		{name: "Tiny.app/_CodeSignature/CodeResources", body: "seal"},
		{name: "Tiny.app/_CodeSignature/._CodeResources", body: "fork"},
		{name: "Tiny.app/.__CodeSignature", body: "fork"},
		{name: "Tiny.app/PlugIns/Probe.appex/Info.plist", body: "plist"},
		{name: "Tiny.app/PlugIns/Probe.appex/Probe", body: "bin", mode: 0o755},
		{name: "Tiny.app/PlugIns/Probe.appex/._Info.plist", body: "fork"},
		{name: "Tiny.app/PlugIns/Probe.appex/._Probe", body: "fork"},
		{name: "Tiny.app/PlugIns/._Probe.appex", body: "fork"},
		{name: "Tiny.app/._PlugIns", body: "fork"},
		{name: "Tiny.app/Tiny", body: "bin", mode: 0o755},
		{name: "Tiny.app/._Tiny", body: "fork"},
		{name: "Tiny.app/Info.plist", body: "plist"},
		{name: "Tiny.app/._Info.plist", body: "fork"},
		{name: "__MACOSX/Tiny.app/._Info.plist", body: "fork"},
	} {
		e.name = prefix + e.name
		entries = append(entries, e)
	}
	if prefix != "" {
		// ditto on a Payload folder writes one beside the bundle too.
		entries = append(entries, zipEntry{name: prefix + "._Tiny.app", body: "fork"})
	}
	return writeZip(t, entries)
}

func assertNoAppleDouble(t *testing.T, app string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(app, "PlugIns", "Probe.appex", "Probe")); err != nil {
		t.Errorf("the extension was not unpacked: %v", err)
	}
	filepath.WalkDir(filepath.Dir(app), func(p string, d os.DirEntry, err error) error {
		if err == nil && (strings.HasPrefix(d.Name(), "._") || d.Name() == "__MACOSX") {
			t.Errorf("unpacked %s", p)
		}
		return nil
	})
}

func TestUnpackIOSAppSkipsAppleDouble(t *testing.T) {
	for name, prefix := range map[string]string{"zipped .app": "", "ipa": "Payload/"} {
		t.Run(name, func(t *testing.T) {
			app, err := UnpackApp(appleDoubleZip(t, prefix), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(app) != "Tiny.app" {
				t.Fatalf("app = %s", app)
			}
			assertNoAppleDouble(t, app)
		})
	}
}

// Both installers unpack through UnpackApp, so neither hands a ._ file to
// simctl or devicectl.
func TestInstallAppSkipsAppleDouble(t *testing.T) {
	defer func(f func(context.Context, string) (string, error)) { appBundleID = f }(appBundleID)
	appBundleID = func(context.Context, string) (string, error) { return "dev.bmcreations.tiny", nil }
	defer func(f func(context.Context, string, string) ([]byte, error)) { simctlInstall = f }(simctlInstall)
	defer func(f func(context.Context, string, string, string) ([]byte, error)) { devicectlInstall = f }(devicectlInstall)
	defer func(f func(context.Context, string) string) { codesignTeam = f }(codesignTeam)
	codesignTeam = func(context.Context, string) string { return "" }
	p := appleDoubleZip(t, "")

	ran := 0
	simctlInstall = func(_ context.Context, _, app string) ([]byte, error) {
		ran++
		assertNoAppleDouble(t, app)
		return nil, nil
	}
	s := &Simulator{info: SimInfo{UDID: "INSTALL-TEST-UDID"}}
	if _, err := s.InstallApp(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	devicectlInstall = func(_ context.Context, _, app, _ string) ([]byte, error) {
		ran++
		assertNoAppleDouble(t, app)
		return nil, nil
	}
	d := &Device{info: DeviceInfo{UDID: "00008140-0004583C22D8801C"}}
	if _, err := d.InstallApp(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if ran != 2 {
		t.Fatalf("%d of 2 installers ran", ran)
	}
}

// simctl 27.2's answer to a plain-ditto zip before loupe skipped ._ files.
const simctlAppleDoubleOut = "An error was encountered processing the command (domain=IXErrorDomain, code=2):\n" +
	"Simulator device failed to install the application.\nFile not found.\n" +
	"Underlying error (domain=IXErrorDomain, code=2):\n" +
	"\tFailed to create app extension placeholder for /var/folders/15/T/loupe-ipa-3265037220/Tiny.app/PlugIns/._Probe.appex\n" +
	"\tFailed to create promise."

// Should a ._ file still reach a device, the refusal names it and the
// ditto flags that leave it out, not only the device's words.
func TestInstallErrorNamesAppleDouble(t *testing.T) {
	defer func(f func(context.Context, string) (string, error)) { appBundleID = f }(appBundleID)
	appBundleID = func(context.Context, string) (string, error) { return "dev.bmcreations.tiny", nil }
	defer func(f func(context.Context, string, string) ([]byte, error)) { simctlInstall = f }(simctlInstall)
	simctlInstall = func(context.Context, string, string) ([]byte, error) {
		return []byte(simctlAppleDoubleOut), exec.Command("false").Run()
	}
	s := &Simulator{info: SimInfo{UDID: "INSTALL-TEST-UDID"}}
	_, err := s.InstallApp(context.Background(), writeZip(t, []zipEntry{{name: "Tiny.app/Info.plist", body: "plist"}}))
	ie, ok := target.IsInstallRefused(err)
	if !ok || ie.Code != "simctlInstall" {
		t.Fatalf("err = %v, want a simctlInstall refusal", err)
	}
	for _, want := range []string{"Simulator device failed to install the application.", "._", "ditto -c -k --norsrc --noextattr --noqtn --keepParent"} {
		if !strings.Contains(ie.Reason, want) {
			t.Errorf("Reason %q lacks %q", ie.Reason, want)
		}
	}

	dc, ok := parseDevicectlInstall([]byte(`{"error":{"code":3000,"domain":"com.apple.dt.CoreDeviceError","userInfo":{` +
		`"NSLocalizedDescription":{"string":"Failed to install the app on the device."},` +
		`"NSLocalizedFailureReason":{"string":"/tmp/loupe-ipa-1/Tiny.app/PlugIns/._Probe.appex is not a valid bundle."}}}}`))
	if !ok || !strings.Contains(dc.Reason, "--norsrc --noextattr --noqtn") {
		t.Errorf("devicectl refusal naming a ._ file: %+v", dc)
	}

	ie = &target.InstallError{Code: "simctlInstall", Reason: "This app could not be installed at this time.", Output: "domain=IXUserPresentableErrorDomain"}
	if got := appleDoubleHint(ie); got.Reason != ie.Reason {
		t.Errorf("hinted at ._ files on an unrelated refusal: %q", got.Reason)
	}
}

// link is a symlink entry: the body is the target.
func link(name, to string) zipEntry {
	return zipEntry{name: name, body: to, mode: os.ModeSymlink | 0o777}
}

func dir(name string) zipEntry { return zipEntry{name: name + "/", mode: os.ModeDir | 0o755} }

// unpackNested unpacks into outer/work, so an escape one or two levels up
// lands in outer, which the test owns, and not in the shared temp root.
func unpackNested(t *testing.T, entries []zipEntry) (outer string, err error) {
	t.Helper()
	outer = t.TempDir()
	work := filepath.Join(outer, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = UnpackApp(writeZip(t, entries), work)
	return outer, err
}

func assertOnlyWork(t *testing.T, outer string) {
	t.Helper()
	ents, err := os.ReadDir(outer)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.Name() != "work" {
			t.Errorf("%s was written outside the bundle", filepath.Join(outer, e.Name()))
		}
	}
}

// longTarget is a relative link target of n bytes whose every component is
// short, so it resolves to ENOENT, not ENAMETOOLONG.
func longTarget(n int) string {
	return strings.Repeat("a/", n/2) + strings.Repeat("a", n%2)
}

func setMaxAppBytes(t *testing.T, n int64) {
	t.Helper()
	old := maxAppBytes
	maxAppBytes = n
	t.Cleanup(func() { maxAppBytes = old })
}

// diskBytes is the size of every regular file under dir.
func diskBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func TestUnpackIOSAppLinkEscapes(t *testing.T) {
	plist := zipEntry{name: "Payload/A.app/Info.plist", body: "plist"}
	cases := map[string]struct {
		entries []zipEntry
		want    string
	}{
		// a/a is the bundle, so a/a/b is lexically inside it and on disk
		// is A.app/b -> ../.., which is above the temp dir.
		"chain through a link to the bundle": {[]zipEntry{
			plist,
			link("Payload/A.app/a", "."),
			link("Payload/A.app/a/a/b", "../.."),
			{name: "Payload/A.app/b/pwn", body: "owned"},
		}, "under a link"},
		// up/../.. is d1 by name and the bundle's parent on disk.
		"chain through links": {[]zipEntry{
			plist,
			dir("Payload/A.app/d1"), dir("Payload/A.app/d1/d2"),
			link("Payload/A.app/d1/d2/up", ".."),
			link("Payload/A.app/x", "d1/d2/up/../.."),
		}, "points out of the bundle"},
		"file under a link": {[]zipEntry{
			plist,
			dir("Payload/A.app/Frameworks"),
			link("Payload/A.app/d", "Frameworks"),
			{name: "Payload/A.app/d/x", body: "x"},
		}, "under a link"},
		"file over a link": {[]zipEntry{
			plist,
			{name: "Payload/A.app/real", body: "orig"},
			link("Payload/A.app/n", "real"),
			{name: "Payload/A.app/n", body: "evil"},
		}, "collides"},
		"link over a file": {[]zipEntry{
			plist,
			{name: "Payload/A.app/n", body: "x"},
			link("Payload/A.app/n", "elsewhere"),
		}, "collides"},
		"link target over 1023 bytes": {[]zipEntry{
			plist,
			link("Payload/A.app/l", longTarget(maxLinkTarget+1)),
		}, "over 1023 bytes"},
		"link cycle": {[]zipEntry{
			plist,
			link("Payload/A.app/a", "b"),
			link("Payload/A.app/b", "a"),
		}, "loops"},
		"file named as the bundle dir": {[]zipEntry{
			plist,
			dir("Payload/A.app/Resources"),
			{name: "Payload/A.app/Resources/..", body: "x"},
		}, "collides"},
		"link named as the bundle dir": {[]zipEntry{
			plist,
			dir("Payload/A.app/Resources"),
			link("Payload/A.app/Resources/..", "Resources"),
		}, "collides"},
		"link named as the bundle dir, dot": {[]zipEntry{
			plist,
			link("Payload/A.app/.", "Resources"),
		}, "collides"},
		// The chain from the issue brief: refused at b already.
		"brief's chain": {[]zipEntry{
			plist,
			link("Payload/A.app/a", "b"),
			link("Payload/A.app/b", "../../escape"),
			{name: "Payload/A.app/a/pwn", body: "owned"},
		}, "points out of the bundle"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			outer, err := unpackNested(t, c.entries)
			assertOnlyWork(t, outer)
			if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want ErrNotIOSApp with %q", err, c.want)
			}
		})
	}
}

// A refused archive leaves no link behind, even the one that escapes.
func TestUnpackIOSAppRefusedLeavesNothing(t *testing.T) {
	outer, err := unpackNested(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		dir("Payload/A.app/d1"), dir("Payload/A.app/d1/d2"),
		link("Payload/A.app/d1/d2/up", ".."),
		link("Payload/A.app/x", "d1/d2/up/../.."),
	})
	if !errors.Is(err, ErrNotIOSApp) {
		t.Fatalf("err = %v", err)
	}
	for _, p := range []string{"A.app/x", "A.app/d1/d2/up", "A.app/Info.plist"} {
		if _, err := os.Lstat(filepath.Join(outer, "work", p)); err == nil {
			t.Errorf("%s survives a refused unpack", p)
		}
	}
}

// A file named after a link must not be written through it.
func TestUnpackIOSAppFileOverLinkLeavesTarget(t *testing.T) {
	outer := t.TempDir()
	// unpackApp, which leaves the tree to read; UnpackApp would clear it.
	_, err := unpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		{name: "Payload/A.app/real", body: "orig"},
		link("Payload/A.app/n", "real"),
		{name: "Payload/A.app/n", body: "evil"},
	}), outer)
	if !errors.Is(err, ErrNotIOSApp) {
		t.Fatalf("err = %v", err)
	}
	b, rerr := os.ReadFile(filepath.Join(outer, "A.app", "real"))
	if rerr != nil || string(b) != "orig" {
		t.Fatalf("real = %q, %v; want it untouched", b, rerr)
	}
}

func TestUnpackIOSAppLongestLink(t *testing.T) {
	to := longTarget(maxLinkTarget)
	if len(to) != 1023 {
		t.Fatalf("fixture is %d bytes", len(to))
	}
	app, err := UnpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		link("Payload/A.app/l", to),
	}), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(app, "l")); err != nil || got != to {
		t.Fatalf("Readlink = %d bytes, %v", len(got), err)
	}
}

// A framework's links point at siblings listed later, and one climbs to a
// folder that holds none of them: all inside the bundle, none refused.
func TestUnpackIOSAppInternalLinks(t *testing.T) {
	const fw = "Payload/A.app/Frameworks/Foo.framework/"
	app, err := UnpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		link(fw+"Foo", "Versions/Current/Foo"),
		link(fw+"Versions/Current", "A"),
		link(fw+"Resources", "Versions/Current/Resources"),
		link("Payload/A.app/PlugIns/Share.appex/Shared", "../../Frameworks"),
		{name: fw + "Versions/A/Foo", body: "binary", mode: 0o755},
	}), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for l, want := range map[string]string{
		"Frameworks/Foo.framework/Foo":              "Versions/Current/Foo",
		"Frameworks/Foo.framework/Versions/Current": "A",
		"Frameworks/Foo.framework/Resources":        "Versions/Current/Resources",
		"PlugIns/Share.appex/Shared":                "../../Frameworks",
	} {
		if got, err := os.Readlink(filepath.Join(app, l)); err != nil || got != want {
			t.Errorf("Readlink(%s) = %q, %v; want %q", l, got, err, want)
		}
	}
	through := filepath.Join(app, "Frameworks", "Foo.framework", "Foo")
	if b, err := os.ReadFile(through); err != nil || string(b) != "binary" {
		t.Errorf("read through the link = %q, %v", b, err)
	}
	if st, err := os.Stat(through); err != nil || st.Mode()&0o111 == 0 {
		t.Errorf("binary lost its executable bit: %v %v", st, err)
	}
}

// os.Root stops after eight links, which the old unpack never did: nine
// aliases in a row still reach their target.
func TestUnpackIOSAppLongAliasChain(t *testing.T) {
	entries := []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		{name: "Payload/A.app/real", body: "data"},
	}
	for i := 9; i >= 1; i-- {
		to := "real"
		if i < 9 {
			to = fmt.Sprintf("l%d", i+1)
		}
		entries = append(entries, link(fmt.Sprintf("Payload/A.app/l%d", i), to))
	}
	if _, err := UnpackApp(writeZip(t, entries), t.TempDir()); err != nil {
		t.Fatalf("nine aliases: %v", err)
	}
}

// A link through a regular file reaches nothing, as a dangling one does.
func TestUnpackIOSAppDanglingThroughFile(t *testing.T) {
	app, err := UnpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		link("Payload/A.app/Optional", "Info.plist/child"),
	}), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(app, "Optional")); err != nil {
		t.Fatalf("link not kept: %v", err)
	}
}

func TestUnpackIOSAppDanglingLinkAndRepeatedFile(t *testing.T) {
	app, err := UnpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "one"},
		link("Payload/A.app/Gone", "Missing/x"),
		{name: "Payload/A.app/Info.plist", body: "two"},
	}), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(app, "Info.plist")); err != nil || string(b) != "two" {
		t.Fatalf("Info.plist = %q, %v; want the last one", b, err)
	}
	if _, err := os.Lstat(filepath.Join(app, "Gone")); err != nil {
		t.Fatalf("dangling link not kept: %v", err)
	}
}

func TestUnpackIOSAppSizeCap(t *testing.T) {
	setMaxAppBytes(t, 1024)
	plist := zipEntry{name: "Payload/A.app/Info.plist"}
	cases := map[string][]zipEntry{
		"one entry": {plist, {name: "Payload/A.app/big", body: strings.Repeat("x", 4096)}},
		"two entries": {plist,
			{name: "Payload/A.app/a", body: strings.Repeat("x", 600)},
			{name: "Payload/A.app/b", body: strings.Repeat("x", 600)}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			_, err := UnpackApp(writeZip(t, entries), d)
			if !errors.Is(err, ErrAppTooLarge) || errors.Is(err, ErrNotIOSApp) {
				t.Fatalf("err = %v, want ErrAppTooLarge alone", err)
			}
			if n := diskBytes(t, d); n > 1025 {
				t.Errorf("%d bytes on disk", n)
			}
		})
	}
}

// writeLyingZip is a zip whose entries declare 1<<63 bytes and hold n real
// ones: Go opens it, and its sizes sum to 0 in a uint64.
func writeLyingZip(t *testing.T, names []string, n int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lying.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	body := bytes.Repeat([]byte("x"), n)
	for _, name := range names {
		w, err := zw.CreateRaw(&zip.FileHeader{
			Name: name, Method: zip.Store, CRC32: crc32.ChecksumIEEE(body),
			CompressedSize64: uint64(n), UncompressedSize64: 1 << 63,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestUnpackIOSAppSizeCapLyingHeaders(t *testing.T) {
	setMaxAppBytes(t, 1024)
	d := t.TempDir()
	_, err := unpackApp(writeLyingZip(t, []string{"Payload/A.app/Info.plist", "Payload/A.app/big"}, 2048), d)
	if !errors.Is(err, ErrAppTooLarge) {
		t.Fatalf("err = %v, want ErrAppTooLarge", err)
	}
	// The declared sizes alone refuse it, before the bundle dir exists.
	if ents, _ := os.ReadDir(d); len(ents) != 0 {
		t.Errorf("destination holds %d entries, want none", len(ents))
	}
}

func TestCopyCapped(t *testing.T) {
	left := int64(1024)
	var out bytes.Buffer
	err := copyCapped(&out, bytes.NewReader(make([]byte, 2000)), &left)
	if !errors.Is(err, ErrAppTooLarge) || out.Len() != 1024 || left != 0 {
		t.Fatalf("err = %v, wrote %d, left %d; want ErrAppTooLarge after exactly 1024", err, out.Len(), left)
	}
	out.Reset()
	if err := copyCapped(&out, bytes.NewReader(make([]byte, 10)), &left); !errors.Is(err, ErrAppTooLarge) || out.Len() != 0 {
		t.Fatalf("on a spent budget: err = %v, wrote %d", err, out.Len())
	}

	left = 1024
	out.Reset()
	if err := copyCapped(&out, bytes.NewReader(make([]byte, 1024)), &left); err != nil || left != 0 {
		t.Fatalf("exactly the budget: err = %v, left %d", err, left)
	}
}

// The cap is on the bundle: a big file outside it is skipped, not counted.
func TestUnpackIOSAppSizeCapCountsTheBundle(t *testing.T) {
	setMaxAppBytes(t, 1024)
	_, err := UnpackApp(writeZip(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: strings.Repeat("p", 24)},
		{name: "Payload/A.app/A", body: strings.Repeat("x", 1000), mode: 0o755},
		{name: "Symbols/x", body: strings.Repeat("x", 4096)},
	}), t.TempDir())
	if err != nil {
		t.Fatalf("exactly the cap: %v", err)
	}
}

func TestInstallAppRefusesOverCap(t *testing.T) {
	setMaxAppBytes(t, 1024)
	defer func(f func(context.Context, string) (string, error)) { appBundleID = f }(appBundleID)
	appBundleID = func(context.Context, string) (string, error) { return "dev.bmcreations.tiny", nil }
	defer func(f func(context.Context, string, string) ([]byte, error)) { simctlInstall = f }(simctlInstall)
	ran := false
	simctlInstall = func(context.Context, string, string) ([]byte, error) { ran = true; return nil, nil }
	s := &Simulator{info: SimInfo{UDID: "INSTALL-TEST-UDID"}}
	_, err := s.InstallApp(context.Background(), writeZip(t, []zipEntry{
		{name: "Tiny.app/Info.plist", body: "plist"},
		{name: "Tiny.app/Tiny", body: strings.Repeat("x", 4096), mode: 0o755},
	}))
	if !errors.Is(err, ErrAppTooLarge) || ran {
		t.Fatalf("err = %v, simctl ran = %v", err, ran)
	}
}

func setMaxLinkSteps(t *testing.T, n int) {
	t.Helper()
	old := maxLinkSteps
	maxLinkSteps = n
	t.Cleanup(func() { maxLinkSteps = old })
}

// nestedPath is "d/d/.../d" with n levels.
func nestedPath(n int) string {
	return strings.TrimSuffix(strings.Repeat("d/", n), "/")
}

func TestUnpackIOSAppDepthCap(t *testing.T) {
	file := func(n int) []zipEntry {
		return []zipEntry{
			{name: "Payload/A.app/Info.plist", body: "plist"},
			{name: "Payload/A.app/" + nestedPath(n) + "/f", body: "x"},
		}
	}
	// maxAppDepth components below the bundle root: the file counts as one.
	if _, err := unpackNested(t, file(maxAppDepth-1)); err != nil {
		t.Fatalf("%d deep: %v", maxAppDepth, err)
	}
	outer, err := unpackNested(t, file(maxAppDepth))
	assertOnlyWork(t, outer)
	if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), "nested over") {
		t.Fatalf("%d deep: err = %v, want ErrNotIOSApp nested over", maxAppDepth+1, err)
	}
	// A directory entry counts the same.
	d := []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		dir("Payload/A.app/" + nestedPath(maxAppDepth+1)),
	}
	if _, err := unpackNested(t, d); !errors.Is(err, ErrNotIOSApp) {
		t.Fatalf("deep dir: err = %v", err)
	}
}

func TestUnpackIOSAppLinkStepBudget(t *testing.T) {
	// Each link goes down a chain of 8 directories, so each costs about 8
	// steps and 12 of them cost about 100.
	entries := []zipEntry{{name: "Payload/A.app/Info.plist", body: "plist"}}
	for i := 1; i <= 8; i++ {
		entries = append(entries, dir("Payload/A.app/"+nestedPath(i)))
	}
	for i := 0; i < 12; i++ {
		entries = append(entries, link(fmt.Sprintf("Payload/A.app/l%d", i), nestedPath(8)))
	}
	if _, err := unpackNested(t, entries); err != nil {
		t.Fatalf("default budget: %v", err)
	}
	setMaxLinkSteps(t, 50)
	outer, err := unpackNested(t, entries)
	assertOnlyWork(t, outer)
	if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), "too many components") {
		t.Fatalf("err = %v, want ErrNotIOSApp too many components", err)
	}
}

// A ".." after a file is ENOTDIR on the kernel, so the link dangles; it does
// not climb to the bundle's parent.
func TestUnpackIOSAppDotDotAfterFile(t *testing.T) {
	_, err := unpackNested(t, []zipEntry{
		{name: "Payload/A.app/Info.plist", body: "plist"},
		link("Payload/A.app/a", "Info.plist/.."),
		link("Payload/A.app/b", "a/.."),
	})
	if err != nil {
		t.Fatalf("err = %v, want the links to dangle", err)
	}
}

func TestUnpackIOSAppBadLinkTargetsAndNames(t *testing.T) {
	cases := []struct {
		name    string
		entries []zipEntry
		want    string
	}{
		{
			name: "empty link target",
			entries: []zipEntry{
				{name: "Payload/A.app/Info.plist", body: "plist"},
				link("Payload/A.app/empty", ""),
			},
			want: "empty target",
		},
		{
			name: "nul byte in link target",
			entries: []zipEntry{
				{name: "Payload/A.app/Info.plist", body: "plist"},
				link("Payload/A.app/nul", "Info.plist\x00x"),
			},
			want: "NUL byte",
		},
		{
			name: "nul byte in entry name",
			entries: []zipEntry{
				{name: "Payload/A.app/Info.plist", body: "plist"},
				{name: "Payload/A.app/bad\x00name", body: "x"},
			},
			want: "NUL byte",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outer, err := unpackNested(t, c.entries)
			assertOnlyWork(t, outer)
			if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want ErrNotIOSApp with %q", err, c.want)
			}
		})
	}
}

func writeRawEntryZip(t *testing.T, hdr zip.FileHeader, raw []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "corrupt.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("Payload/A.app/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("plist")); err != nil {
		t.Fatal(err)
	}
	rw, err := zw.CreateRaw(&hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestUnpackIOSAppCorruptEntriesReturnErrNotIOSApp(t *testing.T) {
	body := []byte("hello world")
	cases := []struct {
		name string
		hdr  zip.FileHeader
		raw  []byte
		cap  int64
	}{
		{
			name: "bad crc on regular file",
			hdr: zip.FileHeader{
				Name:               "Payload/A.app/badcrc",
				Method:             zip.Store,
				CRC32:              crc32.ChecksumIEEE(body) ^ 0xffffffff,
				CompressedSize64:   uint64(len(body)),
				UncompressedSize64: uint64(len(body)),
			},
			raw: body,
		},
		{
			name: "bad crc on exact byte budget",
			hdr: zip.FileHeader{
				Name:               "Payload/A.app/exactcrc",
				Method:             zip.Store,
				CRC32:              crc32.ChecksumIEEE(body) ^ 0xffffffff,
				CompressedSize64:   uint64(len(body)),
				UncompressedSize64: uint64(len(body)),
			},
			raw: body,
			cap: int64(len("plist") + len(body)),
		},
		{
			name: "corrupt deflate stream",
			hdr: zip.FileHeader{
				Name:               "Payload/A.app/badflate",
				Method:             zip.Deflate,
				CRC32:              crc32.ChecksumIEEE(body),
				CompressedSize64:   4,
				UncompressedSize64: uint64(len(body)),
			},
			raw: []byte{0xff, 0xff, 0xff, 0xff},
		},
		{
			name: "unsupported compression method",
			hdr: zip.FileHeader{
				Name:               "Payload/A.app/badmethod",
				Method:             99,
				CRC32:              crc32.ChecksumIEEE(body),
				CompressedSize64:   uint64(len(body)),
				UncompressedSize64: uint64(len(body)),
			},
			raw: body,
		},
		{
			name: "corrupt symlink entry",
			hdr: func() zip.FileHeader {
				h := zip.FileHeader{
					Name:               "Payload/A.app/badlink",
					Method:             zip.Store,
					CRC32:              crc32.ChecksumIEEE([]byte("Info.plist")) ^ 0xffffffff,
					CompressedSize64:   uint64(len("Info.plist")),
					UncompressedSize64: uint64(len("Info.plist")),
				}
				h.SetMode(os.ModeSymlink | 0o777)
				return h
			}(),
			raw: []byte("Info.plist"),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.cap > 0 {
				setMaxAppBytes(t, c.cap)
			}
			_, err := UnpackApp(writeRawEntryZip(t, c.hdr, c.raw), t.TempDir())
			if !errors.Is(err, ErrNotIOSApp) || !strings.Contains(err.Error(), "corrupt entry") {
				t.Fatalf("err = %v, want ErrNotIOSApp with corrupt entry", err)
			}
		})
	}
}

type failWriter struct{ err error }

func (w failWriter) Write([]byte) (int, error) { return 0, w.err }

func TestCopyCappedPreservesDiskWriteErrors(t *testing.T) {
	diskErr := errors.New("no space left on device")
	left := int64(1024)
	err := copyCapped(failWriter{err: diskErr}, bytes.NewReader([]byte("hello")), &left)
	if !errors.Is(err, diskErr) {
		t.Fatalf("err = %v, want %v", err, diskErr)
	}
	var sr srcReadError
	if errors.As(err, &sr) {
		t.Fatalf("disk write error was wrapped as srcReadError: %v", err)
	}
}
