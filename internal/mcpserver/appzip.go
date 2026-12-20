package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxAppZipBytes is the largest zip of a .app the tool sends: the server's
// maxInstallBytes, so an app over it fails here rather than after the upload.
// A var so a test can lower it.
var maxAppZipBytes int64 = 1 << 30

var errAppTooBig = errors.New("app zip over the upload limit")

// installBody picks the body for an install from its paths: a .app directory
// zipped here, or every path (APKs, an .aab, an .ipa or a .zip) as multipart.
// A path that cannot go to the target's platform is refused before anything
// is read. Only avd:, apksim:, sim: and ios: say what a target is: an adb serial has
// no prefix and a revyl: target can be either, so those are left to the
// server.
func installBody(ctx context.Context, in installIn) ([]byte, string, error) {
	local := in.Target[strings.LastIndex(in.Target, "/")+1:]
	android := strings.HasPrefix(local, "avd:") || strings.HasPrefix(local, "apksim:")
	iosTarget := strings.HasPrefix(local, "sim:") || strings.HasPrefix(local, "ios:")
	notAndroid := func(p string) error {
		return fmt.Errorf("target %q is Android: pass APK(s) or an .aab, not %s", in.Target, p)
	}
	for _, p := range in.Paths {
		if !isAppDir(p) {
			continue
		}
		switch {
		case len(in.Paths) > 1:
			return nil, "", fmt.Errorf("paths: a .app is the whole install; got %d paths", len(in.Paths))
		case in.Downgrade:
			return nil, "", errors.New("downgrade is Android only (adb install -d). Drop it")
		case android:
			return nil, "", notAndroid(p)
		}
		fi, err := os.Stat(p)
		if err != nil {
			return nil, "", err
		}
		if !fi.IsDir() {
			return nil, "", fmt.Errorf("%s is not a directory: pass the .app bundle, an .ipa, or a .zip of the .app", p)
		}
		if _, err := os.Stat(filepath.Join(p, "Info.plist")); err != nil {
			return nil, "", fmt.Errorf("%s has no Info.plist: not a built .app bundle", p)
		}
		body, err := zipApp(ctx, p)
		if err != nil {
			return nil, "", err
		}
		return body, "application/zip", nil
	}
	for _, p := range in.Paths {
		if android && hasExt(p, ".ipa") {
			return nil, "", notAndroid(p)
		}
		if iosTarget && (hasExt(p, ".apk") || hasExt(p, ".aab")) {
			return nil, "", fmt.Errorf("target %q is iOS: pass one .app directory, .ipa or zipped .app, not %s", in.Target, p)
		}
	}
	return multipartAPKs(in.Paths)
}

// isAppDir reports whether p names an app bundle: Demo.app or Demo.app/.
func isAppDir(p string) bool { return hasExt(strings.TrimRight(p, "/"), ".app") }

func hasExt(p, ext string) bool { return strings.HasSuffix(strings.ToLower(p), ext) }

// zipApp zips the bundle at dir with Name.app/ at the top, the shape the
// server's UnpackApp takes from Finder. It never follows a symlink: a link
// is stored as its target text, which the server refuses if it leaves the
// bundle, so no byte outside dir is read.
func zipApp(ctx context.Context, dir string) ([]byte, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// The entry names come from the bundle's own name; the walk runs on the
	// resolved path, since dir may sit under a symlink (/var on macOS).
	prefix := filepath.Base(abs)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	out := &cappedBuffer{max: maxAppZipBytes}
	zw := zip.NewWriter(out)
	walkErr := filepath.WalkDir(resolved, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(resolved, p)
		if err != nil {
			return err
		}
		name := prefix
		if rel != "." {
			name += "/" + filepath.ToSlash(rel)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return addZipEntry(zw, p, name, fi)
	})
	if walkErr == nil {
		walkErr = zw.Close()
	}
	if errors.Is(walkErr, errAppTooBig) {
		return nil, fmt.Errorf("%s zips to over %d bytes, the /api/install limit", dir, maxAppZipBytes)
	}
	if walkErr != nil {
		return nil, walkErr
	}
	return out.buf.Bytes(), nil
}

// addZipEntry writes one file of the bundle. The header keeps the mode, so
// the main binary's exec bit and a symlink's type reach the server.
func addZipEntry(zw *zip.Writer, path, name string, fi fs.FileInfo) error {
	hdr, err := zip.FileInfoHeader(fi)
	if err != nil {
		return err
	}
	hdr.Name = name
	mode := fi.Mode()
	switch {
	case mode.IsDir():
		hdr.Name += "/"
		hdr.Method = zip.Store
		_, err = zw.CreateHeader(hdr)
		return err
	case mode&fs.ModeSymlink != 0:
		link, err := os.Readlink(path)
		if err != nil {
			return err
		}
		hdr.Method = zip.Store
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.WriteString(w, link)
		return err
	case mode.IsRegular():
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		f, err := openWalked(path)
		if err != nil {
			return err
		}
		defer f.Close()
		// The walk saw a regular file; a build replacing it (or a parent)
		// with a link or a FIFO since then must not pull in bytes from
		// outside or block.
		if ofi, err := f.Stat(); err != nil || !ofi.Mode().IsRegular() || !os.SameFile(fi, ofi) {
			return fmt.Errorf("%s changed while zipping", path)
		}
		_, err = io.Copy(w, f)
		return err
	}
	return fmt.Errorf("%s: not a regular file, directory or symlink", path)
}

// cappedBuffer is a bytes.Buffer that fails a write past max bytes.
type cappedBuffer struct {
	buf bytes.Buffer
	max int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if int64(c.buf.Len())+int64(len(p)) > c.max {
		return 0, errAppTooBig
	}
	return c.buf.Write(p)
}
