package ios

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
)

// CheckAppFile implements target.AppFiler.
func (d *Device) CheckAppFile(bundle, rel string) error {
	if err := d.CheckLaunch(bundle, ""); err != nil {
		return err
	}
	return target.CheckAppPath(rel)
}

// PutAppFile implements target.AppFiler. devicectl makes the folders rel
// names.
func (d *Device) PutAppFile(ctx context.Context, bundle, rel, src string) error {
	if err := d.CheckAppFile(bundle, rel); err != nil {
		return err
	}
	return d.copyToApp(ctx, bundle, src, rel)
}

// GetAppFile implements target.AppFiler.
func (d *Device) GetAppFile(ctx context.Context, bundle, rel, dst string) error {
	if err := d.CheckAppFile(bundle, rel); err != nil {
		return err
	}
	return d.copyFromApp(ctx, bundle, rel, dst)
}

// copyError is a failed `devicectl device copy`, as ErrAppNotInstalled for
// an app with no container and fs.ErrNotExist for a file copied from that
// is not there. Those are the messages devicectl 651 printed for each.
func copyError(verb, bundle, rel string, out []byte, err error) error {
	s := strings.TrimSpace(string(out))
	switch {
	case strings.Contains(s, "ContainerLookupErrorDomain"):
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	case verb == "from" && strings.Contains(s, "Failed to retrieve the file node"):
		return fmt.Errorf("%s in %s: %w", rel, bundle, fs.ErrNotExist)
	}
	return fmt.Errorf("devicectl copy %s %s: %v: %s", verb, bundle, err, s)
}

var _ target.AppFiler = (*Device)(nil)
