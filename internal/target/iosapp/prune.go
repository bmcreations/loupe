package iosapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// process is one of this user's running programs.
type process struct {
	pid, parent, group int
	started            int64
	program            string // the path it was started from
}

// Prune clears what earlier runs left in the cache folder: apps whose Loupe is
// gone, control sockets no process holds, and copies and helpers unused for
// unusedLimit. keep names the folders, one per app, whose copy stays however
// old it is. Another Loupe may share the folder, so nothing in use is touched,
// and an app's data never is.
func Prune(ctx context.Context, keep []string) error {
	if checkMac() != nil {
		return nil
	}
	cache, err := CacheDir()
	if err != nil {
		return err
	}
	return prune(ctx, cache, keep)
}

func prune(ctx context.Context, cache string, keep []string) error {
	cache, err := filepath.EvalSymlinks(cache)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// Processes first: they hold sockets and copies.
	err = errors.Join(stopLeftovers(ctx, cache), pruneSockets(ctx, filepath.Join(cache, "sock")), pruneCopies(cache, keep))
	helperMu.Lock()
	defer helperMu.Unlock()
	pruneHelpers(cache, "")
	return err
}

// stopLeftovers ends the apps in cache whose Loupe is gone. A process whose
// parent ends becomes launchd's, which is process 1.
func stopLeftovers(ctx context.Context, cache string) error {
	all, err := processes()
	if err != nil {
		return err
	}
	var failed error
	for _, p := range all {
		if p.parent != 1 || !holds(cache, p.program) {
			continue
		}
		// Its id may be another's by now.
		if now, ok := processByID(p.pid); !ok || now != p {
			continue
		}
		signal := target.SignalPID
		if p.group == p.pid {
			signal = target.SignalGroup
		}
		if err := signal(p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			failed = errors.Join(failed, fmt.Errorf("could not stop %s: %w", p.program, err))
			continue
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if now, ok := processByID(p.pid); !ok || now.started != p.started {
				break
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				failed = errors.Join(failed, fmt.Errorf("%s is still running", p.program))
				break
			}
		}
	}
	return failed
}

func pruneSockets(ctx context.Context, dir string) error {
	entries, err := readDir(dir)
	for _, e := range entries {
		if path := filepath.Join(dir, e.Name()); e.Type() == fs.ModeSocket && abandoned(ctx, path) {
			err = errors.Join(err, os.Remove(path))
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
	running, err := processes()
	if err != nil {
		return err
	}
	folders, err := readDir(cache)
	for _, folder := range folders {
		if !folder.IsDir() || folder.Name() == "sock" || strings.HasPrefix(folder.Name(), "helper-") {
			continue
		}
		entries, readErr := readDir(filepath.Join(cache, folder.Name()))
		err = errors.Join(err, readErr)
		for _, e := range entries {
			path, isCopy := filepath.Join(cache, folder.Name(), e.Name()), filepath.Ext(e.Name()) == ".app"
			switch {
			case !e.IsDir() || !isCopy && !strings.HasPrefix(e.Name(), "stage-"),
				isCopy && slices.Contains(keep, folder.Name()),
				!unused(path),
				slices.ContainsFunc(running, func(p process) bool { return holds(path, p.program) }):
			case isCopy:
				err = errors.Join(err, Prepared{App: path}.Remove())
			default:
				err = errors.Join(err, os.RemoveAll(path))
			}
		}
	}
	return err
}

// readDir is os.ReadDir, for a folder that may not be there.
func readDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}
