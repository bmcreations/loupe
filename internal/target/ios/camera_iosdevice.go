package ios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target"
)

// A phone's camera is fed by the same shim as a simulator's, which works
// because dyld honours DYLD_INSERT_LIBRARIES in a development-signed app
// (one with get-task-allow), the way Xcode's Main Thread Checker gets in.
// devicectl passes DEVICECTL_CHILD_* to the launched app as its environment,
// and the shim and the image go into the app's data container with
// `devicectl device copy to`. Measured on an iPhone 16 Pro on iOS 27.2:
//
//   - dyld refuses a library signed by a team other than the app's (library
//     validation), and skips it without a word, as it does a path that is
//     not there. So the shim is signed once per local Apple Development
//     identity's team, and every copy goes into the insert list: the one
//     that matches loads.
//   - DYLD_INSERT_LIBRARIES wants an absolute path, and devicectl does not
//     say where a data container is. dyld does: with DYLD_PRINT_ENV set it
//     prints the app's environment, HOME included, to the console.
//   - An App Store, TestFlight or enterprise build has no get-task-allow, so
//     dyld ignores the whole environment and prints nothing.
//
// The shim writes the pid it loaded into next to the image, and loupe reads
// it back after the launch: dyld's silence is otherwise the only answer.

const (
	// phoneCameraFile is the image, relative to the app's home, where
	// the shim resolves LOUPE_CAMERA_FILE.
	phoneCameraFile = "Library/Caches/loupe-camera.png"
	// phoneCameraMarker is what the shim writes its pid to.
	phoneCameraMarker = phoneCameraFile + ".loaded"
)

// ErrNotDevSigned is a phone app that dyld will not inject into: neither
// the camera nor a launch extension can reach it.
var ErrNotDevSigned = errors.New("the app is not development-signed (no get-task-allow), so iOS ignores the launch environment loupe gives it")

// ErrShimNotLoaded is a launch that went through but without the shim.
var ErrShimNotLoaded = errors.New("the app launched without the camera shim: no local Apple Development identity matches the team that signed it")

// phoneCam is what loupe knows about one app on a phone.
type phoneCam struct {
	stream *cameraStream
	home   string // the data container's absolute path on the phone
	libs   string // the shim build whose copies are in the container
	pid    int    // the process launched with the shim
	// team signed the app, from its install through loupe or a probe
	// launch; "" until one says.
	team string
	// url is the app bundle's file URL on the phone, which its running
	// process's executable is under. It moves with home on a reinstall.
	url string
	// stopped is set when AppLaunchFacts's probe stopped the running app,
	// so the launch that follows still answers relaunched.
	stopped bool
}

// phoneShims is the shim built for iphoneos and signed by each local Apple
// Development identity, one copy per team.
type phoneShims struct {
	key   string            // the unsigned build and the identities that signed it: shimKey
	teams map[string]string // team ID -> signed copy
	ids   map[string]string // team ID -> the identity that signed it
}

// phoneShimsFor is loupecamPhoneShims. A var so tests need neither Xcode
// nor a signing identity.
var phoneShimsFor = loupecamPhoneShims

// identityRE matches a line of `security find-identity -v -p codesigning`.
var identityRE = lazyregexp.New(`^\s*\d+\)\s+([0-9A-F]{40})\s+"Apple Development: `)

// parseIdentities returns the Apple Development identities' hashes, each
// once. security lists an identity once per keychain that holds it, and a
// repeat would sign the copy already kept for its team and then remove it as
// that team's second copy.
func parseIdentities(out string) []string {
	var ids []string
	for _, l := range strings.Split(out, "\n") {
		if m := identityRE.FindStringSubmatch(l); m != nil && !slices.Contains(ids, m[1]) {
			ids = append(ids, m[1])
		}
	}
	return ids
}

// teamRE is codesign -dv's TeamIdentifier line.
var teamRE = lazyregexp.New(`(?m)^TeamIdentifier=(\w+)$`)

var (
	phoneShimMu sync.Mutex
	phoneShimAt phoneShims
)

// listIdentities is this Mac's valid Apple Development identities, from
// `security find-identity`, which takes about 40ms. A var so tests need no
// keychain.
var listIdentities = func(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "security", "find-identity", "-v", "-p", "codesigning").Output()
	if err != nil {
		return nil, fmt.Errorf("%w: list signing identities: %v", target.ErrCameraShim, err)
	}
	return parseIdentities(string(out)), nil
}

// loupecamPhoneShims builds the shim for iphoneos and signs a copy with each
// local Apple Development identity, keeping one per team.
func loupecamPhoneShims(ctx context.Context) (phoneShims, error) {
	lib, err := loupecamBuild(ctx, "iphoneos")
	if err != nil {
		return phoneShims{}, err
	}
	return phoneShimsSigned(ctx, lib)
}

// phoneShimsSigned is lib signed with each identity the keychain lists now.
// The copies are reused while the list stays the same and every copy is still
// on disk, and signed again when it changes or one is gone (a cleared cache
// leaves the same content-hashed path to rebuild to), so a renewed
// certificate, an identity added for another team, or a deleted copy works
// without restarting loupe.
func phoneShimsSigned(ctx context.Context, lib string) (phoneShims, error) {
	ids, err := listIdentities(ctx)
	if err != nil {
		return phoneShims{}, err
	}
	phoneShimMu.Lock()
	defer phoneShimMu.Unlock()
	if phoneShimAt.key == shimKey(lib, ids) && phoneShimAt.onDisk() {
		return phoneShimAt, nil
	}
	shims, err := signPhoneShims(ctx, lib, ids)
	if err != nil {
		return phoneShims{}, err
	}
	phoneShimAt = shims
	return shims, nil
}

// onDisk reports whether p has a copy and every copy still exists.
func (p phoneShims) onDisk() bool {
	if len(p.teams) == 0 {
		return false
	}
	for _, f := range p.teams {
		if _, err := os.Stat(f); err != nil {
			return false
		}
	}
	return true
}

// shimKey names lib signed with ids, in any order. copyShims compares it
// with what an app holds, so a new identity copies again too.
func shimKey(lib string, ids []string) string {
	return lib + "|" + strings.Join(slices.Sorted(slices.Values(ids)), ",")
}

// signPhoneShims signs a copy of lib with each of ids, keeping one per
// team. No identity, or none that names a team, is ErrNoTeam: the request
// can be fixed by adding one to the keychain. A copy codesign refuses is
// ErrCameraShim, this Mac's failure.
//
// Each copy is signed under a temporary name and renamed into place, so a
// copy at its final name is whole and signed, and nothing removes one: a
// repeated identity or a second identity for a team removes its own
// temporary file only.
func signPhoneShims(ctx context.Context, lib string, ids []string) (phoneShims, error) {
	if len(ids) == 0 {
		return phoneShims{}, noIdentity("this Mac's keychain has no Apple Development identity to sign a library for the phone with")
	}
	raw, err := os.ReadFile(lib)
	if err != nil {
		return phoneShims{}, err
	}
	shims := phoneShims{key: shimKey(lib, ids), teams: map[string]string{}, ids: map[string]string{}}
	base := strings.TrimSuffix(lib, ".dylib")
	var seen []string
	for _, id := range ids {
		if slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		tmp, err := signedTemp(ctx, lib, raw, id)
		if err != nil {
			return phoneShims{}, err
		}
		team := codesignTeam(ctx, tmp)
		if team == "" || shims.teams[team] != "" {
			os.Remove(tmp)
			continue
		}
		final := base + "-" + id[:8] + ".dylib"
		if err := os.Rename(tmp, final); err != nil {
			os.Remove(tmp)
			return phoneShims{}, err
		}
		shims.teams[team] = final
		shims.ids[team] = id
	}
	if len(shims.teams) == 0 {
		return phoneShims{}, noIdentity("no Apple Development identity in this Mac's keychain names a team to sign a library for the phone with")
	}
	return shims, nil
}

// signedTemp writes raw, lib's bytes, to a temporary file next to lib and
// signs it with id. A failed write or signature removes the file.
func signedTemp(ctx context.Context, lib string, raw []byte, id string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(lib), "signing-")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	_, err = f.Write(raw)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o755)
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	if b, err := codesignSign(ctx, id, tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("%w: sign with %s: %v: %s", target.ErrCameraShim, id[:8], err, strings.TrimSpace(string(b)))
	}
	return tmp, nil
}

// noIdentity is ErrNoTeam for a keychain with nothing to sign with, in its
// own words.
type noIdentity string

func (e noIdentity) Error() string { return string(e) }
func (noIdentity) Unwrap() error   { return ErrNoTeam }

// libName is a team's shim copy's name in the container.
func (p phoneShims) libName(team string) string { return "Library/loupecam-" + team + ".dylib" }

// paths is every team's copy's absolute path in a container at home, in
// sortedTeams' order.
func (p phoneShims) paths(home string) []string {
	var out []string
	for _, team := range p.sortedTeams() {
		out = append(out, home+"/"+p.libName(team))
	}
	return out
}

// sortedTeams is the teams in a stable order.
func (p phoneShims) sortedTeams() []string {
	t := make([]string, 0, len(p.teams))
	for k := range p.teams {
		t = append(t, k)
	}
	sort.Strings(t)
	return t
}

// homeRE is dyld's DYLD_PRINT_ENV line for HOME.
var homeRE = lazyregexp.New(`dyld\[\d+\]: HOME=(/\S+)`)

// phoneHome finds bundle's data container by launching it once with
// DYLD_PRINT_ENV and reading HOME off the console. Stopping devicectl ends
// that launch too; the real one follows. An app dyld will not take an
// environment from prints nothing, which is ErrNotDevSigned.
func (d *Device) phoneHome(ctx context.Context, bundle string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var home string
	var said bytes.Buffer
	err := devicectlConsole(ctx, []string{"DEVICECTL_CHILD_DYLD_PRINT_ENV=1"}, func(l string) bool {
		if m := homeRE.FindStringSubmatch(l); m != nil {
			home = m[1]
			return false
		}
		if said.Len() < 4096 {
			said.WriteString(l + "\n")
		}
		// The app is up and dyld has had its say without HOME.
		if strings.Contains(l, "Waiting for the application to terminate") {
			grace := consoleGrace
			go func() { time.Sleep(grace); cancel() }()
		}
		return true
	}, "device", "process", "launch", "--device", d.device(), "--terminate-existing", "--console", bundle)
	if home != "" {
		d.ClearAppFileFailures()
		return home, nil
	}
	if err != nil && said.Len() == 0 {
		return "", fmt.Errorf("devicectl launch %s: %w", bundle, err)
	}
	if devicectlNotInstalled(said.Bytes()) {
		return "", fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	}
	if strings.Contains(said.String(), "Waiting for the application") {
		return "", fmt.Errorf("%s: %w", bundle, ErrNotDevSigned)
	}
	if said.Len() == 0 {
		// Seen with the phone at its passcode screen: devicectl neither
		// launches nor says why.
		return "", fmt.Errorf("devicectl launch %s: no answer in 30s; is the phone locked?", bundle)
	}
	return "", fmt.Errorf("devicectl launch %s: %s", bundle, strings.TrimSpace(said.String()))
}

// copyToApp copies a local file into bundle's data container at rel. A
// source missing on this Mac fails here, before devicectl runs, so its
// wording does not decide what the caller sees.
func (d *Device) copyToApp(ctx context.Context, bundle, src, rel string) error {
	if _, err := os.Stat(src); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("devicectl copy to %s: local file %s is missing", bundle, src)
		}
		return fmt.Errorf("devicectl copy to %s: local file %s: %v", bundle, src, err)
	}
	b, err := devicectl(ctx, nil, "device", "copy", "to",
		"--device", d.device(), "--domain-type", "appDataContainer", "--domain-identifier", bundle,
		"--source", src, "--destination", rel)
	if err != nil {
		return copyError("to", bundle, rel, b, err)
	}
	d.ClearAppFileFailures()
	return nil
}

// readFromApp reads rel out of bundle's data container.
func (d *Device) readFromApp(ctx context.Context, bundle, rel string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "loupe-phonecam")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dst := filepath.Join(dir, "f")
	if err := d.copyFromAppDevicectl(ctx, bundle, rel, dst); err != nil {
		return nil, err
	}
	return os.ReadFile(dst)
}

// copyFromAppDevicectl copies rel out of bundle's data container to the local file
// dst.
func (d *Device) copyFromAppDevicectl(ctx context.Context, bundle, rel, dst string) error {
	b, err := devicectl(ctx, nil, "device", "copy", "from",
		"--device", d.device(), "--domain-type", "appDataContainer", "--domain-identifier", bundle,
		"--source", rel, "--destination", dst)
	if err != nil {
		return copyError("from", bundle, rel, b, err)
	}
	d.ClearAppFileFailures()
	return nil
}

// emptyFile is a zero-byte file to copy over one on the phone: devicectl
// has no way to delete a file. The shim reads an empty image as none.
func emptyFile() (string, error) {
	dir, err := target.CameraDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "empty")
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		return "", err
	}
	return p, nil
}

// launchPid reads the pid out of `devicectl device process launch -j`.
func launchPid(raw []byte) int {
	var v struct {
		Result struct {
			Process struct {
				ProcessIdentifier int `json:"processIdentifier"`
			} `json:"process"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	return v.Result.Process.ProcessIdentifier
}

// phoneProc is one of the phone's running processes.
type phoneProc struct {
	PID        int    `json:"processIdentifier"`
	Executable string `json:"executable"`
}

// processes is the phone's running processes.
func (d *Device) processes(ctx context.Context) ([]phoneProc, error) {
	dir, err := os.MkdirTemp("", "loupe-phonecam")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "p.json")
	if b, err := devicectl(ctx, nil, "device", "info", "processes",
		"--device", d.device(), "-j", path); err != nil {
		return nil, fmt.Errorf("devicectl processes: %v: %s", err, strings.TrimSpace(string(b)))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d.ClearAppFileFailures()
	return parseProcesses(raw), nil
}

// runningPids is the phone's running processes' pids.
func (d *Device) runningPids(ctx context.Context) (map[int]bool, error) {
	procs, err := d.processes(ctx)
	if err != nil {
		return nil, err
	}
	pids := map[int]bool{}
	for _, p := range procs {
		pids[p.PID] = true
	}
	return pids, nil
}

func parseProcesses(raw []byte) []phoneProc {
	var v struct {
		Result struct {
			RunningProcesses []phoneProc `json:"runningProcesses"`
		} `json:"result"`
	}
	json.Unmarshal(raw, &v)
	return v.Result.RunningProcesses
}

func parseRunningPids(raw []byte) map[int]bool {
	pids := map[int]bool{}
	for _, p := range parseProcesses(raw) {
		pids[p.PID] = true
	}
	return pids
}

// liveCams is the apps launched with the shim that are still running,
// forgetting the pids of the ones that are not.
func (d *Device) liveCams(ctx context.Context) ([]string, error) {
	d.camMu.Lock()
	n := 0
	for _, c := range d.cams {
		if c.pid > 0 {
			n++
		}
	}
	d.camMu.Unlock()
	if n == 0 {
		return nil, nil
	}
	pids, err := d.runningPids(ctx)
	if err != nil {
		return nil, err
	}
	d.camMu.Lock()
	defer d.camMu.Unlock()
	var live []string
	for b, c := range d.cams {
		if c.pid > 0 && pids[c.pid] {
			live = append(live, b)
		} else {
			c.stream.close()
			c.stream = nil
			c.pid = 0
		}
	}
	sort.Strings(live)
	return live, nil
}

func (d *Device) cam(bundle string) *phoneCam {
	d.camMu.Lock()
	defer d.camMu.Unlock()
	if d.cams == nil {
		d.cams = map[string]*phoneCam{}
	}
	c := d.cams[bundle]
	if c == nil {
		c = &phoneCam{}
		d.cams[bundle] = c
	}
	return c
}

func (d *Device) cameraName() string { return "ios-" + d.Info().UDID }

// stagedCamera is the phone's staged image on this Mac, or "".
func (d *Device) stagedCamera() string {
	path, err := target.CameraFile(d.cameraName())
	if err != nil {
		return ""
	}
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// SetCamera implements CameraFeeder. The image is staged on this Mac and
// sent directly to a connected camera helper when possible. Older helpers
// and disconnected phones still receive the file via devicectl.
func (d *Device) SetCamera(ctx context.Context, png []byte) (target.CameraApplies, error) {
	if d.streamCamera(ctx, png) {
		path, err := target.CameraFile(d.cameraName())
		if err != nil {
			return "", err
		}
		return target.CameraLive, target.WriteCameraFile(path, png)
	}
	// Built and signed now, so a missing Xcode or identity fails here
	// rather than at the launch.
	if _, err := phoneShimsFor(ctx); err != nil {
		return "", err
	}
	path, err := target.CameraFile(d.cameraName())
	if err != nil {
		return "", err
	}
	if err := target.WriteCameraFile(path, png); err != nil {
		return "", err
	}
	return d.pushCamera(ctx, path)
}

// ClearCamera implements CameraFeeder. Running apps with the shim see black;
// the next launch of each is a plain one.
func (d *Device) ClearCamera(ctx context.Context) (target.CameraApplies, error) {
	path, err := target.CameraFile(d.cameraName())
	if err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if d.streamCamera(ctx, nil) {
		return target.CameraLive, nil
	}
	empty, err := emptyFile()
	if err != nil {
		return "", err
	}
	return d.pushCamera(ctx, empty)
}

// pushCamera copies src over the image in each running app with the shim.
func (d *Device) pushCamera(ctx context.Context, src string) (target.CameraApplies, error) {
	live, err := d.liveCams(ctx)
	if err != nil {
		return "", err
	}
	for _, b := range live {
		if err := d.copyToApp(ctx, b, src, phoneCameraFile); err != nil {
			return "", err
		}
	}
	if len(live) > 0 {
		return target.CameraLive, nil
	}
	return target.CameraOnLaunch, nil
}

// LaunchBudget implements LaunchBudgeter: a launch that gives an app the
// shim is a handful of devicectl calls, each a few seconds over Wi-Fi.
func (d *Device) LaunchBudget() time.Duration {
	if d.stagedCamera() == "" {
		return 0
	}
	return 2 * time.Minute
}

// cameraLaunch is how Launch starts bundle while an image is staged: the
// shims and the image are copied into its container and it is relaunched
// with them in its environment, then the shim's marker is read back. It
// reports false when there is nothing staged or the running app already has
// the shim, and the launch should be a plain one.
func (d *Device) cameraLaunch(ctx context.Context, bundle string) (bool, error) {
	file := d.stagedCamera()
	if file == "" {
		return false, nil
	}
	if live, err := d.liveCams(ctx); err == nil {
		for _, b := range live {
			if b == bundle {
				return false, nil
			}
		}
	}
	shims, err := phoneShimsFor(ctx)
	if err != nil {
		return true, err
	}
	r, err := d.appLaunchRetry(ctx, bundle, phoneLaunch{camera: file, shims: shims})
	if err != nil {
		return true, err
	}
	if !r.shim {
		return true, fmt.Errorf("%s: %w", bundle, ErrShimNotLoaded)
	}
	return true, nil
}
