package iosapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// system is how this package looks at processes and stops them. A variable for
// the tests, which may look at no process but their own.
var system = struct {
	byID func(pid int) (process, bool)
	all  func() ([]process, error)
	held func(ctx context.Context, socket string) bool
	kill func(pid int, sig syscall.Signal) error
}{processByID, processes, socketHeld, target.SignalPID}

// store is the folder with what Loupe itself needs to run apps, and nothing of
// theirs: an app's folder in CacheDir can have any name. It holds:
//
//	helpers/<hash>/    a built helper with its launcher, and build-* while one is built
//	sock/<name>        the control socket of a running app
//	runs/<name>.json   the record of the process that holds it
//	lock               held while any of this, or an app's copy, is taken or removed
//
// Every Loupe on this Mac shares it. Its folders are opened once and then used
// through the open folder, so a link put in a folder's place leads nowhere.
type store struct {
	dir  string // its real path
	root *os.Root
}

func storeDir() (string, error) {
	cache, err := CacheDir()
	return cache + "-run", err
}

func openStore() (*store, error) {
	dir, err := storeDir()
	if err != nil {
		return nil, err
	}
	root, dir, err := openFolder(dir)
	if err != nil {
		return nil, err
	}
	return &store{dir: dir, root: root}, nil
}

// storePath returns the real path of the store, which may not be there yet. It
// writes nothing.
func storePath() (string, error) {
	dir, err := storeDir()
	if err != nil {
		return "", err
	}
	at, real, missing, err := walkFolder(dir)
	if err != nil {
		return "", err
	}
	at.Close()
	return filepath.Join(append([]string{real}, missing...)...), nil
}

func (s *store) Close() error { return s.root.Close() }

// folderPath cleans the path of a folder Loupe may make. It refuses one that is
// empty or relative, as that would name a folder by where Loupe was started.
func folderPath(path string) (string, error) {
	if clean := filepath.Clean(path); filepath.IsAbs(path) && clean != filepath.Dir(clean) && !strings.ContainsRune(path, 0) {
		return clean, nil
	}
	return "", fmt.Errorf("%q is not the full path of a folder.", path)
}

// walkFolder opens the folder at path, or the last one on the way there when it
// does not exist yet, and returns that one's real path and the names still to
// make. It writes nothing. It goes part by part from the Mac's root, where no
// part can lead elsewhere, and refuses a link or a file in place of a folder. It
// follows only links of the system, such as /var and /tmp, and those only on the
// way: one that is itself the folder would share a system folder with others.
func walkFolder(path string) (at *os.Root, real string, missing []string, err error) {
	if path, err = folderPath(path); err != nil {
		return nil, "", nil, err
	}
	real = "/"
	if at, err = os.OpenRoot(real); err != nil {
		return nil, "", nil, err
	}
	for rest := strings.Split(path[1:], "/"); len(rest) > 0; rest = rest[1:] {
		name := rest[0]
		info, err := at.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return at, real, rest, nil
		}
		real = filepath.Join(real, name)
		if len(rest) > 1 && err == nil && info.Mode()&fs.ModeSymlink != 0 && systemLink(at, info) {
			at.Close()
			to, err := filepath.EvalSymlinks(real)
			if err != nil {
				return nil, "", nil, err
			}
			return walkFolder(filepath.Join(append([]string{to}, rest[1:]...)...))
		}
		next, err := existingFolder(at, name)
		at.Close()
		if err != nil {
			return nil, "", nil, err
		}
		at = next
	}
	return at, real, nil, nil
}

// wouldHold is holds for folders that may not exist yet.
func wouldHold(folder, path string) bool {
	for !samePlace(folder, path) {
		if path == filepath.Dir(path) {
			return false
		}
		path = filepath.Dir(path)
	}
	return true
}

// samePlace reports whether two real paths lead to one place. What exists is
// compared by file, as the system has a second path for some folders, and the
// rest by name. That ignores case, as most Macs do.
func samePlace(a, b string) bool {
	one, errA := os.Stat(a)
	other, errB := os.Stat(b)
	if errA == nil || errB == nil {
		return errA == nil && errB == nil && os.SameFile(one, other)
	}
	return strings.EqualFold(filepath.Base(a), filepath.Base(b)) && samePlace(filepath.Dir(a), filepath.Dir(b))
}

// openFolder opens the folder at path, which it makes when needed, and returns
// its real path too. Each part is made in the open folder above it.
func openFolder(path string) (*os.Root, string, error) {
	root, real, missing, err := walkFolder(path)
	if err != nil {
		return nil, "", err
	}
	for _, name := range missing {
		next, err := subfolder(root, name)
		root.Close()
		if err != nil {
			return nil, "", err
		}
		root, real = next, filepath.Join(real, name)
	}
	// Others use the path, so it must still lead to the folder that is open.
	there, err := os.Lstat(real)
	opened, openErr := root.Stat(".")
	if err != nil || openErr != nil || !os.SameFile(there, opened) {
		root.Close()
		return nil, "", fmt.Errorf("%s was replaced while Loupe opened it.", real)
	}
	return root, real, nil
}

// subfolder opens the folder called name in root, and makes it when needed. It
// refuses a link, even one to a folder in root.
func subfolder(root *os.Root, name string) (*os.Root, error) {
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return existingFolder(root, name)
}

// existingFolder is subfolder for a folder that must be there.
func existingFolder(root *os.Root, name string) (*os.Root, error) {
	bad := fmt.Errorf("%s is not a folder, or is a link to one.", filepath.Join(root.Name(), name))
	if info, err := root.Lstat(name); err != nil || !info.IsDir() {
		return nil, errors.Join(bad, err)
	}
	sub, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// It may have been replaced in between.
	there, err := root.Lstat(name)
	opened, openErr := sub.Stat(".")
	if err != nil || openErr != nil || !os.SameFile(there, opened) {
		sub.Close()
		return nil, bad
	}
	return sub, nil
}

// newFile puts a new file called name in root and returns it open. What was
// there stays until the new file is complete. It is replaced, not written to, so
// a link does not lead the write elsewhere.
func newFile(root *os.Root, name string, b []byte) (*os.File, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	tmp := "." + name + "-" + hex.EncodeToString(random)
	f, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err = f.Write(b); err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		f.Close()
		_ = root.Remove(tmp)
		return nil, err
	}
	return f, nil
}

func replaceFile(root *os.Root, name string, b []byte) error {
	f, err := newFile(root, name, b)
	if err != nil {
		return err
	}
	return f.Close()
}

// lock waits until no other Loupe, and no other part of this one, holds the
// store. Without it a copy or a helper could be removed between the moment one
// Loupe finds it unused and the moment another starts an app with it.
func (s *store) lock(ctx context.Context) (unlock func(), err error) {
	f, err := s.root.OpenFile("lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	there, err := s.root.Lstat("lock")
	opened, openErr := f.Stat()
	if err != nil || openErr != nil || !there.Mode().IsRegular() || !os.SameFile(there, opened) {
		f.Close()
		return nil, fmt.Errorf("%s is not a file, or is a link to one.", filepath.Join(s.dir, "lock"))
	}
	for {
		held, err := tryLockFile(f)
		if held {
			return func() { f.Close() }, nil // which also unlocks it
		}
		if err == nil {
			select {
			case <-time.After(20 * time.Millisecond):
				continue
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		f.Close()
		return nil, err
	}
}

// locked runs f while it holds the store.
func locked(ctx context.Context, f func(*store) error) error {
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return f(s)
}

// run is the record of a process Loupe started. Nothing else says that a
// process is Loupe's to stop.
type run struct {
	PID      int    `json:"pid"`
	Started  int64  `json:"started"`
	Launcher string `json:"launcher"` // the program it starts as
	App      string `json:"app"`      // the one it becomes
}

// running returns the process r describes, unless it has ended. Its id may be
// another's by now, whose start time differs. The system names no program for one
// that is just becoming the app, or has ended and still has its id, so that one
// counts as running.
func (r run) running() (process, bool) {
	p, named := system.byID(r.PID)
	if p.pid <= 0 || p.pid != r.PID || p.started != r.Started {
		return p, false
	}
	return p, !named || p.program == r.Launcher || p.program == r.App
}

// Compiled on first use: every loupe command links this package.
var (
	runName    = pattern(`^[0-9a-f]{8}$`) // also the socket's
	helperName = pattern(`^[0-9a-f]{12}$`)
	buildName  = pattern(`^build-[0-9]+$`)
)

func pattern(s string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(s) })
}

// record notes that pid is a process Loupe started as launcher, to become app.
func (s *store) record(name string, pid int, launcher, app string) error {
	r := run{PID: pid, Launcher: launcher, App: app}
	p, ok := system.byID(pid)
	// The system cannot describe it while it changes into the app.
	for try := 0; !ok && try < 20; try++ {
		time.Sleep(10 * time.Millisecond)
		p, ok = system.byID(pid)
	}
	if !ok {
		return errNoProcess
	}
	r.Started = p.started
	if _, ok := r.running(); !ok {
		return fmt.Errorf("the process started as %s runs %s", launcher, p.program)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	runs, err := subfolder(s.root, "runs")
	if err != nil {
		return err
	}
	defer runs.Close()
	return replaceFile(runs, name+".json", b)
}

// eachRun calls f for each record in the store, which the caller holds. file is
// the record's name in runs.
func (s *store) eachRun(f func(runs *os.Root, file string, r run) error) error {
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
		file, openErr := runs.Open(e.Name())
		if errors.Is(openErr, fs.ErrNotExist) {
			continue // its process has just ended
		} else if openErr != nil {
			err = errors.Join(err, openErr)
			continue
		}
		var r run
		decodeErr := json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&r)
		file.Close()
		if decodeErr == nil { // else it is not one of ours
			err = errors.Join(err, f(runs, e.Name(), r))
		}
	}
	return err
}

// inUse reports whether a process on record runs from the app's copy at path, or
// is about to.
func (s *store) inUse(path string) (used bool, err error) {
	err = s.eachRun(func(_ *os.Root, _ string, r run) error {
		if !used && holds(path, r.App) {
			_, used = r.running()
		}
		return nil
	})
	return used, err
}

// checkUnused fails while the copy at path may not be replaced or removed.
func (s *store) checkUnused(path string) error {
	used, err := s.inUse(path)
	if err == nil && used {
		err = fmt.Errorf("%s is in use. Stop the app that runs from it first.", path)
	}
	return err
}

var errNoProcess = errors.New("the process has ended")

// forget removes what the store holds for a process that has ended.
func (s *store) forget(name string) {
	for dir, file := range map[string]string{"sock": name, "runs": name + ".json"} {
		if folder, err := subfolder(s.root, dir); err == nil {
			_ = folder.Remove(file)
			folder.Close()
		}
	}
}

// stop ends the process r describes, if it runs and its Loupe is gone: a process
// whose parent ends becomes launchd's, which is process 1. gone is false when it
// still runs.
func (r run) stop(ctx context.Context) (gone bool, err error) {
	p, ok := r.running()
	if !ok {
		return true, nil
	}
	if p.parent != 1 {
		return false, nil
	}
	// This process alone. The sandbox lets it start no others.
	if err := system.kill(p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, fmt.Errorf("could not stop %s: %w", r.App, err)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, ok := r.running(); !ok {
			return true, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false, fmt.Errorf("%s is still running", r.App)
		}
	}
}
