package iosapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
		return errors.Join(stopLeftovers(ctx, s), pruneSockets(ctx, s), pruneCopies(cache, keep), pruneHelpers(s, ""))
	})
}

// stopLeftovers ends the processes on record whose Loupe is gone, and drops the
// records of those that have ended.
func stopLeftovers(ctx context.Context, s *store) error {
	runs, err := subfolder(s.root, "runs")
	if err != nil {
		return err
	}
	defer runs.Close()
	entries, err := fs.ReadDir(runs.FS(), ".")
	for _, e := range entries {
		name, found := strings.CutSuffix(e.Name(), ".json")
		if !found || !runName().MatchString(name) || !e.Type().IsRegular() {
			continue
		}
		var r run
		if f, openErr := runs.Open(e.Name()); openErr != nil {
			continue
		} else {
			decodeErr := json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&r)
			f.Close()
			if decodeErr != nil {
				continue // not one of ours
			}
		}
		gone, stopErr := r.stop(ctx)
		if err = errors.Join(err, stopErr); gone {
			err = errors.Join(err, runs.Remove(e.Name()))
		}
	}
	return err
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
// busy to answer refuses connections too, so lsof has the last word: with -t it
// prints nothing and exits with 1 when it finds no holder.
func abandoned(ctx context.Context, path string) bool {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err == nil {
		conn.Close()
		return false
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return false
	}
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-w", "-t", "--", path)
	out, _ := cmd.CombinedOutput()
	return len(out) == 0 && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1
}

// pruneCopies removes prepared copies, and what Prepare left when it was cut
// short. They lie in a folder per app, with whatever else Loupe keeps there.
func pruneCopies(cache string, keep []string) error {
	cache, err := filepath.EvalSymlinks(cache)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	running, err := processes()
	if err != nil {
		return err
	}
	folders, err := os.ReadDir(cache)
	for _, folder := range folders {
		if !folder.IsDir() { // a link is not one
			continue
		}
		entries, readErr := os.ReadDir(filepath.Join(cache, folder.Name()))
		err = errors.Join(err, readErr)
		for _, e := range entries {
			path, isCopy := filepath.Join(cache, folder.Name(), e.Name()), filepath.Ext(e.Name()) == ".app"
			switch {
			case !e.IsDir() || !isCopy && !strings.HasPrefix(e.Name(), "stage-"),
				isCopy && slices.Contains(keep, folder.Name()),
				!unused(path),
				slices.ContainsFunc(running, func(p process) bool { return holds(path, p.program) }):
			case isCopy:
				err = errors.Join(err, Prepared{App: path}.remove())
			default:
				err = errors.Join(err, os.RemoveAll(path))
			}
		}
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
		if !e.IsDir() || name == current || !unused(filepath.Join(s.dir, "helpers", name)) {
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
