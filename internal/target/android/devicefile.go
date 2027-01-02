package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// A pull reads what adb pull would: any file or folder the adb shell user
// can read, as that user. An app's private data, /data/data/<package>/ and
// /data/user/<n>/<package>/ (user_de too), is read through run-as as the
// app, which Android allows only for a debuggable build: that is how an
// agent pulls a debug app's databases. A read through run-as must resolve
// inside that app's data folder, so a symlink the app keeps there cannot
// carry the app's uid anywhere else.

// devicePathPartRE is what each part of a pulled path may hold. Letters,
// digits, spaces and a few separators; anything else (quotes, "$",
// newlines) is refused before it nears the shell, on top of the quoting.
var devicePathPartRE = lazyregexp.New(`^[A-Za-z0-9_.,+=@-][A-Za-z0-9_.,+=@ -]*$`)

// devicePath checks p and returns the full path on the device, without a
// trailing slash. With app empty p is absolute. With app set p is relative
// to the package's data folder, /data/data/<app>, and empty names the
// folder itself.
func devicePath(app, p string) (string, error) {
	if len(p) > 1024 {
		return "", fmt.Errorf("%w: path is longer than 1024 bytes", target.ErrPathOutOfScope)
	}
	if app != "" {
		return appRelPath(app, p)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q: path must be absolute, or relative with package", target.ErrPathOutOfScope, p)
	}
	full := strings.TrimSuffix(p, "/")
	if full == "" {
		return "/", nil
	}
	if err := checkParts(full[1:], p); err != nil {
		return "", err
	}
	return full, nil
}

// appRelPath is devicePath for package + relative path.
func appRelPath(app, p string) (string, error) {
	if !ValidPackageName(app) {
		return "", fmt.Errorf("%w: %q is not a package name", target.ErrPathOutOfScope, app)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q: with package, path is relative to the app's data folder", target.ErrPathOutOfScope, p)
	}
	root := "/data/data/" + app
	rel := strings.TrimSuffix(p, "/")
	if rel == "" {
		return root, nil
	}
	if err := checkParts(rel, p); err != nil {
		return "", err
	}
	return root + "/" + rel, nil
}

// checkParts checks each slash-separated part of rel; p is what the
// caller asked for, for the error.
func checkParts(rel, p string) error {
	for _, part := range strings.Split(rel, "/") {
		if part == "." || part == ".." || !devicePathPartRE.MatchString(part) {
			return fmt.Errorf("%w: %q: each part must match %s and not be . or ..", target.ErrPathOutOfScope, p, devicePathPartRE)
		}
	}
	return nil
}

// appDataRE matches a path in an app's private data and captures the user
// (empty for /data/data) and the package.
var appDataRE = lazyregexp.New(`^/data/(?:data|user(?:_de)?/([0-9]{1,6}))/([^/]+)(?:/|$)`)

// runAsFor is the package and user a pull of full runs as, and the app's
// data folder full is under as requested, or "" for a path the shell user
// reads itself.
func runAsFor(full string) (pkg, user, root string) {
	m := appDataRE.FindStringSubmatch(full)
	if m == nil || !ValidPackageName(m[2]) {
		return "", "", ""
	}
	return m[2], m[1], strings.TrimSuffix(m[0], "/")
}

// asApp wraps cmd to run as pkg when pkg is set. pkg has passed
// ValidPackageName and user is digits, and both are quoted besides.
func asApp(pkg, user, cmd string) string {
	if pkg == "" {
		return cmd
	}
	u := ""
	if user != "" && user != "0" {
		u = "--user " + ShellQuote(user) + " "
	}
	return "run-as " + u + ShellQuote(pkg) + " sh -c " + ShellQuote(cmd)
}

// CheckDevicePath checks p with no I/O.
func (d *Device) CheckDevicePath(app, p string) error {
	_, err := devicePath(app, p)
	return err
}

// Probe markers. Every line the probe prints is one of these.
const (
	probeRoot = "LOUPE_ROOT="
	probeReal = "LOUPE_REAL="
	probeStat = "LOUPE_STAT="
	probeLink = "LOUPE_LINK=" // the path is a symlink readlink -f cannot resolve
)

// pullProbe is the shell that checks a pull before it reads: the app's data
// folder resolved (when root is set), the path with every symlink resolved,
// then what it is and its size. The root is resolved on the device, not
// assumed: /data/user/0 is a symlink to /data/data on API 29 and a bind
// mount on API 37, so readlink -f folds the two names on one release and
// not the other (insideAppData accepts either). Its line prints whatever
// follows, so a missing path still has the root to be checked against.
// readlink -f fails when a folder on the way is missing or the app cannot
// search it, as for a link to /sdcard/Download/x under run-as (readlink -m
// fails there too). When the path is itself a symlink the probe says so,
// and the link is refused rather than reported missing. readlink and stat
// print their errors to /dev/null, so a path that is not there prints no
// LOUPE_STAT line.
func pullProbe(full, root string) string {
	s := ""
	if root != "" {
		s = "o=$(readlink -f -- " + ShellQuote(root) + " 2>/dev/null) && " +
			"printf '" + probeRoot + "%s\\n' \"$o\"; "
	}
	q := ShellQuote(full)
	return s + "if r=$(readlink -f -- " + q + " 2>/dev/null); then " +
		"printf '" + probeReal + "%s\\n' \"$r\" && " +
		"stat -c '" + probeStat + "%F|%s' -- \"$r\" 2>/dev/null; " +
		"elif [ -L " + q + " ]; then printf '" + probeLink + "\\n'; fi"
}

// probeResult is what pullProbe found.
type probeResult struct {
	root string // the app's data folder, resolved; "" when not asked
	real string
	kind string // stat's %F: "regular file", "directory", ...
	size int64
	// unresolved: the path is a symlink the device could not resolve.
	unresolved bool
}

func parseProbe(out string) (probeResult, error) {
	var r probeResult
	var roots, reals, stats []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, probeRoot):
			roots = append(roots, strings.TrimPrefix(line, probeRoot))
		case strings.HasPrefix(line, probeReal):
			reals = append(reals, strings.TrimPrefix(line, probeReal))
		case strings.HasPrefix(line, probeStat):
			stats = append(stats, strings.TrimPrefix(line, probeStat))
		case line == probeLink:
			r.unresolved = true
		}
	}
	// A resolved path with a newline in it would print two lines; refuse
	// it rather than pick one.
	if len(roots) > 1 || len(reals) > 1 || len(stats) > 1 {
		return r, fmt.Errorf("%w: the path resolves to a name with a newline in it", target.ErrPathOutOfScope)
	}
	if len(roots) == 1 {
		r.root = roots[0]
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

// insideRoot reports whether real is root or under it. A root of "/" or
// one that is not absolute contains nothing.
func insideRoot(real, root string) bool {
	if !strings.HasPrefix(root, "/") || root == "/" {
		return false
	}
	return real == root || strings.HasPrefix(real, root+"/")
}

// insideAppData reports whether real, resolved on the device, is inside
// the data folder of pkg: resolved, the folder as the device resolved it;
// asked, the folder as the request named it. User 0's folder has two
// names, /data/data/<pkg> and /data/user/0/<pkg>. On API 37 the second is
// a bind mount rather than a symlink, so readlink -f keeps whichever name
// a path used, and a link the app made from getFilesDir() resolves under
// /data/user/0 while the root resolves under /data/data. Both names are
// that package's own folder, so either one contains.
func insideAppData(real, resolved, pkg, asked string) bool {
	if insideRoot(real, resolved) {
		return true
	}
	dataData, user0 := "/data/data/"+pkg, "/data/user/0/"+pkg
	if asked != dataData && asked != user0 {
		return false
	}
	return insideRoot(real, dataData) || insideRoot(real, user0)
}

// probed is a checked, resolved path and how to read it.
type probed struct {
	full, pkg, user string
	probeResult
}

// probe checks p, resolves it on the device (as the app for app data),
// and checks the result: inside the app's data folder for a run-as read,
// there, and a name that passes the same pattern.
func (d *Device) probe(ctx context.Context, app, p string) (probed, error) {
	var pr probed
	full, err := devicePath(app, p)
	if err != nil {
		return pr, err
	}
	pkg, user, root := runAsFor(full)
	pr.full, pr.pkg, pr.user = full, pkg, user
	if pkg != "" && (user == "" || user == "0") {
		sh := func(ctx context.Context, args ...string) (string, error) {
			return d.adb.Shell(ctx, d.info.Serial, args...)
		}
		if err := runAsCheck(ctx, sh, pkg); err != nil {
			if errors.Is(err, ErrNotDebuggable) {
				return pr, fmt.Errorf("%w: %s is app-private data, which run-as reads only for a debuggable build: %w", target.ErrPathOutOfScope, full, err)
			}
			return pr, err
		}
	}
	out, err := d.adb.Shell(ctx, d.info.Serial, asApp(pkg, user, pullProbe(full, root)))
	// The probe's last command fails on a missing path; its output still
	// says so, so an exit status alone is not the error.
	if err != nil && ctx.Err() != nil {
		return pr, ctx.Err()
	}
	// runAsCheck covers user 0; for another user, run-as's refusal shows
	// in the probe's output.
	if pkg != "" && (strings.Contains(out, "not debuggable") || strings.Contains(out, "not an application")) {
		return pr, fmt.Errorf("%w: %s is app-private data, which run-as reads only for a debuggable build: %s: %w", target.ErrPathOutOfScope, full, pkg, ErrNotDebuggable)
	}
	r, perr := parseProbe(out)
	if perr != nil {
		return pr, perr
	}
	pr.probeResult = r
	if pkg != "" {
		if r.root == "" {
			if err != nil {
				return pr, fmt.Errorf("probing %s: %w: %s", full, err, strings.TrimSpace(out))
			}
			return pr, fmt.Errorf("%w: %s: the device did not resolve the app's data folder %s", target.ErrPathOutOfScope, full, root)
		}
		// Checked before "not there": a link out to a path the app cannot
		// stat is still a link out.
		if r.real != "" && !insideAppData(r.real, r.root, pkg, root) {
			return pr, fmt.Errorf("%w: %s resolves to %s, outside %s's data folder %s", target.ErrPathOutOfScope, full, r.real, pkg, r.root)
		}
		// A link the app cannot follow to its end (through a folder it
		// cannot search) is not shown to stay inside, so it is refused.
		if r.real == "" && r.unresolved {
			return pr, fmt.Errorf("%w: %s is a symlink %s cannot follow, so it is not shown to stay in its data folder %s", target.ErrPathOutOfScope, full, pkg, r.root)
		}
	}
	if r.kind == "" {
		return pr, fmt.Errorf("%s: %w", full, fs.ErrNotExist)
	}
	if _, err := devicePath("", r.real); err != nil {
		return pr, err
	}
	return pr, nil
}

// OpenDeviceFile checks p, resolves its symlinks, checks the resolved name
// passes the same pattern (and for app data stays in the app's data
// folder), then streams it: a file through cat, a folder as a tar. App-private
// data is probed and read as the app, and a folder there is walked by
// dirWalk, which reads each file from a descriptor it has checked. A shell
// user's folder goes through tar. Either way a symlink inside is stored as
// a link and never followed. What the reader cannot read comes back short
// (a file) or missing from the tar (a folder).
func (d *Device) OpenDeviceFile(ctx context.Context, app, p string) (*target.DeviceFile, error) {
	pr, err := d.probe(ctx, app, p)
	if err != nil {
		return nil, err
	}
	switch pr.kind {
	case "regular file", "regular empty file":
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial, asApp(pr.pkg, pr.user, fileRead(pr.real, pr.pkg != "")))
		if err != nil {
			return nil, err
		}
		return &target.DeviceFile{Path: pr.real, Size: pr.size, Body: &sizedBody{ReadCloser: body, want: pr.size, path: pr.real}}, nil
	case "directory":
		if pr.pkg != "" {
			// As the app, the data folder is a boundary: dirWalk opens
			// each file once and reads it only if the kernel's name for
			// that descriptor is inside, as fileRead does for one file.
			return d.openAppDir(ctx, pr)
		}
		// The shell user crosses no boundary (it could name any file it
		// can read), so tar is enough. cd and pwd -P: if the folder was
		// swapped for a symlink since the probe, tar never runs.
		q := ShellQuote(pr.real)
		body, err := d.adb.ExecOutStream(ctx, d.info.Serial,
			asApp(pr.pkg, pr.user, "cd -- "+q+" 2>/dev/null && [ \"$(pwd -P)\" = "+q+" ] && tar -cf - . 2>/dev/null"))
		if err != nil {
			return nil, err
		}
		return &target.DeviceFile{Path: pr.real, Dir: true, Size: -1, Body: body}, nil
	default:
		return nil, fmt.Errorf("%w: %s is a %s, not a file or folder", target.ErrPathOutOfScope, pr.real, pr.kind)
	}
}

// fileRead reads the file real only if it is still real: a symlink put in
// its place since the probe reads nothing. As the app (asApp), the data
// folder is a boundary, so there is no window between the check and the
// read: the shell opens the file once, checks the kernel's name for what
// it opened (links resolved), and cat reads that same descriptor. A failed
// open ends the shell. The shell user crosses no boundary that way (it
// could name the other file itself), and keeps readlink -f then cat.
func fileRead(real string, asApp bool) string {
	q := ShellQuote(real)
	if asApp {
		return "exec 2>/dev/null 3< " + q + " && [ \"$(readlink /proc/self/fd/0 <&3)\" = " + q + " ] && cat <&3"
	}
	return "[ \"$(readlink -f -- " + q + ")\" = " + q + " ] && cat -- " + q + " 2>/dev/null"
}

// A listing's markers. They are fixed: no name reaches stat's arguments
// with a newline in it, so every line stat prints is one entry and no name
// can add a line of its own.
const (
	listEnt = "LOUPE_ENT="
	listEnd = "LOUPE_END="
)

// maxListOutput bounds what one listing reads from adb. One stat argv
// cannot print near this much; it is a memory backstop.
const maxListOutput = 8 << 20

// errListingIncomplete is a listing whose entries do not add up to the
// count the shell made, or that has no count.
var errListingIncomplete = errors.New("listing incomplete")

// listProbe lists the folder dir, one level, after the same cd and pwd -P
// check as a folder pull. Each of the three globs is expanded once, into
// the front of the arguments. A glob that matches nothing stays one literal
// argument, so when a glob adds exactly one name the shell checks the name
// exists and drops it if not; a file really called "*" is kept, and one
// made after the check is left out, so no argument reaches stat unless the
// shell found it. Builtins then count the entries (n) and the names holding
// a newline (s, for those still there; k, for any), and drop those names
// before stat runs, so each stat line is exactly one entry and a name
// cannot print a line that passes for another. Each argument prints at
// most one line, so a count that matches the lines means every counted
// entry was printed. The arguments rebuild only when k is not 0; rebuilding
// is quadratic in the shell. stat's exit status says nothing here (a name
// removed since the count fails it), so Go requires one LOUPE_ENT line per
// counted entry. stat uses lstat, so a symlink is reported as one and not
// followed. %n is last so a name holding "|" still parses. nl is made by
// echo, so the script holds no newline of its own. Nothing in the script
// is secret.
func listProbe(dir string) string {
	q := ShellQuote(dir)
	// Reverse order: each glob goes in front, so its new names are $1..
	// and a lone one is $1.
	var globs string
	for _, g := range []string{"..?*", ".[!.]*", "*"} {
		globs += "b=$#; set -- " + g + " \"$@\"; " +
			"{ [ $(($#-b)) -ne 1 ] || [ -e \"$1\" ] || [ -L \"$1\" ]; } || shift; "
	}
	return "cd -- " + q + " 2>/dev/null && [ \"$(pwd -P)\" = " + q + " ] && { " +
		"nl=$(echo; echo .); nl=${nl%.}; n=0; s=0; k=0; " + globs +
		"for f; do case $f in *\"$nl\"*) k=1; { [ -e \"$f\" ] || [ -L \"$f\" ]; } && s=$((s+1)); continue;; esac; " +
		"{ [ -e \"$f\" ] || [ -L \"$f\" ]; } && n=$((n+1)); done; " +
		"[ $k -eq 0 ] || for f; do shift; case $f in *\"$nl\"*) ;; *) set -- \"$@\" \"$f\";; esac; done; " +
		"stat -c '" + listEnt + "%F|%s|%Y|%n' -- \"$@\" 2>/dev/null; " +
		"echo \"" + listEnd + "$n|$s\"; }"
}

// parseListing reads listProbe's output. A name the path pattern refuses
// is counted as skipped, as are the names holding a newline the shell kept
// from stat. Any other line, no count, more than one, or a count other
// than the entry lines is errListingIncomplete; a size or time that is not
// a number is an error.
func parseListing(out string) (*target.DeviceListing, error) {
	var ents []target.DeviceEntry
	ends := 0
	n, s := -1, 0
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, listEnt):
			f := strings.SplitN(strings.TrimPrefix(line, listEnt), "|", 4)
			if len(f) != 4 {
				return nil, fmt.Errorf("unexpected stat output %q", line)
			}
			size, err1 := strconv.ParseInt(f[1], 10, 64)
			mod, err2 := strconv.ParseInt(f[2], 10, 64)
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("unexpected stat output %q", line)
			}
			ents = append(ents, target.DeviceEntry{Name: f[3], Type: entryType(f[0]), Size: size, Modified: mod})
		case strings.HasPrefix(line, listEnd):
			ends++
			c, sk, ok := strings.Cut(strings.TrimPrefix(line, listEnd), "|")
			var err1, err2 error
			n, err1 = strconv.Atoi(c)
			s, err2 = strconv.Atoi(sk)
			if !ok || err1 != nil || err2 != nil || n < 0 || s < 0 {
				return nil, fmt.Errorf("%w: count %q is not two numbers", errListingIncomplete, line)
			}
		default:
			return nil, fmt.Errorf("%w: unexpected line %q", errListingIncomplete, line)
		}
	}
	if ends != 1 {
		return nil, fmt.Errorf("%w: %d counts in the device's answer, want 1", errListingIncomplete, ends)
	}
	if len(ents) != n {
		return nil, fmt.Errorf("%w: the shell counted %d entries, stat printed %d", errListingIncomplete, n, len(ents))
	}
	l := &target.DeviceListing{Entries: []target.DeviceEntry{}, Skipped: s}
	for _, e := range ents {
		if e.Name == "." || e.Name == ".." || !devicePathPartRE.MatchString(e.Name) {
			l.Skipped++
			continue
		}
		l.Entries = append(l.Entries, e)
	}
	return l, nil
}

// entryType maps stat's %F to a DeviceEntry Type.
func entryType(kind string) string {
	switch kind {
	case "regular file", "regular empty file":
		return "file"
	case "directory":
		return "dir"
	case "symbolic link":
		return "symlink"
	}
	return "other"
}

// ListDeviceDir lists the folder p names, after the same checks as a pull:
// resolved on the device, inside the app's data folder for app data. A
// listing whose count does not add up is run once more, then refused, so a
// stat that never ran is never an empty folder. Every name listed is
// checked again by the probe when it is pulled.
func (d *Device) ListDeviceDir(ctx context.Context, app, p string) (*target.DeviceListing, error) {
	pr, err := d.probe(ctx, app, p)
	if err != nil {
		return nil, err
	}
	if pr.kind != "directory" {
		return nil, fmt.Errorf("%w: %s is a %s", target.ErrNotAFolder, pr.real, pr.kind)
	}
	for try := 0; ; try++ {
		out, err := d.listOnce(ctx, pr)
		if err != nil {
			return nil, err
		}
		l, err := parseListing(out)
		if errors.Is(err, errListingIncomplete) && try == 0 {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", pr.real, err)
		}
		l.Path = pr.real
		return l, nil
	}
}

func (d *Device) listOnce(ctx context.Context, pr probed) (string, error) {
	body, err := d.adb.ExecOutStream(ctx, d.info.Serial, asApp(pr.pkg, pr.user, listProbe(pr.real)))
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(body, maxListOutput+1))
	body.Close()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("listing %s: %w", pr.real, err)
	}
	if len(b) > maxListOutput {
		return "", fmt.Errorf("listing %s: the device sent more than %d bytes", pr.real, maxListOutput)
	}
	return string(b), nil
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

// ListDeviceDir holds off an idle pause while the listing runs.
func (e *Emulator) ListDeviceDir(ctx context.Context, app, p string) (*target.DeviceListing, error) {
	if err := e.CheckDevicePath(app, p); err != nil {
		return nil, err
	}
	in, done, err := e.running()
	if err != nil {
		return nil, err
	}
	defer done()
	return in.ListDeviceDir(ctx, app, p)
}

var (
	_ target.DeviceFiler  = (*Device)(nil)
	_ target.DeviceFiler  = (*Emulator)(nil)
	_ target.DeviceLister = (*Device)(nil)
	_ target.DeviceLister = (*Emulator)(nil)
)
