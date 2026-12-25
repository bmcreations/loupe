package iosapp

import (
	"bytes"
	"cmp"
	"context"
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

var (
	errSimulatorBuild = errors.New("This is a simulator build. Add the device build (Debug-iphoneos).")
	errEncrypted      = errors.New("This build is encrypted, as App Store downloads are. Headless iOS runs only builds you made from source.")
)

// Mach-O values debug/macho does not name.
const (
	loadVersionMinIOS  = 0x25
	loadEncryption     = 0x21
	loadEncryption64   = 0x2c
	loadBuildVersion   = 0x32
	platformIOS        = 2
	platformCatalyst   = 6
	platformSimulator  = 7
	oldestCatalyst     = 14 << 16 // 14.0, the first on Apple silicon
	supportFrameworks  = "/System/iOSSupport"
	systemFrameworkDir = "/System/Library/"
)

// droppedFolders hold code for other processes and other devices. None of it
// runs in the app, and an unsigned part of it would stop codesign.
var droppedFolders = []string{"PlugIns", "Extensions", "Watch", "AppClips"}

// Prepared is an app's copy, ready to launch.
type Prepared struct {
	App        string // the copy
	Executable string // its binary
	BundleID   string
	Retagged   int // binaries converted for the Mac
	Extensions int // app extensions left out
}

// version is a Mach-O version: 16 bits, 8 bits, 8 bits.
type version uint32

func (v version) String() string {
	s := fmt.Sprintf("%d.%d", v>>16, v>>8&0xff)
	if v&0xff != 0 {
		s += fmt.Sprintf(".%d", v&0xff)
	}
	return s
}

func parseVersion(s string) version {
	var part [3]uint64
	for i, p := range strings.SplitN(strings.TrimSpace(s), ".", 3) {
		part[i], _ = strconv.ParseUint(p, 10, 8)
	}
	return version(part[0]<<16 | part[1]<<8 | part[2])
}

type binaryInfo struct {
	platform  uint32
	min, sdk  version
	encrypted bool
	libraries []string // that must load
}

// inspect reads path's arm64 code. ok is false for a file that is not Mach-O.
func inspect(path string) (info binaryInfo, ok bool, err error) {
	f, err := macho.Open(path)
	if err != nil {
		fat, fatErr := macho.OpenFat(path)
		if fatErr != nil {
			return info, false, nil
		}
		defer fat.Close()
		for _, arch := range fat.Arches {
			if arch.Cpu == macho.CpuArm64 {
				f = arch.File
			}
		}
		if f == nil {
			return info, true, fmt.Errorf("%s has no arm64 code", filepath.Base(path))
		}
	} else {
		defer f.Close()
	}
	for _, load := range f.Loads {
		raw := load.Raw()
		word := func(i int) uint32 {
			if len(raw) < i*4+4 {
				return 0
			}
			return binary.LittleEndian.Uint32(raw[i*4:])
		}
		switch word(0) {
		case loadBuildVersion:
			info.platform, info.min, info.sdk = word(2), version(word(3)), version(word(4))
		case loadVersionMinIOS:
			info.platform, info.min, info.sdk = platformIOS, version(word(2)), version(word(3))
		case loadEncryption, loadEncryption64:
			info.encrypted = word(4) != 0
		case uint32(macho.LoadCmdDylib):
			if at := int(word(2)); at < len(raw) {
				name, _, _ := bytes.Cut(raw[at:], []byte{0})
				info.libraries = append(info.libraries, string(name))
			}
		}
	}
	return info, true, nil
}

// refuse says why a binary cannot run on a Mac at system, which is in iOS
// version numbers, or returns nil.
func (b binaryInfo) refuse(system version, macOS string, exists func(string) bool) error {
	switch {
	case b.encrypted:
		return errEncrypted
	case b.platform == platformSimulator:
		return errSimulatorBuild
	case b.platform != platformIOS && b.platform != platformCatalyst:
		return errors.New("This is not an iOS build. Add the device build (Debug-iphoneos).")
	case b.min > system:
		return fmt.Errorf("This build needs macOS %s or later.", macOS)
	}
	for _, lib := range b.libraries {
		folder, _, found := strings.Cut(lib, ".framework/")
		if !found || !strings.HasPrefix(lib, systemFrameworkDir) {
			continue
		}
		folder += ".framework"
		if !exists(folder) && !exists(supportFrameworks+folder) {
			return fmt.Errorf("This app links %s, which the Mac does not have. Headless iOS cannot run it. Use a simulator.", strings.TrimSuffix(filepath.Base(folder), ".framework"))
		}
	}
	return nil
}

// macOSFor names the macOS release an iOS version came with.
func macOSFor(ios version) string {
	if major := ios >> 16; major < 26 {
		return strconv.Itoa(int(major) - 3)
	}
	return ios.String()
}

// Prepare makes dir/<App>.app from the device build at src: retagged for Mac
// Catalyst and signed ad hoc. It never changes src.
func Prepare(ctx context.Context, src, dir string) (Prepared, error) {
	var p Prepared
	if err := checkMac(); err != nil {
		return p, err
	}
	if _, err := os.Stat(filepath.Join(src, "Info.plist")); err != nil {
		return p, fmt.Errorf("No build at %s. Rebuild, or add the app again.", src)
	}
	if err := exec.CommandContext(ctx, "xcrun", "--find", "vtool").Run(); err != nil {
		return p, errNoTools
	}
	support, err := exec.CommandContext(ctx, "plutil", "-extract", "iOSSupportVersion", "raw", "/System/Library/CoreServices/SystemVersion.plist").Output()
	if err != nil {
		return p, fmt.Errorf("could not read this Mac's version: %w", err)
	}

	p.App = filepath.Join(dir, filepath.Base(filepath.Clean(src)))
	if err := os.RemoveAll(p.App); err != nil {
		return p, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return p, err
	}
	if b, err := exec.CommandContext(ctx, "cp", "-Rc", filepath.Clean(src), p.App).CombinedOutput(); err != nil {
		return p, fmt.Errorf("could not copy the build: %s", bytes.TrimSpace(b))
	}
	for _, name := range droppedFolders[:2] {
		found, _ := filepath.Glob(filepath.Join(p.App, name, "*.appex"))
		p.Extensions += len(found)
	}
	for _, name := range append([]string{"embedded.mobileprovision"}, droppedFolders...) {
		if err := os.RemoveAll(filepath.Join(p.App, name)); err != nil {
			return p, err
		}
	}

	var binaries, frameworks []string
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	err = filepath.WalkDir(p.App, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && filepath.Ext(path) == ".framework" {
			frameworks = append(frameworks, path)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, ok, err := inspect(path)
		if err != nil || !ok {
			return err
		}
		if err := info.refuse(parseVersion(string(support)), macOSFor(info.min), exists); err != nil {
			return err
		}
		if err := retag(ctx, path, max(info.min, oldestCatalyst), info.sdk); err != nil {
			return err
		}
		binaries = append(binaries, path)
		return nil
	})
	if err != nil {
		return p, err
	}
	p.Retagged = len(binaries)

	plist := filepath.Join(p.App, "Info.plist")
	for key, to := range map[string]*string{"CFBundleExecutable": &p.Executable, "CFBundleIdentifier": &p.BundleID} {
		b, err := exec.CommandContext(ctx, "plutil", "-extract", key, "raw", plist).Output()
		if err != nil {
			return p, fmt.Errorf("the app's Info.plist has no %s", key)
		}
		*to = strings.TrimSpace(string(b))
	}
	p.Executable = filepath.Join(p.App, p.Executable)
	// No Dock icon, from the first moment on.
	if b, err := exec.CommandContext(ctx, "plutil", "-replace", "LSUIElement", "-bool", "YES", plist).CombinedOutput(); err != nil {
		return p, fmt.Errorf("could not edit the copy's Info.plist: %s", bytes.TrimSpace(b))
	}

	// Inside out: signing a bundle seals what is in it.
	order := func(a, b string) int { return cmp.Compare(strings.Count(b, "/"), strings.Count(a, "/")) }
	slices.SortStableFunc(binaries, order)
	slices.SortStableFunc(frameworks, order)
	for _, path := range slices.Concat(binaries, frameworks, []string{p.App}) {
		if path == p.Executable {
			continue // signed with the app
		}
		if err := sign(ctx, path); err != nil {
			return p, err
		}
	}
	return p, nil
}

func retag(ctx context.Context, path string, min, sdk version) error {
	out, err := exec.CommandContext(ctx, "xcrun", "vtool", "-arch", "arm64", "-set-build-version", "maccatalyst", min.String(), sdk.String(),
		"-replace", "-output", path, path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Could not convert %s for the Mac: %s", filepath.Base(path), bytes.TrimSpace(out))
	}
	return nil
}

func sign(ctx context.Context, path string) error {
	out, err := exec.CommandContext(ctx, "codesign", "--force", "--sign", "-", "--timestamp=none", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("Could not sign %s: %s. Every binary must be signed to run on this Mac.", filepath.Base(path), bytes.TrimSpace(out))
	}
	return nil
}
