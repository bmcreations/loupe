package ios

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// A launch with extensions on a physical iPhone rides the camera's
// mechanism (camera_iosdevice.go): DEVICECTL_CHILD_ variables for the
// environment, the app's data container for files, and a marker file read
// back after the launch. What the extension answers names the container as
// "@home"; loupe swaps in the absolute path dyld needs. dyld loads only a
// library signed by the app's team, so loupe tells the extension the team
// and signs each Mach-O the extension hands over with a local Apple
// Development identity of that team, on a copy.
//
// The team comes from the app's install through loupe (codesign -dv on the
// .app) or, failing that, from a probe launch before any extension is
// asked: every team's shim copy goes into the insert list with
// DYLD_PRINT_LIBRARIES, and the copy dyld names on the console is the
// team's.

// devicectl runs `xcrun devicectl args...` with env added to loupe's own and
// returns what it printed. A var so tests stand in for the phone.
var devicectl = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "xcrun", append([]string{"devicectl"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	// A child can keep CombinedOutput's pipe open past the readiness deadline.
	cmd.SysProcAttr = target.ProcGroupAttr()
	cmd.Cancel = func() error { return target.SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd.CombinedOutput()
}

// devicectlConsole runs `xcrun devicectl args...` with env added and hands
// line each line it prints until line returns false or ctx ends, then stops
// it, which ends a --console launch's app too. A var so tests stand in.
var devicectlConsole = func(ctx context.Context, env []string, line func(string) bool, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xcrun", append([]string{"devicectl"}, args...)...)
	// devicectl block-buffers the console into a pipe, and a kill loses
	// the buffer: NSUnbufferedIO makes it write each line as it comes.
	cmd.Env = append(append(os.Environ(), env...), "NSUnbufferedIO=YES")
	cmd.SysProcAttr = target.ProcGroupAttr()
	cmd.Cancel = func() error { return target.SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(pipe)
	for sc.Scan() {
		if !line(sc.Text()) {
			break
		}
	}
	cancel()
	cmd.Wait()
	return nil
}

// consoleGrace is how long a console launch keeps reading after devicectl
// says the app is up. A var so tests do not wait.
var consoleGrace = 3 * time.Second

// codesignSign signs path in place with identity. A var so tests do not.
var codesignSign = func(ctx context.Context, identity, path string) ([]byte, error) {
	return exec.CommandContext(ctx, "codesign", "-f", "-s", identity, path).CombinedOutput()
}

// codesignTeam is the team ID that signed path, or "" when none did. A var
// so tests do not run codesign.
var codesignTeam = func(ctx context.Context, path string) string {
	b, _ := exec.CommandContext(ctx, "codesign", "-dv", path).CombinedOutput()
	if m := teamRE.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// ErrNoTeam is a phone app signed by a team no local Apple Development
// identity belongs to, so dyld would refuse every library loupe can sign.
var ErrNoTeam = errors.New("no local Apple Development identity belongs to the team that signed the app, so dyld would load no library loupe signs")

// LaunchFacts implements target.LaunchInjector. A launch asks
// AppLaunchFacts, which adds the team.
func (d *Device) LaunchFacts(ctx context.Context) (target.LaunchFacts, error) {
	i := d.Info()
	return target.LaunchFacts{Platform: target.LaunchIOSDevice, UDID: i.UDID, IOSVersion: i.OSVersion}, nil
}

// AppLaunchFacts implements target.AppLaunchFacter: LaunchFacts and the
// team that signed bundle. An extension that hands over a library has to
// sign what it later puts in the container with that team, so the team is
// always found: from an install through loupe or an earlier launch, or else
// with appTeam's probe launch, which stops the app if it was running.
func (d *Device) AppLaunchFacts(ctx context.Context, bundle string) (target.LaunchFacts, error) {
	f, _ := d.LaunchFacts(ctx)
	if err := d.CheckLaunch(bundle, ""); err != nil {
		return f, err
	}
	c := d.cam(bundle)
	d.camMu.Lock()
	f.Team, c.stopped = c.team, false
	d.camMu.Unlock()
	if f.Team != "" {
		return f, nil
	}
	running, _ := d.AppRunning(ctx, bundle)
	team, err := d.appTeam(ctx, bundle)
	if err != nil {
		return f, err
	}
	d.camMu.Lock()
	c.stopped = running
	d.camMu.Unlock()
	f.Team = team
	return f, nil
}

// takeStopped reports whether AppLaunchFacts's probe stopped bundle while it
// was running, and clears it.
func (d *Device) takeStopped(bundle string) bool {
	c := d.cam(bundle)
	d.camMu.Lock()
	defer d.camMu.Unlock()
	s := c.stopped
	c.stopped = false
	return s
}

// LaunchWithBudget implements target.LaunchWithBudgeter. A first launch
// over Wi-Fi finds the container and the team (up to 30s each), copies the
// shims and the files, launches, and reads each marker back, a few seconds
// a copy; a marker without the pid costs all of it again.
func (d *Device) LaunchWithBudget() time.Duration { return 4 * time.Minute }

// noteInstall records an install of bundle through loupe: team signed it,
// and the reinstall moved its container.
func (d *Device) noteInstall(bundle, team string) {
	d.ClearAppFileFailures()
	c := d.cam(bundle)
	d.camMu.Lock()
	c.team, c.home, c.libs, c.url = team, "", "", ""
	d.camMu.Unlock()
	d.forgetContainer(bundle)
}

// forgetApp drops what loupe knows of bundle's container and team, so the
// next launch finds them again. An install outside loupe can move the
// container or change the team, and dyld skips a library that is gone or
// signed by another team without a word.
func (d *Device) forgetApp(bundle string) {
	d.forgetContainer(bundle)
	c := d.cam(bundle)
	d.camMu.Lock()
	c.team, c.home, c.libs, c.url = "", "", "", ""
	d.camMu.Unlock()
}

// appHome is bundle's container, found once and then remembered. Finding it
// is a --terminate-existing launch, so a launch that copies files first does
// that before it calls this. It leaves c.libs alone: home is empty only at
// the start and after noteInstall or forgetApp, which clear libs themselves.
func (d *Device) appHome(ctx context.Context, bundle string) (string, error) {
	c := d.cam(bundle)
	d.camMu.Lock()
	home := c.home
	d.camMu.Unlock()
	if home != "" {
		return home, nil
	}
	h, err := d.phoneHome(ctx, bundle)
	if err != nil {
		return "", err
	}
	d.camMu.Lock()
	c.home = h
	d.camMu.Unlock()
	return h, nil
}

// copyShims copies every team's shim into bundle's container, unless this
// build's copies are there already. It does not need the container's path, so
// it runs before appHome: a copy that fails then leaves the app running.
func (d *Device) copyShims(ctx context.Context, bundle string, shims phoneShims) error {
	c := d.cam(bundle)
	d.camMu.Lock()
	libs := c.libs
	d.camMu.Unlock()
	if libs == shims.key {
		return nil
	}
	for _, team := range shims.sortedTeams() {
		if err := d.copyToApp(ctx, bundle, shims.teams[team], shims.libName(team)); err != nil {
			return err
		}
	}
	d.camMu.Lock()
	c.libs = shims.key
	d.camMu.Unlock()
	return nil
}

// appTeam is the team that signed bundle: from its install through loupe,
// or a probe launch that asks dyld which of the shim's copies it loaded.
func (d *Device) appTeam(ctx context.Context, bundle string) (string, error) {
	c := d.cam(bundle)
	d.camMu.Lock()
	team := c.team
	d.camMu.Unlock()
	if team != "" {
		return team, nil
	}
	shims, err := phoneShimsFor(ctx)
	if err != nil {
		return "", err
	}
	if err := d.copyShims(ctx, bundle, shims); err != nil {
		return "", err
	}
	home, err := d.appHome(ctx, bundle)
	if err != nil {
		return "", err
	}
	team, err = d.probeTeam(ctx, bundle, home, shims)
	if err != nil {
		return "", err
	}
	d.camMu.Lock()
	c.team = team
	d.camMu.Unlock()
	return team, nil
}

// loadedShimRE is DYLD_PRINT_LIBRARIES' line for a shim copy it loaded, as
// a phone on iOS 27 printed it:
//
//	dyld[76568]: <BB07FEB0-6050-3F0D-89FE-95BEA8B3F056> /private/var/mobile/Containers/Data/Application/29A1132C-C6AC-4AFF-8A51-42528712AA9D/Library/loupecam-2X56L589EV.dylib
//
// Anchored, so a line that only names a copy, such as dyld's refusal of
// one, names no team.
var loadedShimRE = lazyregexp.New(`^dyld\[\d+\]: (?:<[0-9A-Fa-f-]+> )?/\S*/Library/loupecam-([A-Z0-9]+)\.dylib\s*$`)

// probeTeam launches bundle with every team's shim copy inserted and
// DYLD_PRINT_LIBRARIES set, and reads the team off the copy dyld loaded.
// The shim does nothing without LOUPE_CAMERA_FILE. An app that ignores the
// environment prints no dyld line at all, and is not development-signed.
func (d *Device) probeTeam(ctx context.Context, bundle, home string, shims phoneShims) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env := []string{
		"DEVICECTL_CHILD_DYLD_PRINT_LIBRARIES=1",
		"DEVICECTL_CHILD_" + target.InsertLibrariesKey + "=" + strings.Join(shims.paths(home), ":"),
	}
	var team string
	var said bytes.Buffer
	var dyld, waited bool
	err := devicectlConsole(ctx, env, func(l string) bool {
		if m := loadedShimRE.FindStringSubmatch(l); m != nil {
			team = m[1]
			return false
		}
		if strings.HasPrefix(l, "dyld[") {
			dyld = true
		} else if said.Len() < 4096 {
			said.WriteString(l + "\n")
		}
		if strings.Contains(l, "Waiting for the application to terminate") {
			waited = true
			grace := consoleGrace
			go func() { time.Sleep(grace); cancel() }()
		}
		return true
	}, "device", "process", "launch", "--device", d.device(), "--terminate-existing", "--console", bundle)
	if team != "" {
		return team, nil
	}
	if devicectlNotInstalled(said.Bytes()) {
		return "", fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	if waited && !dyld {
		return "", fmt.Errorf("%s: %w", bundle, ErrNotDevSigned)
	}
	if err != nil {
		return "", fmt.Errorf("devicectl launch %s: %w", bundle, err)
	}
	return "", fmt.Errorf("%s: %w (tried %s)", bundle, ErrNoTeam, strings.Join(shims.sortedTeams(), ", "))
}

// appURL is bundle's app bundle as a file URL on the phone. devicectl
// lists developer apps by default; an app it lists only with
// --include-default-apps (App Store, system) is taken to be
// not development-signed, and appURL answers ErrNotDevSigned for it
// rather than claiming it isn't installed.
func (d *Device) appURL(ctx context.Context, bundle string) (string, error) {
	c := d.cam(bundle)
	d.camMu.Lock()
	u := c.url
	d.camMu.Unlock()
	if u != "" {
		return u, nil
	}
	u, err := d.findAppURL(ctx, bundle)
	if err != nil {
		return "", err
	}
	d.camMu.Lock()
	c.url = u
	d.camMu.Unlock()
	return u, nil
}

// findAppURL is bundle's URL from the phone's app list, asked every time:
// ErrNotDevSigned for an app only the default list has, and ErrAppNotInstalled
// for one in neither. It starts and stops nothing.
func (d *Device) findAppURL(ctx context.Context, bundle string) (string, error) {
	u, err := d.listedAppURL(ctx, bundle)
	if err != nil {
		return "", err
	}
	if u == "" {
		other, err := d.listedAppURL(ctx, bundle, "--include-default-apps")
		if err != nil {
			return "", err
		}
		if other != "" {
			return "", fmt.Errorf("%s: %w", bundle, ErrNotDevSigned)
		}
		return "", fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	return u, nil
}

// listedAppURL is bundle's URL from devicectl's app list with extra
// flags, or "" when the list leaves it out.
func (d *Device) listedAppURL(ctx context.Context, bundle string, extra ...string) (string, error) {
	raw, err := d.listedApps(ctx, append([]string{"--bundle-id", bundle}, extra...)...)
	if err != nil {
		return "", err
	}
	return parseAppURL(raw, bundle), nil
}

func (d *Device) listedApps(ctx context.Context, extra ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "loupe-phoneapp")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "apps.json")
	args := append([]string{"device", "info", "apps",
		"--device", d.device()}, extra...)
	if b, err := devicectl(ctx, nil, append(args, "-j", path)...); err != nil {
		return nil, fmt.Errorf("devicectl apps: %v: %s", err, strings.TrimSpace(string(b)))
	}
	d.ClearAppFileFailures()
	return os.ReadFile(path)
}

// parseAppURL is bundle's URL in devicectl's app list JSON, with a
// trailing slash, or "".
func parseAppURL(raw []byte, bundle string) string {
	var v struct {
		Result struct {
			Apps []struct {
				Bundle string `json:"bundleIdentifier"`
				URL    string `json:"url"`
			} `json:"apps"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	for _, a := range v.Result.Apps {
		if a.Bundle != bundle || a.URL == "" {
			continue
		}
		u := a.URL
		if !strings.HasSuffix(u, "/") {
			u += "/"
		}
		return u
	}
	return ""
}

var _ target.AppRunningChecker = (*Device)(nil)

// AppRunning implements target.AppRunningChecker: whether a process of
// bundle is running, one whose executable is inside its app bundle.
func (d *Device) AppRunning(ctx context.Context, bundle string) (bool, error) {
	u, err := d.appURL(ctx, bundle)
	if err != nil {
		return false, err
	}
	procs, err := d.processes(ctx)
	if err != nil {
		return false, err
	}
	for _, p := range procs {
		if strings.HasPrefix(p.Executable, u) {
			return true, nil
		}
	}
	return false, nil
}

// LaunchWith implements target.LaunchInjector: it copies each extension's
// files into bundle's container, launches it with their environment and,
// when an image is staged, the camera shim, and reads each extension's
// marker back. A marker without the launched pid is reported as loaded
// false rather than failing the launch.
func (d *Device) LaunchWith(ctx context.Context, bundle, activity string, exts []target.LaunchExtension) (*target.LaunchWithResult, error) {
	if err := d.CheckLaunch(bundle, activity); err != nil {
		return nil, err
	}
	for _, e := range exts {
		if err := e.Validate(target.LaunchIOSDevice); err != nil {
			return nil, fmt.Errorf("extension %s: %w", e.Name, err)
		}
	}
	if err := target.CheckPhoneLaunch(exts); err != nil {
		return nil, err
	}
	running, _ := d.AppRunning(ctx, bundle)
	running = d.takeStopped(bundle) || running
	l := phoneLaunch{exts: exts}
	if file := d.stagedCamera(); file != "" {
		shims, err := phoneShimsFor(ctx)
		if err != nil {
			return nil, err
		}
		l.camera, l.shims = file, shims
	}
	r, err := d.appLaunchRetry(ctx, bundle, l)
	if err != nil {
		return nil, err
	}
	res := &target.LaunchWithResult{LaunchResult: target.LaunchResult{PID: r.pid}, Relaunched: running}
	for i, e := range exts {
		res.With = append(res.With, target.LaunchedExtension{Name: e.Name, PID: r.pid, Loaded: r.loaded[i]})
	}
	return res, nil
}

// CheckLaunchOptions implements target.OptionLauncher: a phone takes args,
// env and relaunch, but no DYLD_INSERT_LIBRARIES, since dyld there loads
// only a library signed by the app's team, which reaches the app as a
// launch extension's file.
func (d *Device) CheckLaunchOptions(o target.LaunchOptions) error {
	if err := o.Check(); err != nil {
		return err
	}
	if _, ok := o.Env[target.InsertLibrariesKey]; ok {
		return fmt.Errorf("%w: env %s is for a launch extension on a physical iPhone, which signs the library with the app's team",
			target.ErrBadLaunchOptions, target.InsertLibrariesKey)
	}
	return nil
}

// LaunchWithOptions implements target.OptionLauncher. Any option starts a
// new process with devicectl's --terminate-existing, since a launch of a
// running app only brings it to the front, and that process never sees
// the arguments or the environment. The camera shim rides along when an
// image is staged, as it does for a launch with extensions.
func (d *Device) LaunchWithOptions(ctx context.Context, bundle, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	if err := d.CheckLaunch(bundle, activity); err != nil {
		return nil, false, err
	}
	if err := d.CheckLaunchOptions(o); err != nil {
		return nil, false, err
	}
	if o.Empty() {
		res, err := d.Launch(ctx, bundle, activity)
		return res, false, err
	}
	running, _ := d.AppRunning(ctx, bundle)
	l := phoneLaunch{args: o.Args, env: o.Env}
	if file := d.stagedCamera(); file != "" {
		shims, err := phoneShimsFor(ctx)
		if err != nil {
			return nil, false, err
		}
		l.camera, l.shims = file, shims
	}
	r, err := d.appLaunchRetry(ctx, bundle, l)
	if err != nil {
		return nil, false, err
	}
	if l.camera != "" && !r.shim {
		return nil, false, fmt.Errorf("%s: %w", bundle, ErrShimNotLoaded)
	}
	return &target.LaunchResult{PID: r.pid}, running, nil
}

var _ target.OptionLauncher = (*Device)(nil)

// phoneLaunch is what one launch of an app on a phone carries.
type phoneLaunch struct {
	camera string     // the staged image on this Mac, or "" for none
	shims  phoneShims // the camera shim's copies, when camera is set
	exts   []target.LaunchExtension
	args   []string          // the app's arguments, after its bundle ID
	env    map[string]string // the request's own env, set as given
}

// phoneLaunched is what came of it.
type phoneLaunched struct {
	pid  int
	shim bool // the camera shim's marker held pid
	// loaded is each extension's marker check, nil for one with none.
	loaded []*bool
}

// missed reports whether a marker came back without the pid.
func (r phoneLaunched) missed(camera bool) bool {
	if camera && !r.shim {
		return true
	}
	for _, b := range r.loaded {
		if b != nil && !*b {
			return true
		}
	}
	return false
}

// appLaunchRetry is appLaunch, run again after finding the container and
// the team again when a marker comes back without the pid: see forgetApp.
func (d *Device) appLaunchRetry(ctx context.Context, bundle string, l phoneLaunch) (phoneLaunched, error) {
	r, err := d.appLaunch(ctx, bundle, l)
	if err != nil || !r.missed(l.camera != "") {
		return r, err
	}
	d.forgetApp(bundle)
	return d.appLaunch(ctx, bundle, l)
}

// copyCamera puts the camera shim's copies and the staged image into
// bundle's container. A copy that fails says why: when the container is not
// known yet, the app list tells an app the phone will not take the shim in
// (ErrNotDevSigned) or one that is not installed (ErrAppNotInstalled), from
// no launch, so a running app stays as it was. Any other failure is the
// copy's own.
func (d *Device) copyCamera(ctx context.Context, bundle string, l phoneLaunch) error {
	err := d.copyShims(ctx, bundle, l.shims)
	if err == nil {
		err = d.copyToApp(ctx, bundle, l.camera, phoneCameraFile)
	}
	if err == nil {
		return nil
	}
	if _, aerr := d.appURL(ctx, bundle); errors.Is(aerr, ErrNotDevSigned) || errors.Is(aerr, target.ErrAppNotInstalled) {
		return aerr
	}
	return err
}

// checkKnownTeam refuses, before anything stops the app, a camera launch of
// an app whose team loupe already knows (from its own install or an earlier
// probe) and has no signed shim copy for. devicectl cannot name an app's
// team, so an app loupe knows nothing about is found out by launching it.
//
// The refusal repeats until the app changes, since the next call that found
// the team again would launch the app. What says it changed is the phone's app
// list, which reads without launching: a bundle URL that moved since the last
// refusal is a reinstall, so the team is dropped and found again; an app no
// longer listed is ErrAppNotInstalled (or ErrNotDevSigned), and its team is
// dropped too. The first refusal after loupe's own install has no URL to
// compare yet and records one, so an Xcode install between loupe's and that
// refusal is not seen: install again through loupe.
func (d *Device) checkKnownTeam(ctx context.Context, bundle string, shims phoneShims) error {
	c := d.cam(bundle)
	for {
		d.camMu.Lock()
		team := c.team
		d.camMu.Unlock()
		if team == "" || shims.teams[team] != "" {
			return nil
		}
		url, lerr := d.findAppURL(ctx, bundle)
		// Read, decide and clear under one lock, against the team that was
		// checked: an install through loupe that landed during the listing
		// recorded a newer team, which is checked in its turn rather than
		// wiped.
		d.camMu.Lock()
		if c.team != team {
			d.camMu.Unlock()
			continue
		}
		switch {
		case lerr != nil:
			if errors.Is(lerr, target.ErrAppNotInstalled) || errors.Is(lerr, ErrNotDevSigned) {
				c.team, c.home, c.libs, c.url = "", "", "", ""
			}
			d.camMu.Unlock()
			return lerr
		case c.url != "" && c.url != url:
			c.team, c.home, c.libs, c.url = "", "", "", url
			d.camMu.Unlock()
			return nil
		}
		c.url = url
		d.camMu.Unlock()
		return fmt.Errorf("%s: %w (team %s, copies for %s)", bundle, ErrNoTeam, team, strings.Join(shims.sortedTeams(), ", "))
	}
}

// appLaunch is one launch of bundle with l: the camera shim's copies and
// image go into the container, then each extension's files, the markers are
// emptied, the app is (re)launched with the environment, and the markers are
// read back.
//
// Finding the container is a --terminate-existing launch, and so is the real
// one, so the camera files are copied before the container is found: devicectl
// copies into an app by its bundle ID, and a copy that fails then returns
// before anything stops a running app. The extensions' files wait for the
// container (a Mach-O among them needs the team, found by a launch).
func (d *Device) appLaunch(ctx context.Context, bundle string, l phoneLaunch) (phoneLaunched, error) {
	r := phoneLaunched{loaded: make([]*bool, len(l.exts))}
	if l.camera != "" {
		if err := d.checkKnownTeam(ctx, bundle, l.shims); err != nil {
			return r, err
		}
		if err := d.copyCamera(ctx, bundle, l); err != nil {
			return r, err
		}
	}
	// Finding the container is a launch of its own, so a launch with
	// nothing to put in it skips it.
	home := ""
	if l.camera != "" || len(l.exts) > 0 {
		var err error
		if home, err = d.appHome(ctx, bundle); err != nil {
			return r, err
		}
	}
	var shims []string
	cameraFile := ""
	markers := []string{}
	if l.camera != "" {
		shims, cameraFile = l.shims.paths(home), phoneCameraFile
		markers = append(markers, phoneCameraMarker)
	}
	exts := make([]target.LaunchExtension, len(l.exts))
	for i, e := range l.exts {
		for _, f := range e.Files {
			src, err := d.launchFileSrc(ctx, bundle, f.Src)
			if err != nil {
				return r, fmt.Errorf("extension %s: %w", e.Name, err)
			}
			if err := d.copyToApp(ctx, bundle, src, f.Dst); err != nil {
				return r, fmt.Errorf("extension %s: %w", e.Name, err)
			}
		}
		if e.Marker != "" {
			markers = append(markers, e.Marker)
		}
		exts[i] = e
		exts[i].Env = resolveHome(e.Env, home)
	}
	// The request's env is the app's as given, with no @home to resolve.
	if len(l.env) > 0 {
		exts = append(exts, target.LaunchExtension{Name: "launch", Env: l.env})
	}
	env, err := launchEnv("DEVICECTL_CHILD_", shims, cameraFile, exts)
	if err != nil {
		return r, err
	}
	if len(markers) > 0 {
		empty, err := emptyFile()
		if err != nil {
			return r, err
		}
		for _, m := range markers {
			if err := d.copyToApp(ctx, bundle, empty, m); err != nil {
				return r, err
			}
		}
	}

	dir, err := os.MkdirTemp("", "loupe-phonelaunch")
	if err != nil {
		return r, err
	}
	defer os.RemoveAll(dir)
	js := filepath.Join(dir, "launch.json")
	args := []string{"device", "process", "launch", "--device", d.device(), "--terminate-existing", "-j", js, bundle}
	if len(l.args) > 0 {
		// The first -- ends devicectl's own options, so an argument such
		// as -j or --device reaches the app rather than devicectl.
		args = append(append(args, "--"), l.args...)
	}
	out, err := devicectl(ctx, env, args...)
	if err != nil && launchRaced(out) {
		// Same arguments and environment: nothing about the launch changed.
		time.Sleep(launchRaceRetry)
		out, err = devicectl(ctx, env, args...)
		if err != nil && launchRaced(out) {
			return r, fmt.Errorf("devicectl launch %s: %w: %s (the app may be quitting as it starts: see /api/crashes)",
				bundle, err, strings.TrimSpace(string(out)))
		}
	}
	if err != nil {
		if devicectlNotInstalled(out) {
			return r, fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
		}
		return r, fmt.Errorf("devicectl launch %s: %w: %s", bundle, err, strings.TrimSpace(string(out)))
	}
	d.ClearAppFileFailures()
	raw, _ := os.ReadFile(js)
	r.pid = launchPid(raw)

	if l.camera != "" {
		pid, stream := cameraMarker(d.readMarker(ctx, bundle, phoneCameraMarker), r.pid)
		r.shim = pid > 0
		if r.shim {
			c := d.cam(bundle)
			d.camMu.Lock()
			old := c.stream
			c.pid, c.stream = pid, stream
			d.camMu.Unlock()
			old.close()
		}
	}
	for i, e := range l.exts {
		if e.Marker != "" {
			ok := d.markerHolds(ctx, bundle, e.Marker, r.pid)
			r.loaded[i] = &ok
		}
	}
	return r, nil
}

// launchRaceRetry is how long appLaunch waits before launching again after
// devicectl answered CoreDeviceError 10004. A var so tests do not wait.
var launchRaceRetry = 500 * time.Millisecond

// launchRaced reports whether out is devicectl's CoreDeviceError 10004, "The
// process identifier of the launched application could not be determined. It
// may have already terminated." On a phone it was the answer to the first
// launch after loupe found the app's container with a console launch it then
// killed: the launch failed about 0.2s in, and the same launch a moment later
// went through. An app that quits as it starts gets the same answer.
func launchRaced(out []byte) bool {
	return bytes.Contains(out, []byte("CoreDeviceError error 10004"))
}

// markerRetry is how long markerHolds waits before reading an empty marker
// again. A var so tests do not wait.
var markerRetry = time.Second

// markerHolds reports whether rel in bundle's container holds pid, or any
// pid when the launch did not say which. The code that writes it runs
// before the app's main, so it is there by the time devicectl answers; one
// retry covers a slow start.
func (d *Device) markerHolds(ctx context.Context, bundle, rel string, pid int) bool {
	n, _ := strconv.Atoi(string(bytes.TrimSpace(d.readMarker(ctx, bundle, rel))))
	return n > 0 && (pid == 0 || n == pid)
}

func (d *Device) readMarker(ctx context.Context, bundle, rel string) []byte {
	var got []byte
	for i := 0; i < 2; i++ {
		got, _ = d.readFromApp(ctx, bundle, rel)
		if len(bytes.TrimSpace(got)) > 0 {
			break
		}
		if i == 0 {
			time.Sleep(markerRetry)
		}
	}
	return got
}

// resolveHome is env with "@home", as a whole value or its prefix before a
// slash, as home. Each part of DYLD_INSERT_LIBRARIES is resolved alone.
func resolveHome(env map[string]string, home string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if k == target.InsertLibrariesKey {
			parts := strings.Split(v, ":")
			for i, p := range parts {
				parts[i] = homePath(p, home)
			}
			out[k] = strings.Join(parts, ":")
			continue
		}
		out[k] = homePath(v, home)
	}
	return out
}

func homePath(v, home string) string {
	if v == target.HomeRef {
		return home
	}
	if rest, ok := strings.CutPrefix(v, target.HomeRef+"/"); ok {
		return home + "/" + rest
	}
	return v
}

// launchFileSrc is the file to copy for src: src itself, or for a Mach-O a
// copy signed by a local identity of the team that signed bundle, since
// dyld loads nothing else into it. Finding the team the first time
// launches the app. The extension's own file is never touched; the signed
// copy is cached by its content, team and identity.
func (d *Device) launchFileSrc(ctx context.Context, bundle, src string) (string, error) {
	macho, err := isMachO(src)
	if err != nil || !macho {
		return src, err
	}
	team, err := d.appTeam(ctx, bundle)
	if err != nil {
		return "", err
	}
	shims, err := phoneShimsFor(ctx)
	if err != nil {
		return "", err
	}
	id := shims.ids[team]
	if id == "" {
		return "", fmt.Errorf("%s (team %s): %w", bundle, team, ErrNoTeam)
	}
	return signedCopy(ctx, src, team, id)
}

// signedCacheAge is how long a signed copy no launch has used stays in the
// cache.
const signedCacheAge = 30 * 24 * time.Hour

// signedCacheMu keeps one launch's prune from removing a copy another
// launch has just found.
var signedCacheMu sync.Mutex

// signedCopy is src signed by identity, kept in loupe's cache by src's
// content, team and identity: a new identity for the same team, after a
// certificate is renewed or revoked, signs a new copy. The copy is renamed
// into place whole, so one that exists was signed. A hit marks it used; a
// miss drops copies unused for signedCacheAge.
func signedCopy(ctx context.Context, src, team, identity string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "loupe", "launch-signed")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, hex.EncodeToString(h.Sum(nil))[:32]+"-"+team+"-"+identity[:min(8, len(identity))])
	// Marking the copy used is the lookup: a copy that is gone fails it and
	// is signed again.
	signedCacheMu.Lock()
	now := time.Now()
	hit := os.Chtimes(dst, now, now) == nil
	if !hit {
		pruneSignedCache(dir, now.Add(-signedCacheAge))
	}
	signedCacheMu.Unlock()
	if hit {
		return dst, nil
	}
	tmp, err := os.CreateTemp(dir, "signing-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := io.Copy(tmp, f); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if b, err := codesignSign(ctx, identity, tmp.Name()); err != nil {
		return "", fmt.Errorf("sign %s for team %s: %v: %s", filepath.Base(src), team, err, strings.TrimSpace(string(b)))
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", err
	}
	return dst, nil
}

// pruneSignedCache removes the copies in dir last used before cutoff, and
// signings left behind before it.
func pruneSignedCache(dir string, cutoff time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// isMachO reports whether path starts with a Mach-O or universal binary's
// magic. A universal binary's magic is a Java class file's too; a class
// file's version, where a universal binary counts its slices, is 45 or
// more.
func isMachO(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var b [8]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return false, nil
	}
	switch binary.BigEndian.Uint32(b[:4]) {
	case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe:
		return true, nil
	case 0xcafebabe, 0xcafebabf:
		return binary.BigEndian.Uint32(b[4:]) < 45, nil
	}
	return false, nil
}

var (
	_ target.LaunchInjector     = (*Device)(nil)
	_ target.AppLaunchFacter    = (*Device)(nil)
	_ target.LaunchWithBudgeter = (*Device)(nil)
)
