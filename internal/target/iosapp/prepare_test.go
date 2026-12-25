package iosapp

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// machO writes an arm64 Mach-O file with the given load commands.
func machO(t *testing.T, loads ...[]uint32) string {
	t.Helper()
	var body []byte
	for _, load := range loads {
		for _, word := range append([]uint32{load[0], uint32(len(load)*4 + 4)}, load[1:]...) {
			body = binary.LittleEndian.AppendUint32(body, word)
		}
	}
	var file []byte
	for _, word := range []uint32{0xfeedfacf, 0x0100000c, 0, 2, uint32(len(loads)), uint32(len(body)), 0, 0} {
		file = binary.LittleEndian.AppendUint32(file, word)
	}
	path := filepath.Join(t.TempDir(), "App")
	if err := os.WriteFile(path, append(file, body...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRefuse(t *testing.T) {
	build := func(platform, min uint32) []uint32 { return []uint32{loadBuildVersion, platform, min, 27 << 16, 0} }
	system := parseVersion("27.4")
	for name, c := range map[string]struct {
		loads [][]uint32
		want  string
	}{
		"device build":    {[][]uint32{build(platformIOS, 16<<16)}, ""},
		"old load":        {[][]uint32{{loadVersionMinIOS, 11 << 16, 27 << 16}}, ""},
		"simulator build": {[][]uint32{build(platformSimulator, 16<<16)}, "This is a simulator build. Add the device build (Debug-iphoneos)."},
		"Mac build":       {[][]uint32{build(1, 16<<16)}, "This is not an iOS build. Add the device build (Debug-iphoneos)."},
		"encrypted": {[][]uint32{build(platformIOS, 16<<16), {loadEncryption64, 0x4000, 0x4000, 1, 0}},
			"This build is encrypted, as App Store downloads are. Headless iOS runs only builds you made from source."},
		"too new": {[][]uint32{build(platformIOS, 28<<16|1<<8)}, "This build needs macOS 28.1 or later."},
	} {
		t.Run(name, func(t *testing.T) {
			info, ok, err := inspect(machO(t, c.loads...))
			if !ok || err != nil {
				t.Fatalf("inspect: %v %v", ok, err)
			}
			got := ""
			if err := info.refuse(system, macOSFor(info.min), func(string) bool { return true }); err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestRefuseMissingFramework(t *testing.T) {
	info := binaryInfo{platform: platformIOS, libraries: []string{
		"@rpath/Own.framework/Own", "/usr/lib/libobjc.A.dylib",
		"/System/Library/Frameworks/UIKit.framework/UIKit",
		"/System/Library/Frameworks/CarKey.framework/CarKey",
	}}
	mac := func(path string) bool { return path == supportFrameworks+"/System/Library/Frameworks/UIKit.framework" }
	err := info.refuse(1, "", mac)
	if err == nil || !strings.HasPrefix(err.Error(), "This app links CarKey, which the Mac does not have.") {
		t.Errorf("got %v", err)
	}
}

func TestInspectOtherFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Info.plist")
	if err := os.WriteFile(path, []byte("bplist00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := inspect(path); ok || err != nil {
		t.Errorf("got %v %v", ok, err)
	}
}

func TestMacOSFor(t *testing.T) {
	for ios, want := range map[string]string{"16.4": "13", "18.0": "15", "26.1": "26.1"} {
		if got := macOSFor(parseVersion(ios)); got != want {
			t.Errorf("iOS %s: got macOS %s, want %s", ios, got, want)
		}
	}
}
