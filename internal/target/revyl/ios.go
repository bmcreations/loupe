package revyl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// ErrTunnel is a launch whose extension asked for a tunnel that did not
// come up. The launch did not happen.
var ErrTunnel = errors.New("revyl tunnel")

// NewTarget returns t as a loupe target: an IOSTarget for an iOS session,
// which can install and launch apps, and t itself otherwise. tunnels
// carries the sessions' tunnels; nil turns a launch that asks for one into
// an ErrTunnel.
func NewTarget(t *Target, tunnels *Tunnels) target.Target {
	if t.Session.Platform == "ios" {
		return &IOSTarget{Target: t, Tunnels: tunnels}
	}
	return t
}

// IOSTarget is a Revyl iOS simulator. It installs an .app archive through
// Revyl's builds and launches with launch arguments, which is how an
// extension reaches the app: Revyl's `device launch` takes arguments and
// an environment, and nothing can be put in the app's container first.
type IOSTarget struct {
	*Target
	Tunnels *Tunnels
}

var (
	_ target.Launcher       = (*IOSTarget)(nil)
	_ target.OptionLauncher = (*IOSTarget)(nil)
	_ target.LaunchInjector = (*IOSTarget)(nil)
	_ target.AppInstaller   = (*IOSTarget)(nil)
	_ target.Screenshotter  = (*Target)(nil)
	_ target.Inspector      = (*Target)(nil)
)

// CheckLaunch takes a bundle ID and no activity.
func (t *IOSTarget) CheckLaunch(app, activity string) error {
	if !ios.ValidBundleID(app) {
		return fmt.Errorf("%w: %q is not a bundle ID", target.ErrBadLaunchName, app)
	}
	if activity != "" {
		return fmt.Errorf("%w: an iOS app has no activity", target.ErrBadLaunchName)
	}
	return nil
}

// CheckLaunchOptions takes args and env. Relaunch is refused: whether
// `revyl device launch` restarts a running app is not documented.
func (t *IOSTarget) CheckLaunchOptions(o target.LaunchOptions) error {
	if err := o.Check(); err != nil {
		return err
	}
	if o.Relaunch {
		return fmt.Errorf("%w: relaunch is not supported on a Revyl device", target.ErrBadLaunchOptions)
	}
	return nil
}

func (t *IOSTarget) Launch(ctx context.Context, app, activity string) (*target.LaunchResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	return t.launch(ctx, app, nil, nil)
}

// LaunchWithOptions reports relaunched false: loupe cannot tell whether the
// app was running.
func (t *IOSTarget) LaunchWithOptions(ctx context.Context, app, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, false, err
	}
	if err := t.CheckLaunchOptions(o); err != nil {
		return nil, false, err
	}
	res, err := t.launch(ctx, app, o.Args, o.Env)
	return res, false, err
}

// launchArgv is `revyl device launch`'s command line: each argument as its
// own --launch-arg in order, then the environment sorted by key. The "="
// form keeps an argument that starts with "-" from being read as a flag.
func launchArgv(session, app string, args []string, env map[string]string) []string {
	argv := []string{"device", "launch", app, "--session-id", session}
	for _, a := range args {
		argv = append(argv, "--launch-arg="+a)
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		argv = append(argv, "--launch-env="+k+"="+env[k])
	}
	return argv
}

func (t *IOSTarget) launch(ctx context.Context, app string, args []string, env map[string]string) (*target.LaunchResult, error) {
	start := time.Now()
	_, err := t.CLI.Run(ctx, nil, launchArgv(t.Session.SessionID, app, args, env)...)
	rec := map[string]any{"event": "revyl_launch", "app": app, "args": len(args), "ms": time.Since(start).Milliseconds()}
	if err != nil {
		rec["err"] = err.Error()
	}
	t.trace(rec)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not installed") {
			return nil, fmt.Errorf("%w: %v", target.ErrAppNotInstalled, err)
		}
		return nil, err
	}
	return &target.LaunchResult{}, nil
}

func (t *IOSTarget) trace(rec map[string]any) {
	if f := t.inputTrace(); f != nil {
		f(rec)
	}
}

// LaunchFacts names the platform and the iOS version asked for at start,
// which is empty when the start named none and for a session loupe adopted.
func (t *IOSTarget) LaunchFacts(context.Context) (target.LaunchFacts, error) {
	return target.LaunchFacts{Platform: target.LaunchRevylIOS, IOSVersion: t.OSVersion}, nil
}

// LaunchWithBudget covers a tunnel coming up (up to a minute) and the
// launch after it.
func (t *IOSTarget) LaunchWithBudget() time.Duration { return 3 * time.Minute }

// LaunchWith brings up the tunnels the extensions asked for, then launches
// app with every extension's arguments, in extension order. A tunnel that
// does not come up fails the whole launch with ErrTunnel before the app
// starts, so no extension's arguments point it at a server it cannot reach.
func (t *IOSTarget) LaunchWith(ctx context.Context, app, activity string, exts []target.LaunchExtension) (*target.LaunchWithResult, error) {
	if err := t.CheckLaunch(app, activity); err != nil {
		return nil, err
	}
	var args []string
	with := make([]target.LaunchedExtension, 0, len(exts))
	for _, e := range exts {
		if e.Tunnel {
			if t.Tunnels == nil {
				return nil, fmt.Errorf("%w: %s: loupe runs no tunnels", ErrTunnel, e.Name)
			}
			if err := t.Tunnels.Ensure(ctx, t.CLI, t.Session.SessionID, e.TunnelPort); err != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrTunnel, e.Name, err)
			}
		}
		args = append(args, e.Args...)
		with = append(with, target.LaunchedExtension{Name: e.Name})
	}
	res, err := t.launch(ctx, app, args, nil)
	if err != nil {
		return nil, err
	}
	return &target.LaunchWithResult{LaunchResult: *res, With: with}, nil
}

// readBundleID unpacks archive and reads its bundle ID. A var so tests
// off macOS, and with no real .app, do not need plutil.
var readBundleID = func(ctx context.Context, archive string) (string, error) {
	dir, err := os.MkdirTemp("", "loupe-revyl-app-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	app, err := ios.UnpackApp(archive, dir)
	if err != nil {
		return "", err
	}
	return ios.AppBundleID(ctx, app)
}

// InstallApp installs a zipped simulator .app. Revyl installs only its own
// builds, so the archive is uploaded as a build of a Revyl app first. The
// app is named after the bundle ID, found by that name with
// `app list --search` and created when there is none, so every upload of
// one bundle lands under one Revyl app.
func (t *IOSTarget) InstallApp(ctx context.Context, archive string) (*target.AppInstallResult, error) {
	bundle, err := readBundleID(ctx, archive)
	if err != nil {
		return nil, err
	}
	if !ios.ValidBundleID(bundle) {
		return nil, fmt.Errorf("revyl: %q is not a bundle ID", bundle)
	}
	appID, err := t.CLI.iosApp(ctx, bundle)
	if err != nil {
		return nil, err
	}
	zipped, cleanup, err := zipNamed(archive, bundle)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out, err := t.CLI.Run(ctx, nil, "build", "upload", "--file", zipped, "--platform", "ios", "--app", appID, "--yes", "--json")
	if err != nil {
		return nil, err
	}
	var up struct {
		Builds []struct {
			BuildID string `json:"build_id"`
		} `json:"builds"`
	}
	if err := json.Unmarshal(out, &up); err != nil || len(up.Builds) == 0 || up.Builds[0].BuildID == "" {
		return nil, fmt.Errorf("revyl build upload: no build_id in its answer")
	}
	out, err = t.CLI.Run(ctx, nil, "device", "install", "--session-id", t.Session.SessionID,
		"--build-version-id", up.Builds[0].BuildID, "--json")
	if err != nil {
		return nil, err
	}
	return &target.AppInstallResult{BundleID: bundle, Output: installOutput(out)}, nil
}

// installOutput is `device install --json`'s answer without app_url, a
// presigned download link for the uploaded build that is good for 7 days
// (X-Amz-Expires=604800). The caller already has the app, and the link
// would let anyone it reaches download the build. An answer that is not a
// JSON object, so cannot be trimmed, becomes "installed".
func installOutput(out []byte) string {
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil || m == nil {
		return "installed"
	}
	delete(m, "app_url")
	b, err := json.Marshal(m)
	if err != nil {
		return "installed"
	}
	return string(b)
}

// zipNamed returns archive under a name ending in .zip. `revyl build upload`
// picks the build type from the file's extension and refuses an iOS upload
// named .apk, which is how loupe stages every upload. A name already ending
// in .zip is returned as is; anything else is linked, or copied when it
// can't be, as <bundle>.zip in a new directory that cleanup removes.
func zipNamed(archive, bundle string) (string, func(), error) {
	if strings.EqualFold(filepath.Ext(archive), ".zip") {
		return archive, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "loupe-revyl-upload-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	p := filepath.Join(dir, bundle+".zip")
	if err := os.Link(archive, p); err != nil {
		if err := copyFile(archive, p); err != nil {
			cleanup()
			return "", nil, err
		}
	}
	return p, cleanup, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// iosApp finds the Revyl iOS app named bundle, or creates it.
func (c CLI) iosApp(ctx context.Context, bundle string) (string, error) {
	out, err := c.Run(ctx, nil, "app", "list", "--platform", "ios", "--search", bundle, "--json")
	if err != nil {
		return "", err
	}
	var list struct {
		Apps []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Platform string `json:"platform"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return "", fmt.Errorf("revyl app list: %w", err)
	}
	// --search matches parts of names, so only the exact name is this app.
	for _, a := range list.Apps {
		if a.Name == bundle && strings.EqualFold(a.Platform, "ios") && a.ID != "" {
			return a.ID, nil
		}
	}
	out, err = c.Run(ctx, nil, "app", "create", "--name", bundle, "--platform", "ios", "--json")
	if err != nil {
		return "", err
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &made); err != nil || made.ID == "" {
		return "", errors.New("revyl app create: no id in its answer")
	}
	return made.ID, nil
}
