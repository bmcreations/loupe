package iosapp

import (
	"debug/macho"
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

type slice struct {
	cpu, sub uint32
	path     string
}

// fatMachO joins Mach-O files into a universal one.
func fatMachO(t *testing.T, slices ...slice) string {
	t.Helper()
	head, body := binary.BigEndian.AppendUint32(nil, macho.MagicFat), []byte(nil)
	head = binary.BigEndian.AppendUint32(head, uint32(len(slices)))
	for _, s := range slices {
		b, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range []uint32{s.cpu, s.sub, uint32(8 + 20*len(slices) + len(body)), uint32(len(b)), 0} {
			head = binary.BigEndian.AppendUint32(head, word)
		}
		body = append(body, b...)
	}
	path := filepath.Join(t.TempDir(), "App")
	if err := os.WriteFile(path, append(head, body...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRefuse(t *testing.T) {
	build := func(platform, min uint32) []uint32 { return []uint32{loadBuildVersion, platform, min, 27 << 16, 0} }
	word := func(s string) uint32 { return binary.LittleEndian.Uint32([]byte(s)) }
	restricted := []uint32{uint32(macho.LoadCmdSegment64), word("__RE"), word("STRI"), word("CT\x00\x00"), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0,
		word("__re"), word("stri"), word("ct\x00\x00"), 0, word("__RE"), word("STRI"), word("CT\x00\x00"), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	encrypted, decrypted := []uint32{loadEncryption64, 0x4000, 0x4000, 1, 0}, []uint32{loadEncryption64, 0x4000, 0x4000, 0, 0}
	device := build(platformIOS, 16<<16)
	plain, tooNew := machO(t, device), machO(t, build(platformIOS, 28<<16|1<<8))
	arm64 := func(path string) slice { return slice{uint32(macho.CpuArm64), 0, path} }
	arm64e := func(path string) slice { return slice{uint32(macho.CpuArm64), 0x80000002, path} }
	system := parseVersion("27.4")
	for name, c := range map[string]struct{ path, want string }{
		"device build":    {plain, ""},
		"old load":        {machO(t, []uint32{loadVersionMinIOS, 11 << 16, 27 << 16}), ""},
		"simulator build": {machO(t, build(platformSimulator, 16<<16)), "This is a simulator build. Add the device build (Debug-iphoneos)."},
		"Mac build":       {machO(t, build(1, 16<<16)), "This is not an iOS build. Add the device build (Debug-iphoneos)."},
		"encrypted":       {machO(t, device, encrypted), "This build is encrypted, as App Store downloads are. Headless iOS runs only builds you made from source."},
		"encrypted once":  {machO(t, device, encrypted, decrypted), errEncrypted.Error()},
		"restricted":      {machO(t, device, restricted), errRestricted.Error()},
		"too new":         {tooNew, "This build needs macOS 28.1 or later."},

		"restricted arm64, then arm64e": {fatMachO(t, arm64(machO(t, device, restricted)), arm64e(plain)), errRestricted.Error()},
		"arm64, then restricted arm64e": {fatMachO(t, arm64(plain), arm64e(machO(t, device, restricted))), errRestricted.Error()},
		"restricted x86_64, then arm64": {fatMachO(t, slice{uint32(macho.CpuAmd64), 3, machO(t, device, restricted)}, arm64(plain)), errRestricted.Error()},
		"encrypted arm64, then arm64e":  {fatMachO(t, arm64(machO(t, device, encrypted)), arm64e(plain)), errEncrypted.Error()},
		"arm64, then too new arm64e":    {fatMachO(t, arm64(plain), arm64e(tooNew)), ""},
		"too new arm64e alone":          {fatMachO(t, arm64e(tooNew)), "This build needs macOS 28.1 or later."},
	} {
		t.Run(name, func(t *testing.T) {
			info, ok, err := inspect(c.path)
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

func TestSocketPath(t *testing.T) {
	if path, err := socketPath("/short", "abcd"); err != nil || path != filepath.Join("/short", "abcd") {
		t.Errorf("got %q, %v", path, err)
	}
	// 104 bytes with the end mark is the most a socket address holds.
	if _, err := socketPath("/"+strings.Repeat("d", 97), "abcd"); err != nil {
		t.Errorf("103 bytes: %v", err)
	}
	if _, err := socketPath("/"+strings.Repeat("d", 98), "abcd"); err == nil || !strings.Contains(err.Error(), "104") {
		t.Errorf("104 bytes: got %v", err)
	}
}

func TestLogFileKeepsTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), logName)
	data, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	log, err := createLog(data)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 1023) + "\n")
	for range logLimit/len(line)*2 + 100 {
		if n, err := log.Write(line); n != len(line) || err != nil {
			t.Fatal(n, err)
		}
	}
	log.Write([]byte("last words\n"))
	end := log.tail()
	log.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > logLimit || len(b) < logLimit/4 || !strings.HasSuffix(string(b), "last words\n") {
		t.Errorf("the log has %d bytes and ends in %q", len(b), b[max(0, len(b)-20):])
	}
	if len(end) > tailSize || !strings.HasSuffix(end, "last words\n") {
		t.Errorf("the tail has %d bytes", len(end))
	}
}
