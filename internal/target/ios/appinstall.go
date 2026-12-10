package ios

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// ErrNotIOSApp is an upload with no app bundle in it.
var ErrNotIOSApp = errors.New("not an iOS app")

// maxAppEntries bounds the files in one archive. A large app is a few
// thousand; this only stops a zip bomb of empty entries.
const maxAppEntries = 200_000

// ErrAppTooLarge is an app that unpacks to more than maxAppBytes. It is not
// an ErrNotIOSApp: the archive may well be an app.
var ErrAppTooLarge = fmt.Errorf("app is too large: unpacks to over %d bytes", int64(appBytesCap))

// appBytesCap is the most one unpack writes. A real debug simulator build
// is 0.5 GB; at the 3.65:1 such a build zips to, a full maxInstallBytes
// upload unpacks to 3.65 GiB, so this refuses nothing that fits the upload.
const appBytesCap = 4 << 30

// maxAppBytes is the bytes one unpack may write in all. A var so a test can
// shrink it.
var maxAppBytes int64 = appBytesCap

// maxLinkTarget is the longest link target symlink(2) takes.
const maxLinkTarget = 1023

// UnpackApp extracts the one .app bundle in archive into dir and returns
// its path. The bundle is either Payload/Name.app, as in an .ipa, or a
// Name.app at the top, as Finder zips one. Entries outside the bundle, and
// macOS's own (macMetadata), are skipped.
//
// Every write goes through an os.Root on the bundle, so no entry, whatever
// links came before it, writes outside it. Past that, the unpack fails with
// ErrNotIOSApp for an entry that lands outside the bundle, is stored under
// a link or collides with another, and for a link that resolves out of the
// bundle once all entries are in; and with ErrAppTooLarge for an archive
// that writes more than maxAppBytes.
func UnpackApp(archive, dir string) (string, error) {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return "", fmt.Errorf("%w: not a zip", ErrNotIOSApp)
	}
	defer zr.Close()
	if len(zr.File) > maxAppEntries {
		return "", fmt.Errorf("%w: over %d entries", ErrNotIOSApp, maxAppEntries)
	}

	bundle := ""
	var declared uint64
	for _, f := range zr.File {
		b, ok := appRoot(f.Name)
		if !ok {
			continue
		}
		if bundle != "" && b != bundle {
			return "", fmt.Errorf("%w: more than one app (%s and %s)", ErrNotIOSApp, bundle, b)
		}
		bundle = b
		// Saturating: two entries declaring 1<<63 sum to 0 in a uint64.
		if declared += f.UncompressedSize64; declared < f.UncompressedSize64 {
			declared = math.MaxUint64
		}
	}
	if bundle == "" {
		return "", fmt.Errorf("%w: no .app in the archive", ErrNotIOSApp)
	}
	// An early exit, so an honest oversized app touches no disk. A header
	// can lie low, so the limit is the bytes written, in copyCapped.
	if declared > uint64(maxAppBytes) {
		return "", ErrAppTooLarge
	}

	root := filepath.Join(dir, filepath.Base(bundle))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer rt.Close()

	left := maxAppBytes
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		if name != bundle+"/" && !strings.HasPrefix(name, bundle+"/") || macMetadata(name) {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(name, bundle), "/")
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if !within(root, dst) {
			return "", fmt.Errorf("%w: %s lands outside the bundle", ErrNotIOSApp, f.Name)
		}
		// The cleaned name, so an "x/../y" is the "y" it was before.
		rel, _ = filepath.Rel(root, dst)
		if rel == "." {
			continue
		}
		if err := unpackEntry(rt, f, root, rel, &left); err != nil {
			return "", err
		}
	}
	if err := checkLinks(rt); err != nil {
		return "", err
	}
	if _, err := rt.Stat("Info.plist"); err != nil {
		return "", fmt.Errorf("%w: %s has no Info.plist", ErrNotIOSApp, filepath.Base(bundle))
	}
	return root, nil
}

// macMetadata is an entry macOS adds when it zips, which is no part of the
// app: anything under __MACOSX/, and the AppleDouble ._X file that plain
// `ditto -c -k` writes beside each file or folder X with extended
// attributes. One beside a nested bundle, such as PlugIns/._Share.appex,
// is read as a bundle of its own, and simctl refuses the app with "Failed
// to create app extension placeholder".
func macMetadata(name string) bool {
	for _, p := range strings.Split(filepath.ToSlash(name), "/") {
		if p == "__MACOSX" || strings.HasPrefix(p, "._") {
			return true
		}
	}
	return false
}

// appRoot is the bundle an entry belongs to: "Payload/Name.app" or
// "Name.app". macOS's own entries belong to nothing.
func appRoot(name string) (string, bool) {
	if macMetadata(name) {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(name), "/")
	switch {
	case len(parts) >= 2 && parts[0] == "Payload" && strings.HasSuffix(parts[1], ".app"):
		return parts[0] + "/" + parts[1], true
	case strings.HasSuffix(parts[0], ".app") && len(parts) >= 2:
		return parts[0], true
	}
	return "", false
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// unpackEntry writes one entry at rel, a cleaned path under root, keeping
// its executable bit: a bundle's main binary is refused without it. A
// symlink is kept as one, since frameworks may carry them, as long as it
// resolves inside the bundle.
//
// Every path goes through rt, which refuses one that leaves the bundle, but
// not by an error loupe can tell from a failed write. So the parents are
// checked first, and each must be a directory this unpack made: an entry
// stored under a link is refused, however the link ends up resolving.
func unpackEntry(rt *os.Root, f *zip.File, root, rel string, left *int64) error {
	mode := f.Mode()
	parts := strings.Split(filepath.ToSlash(rel), "/")
	last := len(parts) - 1
	if mode.IsDir() {
		last = len(parts)
	}
	for i := 1; i <= last; i++ {
		if err := ensureDir(rt, filepath.Join(parts[:i]...), f.Name); err != nil {
			return err
		}
	}
	switch {
	case mode.IsDir():
		return nil
	case mode&os.ModeSymlink != 0:
		rc, err := f.Open()
		if err != nil {
			return err
		}
		linkTo, err := io.ReadAll(io.LimitReader(rc, maxLinkTarget+1))
		rc.Close()
		if err != nil {
			return err
		}
		if len(linkTo) > maxLinkTarget {
			return fmt.Errorf("%w: link %s has a target over %d bytes", ErrNotIOSApp, f.Name, maxLinkTarget)
		}
		link := string(linkTo)
		if filepath.IsAbs(link) || !within(root, filepath.Join(filepath.Dir(filepath.Join(root, rel)), link)) {
			return fmt.Errorf("%w: link %s points out of the bundle", ErrNotIOSApp, f.Name)
		}
		if err := rt.Symlink(link, rel); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%w: %s collides with another entry", ErrNotIOSApp, f.Name)
			}
			return err
		}
		return nil
	}
	// A regular file earlier in the archive under this name is replaced, as
	// it was when this truncated it. A link or a directory is not: writing
	// would follow the link, or fail.
	switch fi, err := rt.Lstat(rel); {
	case err == nil && fi.Mode().IsRegular():
		if err := rt.Remove(rel); err != nil {
			return err
		}
	case err == nil:
		return fmt.Errorf("%w: %s collides with another entry", ErrNotIOSApp, f.Name)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	// O_EXCL, so the last element is never followed either.
	out, err := rt.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if err := copyCapped(out, rc, left); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ensureDir makes the directory p under rt, or checks it is one. A link in
// its place is refused whatever it points at: it is why an entry that
// follows would write through it.
func ensureDir(rt *os.Root, p, entry string) error {
	fi, err := rt.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return rt.Mkdir(p, 0o755)
	case err != nil:
		return err
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%w: %s is under a link", ErrNotIOSApp, entry)
	case !fi.IsDir():
		return fmt.Errorf("%w: %s collides with another entry", ErrNotIOSApp, entry)
	}
	return nil
}

// checkLinks resolves every link in the unpacked tree through rt. The name
// check on each link cannot see one that climbs back through other links
// (d/up -> .., then x -> d/up/../..), so this does, once all are in. A link
// to something the archive did not hold is fine: frameworks list a link
// before its target, and a build may carry one that dangles. One that
// escapes, or loops, is not.
func checkLinks(rt *os.Root) error {
	return fs.WalkDir(rt.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if _, err := rt.Stat(filepath.FromSlash(p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: link %s points out of the bundle", ErrNotIOSApp, p)
		}
		return nil
	})
}

// copyCapped copies src to dst out of the budget *left, which it spends:
// one budget covers a whole unpack, so many small entries add up. It reads
// one byte past the budget, which is how it tells a source that is over
// from one that is exactly on it, and returns ErrAppTooLarge once the
// budget is below zero.
func copyCapped(dst io.Writer, src io.Reader, left *int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, *left+1))
	*left -= n
	if err != nil {
		return err
	}
	if *left < 0 {
		return ErrAppTooLarge
	}
	return nil
}

// AppBundleID reads CFBundleIdentifier out of an unpacked bundle, for a
// target in another package that installs an .app archive.
func AppBundleID(ctx context.Context, app string) (string, error) { return appBundleID(ctx, app) }

// appBundleID reads CFBundleIdentifier out of an unpacked bundle. plutil
// reads both the XML and binary forms an Info.plist ships in. A var so
// tests off macOS do not need it.
var appBundleID = func(ctx context.Context, app string) (string, error) {
	out, err := exec.CommandContext(ctx, "plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-",
		filepath.Join(app, "Info.plist")).Output()
	if err != nil {
		return "", fmt.Errorf("%w: Info.plist has no CFBundleIdentifier", ErrNotIOSApp)
	}
	return strings.TrimSpace(string(out)), nil
}

// devicectlError is the error object `devicectl -j` writes when a command
// fails: the outermost description, with each underlying error's below it.
type devicectlError struct {
	Error *devicectlNSError `json:"error"`
}

type devicectlNSError struct {
	Code     int    `json:"code"`
	Domain   string `json:"domain"`
	UserInfo struct {
		Description struct {
			S string `json:"string"`
		} `json:"NSLocalizedDescription"`
		Reason struct {
			S string `json:"string"`
		} `json:"NSLocalizedFailureReason"`
		Suggestion struct {
			S string `json:"string"`
		} `json:"NSLocalizedRecoverySuggestion"`
		Underlying *struct {
			Error *devicectlNSError `json:"error"`
		} `json:"NSUnderlyingError"`
	} `json:"userInfo"`
}

// parseDevicectlInstall reads a failed `devicectl device install app -j`.
// Code is the innermost CoreDevice error, which is the one that says what
// was wrong with the app (3000 is "not a valid bundle"); Reason is every
// level's description, outermost first. ok is false when there is no error
// object, so the caller reports the exit instead.
func parseDevicectlInstall(b []byte) (*target.InstallError, bool) {
	var d devicectlError
	if json.Unmarshal(b, &d) != nil || d.Error == nil {
		return nil, false
	}
	var parts []string
	inner := d.Error
	for e := d.Error; e != nil; {
		for _, s := range []string{e.UserInfo.Description.S, e.UserInfo.Reason.S, e.UserInfo.Suggestion.S} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		inner = e
		if e.UserInfo.Underlying == nil {
			break
		}
		e = e.UserInfo.Underlying.Error
	}
	return appleDoubleHint(&target.InstallError{
		Code:   fmt.Sprintf("%s %d", inner.Domain, inner.Code),
		Reason: strings.Join(parts, " "),
		Output: string(b),
	}), true
}

// appleDoubleRe finds a ._ or __MACOSX path component in a device's
// answer.
var appleDoubleRe = regexp.MustCompile(`(^|[/\s"'])(\._[^/\s"']+|__MACOSX)([/\s"']|$)`)

// appleDoubleHint adds the cause to a refusal that names one of macOS's ._
// files. UnpackApp skips them, so this is for one that gets past it: the
// device's own words, such as simctl's "File not found", do not say it.
func appleDoubleHint(ie *target.InstallError) *target.InstallError {
	if !appleDoubleRe.MatchString(ie.Output) {
		return ie
	}
	ie.Reason = strings.TrimSpace(ie.Reason + " The app holds macOS AppleDouble (._) files from the zip;" +
		" zip it with ditto -c -k --norsrc --noextattr --noqtn --keepParent Name.app Name.zip.")
	return ie
}
