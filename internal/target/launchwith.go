package target

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// LaunchInjector is a Launcher that can start an app with what extensions
// ask a launch to carry: environment variables on an iOS simulator, a JVMTI
// agent and an adb reverse on Android. It is its own interface, not a wider
// Launch, so every other Launcher refuses a launch with extensions by not
// implementing it. See docs/extensions.md, "Launch-time injection".
type LaunchInjector interface {
	Launcher
	// LaunchFacts is what an extension is told about the target before it
	// answers: the platform and the facts that pick its build.
	LaunchFacts(ctx context.Context) (LaunchFacts, error)
	// LaunchWith launches app the way Launch does, carrying exts, which
	// have passed Validate for the platform LaunchFacts named.
	LaunchWith(ctx context.Context, app, activity string, exts []LaunchExtension) (*LaunchWithResult, error)
}

// AppLaunchFacter is a LaunchInjector whose facts depend on the app: a
// physical iPhone, which names the team that signed it. A launch asks it
// instead of LaunchFacts, within the LaunchWithBudget when there is one:
// finding the team can launch the app.
type AppLaunchFacter interface {
	AppLaunchFacts(ctx context.Context, app string) (LaunchFacts, error)
}

// LaunchWithBudgeter is a LaunchInjector whose launch with extensions can
// take longer than the ordinary budget for one.
type LaunchWithBudgeter interface {
	LaunchWithBudget() time.Duration
}

// The platforms a LaunchFacts names.
const (
	LaunchIOSSimulator = "ios-simulator"
	LaunchIOSDevice    = "ios-device"
	LaunchAndroid      = "android"
	// LaunchRevylIOS is an iOS simulator in Revyl's cloud. It takes launch
	// arguments and a tunnel back to this Mac, not an environment.
	LaunchRevylIOS = "revyl-ios"
)

// LaunchFacts describes a target to an extension. UDID and IOSVersion are
// set for an iOS simulator and a physical iPhone, Team for a physical
// iPhone, and ABI and SDK for Android. A Revyl iOS simulator sets
// IOSVersion only.
type LaunchFacts struct {
	Platform   string
	UDID       string
	IOSVersion string
	// Team is the team ID that signed the app, which every library dyld
	// loads into it must be signed by too.
	Team string
	ABI  string
	SDK  int
}

// LaunchExtension is one extension's part of a launch.
type LaunchExtension struct {
	// Name is the extension's registered name. Android names the agent's
	// files on the device after it, so the device paths never come from the
	// extension.
	Name string
	// Env is an iOS launch environment, without the SIMCTL_CHILD_ or
	// DEVICECTL_CHILD_ prefix. On a physical iPhone "@home" in a value is
	// the app's data container, and each DYLD_INSERT_LIBRARIES part is
	// "@home/" and one of Files' Dst.
	Env map[string]string
	// Agent is a JVMTI agent to attach to an Android app after it starts.
	Agent *LaunchAgent
	// Reverse is the localabstract socket name an Android launch reverses
	// to ReversePort on this Mac. ReversePort is the port of the
	// extension's registered URL, never one the extension answered with.
	Reverse     string
	ReversePort int
	// Relay serves Reverse with loupe's relay under run-as in place of adb
	// reverse, which an app cannot connect to on Firebase Device Streaming.
	// loupe sets it, never the extension.
	Relay bool
	// Files are copied into a physical iPhone app's data container before
	// the launch. Env values name the container as "@home".
	Files []LaunchFile
	// Marker is a file in the container, relative to it, that loupe empties
	// before the launch and reads back after it: the extension's code
	// writes the pid it loaded into there. A physical iPhone only.
	Marker string
	// Args are launch arguments for a Revyl iOS app, in "-Key value" pairs,
	// each element passed as one --launch-arg in order.
	Args []string
	// Tunnel asks for a tunnel from the Revyl device to TunnelPort on this
	// Mac before the launch. TunnelPort is the port of the extension's
	// registered tunnelUrl, never one the extension answered with.
	Tunnel     bool
	TunnelPort int
}

// LaunchFile is one file a launch copies into a physical iPhone app's data
// container: Src on this Mac to Dst, relative to the container.
type LaunchFile struct {
	Src string
	Dst string
}

// LaunchAgent is a JVMTI agent: the .so and the dex on this Mac, and the
// options loupe passes to Agent_OnAttach. An option value may name the
// dex's device path as "@dex".
type LaunchAgent struct {
	SO      string
	Dex     string
	Options map[string]string
}

// LaunchWithResult is a launch with extensions. Relaunched says the app was
// running and was started again, which an iOS simulator always does so the
// app picks up its environment.
type LaunchWithResult struct {
	LaunchResult
	Relaunched bool
	With       []LaunchedExtension
}

// LaunchedExtension is what one extension's part of a launch did. Attached
// is true when loupe attached the agent, "already" when it had attached it
// to this process before, and nil when the extension asked for no agent.
// Skipped is why the launch went ahead without the extension; the other
// fields are then empty.
//
// Loaded is set for an extension that named a marker: true when the marker
// held the launched pid.
type LaunchedExtension struct {
	Name     string `json:"name"`
	PID      int    `json:"pid,omitempty"`
	Attached any    `json:"attached,omitempty"`
	Skipped  string `json:"skipped,omitempty"`
	Loaded   *bool  `json:"loaded,omitempty"`
}

// DebuggableChecker is a target that can tell whether an app takes an
// agent: on Android, whether run-as enters it. A launch asks before it asks
// any extension, so an app that cannot load one is launched without it.
type DebuggableChecker interface {
	Debuggable(ctx context.Context, app string) (bool, error)
}

// AttachedAlready is LaunchedExtension.Attached for an agent loupe had
// attached to the same process before.
const AttachedAlready = "already"

// ErrBadLaunchSpec is an extension's launch spec that fails a check, so
// nothing was launched.
var ErrBadLaunchSpec = errors.New("bad launch spec")

var (
	launchEnvKeyRE    = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	launchOptKeyRE    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	launchOptValueRE  = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,200}$`)
	launchReverseRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	launchExtensionRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

const (
	maxLaunchEnvKeys     = 16
	maxLaunchEnvValueLen = 1024
	// MaxLaunchFiles and MaxLaunchFilesBytes bound one extension's files:
	// each is a devicectl copy, a second or more over Wi-Fi.
	MaxLaunchFiles      = 16
	MaxLaunchFilesBytes = 128 << 20
)

// HomeRef in an env value stands for the app's data container on a physical
// iPhone: the whole value, or its prefix followed by a slash.
const HomeRef = "@home"

// InsertLibrariesKey is dyld's insert list, the one key whose value is a
// list of files: loupe checks each and joins it with the camera shim's.
const InsertLibrariesKey = "DYLD_INSERT_LIBRARIES"

// ReservedLaunchEnv is a key loupe sets itself and an extension may not.
const ReservedLaunchEnv = "LOUPE_CAMERA_FILE"

// Validate checks e for platform: every rule in docs/extensions.md,
// "Launch-time injection", and that it asks for something the platform
// does. A spec with nothing for the platform is an error, never a plain
// launch. Errors wrap ErrBadLaunchSpec.
func (e LaunchExtension) Validate(platform string) error {
	if !launchExtensionRE.MatchString(e.Name) {
		return fmt.Errorf("%w: extension name %q", ErrBadLaunchSpec, e.Name)
	}
	if platform != LaunchIOSDevice && (len(e.Files) != 0 || e.Marker != "") {
		return fmt.Errorf("%w: files and marker are for a physical iPhone only", ErrBadLaunchSpec)
	}
	if platform != LaunchRevylIOS && (len(e.Args) != 0 || e.Tunnel) {
		return fmt.Errorf("%w: args and tunnel are for a Revyl iOS simulator only", ErrBadLaunchSpec)
	}
	switch platform {
	case LaunchRevylIOS:
		if len(e.Env) != 0 || e.Agent != nil || e.Reverse != "" {
			return fmt.Errorf("%w: a Revyl iOS simulator takes args and a tunnel, not env, an agent or a reverse", ErrBadLaunchSpec)
		}
		if len(e.Args) == 0 {
			return fmt.Errorf("%w: no args for a Revyl iOS simulator", ErrBadLaunchSpec)
		}
		if e.Tunnel && (e.TunnelPort < 1 || e.TunnelPort > 65535) {
			return fmt.Errorf("%w: tunnel port %d", ErrBadLaunchSpec, e.TunnelPort)
		}
		return CheckLaunchArgPairs(e.Args)
	case LaunchIOSDevice:
		if e.Agent != nil || e.Reverse != "" {
			return fmt.Errorf("%w: an iOS device takes env and files, not an agent or a reverse", ErrBadLaunchSpec)
		}
		if len(e.Env) == 0 {
			return fmt.Errorf("%w: no env for an iOS device", ErrBadLaunchSpec)
		}
		if err := checkLaunchFiles(e.Files, e.Marker); err != nil {
			return err
		}
		return checkLaunchEnv(e.Env, e.Files, true)
	case LaunchIOSSimulator:
		if e.Agent != nil || e.Reverse != "" {
			return fmt.Errorf("%w: an iOS simulator takes env, not an agent or a reverse", ErrBadLaunchSpec)
		}
		if len(e.Env) == 0 {
			return fmt.Errorf("%w: no env for an iOS simulator", ErrBadLaunchSpec)
		}
		return checkLaunchEnv(e.Env, nil, false)
	case LaunchAndroid:
		if len(e.Env) != 0 {
			return fmt.Errorf("%w: Android takes an agent or a reverse, not env", ErrBadLaunchSpec)
		}
		if e.Agent == nil && e.Reverse == "" {
			return fmt.Errorf("%w: no agent or reverse for Android", ErrBadLaunchSpec)
		}
		if e.Agent != nil {
			if err := e.Agent.check(); err != nil {
				return err
			}
		}
		if e.Reverse != "" {
			if !launchReverseRE.MatchString(e.Reverse) {
				return fmt.Errorf("%w: reverse %q must match %s", ErrBadLaunchSpec, e.Reverse, launchReverseRE)
			}
			if e.ReversePort < 1 || e.ReversePort > 65535 {
				return fmt.Errorf("%w: reverse port %d", ErrBadLaunchSpec, e.ReversePort)
			}
		}
		return nil
	}
	return fmt.Errorf("%w: unknown platform %q", ErrBadLaunchSpec, platform)
}

// Bounds on one extension's launch arguments. Each element is one
// --launch-arg on the revyl command line, so the total stays well inside
// what a command line can carry.
const (
	MaxLaunchArgPairs    = 16
	MaxLaunchArgBytes    = 4096
	maxLaunchArgKeyLen   = 64
	maxLaunchArgValueLen = 1024
)

var launchArgKeyRE = regexp.MustCompile(`^-[A-Za-z][A-Za-z0-9]*$`)

// CheckLaunchArgPairs checks launch arguments as "-Key value" pairs: an even
// count, at most MaxLaunchArgPairs pairs and MaxLaunchArgBytes in all, each
// key matching ^-[A-Za-z][A-Za-z0-9]*$ and each value free of control
// characters. Errors wrap ErrBadLaunchSpec.
func CheckLaunchArgPairs(args []string) error {
	if len(args)%2 != 0 {
		return fmt.Errorf("%w: %d args, which must come in -Key value pairs", ErrBadLaunchSpec, len(args))
	}
	if len(args)/2 > MaxLaunchArgPairs {
		return fmt.Errorf("%w: %d arg pairs, at most %d", ErrBadLaunchSpec, len(args)/2, MaxLaunchArgPairs)
	}
	total := 0
	for i := 0; i < len(args); i += 2 {
		k, v := args[i], args[i+1]
		if len(k) > maxLaunchArgKeyLen || !launchArgKeyRE.MatchString(k) {
			return fmt.Errorf("%w: arg key %q must match %s, at most %d bytes", ErrBadLaunchSpec, k, launchArgKeyRE, maxLaunchArgKeyLen)
		}
		if len(v) > maxLaunchArgValueLen {
			return fmt.Errorf("%w: arg %s's value is %d bytes, at most %d", ErrBadLaunchSpec, k, len(v), maxLaunchArgValueLen)
		}
		for _, r := range v {
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
				return fmt.Errorf("%w: arg %s's value holds a control character", ErrBadLaunchSpec, k)
			}
		}
		total += len(k) + len(v)
	}
	if total > MaxLaunchArgBytes {
		return fmt.Errorf("%w: args total %d bytes, at most %d", ErrBadLaunchSpec, total, MaxLaunchArgBytes)
	}
	return nil
}

// checkLaunchEnv checks env. On a phone each DYLD_INSERT_LIBRARIES part must
// be one of files in the container, as "@home/<dst>": dyld skips a path on
// this Mac without a word. Elsewhere each part is a file on this Mac.
func checkLaunchEnv(env map[string]string, files []LaunchFile, phone bool) error {
	if len(env) > maxLaunchEnvKeys {
		return fmt.Errorf("%w: %d env keys, at most %d", ErrBadLaunchSpec, len(env), maxLaunchEnvKeys)
	}
	for k, v := range env {
		if !launchEnvKeyRE.MatchString(k) {
			return fmt.Errorf("%w: env key %q must match %s", ErrBadLaunchSpec, k, launchEnvKeyRE)
		}
		if k == ReservedLaunchEnv || k == "LOUPE_OFFLINE_FILE" {
			return fmt.Errorf("%w: env key %s is loupe's own", ErrBadLaunchSpec, k)
		}
		if len(v) > maxLaunchEnvValueLen {
			return fmt.Errorf("%w: env %s is %d bytes, at most %d", ErrBadLaunchSpec, k, len(v), maxLaunchEnvValueLen)
		}
		if strings.ContainsAny(v, "\x00\n\r") {
			return fmt.Errorf("%w: env %s holds a NUL or a newline", ErrBadLaunchSpec, k)
		}
		if k == InsertLibrariesKey {
			for _, p := range strings.Split(v, ":") {
				if phone {
					if !insertsFile(p, files) {
						return fmt.Errorf("%w: %s part %q is not @home/ and the dst of one of the files", ErrBadLaunchSpec, k, p)
					}
					continue
				}
				if err := checkMacFile(k, p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func insertsFile(p string, files []LaunchFile) bool {
	rel, ok := strings.CutPrefix(p, HomeRef+"/")
	if !ok {
		return false
	}
	for _, f := range files {
		if f.Dst == rel {
			return true
		}
	}
	return false
}

// checkLaunchFiles checks a phone launch's files and marker: at most
// MaxLaunchFiles and MaxLaunchFilesBytes, each from a file on this Mac to an
// app path no other file or the marker names.
func checkLaunchFiles(files []LaunchFile, marker string) error {
	if len(files) > MaxLaunchFiles {
		return fmt.Errorf("%w: %d files, at most %d", ErrBadLaunchSpec, len(files), MaxLaunchFiles)
	}
	var total int64
	dst := map[string]bool{}
	for _, f := range files {
		if err := checkMacFile("file src", f.Src); err != nil {
			return err
		}
		if err := CheckAppPath(f.Dst); err != nil {
			return fmt.Errorf("%w: file dst: %v", ErrBadLaunchSpec, err)
		}
		k := strings.ToLower(f.Dst)
		if dst[k] {
			return fmt.Errorf("%w: file dst %q is named twice", ErrBadLaunchSpec, f.Dst)
		}
		dst[k] = true
		fi, err := os.Stat(f.Src)
		if err != nil {
			return fmt.Errorf("%w: file src %s: %v", ErrBadLaunchSpec, f.Src, err)
		}
		total += fi.Size()
	}
	if total > MaxLaunchFilesBytes {
		return fmt.Errorf("%w: files total %d bytes, at most %d", ErrBadLaunchSpec, total, MaxLaunchFilesBytes)
	}
	if marker != "" {
		if err := CheckAppPath(marker); err != nil {
			return fmt.Errorf("%w: marker: %v", ErrBadLaunchSpec, err)
		}
		if dst[strings.ToLower(marker)] {
			return fmt.Errorf("%w: marker %q is also a file's dst", ErrBadLaunchSpec, marker)
		}
	}
	return nil
}

// CheckPhoneLaunch checks the files and markers of every extension in one
// physical iPhone launch together, after each has passed Validate: at most
// MaxLaunchFiles and MaxLaunchFilesBytes in all, and no two paths the same
// or one inside the other, ignoring case as APFS does. One extension's
// marker on another's file would empty that file before the launch. The
// error names the later extension and wraps ErrBadLaunchSpec.
func CheckPhoneLaunch(exts []LaunchExtension) error {
	type owned struct{ path, what, ext string }
	var paths []owned
	var n int
	var total int64
	for _, e := range exts {
		for _, f := range e.Files {
			n++
			fi, err := os.Stat(f.Src)
			if err != nil {
				return fmt.Errorf("extension %s: %w: file src %s: %v", e.Name, ErrBadLaunchSpec, f.Src, err)
			}
			total += fi.Size()
			paths = append(paths, owned{f.Dst, "file dst", e.Name})
		}
		if e.Marker != "" {
			paths = append(paths, owned{e.Marker, "marker", e.Name})
		}
		if n > MaxLaunchFiles {
			return fmt.Errorf("extension %s: %w: the launch has %d files, at most %d", e.Name, ErrBadLaunchSpec, n, MaxLaunchFiles)
		}
		if total > MaxLaunchFilesBytes {
			return fmt.Errorf("extension %s: %w: the launch's files total %d bytes, at most %d", e.Name, ErrBadLaunchSpec, total, MaxLaunchFilesBytes)
		}
	}
	for j, b := range paths {
		lb := strings.ToLower(b.path)
		for _, a := range paths[:j] {
			la := strings.ToLower(a.path)
			if la == lb || strings.HasPrefix(lb, la+"/") || strings.HasPrefix(la, lb+"/") {
				return fmt.Errorf("extension %s: %w: %s %q collides with extension %s's %s %q", b.ext, ErrBadLaunchSpec, b.what, b.path, a.ext, a.what, a.path)
			}
		}
	}
	return nil
}

// ErrBadAppPath is a path in an app's data container that fails
// CheckAppPath.
var ErrBadAppPath = errors.New("bad app path")

var appPathSegmentRE = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*$`)

// maxAppPathLen bounds a path in an app's data container.
const maxAppPathLen = 255

// loupeAppPaths are the paths in a phone app's container that loupe's camera
// shim uses, matched as prefixes and without case: the shim's copies
// (Library/loupecam-<team>.dylib), the image and its marker. A test in
// package ios holds them to its names.
var loupeAppPaths = []string{"library/loupecam-", "library/caches/loupe-camera.png"}

// CheckAppPath requires rel to be a clean relative path in an app's data
// container, each segment [A-Za-z0-9._-]+ not starting with '-' and not "."
// or "..", that is not one of the camera shim's files or a folder that holds
// them. Errors wrap ErrBadAppPath.
func CheckAppPath(rel string) error {
	if rel == "" || len(rel) > maxAppPathLen {
		return fmt.Errorf("%w: %q must be 1 to %d bytes", ErrBadAppPath, rel, maxAppPathLen)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "." || seg == ".." || !appPathSegmentRE.MatchString(seg) {
			return fmt.Errorf("%w: %q: each part must match %s and not be . or ..", ErrBadAppPath, rel, appPathSegmentRE)
		}
	}
	low := strings.ToLower(rel)
	for _, p := range loupeAppPaths {
		if strings.HasPrefix(low, p) {
			return fmt.Errorf("%w: %q is loupe's own", ErrBadAppPath, rel)
		}
		// A file written over the folder, or a marker emptied there, would
		// replace the shim's files.
		if strings.HasPrefix(p, low+"/") {
			return fmt.Errorf("%w: %q holds loupe's own files", ErrBadAppPath, rel)
		}
	}
	return nil
}

func (a *LaunchAgent) check() error {
	if err := checkMacFile("agent so", a.SO); err != nil {
		return err
	}
	if err := checkMacFile("agent dex", a.Dex); err != nil {
		return err
	}
	for k, v := range a.Options {
		if !launchOptKeyRE.MatchString(k) {
			return fmt.Errorf("%w: option key %q must match %s", ErrBadLaunchSpec, k, launchOptKeyRE)
		}
		if !launchOptValueRE.MatchString(v) {
			return fmt.Errorf("%w: option %s's value %q must match %s", ErrBadLaunchSpec, k, v, launchOptValueRE)
		}
	}
	return nil
}

// checkMacFile requires p to be an absolute path to a regular file on this
// Mac. It follows a symlink, the way dyld and adb push would.
func checkMacFile(what, p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%w: %s %q is not a clean absolute path", ErrBadLaunchSpec, what, p)
	}
	fi, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("%w: %s %s: %v", ErrBadLaunchSpec, what, p, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s %s is not a regular file", ErrBadLaunchSpec, what, p)
	}
	return nil
}
