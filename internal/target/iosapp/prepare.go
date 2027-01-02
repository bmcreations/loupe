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
	// dyld ignores DYLD_INSERT_LIBRARIES for such an app, so it would run in the
	// launcher's sandbox but with no helper to check that, hide it or drive it.
	errRestricted = errors.New("This app has a __RESTRICT section, which keeps Loupe's helper out, so Headless iOS cannot isolate it. Use a simulator.")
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

// droppedKeys offer the app to the rest of the Mac: LaunchServices records each
// copy that runs, and would pick one to open the app's links and documents.
var droppedKeys = []string{"CFBundleURLTypes", "CFBundleDocumentTypes", "NSUserActivityTypes"}

// A variable for the tests.
var lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

// Prepared is an app's copy, ready to launch.
type Prepared struct {
	App        string // the copy
	Executable string // its binary
	BundleID   string
	Retagged   int // binaries converted for the Mac
	Extensions int // app extensions left out
}

// Remove deletes the copy and the Mac's record of it. It fails while an app runs
// from the copy.
func (p Prepared) Remove() error {
	ctx, cancel := context.WithTimeout(context.Background(), startLimit)
	defer cancel()
	return locked(ctx, func(s *store) error {
		if err := s.checkUnused(p.App); err != nil {
			return err
		}
		unregister(p.App)
		return os.RemoveAll(p.App)
	})
}

// unregister deletes the Mac's record of a copy.
func unregister(app string) {
	_ = exec.Command(lsregister, "-u", app).Run() // fails when it never ran
}

// replaceCopy puts the complete copy at stage in place of the one at final,
// unless an app runs from that, or is about to.
func (s *store) replaceCopy(stage, final string) error {
	if err := s.checkUnused(final); err != nil {
		return err
	}
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	return os.Rename(stage, final)
}

// resolve checks that p is as Prepare left it and can be launched, without
// writing anything, and returns it with real paths: the sandbox matches those,
// not links to them.
func (p Prepared) resolve(ctx context.Context) (Prepared, error) {
	for _, path := range []*string{&p.App, &p.Executable} {
		if !filepath.IsAbs(*path) {
			return p, fmt.Errorf("%q is not the full path of an app or its program.", *path)
		}
		real, err := filepath.EvalSymlinks(*path)
		if err != nil {
			return p, err
		}
		*path = real
	}
	// What Prepare asks of a build too.
	plist := filepath.Join(p.App, "Info.plist")
	if info, err := os.Lstat(plist); err != nil || !info.Mode().IsRegular() {
		return p, fmt.Errorf("%s is not an app.", p.App)
	}
	if info, err := os.Lstat(p.Executable); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return p, fmt.Errorf("%s is not a program.", p.Executable)
	}
	if !holds(p.App, p.Executable) {
		return p, fmt.Errorf("The program %s is not in the app.", p.Executable)
	}
	info, _, err := inspect(p.Executable) // empty for a file that is not Mach-O
	switch {
	case err != nil:
		return p, err
	case info.kind != macho.TypeExec || info.cpu != macho.CpuArm64 || info.platform != platformCatalyst:
		return p, fmt.Errorf("%s is not a program made for this Mac. Add the app again.", p.Executable)
	case info.encrypted:
		return p, errEncrypted
	case info.restricted:
		return p, errRestricted
	}
	for key, want := range map[string]string{"CFBundleExecutable": strings.TrimPrefix(p.Executable, p.App+"/"), "CFBundleIdentifier": p.BundleID} {
		got, err := plistValue(ctx, plist, key)
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		if err != nil || got != want {
			return p, fmt.Errorf("The app's Info.plist has %s %q, not %q. Add the app again.", key, got, want)
		}
	}
	// Covers the program and the Info.plist. The other files can be large, and
	// this runs at each launch.
	if err := exec.CommandContext(ctx, "codesign", "--verify", "--ignore-resources", p.App).Run(); err != nil {
		return p, cmp.Or(ctx.Err(), fmt.Errorf("%s is damaged. Add the app again.", p.App))
	}
	return p, nil
}

// plistValue reads a text from the top level of a plist.
func plistValue(ctx context.Context, plist, key string) (string, error) {
	b, err := exec.CommandContext(ctx, "plutil", "-extract", key, "raw", plist).Output()
	return strings.TrimSpace(string(b)), err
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
	kind       macho.Type
	cpu        macho.Cpu
	platform   uint32
	min, sdk   version
	encrypted  bool
	restricted bool
	libraries  []string // that must load
}

// inspect reads path's arm64 code. ok is false for a file that is not Mach-O.
func inspect(path string) (info binaryInfo, ok bool, err error) {
	if f, err := macho.Open(path); err == nil {
		defer f.Close()
		return inspectSlice(f), true, nil
	}
	fat, err := macho.OpenFat(path)
	if err != nil {
		return info, false, nil
	}
	defer fat.Close()
	found, restricted, encrypted := false, false, false
	for _, arch := range fat.Arches {
		slice := inspectSlice(arch.File)
		restricted = restricted || slice.restricted
		if arch.Cpu != macho.CpuArm64 {
			continue
		}
		encrypted = encrypted || slice.encrypted
		// arm64e has the same Cpu, but plain arm64 is the slice retag converts.
		// The top byte of SubCpu holds flags.
		if !found || arch.SubCpu&0xffffff == 0 {
			info, found = slice, true
		}
	}
	if !found {
		return info, true, fmt.Errorf("%s has no arm64 code", filepath.Base(path))
	}
	info.restricted, info.encrypted = restricted, encrypted
	return info, true, nil
}

func inspectSlice(f *macho.File) (info binaryInfo) {
	info.kind, info.cpu = f.Type, f.Cpu
	for _, s := range f.Sections {
		info.restricted = info.restricted || s.Seg == "__RESTRICT" && s.Name == "__restrict"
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
			info.encrypted = info.encrypted || word(4) != 0
		case uint32(macho.LoadCmdDylib):
			if at := int(word(2)); at < len(raw) {
				name, _, _ := bytes.Cut(raw[at:], []byte{0})
				info.libraries = append(info.libraries, string(name))
			}
		}
	}
	return info
}

// refuse says why a binary cannot run on a Mac at system, which is in iOS
// version numbers, or returns nil.
func (b binaryInfo) refuse(system version, macOS string, exists func(string) bool) error {
	switch {
	case b.encrypted:
		return errEncrypted
	case b.platform == platformSimulator:
		return errSimulatorBuild
	case b.restricted:
		return errRestricted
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

// realPath resolves the links in path, whose last parts need not exist yet.
func realPath(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
		return real, err
	}
	parent, err := realPath(filepath.Dir(path))
	return filepath.Join(parent, filepath.Base(path)), err
}

// holds reports whether path is folder or in it. Both are real paths. It
// compares files, not names, as names on a Mac ignore case.
func holds(folder, path string) bool {
	want, err := os.Stat(folder)
	for err == nil {
		if got, err := os.Stat(path); err == nil && os.SameFile(got, want) {
			return true
		}
		if path == filepath.Dir(path) {
			break
		}
		path = filepath.Dir(path)
	}
	return false
}

// Prepare makes dir/<App>.app from the device build at src: retagged for Mac
// Catalyst and signed ad hoc. It never changes src, and an earlier copy stays
// as it was until the new one is complete.
func Prepare(ctx context.Context, src, dir string) (Prepared, error) {
	var p Prepared
	if err := checkMac(); err != nil {
		return p, err
	}
	// Regular, as editing a linked one would edit what it links to.
	if info, err := os.Lstat(filepath.Join(src, "Info.plist")); err != nil || !info.Mode().IsRegular() {
		return p, fmt.Errorf("No build at %s. Rebuild, or add the app again.", src)
	}
	src, err := filepath.Abs(src)
	if err != nil {
		return p, err
	}
	name := filepath.Base(src)
	if src, err = realPath(src); err != nil {
		return p, err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return p, err
	}
	if dir, err = realPath(dir); err != nil {
		return p, err
	}
	final := filepath.Join(dir, name)
	if holds(src, final) || holds(final, src) {
		return p, fmt.Errorf("The copy at %s would overlap the build at %s.", final, src)
	}
	if err := exec.CommandContext(ctx, "xcrun", "--find", "vtool").Run(); err != nil {
		return p, errNoTools
	}
	support, err := exec.CommandContext(ctx, "plutil", "-extract", "iOSSupportVersion", "raw", "/System/Library/CoreServices/SystemVersion.plist").Output()
	if err != nil {
		return p, fmt.Errorf("could not read this Mac's version: %w", err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return p, err
	}
	stage, err := os.MkdirTemp(dir, "stage-")
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(stage)
	p.App = filepath.Join(stage, name)
	if b, err := exec.CommandContext(ctx, "cp", "-Rc", src, p.App).CombinedOutput(); err != nil {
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
		if *to, err = plistValue(ctx, plist, key); err != nil {
			return p, fmt.Errorf("the app's Info.plist has no %s", key)
		}
	}
	program := p.Executable
	p.Executable = filepath.Join(p.App, program)
	if !slices.Contains(binaries, p.Executable) {
		return p, fmt.Errorf("The app's Info.plist names %q, which is not a program in the app.", program)
	}
	for _, key := range droppedKeys {
		if exec.CommandContext(ctx, "plutil", "-extract", key, "xml1", "-o", "/dev/null", plist).Run() != nil {
			continue // not there
		}
		if b, err := exec.CommandContext(ctx, "plutil", "-remove", key, plist).CombinedOutput(); err != nil {
			return p, fmt.Errorf("could not edit the copy's Info.plist: %s", bytes.TrimSpace(b))
		}
	}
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
	err = locked(ctx, func(s *store) error { return s.replaceCopy(p.App, final) })
	if err != nil {
		return p, err
	}
	p.App, p.Executable = final, filepath.Join(final, program)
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
