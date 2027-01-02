package ios

import (
	"archive/zip"
	"bufio"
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
	"strings"
	"syscall"

	"github.com/bmcreations/loupe/internal/lazyregexp"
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
//
// A refused archive leaves nothing behind: whatever was written is removed,
// so no link that escapes the bundle outlives the call.
func UnpackApp(archive, dir string) (string, error) {
	root, err := unpackApp(archive, dir)
	if err != nil {
		if root != "" {
			removeContents(root)
		}
		return "", err
	}
	return root, nil
}

// removeContents empties the bundle dir root and removes it. It goes through
// an os.Root and removes each link as a link, so nothing it holds is followed.
func removeContents(root string) {
	if rt, err := os.OpenRoot(root); err == nil {
		if ents, err := fs.ReadDir(rt.FS(), "."); err == nil {
			for _, e := range ents {
				rt.RemoveAll(e.Name())
			}
		}
		rt.Close()
	}
	os.Remove(root)
}

// unpackApp is UnpackApp without the cleanup. It returns the bundle dir as
// soon as it exists, with the error, for UnpackApp to clear.
func unpackApp(archive, dir string) (string, error) {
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
		return root, err
	}
	defer rt.Close()
	return root, extract(rt, zr, bundle, root)
}

// extract writes the bundle's entries through rt, then checks the links and
// the Info.plist.
func extract(rt *os.Root, zr *zip.ReadCloser, bundle, root string) error {
	left := maxAppBytes
	// The directories already checked, so a file d levels down does not
	// re-check its d parents. One stays a directory: nothing here replaces a
	// directory, and a link is only made where nothing was.
	dirs := map[string]struct{}{}
	w := bufio.NewWriterSize(nil, writeChunk)
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		if name != bundle+"/" && !strings.HasPrefix(name, bundle+"/") || macMetadata(name) {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(name, bundle), "/")
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if !within(root, dst) {
			return fmt.Errorf("%w: %s lands outside the bundle", ErrNotIOSApp, f.Name)
		}
		// The cleaned name, so an "x/../y" is the "y" it was before.
		rel, _ = filepath.Rel(root, dst)
		if rel == "." {
			// "Resources/.." is the bundle dir: fine as a directory entry,
			// a collision as anything else.
			if f.Mode().IsDir() {
				continue
			}
			return fmt.Errorf("%w: %s collides with another entry", ErrNotIOSApp, f.Name)
		}
		if strings.IndexByte(rel, 0) >= 0 {
			return fmt.Errorf("%w: %s has a NUL byte", ErrNotIOSApp, f.Name)
		}
		if strings.Count(filepath.ToSlash(rel), "/") >= maxAppDepth {
			return fmt.Errorf("%w: %s is nested over %d directories deep", ErrNotIOSApp, f.Name, maxAppDepth)
		}
		if err := unpackEntry(rt, f, root, rel, dirs, w, &left); err != nil {
			return err
		}
	}
	if err := checkLinks(rt); err != nil {
		return err
	}
	if _, err := rt.Stat("Info.plist"); err != nil {
		return fmt.Errorf("%w: %s has no Info.plist", ErrNotIOSApp, filepath.Base(bundle))
	}
	return nil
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
func unpackEntry(rt *os.Root, f *zip.File, root, rel string, dirs map[string]struct{}, w *bufio.Writer, left *int64) error {
	mode := f.Mode()
	parts := strings.Split(filepath.ToSlash(rel), "/")
	last := len(parts) - 1
	if mode.IsDir() {
		last = len(parts)
	}
	for i := 1; i <= last; i++ {
		p := filepath.Join(parts[:i]...)
		if _, ok := dirs[p]; ok {
			continue
		}
		if err := ensureDir(rt, p, f.Name); err != nil {
			return err
		}
		dirs[p] = struct{}{}
	}
	switch {
	case mode.IsDir():
		return nil
	case mode&os.ModeSymlink != 0:
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("%w: corrupt entry %s: %v", ErrNotIOSApp, f.Name, err)
		}
		linkTo, err := io.ReadAll(io.LimitReader(rc, maxLinkTarget+1))
		rc.Close()
		if err != nil {
			return fmt.Errorf("%w: corrupt entry %s: %v", ErrNotIOSApp, f.Name, err)
		}
		if len(linkTo) == 0 {
			return fmt.Errorf("%w: link %s has an empty target", ErrNotIOSApp, f.Name)
		}
		if len(linkTo) > maxLinkTarget {
			return fmt.Errorf("%w: link %s has a target over %d bytes", ErrNotIOSApp, f.Name, maxLinkTarget)
		}
		link := string(linkTo)
		if strings.IndexByte(link, 0) >= 0 {
			return fmt.Errorf("%w: link %s has a NUL byte in its target", ErrNotIOSApp, f.Name)
		}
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
		return fmt.Errorf("%w: corrupt entry %s: %v", ErrNotIOSApp, f.Name, err)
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
	if err := copyEntry(w, out, rc, left); err != nil {
		out.Close()
		var sr srcReadError
		if errors.As(err, &sr) {
			return fmt.Errorf("%w: corrupt entry %s: %v", ErrNotIOSApp, f.Name, sr.err)
		}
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

// maxLinkHops is how many links one resolution follows before it is a loop,
// as many as the kernel allows on Linux. os.Root stops at eight, which a
// chain of aliases in a real bundle can pass.
const maxLinkHops = 40

// maxAppDepth is how many path components an entry may have below the bundle
// root. Every os.Root call walks from the root, so a path's cost grows with
// its depth; a real bundle is under a dozen deep.
const maxAppDepth = 32

// maxLinkSteps is the components all link resolutions in one unpack may
// consume between them. A var so a test can shrink it.
var maxLinkSteps = 100000

// checkLinks resolves every link in the unpacked tree once all are in. The
// name check on each link cannot see one that climbs back through other
// links (d/up -> .., then x -> d/up/../..), so this does. A link to
// something the archive did not hold is fine: frameworks list a link before
// its target, and a build may carry one that dangles. One that escapes, or
// loops, is not.
func checkLinks(rt *os.Root) error {
	steps := maxLinkSteps
	return fs.WalkDir(rt.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		switch resolveLink(rt, p, &steps) {
		case linkLoops:
			return fmt.Errorf("%w: link %s loops", ErrNotIOSApp, p)
		case linkEscapes:
			return fmt.Errorf("%w: link %s points out of the bundle", ErrNotIOSApp, p)
		case linkTooLong:
			return fmt.Errorf("%w: links in the bundle resolve through too many components", ErrNotIOSApp)
		}
		return nil
	})
}

type linkResult int

const (
	linkInside linkResult = iota // resolves in the bundle, or to nothing
	linkEscapes
	linkLoops
	linkTooLong // the unpack's steps are spent
)

// resolveLink follows the link at p, a slash path under rt, one component at
// a time. cur holds the components resolved so far, all real directories or
// files, so the Lstat of the next one never crosses a link and every ".."
// is taken against where the path really is. A ".." with cur empty is above
// the bundle. Each component taken off the path spends one of *steps, which
// the caller shares across every link, so a bundle cannot make the walk cost
// more than maxLinkSteps os.Root calls in all.
func resolveLink(rt *os.Root, p string, steps *int) linkResult {
	todo := strings.Split(p, "/")
	var cur []string
	for hops := 0; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		if *steps--; *steps < 0 {
			return linkTooLong
		}
		switch c {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return linkEscapes
			}
			cur = cur[:len(cur)-1]
			continue
		}
		next := filepath.Join(append(append([]string(nil), cur...), c)...)
		fi, err := rt.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ENAMETOOLONG):
			return linkInside // nothing there, or nothing can be
		case err != nil:
			return linkEscapes
		case fi.Mode()&fs.ModeSymlink == 0:
			if !fi.IsDir() {
				return linkInside // a file has no "..", so the path dangles
			}
			cur = append(cur, c)
			continue
		}
		if hops++; hops > maxLinkHops {
			return linkLoops
		}
		to, err := rt.Readlink(next)
		if err != nil || filepath.IsAbs(to) {
			return linkEscapes
		}
		todo = append(strings.Split(to, "/"), todo...)
	}
	return linkInside
}

// writeChunk is how much of an entry goes to the disk in one write. A write
// call can stall for milliseconds on a busy disk, and a decompressor hands
// out a few KiB a time, so writing as it reads turns a 70 MB framework into
// thousands of chances to stall.
const writeChunk = 1 << 20

// copyEntry is copyCapped into out, a chunk of w at a time.
func copyEntry(w *bufio.Writer, out io.Writer, src io.Reader, left *int64) error {
	// Only Write: given a file's ReadFrom, w would hand it src and buffer
	// nothing.
	w.Reset(struct{ io.Writer }{out})
	if err := copyCapped(w, src, left); err != nil {
		return err
	}
	return w.Flush()
}

// srcReadError marks a failure from reading the archive entry rather than
// writing to disk, so the caller can report a corrupt zip as ErrNotIOSApp
// while leaving disk write errors (such as ENOSPC) as 502.
type srcReadError struct{ err error }

func (e srcReadError) Error() string { return e.err.Error() }
func (e srcReadError) Unwrap() error { return e.err }

type trackRead struct {
	r   io.Reader
	err error
}

func (t *trackRead) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		t.err = err
	}
	return n, err
}

// copyCapped copies src to dst out of the budget *left, which it spends:
// one budget covers a whole unpack, so many small entries add up. It writes
// at most the budget, then reads one byte more from src, which is how it
// tells a source that is over from one that is exactly on it. It returns
// ErrAppTooLarge on the former, with the whole budget written and none left.
func copyCapped(dst io.Writer, src io.Reader, left *int64) error {
	tr := &trackRead{r: src}
	n, err := io.Copy(dst, io.LimitReader(tr, *left))
	*left -= n
	if err != nil {
		if tr.err != nil {
			return srcReadError{err: tr.err}
		}
		return err
	}
	if *left > 0 {
		return nil // src ended inside the budget
	}
	var b [1]byte
	switch _, err := io.ReadFull(src, b[:]); {
	case err == nil:
		return ErrAppTooLarge
	case errors.Is(err, io.EOF):
		return nil
	default:
		return srcReadError{err: err}
	}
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
var appleDoubleRe = lazyregexp.New(`(^|[/\s"'])(\._[^/\s"']+|__MACOSX)([/\s"']|$)`)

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
