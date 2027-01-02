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
	"strings"
	"sync"
	"time"
)

//go:embed helper
var helperSource embed.FS

var (
	errNotAppleSilicon = errors.New("Headless iOS needs an Apple silicon Mac.")
	errNoTools         = errors.New("Install the Xcode command line tools: xcode-select --install.")
)

var helperMu sync.Mutex

// helperKept is how long a helper of another version stays after its last use:
// another Loupe may be about to launch an app with it.
const helperKept = 24 * time.Hour

// CacheDir holds the built helper and each app's prepared copy.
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

// Helper compiles loupe-iosapp.dylib once per source and SDK and returns its
// path. Like the camera shim it is built on the user's Mac, so Loupe ships no
// binary for it.
func Helper(ctx context.Context) (string, error) {
	if err := checkMac(); err != nil {
		return "", err
	}
	helperMu.Lock()
	defer helperMu.Unlock()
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
	fmt.Fprintln(sum, root)
	source := map[string][]byte{}
	for _, f := range files {
		b, err := helperSource.ReadFile("helper/" + f.Name())
		if err != nil {
			return "", err
		}
		source[f.Name()] = b
		fmt.Fprintf(sum, "%s %d\n%s", f.Name(), len(b), b)
	}
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "helper-"+hex.EncodeToString(sum.Sum(nil)[:6]))
	pruneHelpers(cache, dir)
	out := filepath.Join(dir, "loupe-iosapp.dylib")
	// Catches a damaged file. Anyone who can write here could also sign it.
	if exec.CommandContext(ctx, "codesign", "--verify", out).Run() == nil {
		now := time.Now()
		return out, os.Chtimes(dir, now, now)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return "", err
	}
	// A folder of its own, as another Loupe may be building the same helper.
	build, err := os.MkdirTemp(cache, "helper-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(build)
	tmp := filepath.Join(build, filepath.Base(out))
	args := []string{"--sdk", "macosx", "clang", "-target", "arm64-apple-ios17.0-macabi", "-isysroot", root,
		"-iframework", filepath.Join(root, "System/iOSSupport/System/Library/Frameworks"),
		"-dynamiclib", "-fobjc-arc", "-fvisibility=hidden", "-O2", "-install_name", "@rpath/loupe-iosapp.dylib"}
	for _, f := range []string{"UIKit", "Foundation", "QuartzCore", "CoreGraphics", "CoreMedia", "CoreVideo", "VideoToolbox"} {
		args = append(args, "-framework", f)
	}
	args = append(args, "-o", tmp)
	for name, b := range source {
		path := filepath.Join(build, name)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return "", err
		}
		if filepath.Ext(name) != ".h" {
			args = append(args, path)
		}
	}
	if b, err := exec.CommandContext(ctx, "xcrun", args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("could not build the headless iOS helper: %v: %s", err, strings.TrimSpace(string(b)))
	}
	if err := sign(ctx, tmp); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return out, os.Rename(tmp, out)
}

// pruneHelpers removes helpers no Loupe has used for a while, and builds that
// were cut short, but not current, which another Loupe of this version may be
// launching with. A running app has its helper loaded and does not need the file.
func pruneHelpers(cache, current string) {
	all, _ := filepath.Glob(filepath.Join(cache, "helper-*"))
	for _, dir := range all {
		if info, err := os.Stat(dir); err == nil && dir != current && time.Since(info.ModTime()) > helperKept {
			os.RemoveAll(dir)
		}
	}
}
