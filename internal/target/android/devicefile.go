package android

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// A pull reads only an app's shared-storage media folder,
// Android/media/<package>/, which is where Macrobenchmark and the AndroidX
// test runner write traces and additionalTestOutputDir. Nothing under
// /data, and nothing of another app's: the package must be an
// instrumentation package or a debuggable build, so a real app's media on a
// personal phone stays out of reach.
const (
	mediaRoot  = "/storage/emulated/0/Android/media/"
	sdcardRoot = "/sdcard/Android/media/"
)

// devicePathPartRE is what each part of a pulled path may hold. Test output
// names are letters, digits and a few separators; anything else (quotes,
// "$", newlines) is refused before it nears the shell, on top of the
// quoting.
var devicePathPartRE = regexp.MustCompile(`^[A-Za-z0-9_.,+=@-][A-Za-z0-9_.,+=@ -]*$`)

// mediaPackage checks p and returns it in its /storage/emulated/0 form with
// the package whose media folder holds it.
func mediaPackage(app, p string) (full, pkg string, err error) {
	if len(p) > 1024 {
		return "", "", fmt.Errorf("%w: path is longer than 1024 bytes", target.ErrPathOutOfScope)
	}
	full = strings.TrimSuffix(p, "/")
	if strings.HasPrefix(full+"/", sdcardRoot) {
		full = mediaRoot + strings.TrimPrefix(full+"/", sdcardRoot)
		full = strings.TrimSuffix(full, "/")
	}
	if !strings.HasPrefix(full, mediaRoot) {
		return "", "", fmt.Errorf("%w: %q: a pull reads only %s<package>/ (or %s<package>/)", target.ErrPathOutOfScope, p, mediaRoot, sdcardRoot)
	}
	rest := strings.TrimPrefix(full, mediaRoot)
	for _, part := range strings.Split(rest, "/") {
		if part == "." || part == ".." || !devicePathPartRE.MatchString(part) {
			return "", "", fmt.Errorf("%w: %q: each part must match %s and not be . or ..", target.ErrPathOutOfScope, p, devicePathPartRE)
		}
	}
	pkg, _, _ = strings.Cut(rest, "/")
	if !ValidPackageName(pkg) {
		return "", "", fmt.Errorf("%w: %q: %q is not a package name", target.ErrPathOutOfScope, p, pkg)
	}
	if app != "" && app != pkg {
		return "", "", fmt.Errorf("%w: %q is in %s's media folder, not %s's", target.ErrPathOutOfScope, p, pkg, app)
	}
	return full, pkg, nil
}

// CheckDevicePath checks p with no I/O.
func (d *Device) CheckDevicePath(app, p string) error {
	_, _, err := mediaPackage(app, p)
	return err
}

// Probe markers. Every line the probe prints is either pm's own
// "instrumentation:" lines, dumpsys's pkgFlags line, or one of these.
const (
	probeReal = "LOUPE_REAL="
	probeStat = "LOUPE_STAT="
)

// pullProbe is the shell that checks a pull before it reads: the packages
// with instrumentation, the package's flags, and the path with every
// symlink resolved, then what it is and its size. readlink and stat print
// their errors to /dev/null, so a path that is not there prints no
// LOUPE_STAT line.
func pullProbe(full, pkg string) string {
	return "pm list instrumentation 2>/dev/null; " +
		"dumpsys package " + shellQuote(pkg) + " 2>/dev/null | grep -m1 'pkgFlags='; " +
		"r=$(readlink -f -- " + shellQuote(full) + " 2>/dev/null) && " +
		"printf '" + probeReal + "%s\\n' \"$r\" && " +
		"stat -c '" + probeStat + "%F|%s' -- \"$r\" 2>/dev/null"
}

// probeResult is what pullProbe found.
type probeResult struct {
	allowed bool // pkg has instrumentation or is debuggable
	real    string
	kind    string // stat's %F: "regular file", "directory", ...
	size    int64
}

func parseProbe(out, pkg string) (probeResult, error) {
	var r probeResult
	var reals, stats []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "instrumentation:"+pkg+"/"):
			r.allowed = true
		case strings.HasPrefix(strings.TrimSpace(line), "pkgFlags=[") && strings.Contains(line, " DEBUGGABLE "):
			r.allowed = true
		case strings.HasPrefix(line, probeReal):
			reals = append(reals, strings.TrimPrefix(line, probeReal))
		case strings.HasPrefix(line, probeStat):
			stats = append(stats, strings.TrimPrefix(line, probeStat))
		}
	}
	// A resolved path with a newline in it would print two lines; refuse
	// it rather than pick one.
	if len(reals) > 1 || len(stats) > 1 {
		return r, fmt.Errorf("%w: the path resolves to a name with a newline in it", target.ErrPathOutOfScope)
	}
	if len(reals) == 1 {
		r.real = reals[0]
	}
	if len(stats) == 1 {
		kind, size, ok := strings.Cut(stats[0], "|")
		n, err := strconv.ParseInt(size, 10, 64)
		if !ok || err != nil {
			return r, fmt.Errorf("unexpected stat output %q", stats[0])
		}
		r.kind, r.size = kind, n
	}
	return r, nil
}

// OpenDeviceFile checks p, checks its package may be read, resolves its
// symlinks and checks the result is still in that package's media folder,
// then streams it: a file through cat, a folder through tar, which stores
// any symlink inside as a link and never follows it.
func (d *Device) OpenDeviceFile(ctx context.Context, app, p string) (*target.DeviceFile, error) {
	full, pkg, err := mediaPackage(app, p)
	if err != nil {
		return nil, err
	}
	out, err := d.adb.Shell(ctx, d.info.Serial, pullProbe(full, pkg))
	// The probe's last command fails on a missing path; its output still
	// says so, so an exit status alone is not the error.
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r, perr := parseProbe(out, pkg)
	if perr != nil {
		return nil, perr
	}
	if !r.allowed {
		return nil, fmt.Errorf("%w: %s is not an instrumentation package or a debuggable build, so its media folder is not test output", target.ErrPathOutOfScope, pkg)
	}
	if r.kind == "" {
		return nil, fmt.Errorf("%s: %w", full, fs.ErrNotExist)
	}
	pkgDir := mediaRoot + pkg
	if r.real != pkgDir && !strings.HasPrefix(r.real, pkgDir+"/") {
		return nil, fmt.Errorf("%w: %s resolves to %s, outside %s/", target.ErrPathOutOfScope, full, r.real, pkgDir)
	}
	if _, _, err := mediaPackage(pkg, r.real); err != nil {
		return nil, err
	}
	switch r.kind {
	case "regular file", "regular empty file":
		// Read only what is still that same resolved path: a symlink put
		// in its place since the probe fails the check and reads nothing.
		q := shellQuote(r.real)
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial,
			"[ \"$(readlink -f -- "+q+")\" = "+q+" ] && cat -- "+q+" 2>/dev/null")
		if err != nil {
			return nil, err
		}
		return &target.DeviceFile{Path: r.real, Size: r.size, Body: &sizedBody{ReadCloser: body, want: r.size, path: r.real}}, nil
	case "directory":
		// cd and pwd -P: if the folder was swapped for a symlink since the
		// probe, the shell is somewhere else and tar never runs.
		q := shellQuote(r.real)
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial,
			"cd -- "+q+" 2>/dev/null && [ \"$(pwd -P)\" = "+q+" ] && tar -cf - . 2>/dev/null")
		if err != nil {
			return nil, err
		}
		return &target.DeviceFile{Path: r.real, Dir: true, Size: -1, Body: body}, nil
	default:
		return nil, fmt.Errorf("%w: %s is a %s, not a file or folder", target.ErrPathOutOfScope, r.real, r.kind)
	}
}

// sizedBody fails a read that ends short of or past the size stat gave:
// exec-out ends cleanly even when cat could not read the file, so the
// byte count is how a failed read shows.
type sizedBody struct {
	io.ReadCloser
	want, got int64
	path      string
}

func (b *sizedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.got += int64(n)
	if b.got > b.want {
		return n, fmt.Errorf("%s grew past %d bytes while it was read", b.path, b.want)
	}
	if err == io.EOF && b.got != b.want {
		return n, fmt.Errorf("read %d of %s's %d bytes: the device stopped sending", b.got, b.path, b.want)
	}
	return n, err
}

// CheckDevicePath checks p with no I/O.
func (e *Emulator) CheckDevicePath(app, p string) error {
	_, _, err := mediaPackage(app, p)
	return err
}

// OpenDeviceFile holds off an idle pause until the Body is closed, since a
// large folder can take longer than the idle window to send.
func (e *Emulator) OpenDeviceFile(ctx context.Context, app, p string) (*target.DeviceFile, error) {
	if err := e.CheckDevicePath(app, p); err != nil {
		return nil, err
	}
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	f, err := in.OpenDeviceFile(ctx, app, p)
	if err != nil {
		done()
		return nil, err
	}
	f.Body = &releaseOnClose{ReadCloser: f.Body, release: done}
	return f, nil
}

var (
	_ target.DeviceFiler = (*Device)(nil)
	_ target.DeviceFiler = (*Emulator)(nil)
)
