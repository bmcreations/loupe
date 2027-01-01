package ios

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"howett.net/plist"
)

func (s *Simulator) ClearAppData(ctx context.Context, bundle string) error {
	if !ValidBundleID(bundle) || !isUDID(s.UDID()) {
		return errors.New("invalid bundle or simulator id")
	}
	data, err := simDataDir(s.UDID())
	if err != nil {
		return err
	}
	if err := s.Terminate(ctx, bundle); err != nil {
		return err
	}
	out, err := simctlCmd(ctx, s.UDID(), "get_app_container", s.UDID(), bundle, "data").Output()
	if err != nil {
		return err
	}
	return clearContainer(data, strings.TrimSpace(string(out)), bundle)
}

// CoreSimulator owns the container directory and metadata. Only remove
// children of the app's own UUID directory, relative to an open handle.
func clearContainer(data, dir, bundle string) error {
	const metadata = ".com.apple.mobile_container_manager.metadata.plist"
	invalid := errors.New("cannot verify simulator app data container")
	id := filepath.Base(dir)
	if !filepath.IsAbs(data) || !isUDID(id) || dir != filepath.Join(data, "Containers", "Data", "Application", id) {
		return invalid
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved != dir {
		return invalid
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return invalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if current, err := root.Stat("."); err != nil || !os.SameFile(info, current) {
		return invalid
	}
	if fi, err := root.Lstat(metadata); err != nil || !fi.Mode().IsRegular() {
		return invalid
	}
	b, err := root.ReadFile(metadata)
	if err != nil {
		return err
	}
	var meta struct{ MCMMetadataIdentifier string }
	if _, err := plist.Unmarshal(b, &meta); err != nil || meta.MCMMetadataIdentifier != bundle {
		return invalid
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != metadata {
			if err := root.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"Documents", "Library/Caches", "Library/Preferences", "tmp"} {
		if err := root.MkdirAll(name, 0700); err != nil {
			return err
		}
	}
	return nil
}
