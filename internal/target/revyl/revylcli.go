package revyl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// PrivateCLI is where earlier loupe builds downloaded a revyl CLI, next to
// the android CLI. loupe no longer writes it, and FindCLI looks there last
// so such a copy still runs until Revyl's installer puts a newer one first.
func PrivateCLI() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "loupe", "bin", "revyl")
}

// WorkDir is the directory revyl runs in, so it neither reads a
// project's .revyl/config.yaml from wherever loupe was started nor caches
// sessions there.
func WorkDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "loupe", "revyl")
}

// FindCLI finds the revyl CLI: the explicit path, then where Revyl's
// install script puts it (~/.revyl/bin, scripts/install.sh), the two
// usual bin directories, PATH, and loupe's own download. launchd's PATH
// reaches none of the others, so PATH comes after them. It returns "" when
// there is none.
func FindCLI(explicit string) string {
	cands := []string{explicit}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".revyl", "bin", "revyl"))
	}
	cands = append(cands, "/opt/homebrew/bin/revyl", "/usr/local/bin/revyl")
	if p, err := exec.LookPath("revyl"); err == nil {
		cands = append(cands, p)
	}
	cands = append(cands, PrivateCLI())
	for _, c := range cands {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// MinCLIVersion is the oldest revyl CLI loupe drives: a launch with
// extensions needs `device launch --launch-arg` and `device tunnel`.
// v0.2.116 is the version checked against a live account.
const MinCLIVersion = "0.2.94"

// Version is a CLI's x.y.z.
type Version [3]int

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// Less reports whether v is older than w.
func (v Version) Less(w Version) bool {
	for i := range v {
		if v[i] != w[i] {
			return v[i] < w[i]
		}
	}
	return false
}

var versionRE = lazyregexp.New(`v?(\d+)\.(\d+)\.(\d+)`)

// ParseVersion reads the first x.y.z in s, such as `revyl version`'s
// "revyl version v0.2.116".
func ParseVersion(s string) (Version, bool) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var v Version
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, false
		}
		v[i] = n
	}
	return v, true
}

// MinVersion is MinCLIVersion parsed.
func MinVersion() Version {
	v, _ := ParseVersion(MinCLIVersion)
	return v
}

// versionCache keeps each binary's version by path, size and mtime, so an
// account read does not run the CLI every time, and an upgrade in place
// is read again.
var versionCache struct {
	sync.Mutex
	m map[string]cachedVersion
}

type cachedVersion struct {
	size int64
	mod  time.Time
	v    Version
}

// Version runs `revyl version` and parses what it prints.
func (c CLI) Version(ctx context.Context) (Version, error) {
	if c.Path == "" {
		return Version{}, errors.New("revyl: CLI not installed")
	}
	fi, err := os.Stat(c.Path)
	if err != nil {
		return Version{}, err
	}
	versionCache.Lock()
	if cv, ok := versionCache.m[c.Path]; ok && cv.size == fi.Size() && cv.mod.Equal(fi.ModTime()) {
		versionCache.Unlock()
		return cv.v, nil
	}
	versionCache.Unlock()
	out, err := c.Run(ctx, nil, "version")
	if err != nil {
		return Version{}, err
	}
	v, ok := ParseVersion(string(out))
	if !ok {
		return Version{}, fmt.Errorf("revyl version: no version in %q", clip(strings.TrimSpace(string(out)), 80))
	}
	versionCache.Lock()
	if versionCache.m == nil {
		versionCache.m = map[string]cachedVersion{}
	}
	versionCache.m[c.Path] = cachedVersion{size: fi.Size(), mod: fi.ModTime(), v: v}
	versionCache.Unlock()
	return v, nil
}
