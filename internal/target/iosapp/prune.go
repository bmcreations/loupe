package iosapp

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// process is one of this user's running programs.
type process struct {
	pid, parent int
	started     int64
	program     string // the path it was started from
}

// Prune clears what earlier runs left: apps whose Loupe is gone, control sockets
// no process holds, and copies and helpers unused for unusedLimit. keep names
// the folders in CacheDir, one per app, whose copy stays however old it is.
// Another Loupe may share the folders, so nothing in use is touched, and an
// app's data never is.
func Prune(ctx context.Context, keep []string) error {
	if checkMac() != nil {
		return nil
	}
	cache, err := CacheDir()
	if err != nil {
		return err
	}
	return locked(ctx, func(s *store) error {
		// Processes first: they hold sockets and copies.
		return errors.Join(stopLeftovers(ctx, s), pruneSockets(ctx, s), pruneCopies(s, cache, keep), pruneHelpers(s, ""))
	})
}

// stopLeftovers ends the processes on record whose Loupe is gone, and drops the
// records of those that have ended.
func stopLeftovers(ctx context.Context, s *store) error {
	return s.eachRun(func(runs *os.Root, file string, r run) error {
		gone, err := r.stop(ctx)
		if gone {
			err = errors.Join(err, runs.Remove(file))
		}
		return err
	})
}

func pruneSockets(ctx context.Context, s *store) error {
	socks, err := subfolder(s.root, "sock")
	if err != nil {
		return err
	}
	defer socks.Close()
	entries, err := fs.ReadDir(socks.FS(), ".")
	for _, e := range entries {
		if e.Type() == fs.ModeSocket && runName().MatchString(e.Name()) && abandoned(ctx, filepath.Join(s.dir, "sock", e.Name())) {
			err = errors.Join(err, socks.Remove(e.Name()))
		}
	}
	return err
}

// abandoned reports whether no process holds the socket at path. An app too
// busy to answer refuses connections too, so socketHeld has the last word.
func abandoned(ctx context.Context, path string) bool {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err == nil {
		conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED) && !system.held(ctx, path)
}

// socketHeld asks lsof, which with -t prints nothing and exits with 1 when it
// finds no holder.
func socketHeld(ctx context.Context, path string) bool {
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-w", "-t", "--", path)
	out, _ := cmd.CombinedOutput()
	return len(out) > 0 || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1
}

// pruneCopies removes prepared copies, and what Prepare left when it was cut
// short. They lie in a folder per app, with whatever else Loupe keeps there. Like
// the store's, the folders are opened once, and a link in place of one is not
// followed.
func pruneCopies(s *store, cache string, keep []string) error {
	parent, err := filepath.EvalSymlinks(filepath.Dir(cache))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	above, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer above.Close()
	root, err := existingFolder(above, filepath.Base(cache))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer root.Close()
	// Also finds an app that runs from a copy and is not on record.
	running, err := system.all()
	if err != nil {
		return err
	}
	folders, err := fs.ReadDir(root.FS(), ".")
	for _, folder := range folders {
		if folder.IsDir() { // a link is not one
			path := filepath.Join(parent, filepath.Base(cache), folder.Name())
			err = errors.Join(err, pruneApp(s, root, path, slices.Contains(keep, folder.Name()), running))
		}
	}
	return err
}

// pruneApp is pruneCopies for one app, whose folder in cache has the real path
// dir. keep saves its copy.
func pruneApp(s *store, cache *os.Root, dir string, keep bool, running []process) error {
	folder, err := existingFolder(cache, filepath.Base(dir))
	if err != nil {
		return err
	}
	defer folder.Close()
	entries, err := fs.ReadDir(folder.FS(), ".")
	for _, e := range entries {
		path, isCopy := filepath.Join(dir, e.Name()), filepath.Ext(e.Name()) == ".app"
		if !e.IsDir() || !isCopy && !strings.HasPrefix(e.Name(), "stage-") || isCopy && keep || !unused(folder, e.Name()) ||
			slices.ContainsFunc(running, func(p process) bool { return holds(path, p.program) }) {
			continue
		}
		if used, useErr := s.inUse(path); used || useErr != nil {
			err = errors.Join(err, useErr)
			continue
		}
		if isCopy {
			unregister(path)
		}
		err = errors.Join(err, folder.RemoveAll(e.Name()))
	}
	return err
}

// pruneHelpers removes helpers no Loupe has used for a while, and builds that
// were cut short, but not current. A running app has its helper loaded and does
// not need the file. A folder with anything but a helper in it is not one.
func pruneHelpers(s *store, current string) error {
	helpers, err := subfolder(s.root, "helpers")
	if err != nil {
		return err
	}
	defer helpers.Close()
	entries, err := fs.ReadDir(helpers.FS(), ".")
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || name == current || !unused(helpers, name) {
			continue
		}
		if buildName().MatchString(name) {
			err = errors.Join(err, helpers.RemoveAll(name))
			continue
		}
		files, readErr := fs.ReadDir(helpers.FS(), name)
		if !helperName().MatchString(name) || readErr != nil || slices.ContainsFunc(files, func(f fs.DirEntry) bool {
			return !f.Type().IsRegular() || f.Name() != helperFile && f.Name() != launcherFile
		}) {
			continue
		}
		for _, f := range files {
			err = errors.Join(err, helpers.Remove(filepath.Join(name, f.Name())))
		}
		err = errors.Join(err, helpers.Remove(name))
	}
	return err
}
