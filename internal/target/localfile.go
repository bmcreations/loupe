package target

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CheckContainerPath checks a path for a read out of an app's data
// container: relative, each part matching the same pattern CheckAppPath
// uses, and not "." or "..". "" or "." is the whole container. Unlike
// CheckAppPath it allows loupe's own files, since reading them changes
// nothing. It wraps ErrPathOutOfScope.
func CheckContainerPath(rel string) error {
	if rel == "" || rel == "." {
		return nil
	}
	if len(rel) > maxAppPathLen {
		return fmt.Errorf("%w: %q is longer than %d bytes", ErrPathOutOfScope, rel, maxAppPathLen)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "." || seg == ".." || !appPathSegmentRE.MatchString(seg) {
			return fmt.Errorf("%w: %q: each part must match %s and not be . or ..", ErrPathOutOfScope, rel, appPathSegmentRE)
		}
	}
	return nil
}

// OpenLocalPath opens rel under root on this Mac, for a target whose files
// are a folder here (a simulator's app container) or were copied here (a
// physical iPhone's). rel must already have passed CheckContainerPath. Its
// symlinks are resolved and the result must still be under root's own
// resolved path, or the open wraps ErrPathOutOfScope. A folder's Body is a
// tar of the folders and regular files under it; symlinks inside are left
// out rather than followed. shown is the DeviceFile's Path.
func OpenLocalPath(root, rel, shown string) (*DeviceFile, error) {
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	if real != base && !strings.HasPrefix(real, base+string(filepath.Separator)) {
		return nil, fmt.Errorf("%w: %s resolves outside the app's container", ErrPathOutOfScope, shown)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	switch {
	case fi.Mode().IsRegular():
		f, err := os.Open(real)
		if err != nil {
			return nil, err
		}
		return &DeviceFile{Path: shown, Size: fi.Size(), Body: f}, nil
	case fi.IsDir():
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(tarFolder(pw, real)) }()
		return &DeviceFile{Path: shown, Dir: true, Size: -1, Body: pr}, nil
	default:
		return nil, fmt.Errorf("%w: %s is not a file or folder", ErrPathOutOfScope, shown)
	}
}

// tarFolder writes dir as a tar whose names start "./", the way the
// device's own tar names them, so CopySafeTar treats both alike.
func tarFolder(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := "./" + filepath.ToSlash(rel)
		if rel == "." {
			name = "./"
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil // a symlink or anything else: never followed
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		h := &tar.Header{Name: name, ModTime: fi.ModTime(), Format: tar.FormatPAX}
		if d.IsDir() {
			if rel != "." {
				h.Name += "/"
			}
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
			return tw.WriteHeader(h)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o644, fi.Size()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		n, err := io.Copy(tw, f)
		if err == nil && n != fi.Size() {
			err = fmt.Errorf("%s changed size while it was read", p)
		}
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// cleanupBody closes body and then runs done, for a DeviceFile read from
// a temporary copy.
type cleanupBody struct {
	io.ReadCloser
	done func()
}

func (c cleanupBody) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
}

// WithCleanup makes f's Body run done after it closes. A nil f, or an
// error, runs done at once.
func WithCleanup(f *DeviceFile, err error, done func()) (*DeviceFile, error) {
	if err != nil || f == nil {
		done()
		return f, err
	}
	f.Body = cleanupBody{f.Body, done}
	return f, nil
}

// errNoEntries is what an empty device tar is.
var errNoEntries = errors.New("the device sent no tar entries: the folder could not be read")
