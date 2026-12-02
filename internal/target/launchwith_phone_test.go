package target

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func phoneExt(so string) LaunchExtension {
	return LaunchExtension{
		Name:   "ext",
		Env:    map[string]string{InsertLibrariesKey: "@home/Library/stub/loader.dylib", "STUB_MARKER": "@home/Library/stub/loaded"},
		Files:  []LaunchFile{{Src: so, Dst: "Library/stub/loader.dylib"}},
		Marker: "Library/stub/loaded",
	}
}

func TestLaunchExtensionValidatePhoneAccepts(t *testing.T) {
	so, dex, _ := launchFiles(t)
	for name, ext := range map[string]LaunchExtension{
		"loader, file and marker": phoneExt(so),
		"env alone":               {Name: "ext", Env: map[string]string{"A": "@home"}},
		"two files, no marker": {Name: "ext", Env: map[string]string{InsertLibrariesKey: "@home/a.dylib"},
			Files: []LaunchFile{{Src: so, Dst: "a.dylib"}, {Src: dex, Dst: "Documents/x_y-z.1"}}},
	} {
		if err := ext.Validate(LaunchIOSDevice); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLaunchExtensionValidatePhoneRefuses(t *testing.T) {
	so, _, dir := launchFiles(t)
	big := filepath.Join(dir, "big")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse, so the cap is tested without writing 128 MiB.
	if err := f.Truncate(MaxLaunchFilesBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	with := func(mod func(*LaunchExtension)) LaunchExtension {
		e := phoneExt(so)
		mod(&e)
		return e
	}
	dst := func(d string) LaunchExtension {
		return with(func(e *LaunchExtension) {
			e.Files = []LaunchFile{{Src: so, Dst: d}}
			e.Env = map[string]string{"A": "b"}
		})
	}
	var many []LaunchFile
	for i := range MaxLaunchFiles + 1 {
		many = append(many, LaunchFile{Src: so, Dst: "f" + strings.Repeat("x", i)})
	}
	for name, c := range map[string]struct {
		platform string
		ext      LaunchExtension
	}{
		"nothing": {LaunchIOSDevice, LaunchExtension{Name: "ext"}},
		"agent":   {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Agent = &LaunchAgent{SO: so, Dex: so} })},
		"reverse": {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Reverse, e.ReversePort = "s", 1 })},
		// dyld on the phone cannot see this Mac.
		"insert a Mac path":        {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Env[InsertLibrariesKey] = so })},
		"insert not a file's dst":  {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Env[InsertLibrariesKey] = "@home/Library/other.dylib" })},
		"insert @home alone":       {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Env[InsertLibrariesKey] = "@home" })},
		"insert one good, one Mac": {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Env[InsertLibrariesKey] = "@home/Library/stub/loader.dylib:" + so })},
		"env key loupe's":          {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Env[ReservedLaunchEnv] = "x" })},
		"17 files":                 {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Files = many })},
		"files over the size cap":  {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Files = append(e.Files, LaunchFile{Src: big, Dst: "big"}) })},
		"src relative":             {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Files[0].Src = "loader.dylib" })},
		"src missing":              {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Files[0].Src = filepath.Join(dir, "none") })},
		"src directory":            {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Files[0].Src = dir })},
		"dst empty":                {LaunchIOSDevice, dst("")},
		"dst absolute":             {LaunchIOSDevice, dst("/Library/x")},
		"dst dotdot":               {LaunchIOSDevice, dst("Library/../../x")},
		"dst dot":                  {LaunchIOSDevice, dst("./x")},
		"dst empty segment":        {LaunchIOSDevice, dst("Library//x")},
		"dst trailing slash":       {LaunchIOSDevice, dst("Library/")},
		"dst dash first":           {LaunchIOSDevice, dst("Library/-x")},
		"dst space":                {LaunchIOSDevice, dst("Library/a b")},
		"dst backslash":            {LaunchIOSDevice, dst(`Library\x`)},
		"dst 256 bytes":            {LaunchIOSDevice, dst(strings.Repeat("a", 256))},
		"dst the camera shim":      {LaunchIOSDevice, dst("Library/loupecam-2X56L589EV.dylib")},
		"dst the camera image":     {LaunchIOSDevice, dst("Library/Caches/loupe-camera.png")},
		"dst the camera marker":    {LaunchIOSDevice, dst("library/caches/LOUPE-CAMERA.png.loaded")},
		"dst named twice": {LaunchIOSDevice, with(func(e *LaunchExtension) {
			e.Files = append(e.Files, LaunchFile{Src: so, Dst: "library/stub/LOADER.dylib"})
		})},
		"marker bad":                {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Marker = "../loaded" })},
		"marker a file's dst":       {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Marker = "Library/stub/loader.dylib" })},
		"marker loupe's":            {LaunchIOSDevice, with(func(e *LaunchExtension) { e.Marker = "Library/Caches/loupe-camera.png.loaded" })},
		"files on a simulator":      {LaunchIOSSimulator, LaunchExtension{Name: "ext", Env: map[string]string{"A": "b"}, Files: []LaunchFile{{Src: so, Dst: "a"}}}},
		"marker on a simulator":     {LaunchIOSSimulator, LaunchExtension{Name: "ext", Env: map[string]string{"A": "b"}, Marker: "a"}},
		"files on Android":          {LaunchAndroid, LaunchExtension{Name: "ext", Reverse: "s", ReversePort: 1, Files: []LaunchFile{{Src: so, Dst: "a"}}}},
		"@home insert on simulator": {LaunchIOSSimulator, LaunchExtension{Name: "ext", Env: map[string]string{InsertLibrariesKey: "@home/a.dylib"}}},
	} {
		err := c.ext.Validate(c.platform)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !errors.Is(err, ErrBadLaunchSpec) {
			t.Errorf("%s: %v is not ErrBadLaunchSpec", name, err)
		}
	}
}

func TestCheckAppPath(t *testing.T) {
	for _, ok := range []string{"a", "Library/stub/loaded", "Documents/.hidden", "_x/y.z-1"} {
		if err := CheckAppPath(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/a", "a/", "a//b", ".", "..", "a/./b", "a/../b", "-a", "a b", "a:b", "a\x00b", "Library/LOUPECAM-x.dylib", strings.Repeat("a", 256)} {
		if err := CheckAppPath(bad); !errors.Is(err, ErrBadAppPath) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
