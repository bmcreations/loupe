package camfeed

import (
	"context"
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

// A loupe outside Handset.app has no loupe-camfeed beside it, so Handset
// tells the server where its copy is (POST /api/camera/helper) each time it
// connects. loupe runs a registered helper only while its code signature
// carries HelperIdentifier and Handset's team: a brew or dev loupe has no team
// of its own to compare with, so both are fixed here.
const (
	// HelperIdentifier is the signing identifier Handset gives loupe-camfeed.
	HelperIdentifier = "dev.bmcreations.loupe.camfeed"
	// HandsetTeamID is the team that signs Handset and its helper.
	HandsetTeamID = "2X56L589EV"
)

// helperRequirement is the code requirement a registered helper must meet:
// an Apple-issued signing certificate for Handset's team, and the helper's
// identifier.
const helperRequirement = `identifier "` + HelperIdentifier + `" and anchor apple generic and certificate leaf[subject.OU] = "` + HandsetTeamID + `"`

// verifyTimeout bounds one codesign check. On this Mac it takes about 30 ms.
const verifyTimeout = 10 * time.Second

// ErrBadHelper is a registered path that is not a loupe-camfeed file: not
// absolute, not a regular executable file, or another name.
var ErrBadHelper = errors.New("not a " + helperName + " file")

// ErrHelperSignature is a helper whose signature does not carry
// HelperIdentifier and Handset's team.
var ErrHelperSignature = errors.New(helperName + " is not signed as " + HelperIdentifier + " by team " + HandsetTeamID)

var registered struct {
	mu   sync.Mutex
	path string
}

// Register makes path, Handset's loupe-camfeed, the helper the next feed
// starts, after checking the file and its signature. It replaces any helper
// registered before.
func Register(path string) error {
	if err := checkHelperFile(path); err != nil {
		return err
	}
	if err := verifyHelper(path); err != nil {
		return err
	}
	registered.mu.Lock()
	registered.path = path
	registered.mu.Unlock()
	return nil
}

// Unregister forgets the registered helper, so no later start runs it. It
// does not stop a helper already running: that one exits once no frame has
// reached it for idleTimeout, or on its own. While a still is held (Hold),
// the idle timeout does not apply until the feed is stopped (Stop).
func Unregister() {
	registered.mu.Lock()
	registered.path = ""
	registered.mu.Unlock()
}

// Registered is the registered helper's path, or "".
func Registered() string {
	registered.mu.Lock()
	defer registered.mu.Unlock()
	return registered.path
}

// checkHelperFile is the part of the check that needs no codesign: an
// absolute, clean path to a regular executable file named loupe-camfeed, not
// a symlink.
func checkHelperFile(path string) error {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%w: %q is not a clean absolute path", ErrBadHelper, path)
	}
	if filepath.Base(path) != helperName {
		return fmt.Errorf("%w: %q is not named %s", ErrBadHelper, path, helperName)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadHelper, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrBadHelper, path)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%w: %q is not executable", ErrBadHelper, path)
	}
	return nil
}

// verifyHelper checks path's signature against helperRequirement with
// codesign. A var so a test can stand in for codesign.
var verifyHelper = func(path string) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("%w: signatures are checked on macOS only", ErrHelperSignature)
	}
	ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	defer cancel()
	// A requirement argument that starts with "=" is the requirement's text,
	// not a file holding it.
	out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "-R", "="+helperRequirement, path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", ErrHelperSignature, strings.TrimSpace(string(out)))
	}
	return nil
}

// registeredHelper is the registered helper's path while the file is still
// there, for findHelper. It only stats: Send calls it on every frame, and
// startHelper checks the signature again before it runs the file.
func registeredHelper() (string, bool) {
	p := Registered()
	if p == "" {
		return "", false
	}
	if _, err := os.Stat(p); err != nil {
		return "", false
	}
	return p, true
}

// checkRegistered re-checks a registered helper just before it runs: the file
// may have been replaced since Handset registered it. A failure drops the
// registration, so the next frame finds no helper rather than trying again.
func checkRegistered(path string) error {
	err := checkHelperFile(path)
	if err == nil {
		err = verifyHelper(path)
	}
	if err != nil {
		registered.mu.Lock()
		if registered.path == path {
			registered.path = ""
		}
		registered.mu.Unlock()
		return fmt.Errorf("%w: registered %s failed its check: %v", ErrNoHelper, helperName, err)
	}
	return nil
}
