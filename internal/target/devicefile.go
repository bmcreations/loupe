package target

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// DeviceFiler is implemented by targets that can hand over files a test
// left on the device, read-only. app names the app whose files are read; p
// is where. On Android p is either the device's own absolute path, with
// app empty, or with app set a path relative to that package's data folder
// (/data/data/<app>). On iOS app is the bundle ID and p is relative to its
// data container.
type DeviceFiler interface {
	// CheckDevicePath is the path check alone, with no I/O. It wraps
	// ErrPathOutOfScope.
	CheckDevicePath(app, p string) error

	// OpenDeviceFile checks p, resolves it on the device, checks the
	// resolved path again, and opens it. A path that is not there wraps
	// fs.ErrNotExist; one whose app may not be read wraps ErrPathOutOfScope.
	OpenDeviceFile(ctx context.Context, app, p string) (*DeviceFile, error)
}

// ErrPathOutOfScope is a device path a pull may not read: outside the
// folders the target allows, through a symlink out of them, or in an app
// that is not a test or debug build.
var ErrPathOutOfScope = errors.New("path is out of scope")

// DeviceLister is implemented by targets that can list one folder on the
// device, by the same path rules and checks as DeviceFiler.
type DeviceLister interface {
	// ListDeviceDir lists the folder p names, one level, without following
	// any symlink in it. A path that is a file wraps ErrNotAFolder.
	ListDeviceDir(ctx context.Context, app, p string) (*DeviceListing, error)
}

// ErrNotAFolder is a listing asked of something that is not a folder.
var ErrNotAFolder = errors.New("not a folder")

// DeviceListing is one folder's entries as the device reported them.
type DeviceListing struct {
	// Path is the folder's resolved path on the device.
	Path    string
	Entries []DeviceEntry
	// Skipped counts names left out: ones the path pattern refuses, or
	// that hold a newline.
	Skipped int
}

// DeviceEntry is one name in a folder.
type DeviceEntry struct {
	Name string
	// Type is "file", "dir", "symlink" or "other". A symlink is reported
	// as one and not followed.
	Type string
	// Size is in bytes, as lstat reports it.
	Size int64
	// Modified is the last change, in Unix seconds.
	Modified int64
}

// DeviceFile is one opened file or folder on a device.
type DeviceFile struct {
	// Path is the resolved path on the device.
	Path string
	// Dir is true for a folder, whose Body is a tar of its contents.
	Dir bool
	// Size is a file's size in bytes, from the device before the read. It
	// is -1 for a folder.
	Size int64
	// Body is the file's bytes, or for a folder a tar of it, as the device
	// wrote it or built from what the device sent. Copy a folder's tar
	// through CopySafeTar, never as is.
	Body io.ReadCloser
}

// TarStats counts what CopySafeTar wrote and left out.
type TarStats struct {
	Files   int
	Dirs    int
	Bytes   int64
	Skipped []string
}

// CopySafeTar reads a tar the device wrote and writes a new one to dst that
// holds only folders and regular files, each under prefix, with names that
// stay inside it: no absolute names and no "..". Links, devices and anything
// else are skipped and named in Skipped, so the archive cannot point outside
// the folder it came from wherever it is unpacked. A tar with no entries is
// an error, since even an empty folder has its own "./" entry: the device
// refused the read or the stream was cut.
func CopySafeTar(dst io.Writer, src io.Reader, prefix string) (TarStats, error) {
	var st TarStats
	tr := tar.NewReader(src)
	tw := tar.NewWriter(dst)
	entries := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return st, fmt.Errorf("reading the device's tar: %w", err)
		}
		entries++
		name, ok := SafeTarName(h.Name)
		if !ok {
			st.Skipped = append(st.Skipped, h.Name)
			continue
		}
		out := &tar.Header{Name: path.Join(prefix, name), ModTime: h.ModTime, Format: tar.FormatPAX}
		switch h.Typeflag {
		case tar.TypeDir:
			out.Typeflag, out.Mode, out.Name = tar.TypeDir, 0o755, out.Name+"/"
			if err := tw.WriteHeader(out); err != nil {
				return st, err
			}
			st.Dirs++
		case tar.TypeReg:
			out.Typeflag, out.Mode, out.Size = tar.TypeReg, 0o644, h.Size
			if err := tw.WriteHeader(out); err != nil {
				return st, err
			}
			n, err := io.Copy(tw, tr)
			st.Bytes += n
			if err != nil {
				return st, fmt.Errorf("copying %s: %w", name, err)
			}
			st.Files++
		default:
			st.Skipped = append(st.Skipped, h.Name)
		}
	}
	if entries == 0 {
		return st, errNoEntries
	}
	return st, tw.Close()
}

// SafeTarName cleans a tar entry's name into a relative path with no ".."
// element, and reports false for one that cannot be made so: absolute,
// escaping, or the folder itself ("." comes back as "", true).
func SafeTarName(name string) (string, bool) {
	if strings.HasPrefix(name, "/") || strings.ContainsRune(name, 0) || strings.Contains(name, `\`) {
		return "", false
	}
	for _, el := range strings.Split(name, "/") {
		if el == ".." {
			return "", false
		}
	}
	c := path.Clean(name)
	if c == "." {
		return "", true
	}
	return c, true
}
