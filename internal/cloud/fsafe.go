package cloud

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrStateUnreadable marks a state file loupe could not read or parse. The
// original is moved aside (see LoadJSON) and the provider refuses new
// reservations until restart, so a bad file never hides billed sessions by
// being overwritten.
var ErrStateUnreadable = errors.New("cloud state file unreadable")

const maxStateFileBytes = 8 << 20

// readFileNoFollow reads path without following a symlink at its last
// component and refuses anything but a regular file. private additionally
// refuses group/other permission bits where the OS has them (credentials).
// A missing file returns an error matching os.ErrNotExist.
func readFileNoFollow(path string, private bool) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if private {
		if err := checkPrivateMode(fi); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Re-check the opened file: the path may have been swapped between Lstat
	// and open.
	ofi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !ofi.Mode().IsRegular() || !os.SameFile(fi, ofi) {
		return nil, fmt.Errorf("%s changed while opening", path)
	}
	return io.ReadAll(io.LimitReader(f, maxStateFileBytes))
}

// writeFileAtomic writes v as JSON to a fresh temp file (O_EXCL, 0600) in
// path's directory, then renames it over path. A symlink or file planted at
// a predictable temp name is never written through.
func writeFileAtomic(path string, v any, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := marshalState(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// moveAside renames an unreadable file to path+".corrupt" (or a numbered
// variant when one exists already) and returns the new name.
func moveAside(path string) (string, error) {
	for i := 0; i < 100; i++ {
		dst := path + ".corrupt"
		if i > 0 {
			dst = fmt.Sprintf("%s.corrupt.%d", path, i)
		}
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		if err := os.Rename(path, dst); err != nil {
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("too many %s.corrupt files", filepath.Base(path))
}
