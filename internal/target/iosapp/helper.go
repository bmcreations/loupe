// Package iosapp runs a Debug-iphoneos build of an iOS app straight on an
// Apple silicon Mac, without a simulator: a copy of the app is retagged for
// Mac Catalyst, signed ad hoc and launched with a helper library inside, which
// hides its window, gives it a phone's shape, cuts it off from the network and
// the user's files, and answers Loupe over a socket.
package iosapp

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

//go:embed helper
var helperSource embed.FS

var (
	errNotAppleSilicon = errors.New("Headless iOS needs an Apple silicon Mac.")
	errNoTools         = errors.New("Install the Xcode command line tools: xcode-select --install.")
)

// The files of a built helper.
const (
	helperFile   = "loupe-iosapp.dylib"
	launcherFile = "loupe-iosapp-launch"
)

// helperFlags are for the tests alone. They make a check fail, or show that the
// clipboard gate's probes work without the rule they test.
var helperFlags []string

// unusedLimit is how long a helper or an app's copy stays after its last use:
// another Loupe may be about to launch an app with it.
const unusedLimit = 24 * time.Hour

// unused reports whether name in folder, which each use touches, is past
// unusedLimit.
func unused(folder *os.Root, name string) bool {
	info, err := folder.Lstat(name)
	return err == nil && time.Since(info.ModTime()) > unusedLimit
}

// CacheDir holds a folder per app, with its prepared copy.
func CacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "loupe", "headless-ios"), nil
}

func checkMac() error {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return errNotAppleSilicon
	}
	return nil
}

// Helper compiles the helper library once per source and SDK and returns its
// path. Its launcher, which starts an app in the sandbox, is built with it and
// lies beside it. Like the camera shim they are built on the user's Mac, so
// Loupe ships no binary for them.
func Helper(ctx context.Context) (string, error) {
	if err := checkMac(); err != nil {
		return "", err
	}
	var out string
	err := locked(ctx, func(s *store) (err error) {
		out, err = s.helper(ctx)
		return err
	})
	return out, err
}

// helper is Helper for a caller that holds the store.
func (s *store) helper(ctx context.Context) (string, error) {
	sdk, err := exec.CommandContext(ctx, "xcrun", "--sdk", "macosx", "--show-sdk-path").Output()
	if err != nil {
		return "", errNoTools
	}
	root := strings.TrimSpace(string(sdk))
	files, err := helperSource.ReadDir("helper")
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	fmt.Fprintln(sum, root, helperFlags)
	source := map[string][]byte{}
	for _, f := range files {
		b, err := helperSource.ReadFile("helper/" + f.Name())
		if err != nil {
			return "", err
		}
		source[f.Name()] = b
		fmt.Fprintf(sum, "%s %d\n%s", f.Name(), len(b), b)
	}
	name := hex.EncodeToString(sum.Sum(nil)[:6])
	if err := pruneHelpers(s, name); err != nil { // which also checks the folder
		return "", err
	}
	helpers, err := subfolder(s.root, "helpers")
	if err != nil {
		return "", err
	}
	defer helpers.Close()
	dir := filepath.Join(s.dir, "helpers", name)
	out := filepath.Join(dir, helperFile)
	// Catches a damaged file. Anyone who can write here could also sign it.
	if info, err := helpers.Lstat(name); err == nil && info.IsDir() &&
		exec.CommandContext(ctx, "codesign", "--verify", out, launcherFor(out)).Run() == nil {
		now := time.Now()
		return out, os.Chtimes(dir, now, now)
	}
	// Apart, so a build that fails or is cut short leaves no helper.
	build, err := os.MkdirTemp(filepath.Join(s.dir, "helpers"), "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(build)
	tmp := filepath.Join(build, filepath.Base(out))
	clang := []string{"--sdk", "macosx", "clang", "-isysroot", root, "-O2"}
	clang = append(clang, helperFlags...)
	launcher := append(slices.Clone(clang), "-target", "arm64-apple-macos14.0", "-o", launcherFor(tmp))
	args := append(slices.Clone(clang), "-target", "arm64-apple-ios17.0-macabi", "-o", tmp,
		"-iframework", filepath.Join(root, "System/iOSSupport/System/Library/Frameworks"),
		"-dynamiclib", "-fobjc-arc", "-fvisibility=hidden", "-install_name", "@rpath/"+helperFile)
	for _, f := range []string{"UIKit", "Foundation", "QuartzCore", "CoreGraphics", "CoreMedia", "CoreVideo", "VideoToolbox"} {
		args = append(args, "-framework", f)
	}
	for name, b := range source {
		path := filepath.Join(build, name)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return "", err
		}
		if name == "launch.c" || name == "selftest.c" {
			launcher = append(launcher, path)
		}
		if name != "launch.c" && filepath.Ext(name) != ".h" {
			args = append(args, path)
		}
	}
	for file, build := range map[string][]string{launcherFor(tmp): launcher, tmp: args} {
		if b, err := exec.CommandContext(ctx, "xcrun", build...).CombinedOutput(); err != nil {
			return "", fmt.Errorf("could not build the headless iOS helper: %v: %s", err, strings.TrimSpace(string(b)))
		}
		if err := sign(ctx, file); err != nil {
			return "", err
		}
	}
	made, err := subfolder(helpers, name)
	if err != nil {
		return "", err
	}
	made.Close()
	for _, file := range []string{launcherFile, helperFile} {
		if err := helpers.Rename(filepath.Join(filepath.Base(build), file), filepath.Join(name, file)); err != nil {
			return "", err
		}
	}
	return out, nil
}

// launcherFor returns the launcher built with helper.
func launcherFor(helper string) string {
	return filepath.Join(filepath.Dir(helper), launcherFile)
}
