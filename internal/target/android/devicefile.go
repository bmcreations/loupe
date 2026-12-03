package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// A pull reads what adb pull would: any file or folder the adb shell user
// can read, as that user. An app's private data, /data/data/<package>/ and
// /data/user/<n>/<package>/ (user_de too), is read through run-as as the
// app, which Android allows only for a debuggable build: that is how an
// agent pulls a debug app's databases.

// devicePathPartRE is what each part of a pulled path may hold. Letters,
// digits, spaces and a few separators; anything else (quotes, "$",
// newlines) is refused before it nears the shell, on top of the quoting.
var devicePathPartRE = regexp.MustCompile(`^[A-Za-z0-9_.,+=@-][A-Za-z0-9_.,+=@ -]*$`)

// devicePath checks p and returns it without a trailing slash. app is for
// iOS; an Android pull is named by its path alone.
func devicePath(app, p string) (string, error) {
	if app != "" {
		return "", fmt.Errorf("%w: package names an iOS app; an Android pull takes only path", target.ErrPathOutOfScope)
	}
	if len(p) > 1024 {
		return "", fmt.Errorf("%w: path is longer than 1024 bytes", target.ErrPathOutOfScope)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q: path must be absolute", target.ErrPathOutOfScope, p)
	}
	full := strings.TrimSuffix(p, "/")
	if full == "" {
		return "/", nil
	}
	for _, part := range strings.Split(full[1:], "/") {
		if part == "." || part == ".." || !devicePathPartRE.MatchString(part) {
			return "", fmt.Errorf("%w: %q: each part must match %s and not be . or ..", target.ErrPathOutOfScope, p, devicePathPartRE)
		}
	}
	return full, nil
}

// appDataRE matches a path in an app's private data and captures the user
// (empty for /data/data) and the package.
var appDataRE = regexp.MustCompile(`^/data/(?:data|user(?:_de)?/([0-9]{1,6}))/([^/]+)(?:/|$)`)

// runAsFor is the package and user a pull of full runs as, or "" for a
// path the shell user reads itself.
func runAsFor(full string) (pkg, user string) {
	m := appDataRE.FindStringSubmatch(full)
	if m == nil || !ValidPackageName(m[2]) {
		return "", ""
	}
	return m[2], m[1]
}

// asApp wraps cmd to run as pkg when pkg is set. pkg has passed
// ValidPackageName and user is digits, and both are quoted besides.
func asApp(pkg, user, cmd string) string {
	if pkg == "" {
		return cmd
	}
	u := ""
	if user != "" && user != "0" {
		u = "--user " + shellQuote(user) + " "
	}
	return "run-as " + u + shellQuote(pkg) + " sh -c " + shellQuote(cmd)
}

// CheckDevicePath checks p with no I/O.
func (d *Device) CheckDevicePath(app, p string) error {
	_, err := devicePath(app, p)
	return err
}

// Probe markers. Every line the probe prints is one of these.
const (
	probeReal = "LOUPE_REAL="
	probeStat = "LOUPE_STAT="
)

// pullProbe is the shell that checks a pull before it reads: the path with
// every symlink resolved, then what it is and its size. readlink and stat
// print their errors to /dev/null, so a path that is not there prints no
// LOUPE_STAT line.
func pullProbe(full string) string {
	return "r=$(readlink -f -- " + shellQuote(full) + " 2>/dev/null) && " +
		"printf '" + probeReal + "%s\\n' \"$r\" && " +
		"stat -c '" + probeStat + "%F|%s' -- \"$r\" 2>/dev/null"
}

// probeResult is what pullProbe found.
type probeResult struct {
	real string
	kind string // stat's %F: "regular file", "directory", ...
	size int64
}

func parseProbe(out string) (probeResult, error) {
	var r probeResult
	var reals, stats []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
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

// OpenDeviceFile checks p, resolves its symlinks, checks the resolved name
// passes the same pattern, then streams it: a file through cat, a folder
// through tar, which stores any symlink inside as a link and never follows
// it. App-private data is probed and read as the app. What the reader
// cannot read comes back short (a file) or missing from the tar (a folder).
func (d *Device) OpenDeviceFile(ctx context.Context, app, p string) (*target.DeviceFile, error) {
	full, err := devicePath(app, p)
	if err != nil {
		return nil, err
	}
	pkg, user := runAsFor(full)
	if pkg != "" {
		sh := func(ctx context.Context, args ...string) (string, error) {
			return d.adb.Shell(ctx, d.info.Serial, args...)
		}
		if user == "" || user == "0" {
			if err := runAsCheck(ctx, sh, pkg); err != nil {
				if errors.Is(err, ErrNotDebuggable) {
					return nil, fmt.Errorf("%w: %s is app-private data, which run-as reads only for a debuggable build: %w", target.ErrPathOutOfScope, full, err)
				}
				return nil, err
			}
		}
	}
	out, err := d.adb.Shell(ctx, d.info.Serial, asApp(pkg, user, pullProbe(full)))
	// The probe's last command fails on a missing path; its output still
	// says so, so an exit status alone is not the error.
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// runAsCheck covers user 0; for another user, run-as's refusal shows
	// in the probe's output.
	if pkg != "" && (strings.Contains(out, "not debuggable") || strings.Contains(out, "not an application")) {
		return nil, fmt.Errorf("%w: %s is app-private data, which run-as reads only for a debuggable build: %s: %w", target.ErrPathOutOfScope, full, pkg, ErrNotDebuggable)
	}
	r, perr := parseProbe(out)
	if perr != nil {
		return nil, perr
	}
	if r.kind == "" {
		return nil, fmt.Errorf("%s: %w", full, fs.ErrNotExist)
	}
	if _, err := devicePath("", r.real); err != nil {
		return nil, err
	}
	switch r.kind {
	case "regular file", "regular empty file":
		// Read only what is still that same resolved path: a symlink put
		// in its place since the probe fails the check and reads nothing.
		q := shellQuote(r.real)
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial,
			asApp(pkg, user, "[ \"$(readlink -f -- "+q+")\" = "+q+" ] && cat -- "+q+" 2>/dev/null"))
		if err != nil {
			return nil, err
		}
		return &target.DeviceFile{Path: r.real, Size: r.size, Body: &sizedBody{ReadCloser: body, want: r.size, path: r.real}}, nil
	case "directory":
		// cd and pwd -P: if the folder was swapped for a symlink since the
		// probe, the shell is somewhere else and tar never runs.
		q := shellQuote(r.real)
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial,
			asApp(pkg, user, "cd -- "+q+" 2>/dev/null && [ \"$(pwd -P)\" = "+q+" ] && tar -cf - . 2>/dev/null"))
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
	_, err := devicePath(app, p)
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
