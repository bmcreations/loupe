package ios

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// A pull on iOS reads one app's data container: the bundle names the app
// and the path is relative to the container, "" or "." for all of it.
// devicectl reaches only a development-signed app's container on a phone,
// and a simulator's apps are all built here, so neither reaches an App
// Store app's data.

func checkContainerPull(bundle, rel string) error {
	if !bundleIDRE.MatchString(bundle) {
		return fmt.Errorf("%w: package must be the app's bundle ID, got %q", target.ErrPathOutOfScope, bundle)
	}
	return target.CheckContainerPath(rel)
}

// shownPath is how a pull names rel in its answer.
func shownPath(rel string) string {
	if rel == "" {
		return "."
	}
	return rel
}

// CheckDevicePath implements target.DeviceFiler.
func (s *Simulator) CheckDevicePath(bundle, rel string) error {
	return checkContainerPull(bundle, rel)
}

// OpenDeviceFile implements target.DeviceFiler. The container is a folder
// on this Mac, read in place.
func (s *Simulator) OpenDeviceFile(ctx context.Context, bundle, rel string) (*target.DeviceFile, error) {
	if err := checkContainerPull(bundle, rel); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "xcrun", "simctl", "get_app_container", s.UDID(), bundle, "data")
	out, err := cmd.Output()
	if err != nil {
		if appContainerMissing(err) && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
		}
		return nil, fmt.Errorf("simctl get_app_container %s: %w", bundle, err)
	}
	root := strings.TrimSpace(string(out))
	if root == "" || !filepath.IsAbs(root) {
		return nil, fmt.Errorf("simctl get_app_container %s: unexpected output %q", bundle, out)
	}
	return target.OpenLocalPath(root, rel, shownPath(rel))
}

// CheckDevicePath implements target.DeviceFiler.
func (d *Device) CheckDevicePath(bundle, rel string) error {
	return checkContainerPull(bundle, rel)
}

// OpenDeviceFile implements target.DeviceFiler. devicectl copies the file
// or folder to a temporary folder here first, which is read as a
// simulator's container is and removed when the Body is closed.
func (d *Device) OpenDeviceFile(ctx context.Context, bundle, rel string) (*target.DeviceFile, error) {
	if err := checkContainerPull(bundle, rel); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "loupe-pull")
	if err != nil {
		return nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	src := shownPath(rel)
	name := path.Base(src)
	if name == "." || name == "/" {
		name = "container"
	}
	if err := d.copyFromApp(ctx, bundle, src, filepath.Join(dir, name)); err != nil {
		cleanup()
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
		cleanup()
		return nil, fmt.Errorf("%s in %s: devicectl copied nothing: %w", src, bundle, fs.ErrNotExist)
	}
	f, err := target.OpenLocalPath(dir, name, shownPath(rel))
	return target.WithCleanup(f, err, cleanup)
}

var (
	_ target.DeviceFiler = (*Simulator)(nil)
	_ target.DeviceFiler = (*Device)(nil)
)
