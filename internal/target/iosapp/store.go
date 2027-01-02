package iosapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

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

func (s *store) Close() error { return s.root.Close() }

// openFolder opens the folder at path, which it makes when needed, and returns
// its real path too.
func openFolder(path string) (*os.Root, string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	parent, name := filepath.Split(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, "", err
	}
	if parent, err = filepath.EvalSymlinks(parent); err != nil {
		return nil, "", err
	}
	above, err := os.OpenRoot(parent)
	if err != nil {
		return nil, "", err
	}
	defer above.Close()
	root, err := subfolder(above, name)
	return root, filepath.Join(parent, name), err
}

// subfolder opens the folder called name in root, and makes it when needed. It
// refuses a link, even one to a folder in root.
func subfolder(root *os.Root, name string) (*os.Root, error) {
	if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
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

// replaceFile puts a new file called name in root. What was there is replaced,
// not written to, so a link does not lead the write elsewhere.
func replaceFile(root *os.Root, name string, b []byte) error {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	tmp := "." + name + "-" + hex.EncodeToString(random)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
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
// another's by now, whose start time differs.
func (r run) running() (process, bool) {
	p, ok := processByID(r.PID)
	return p, ok && p.pid == r.PID && p.started == r.Started && (p.program == r.Launcher || p.program == r.App)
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
	p, ok := processByID(pid)
	// The system cannot describe it while it changes into the app.
	for try := 0; !ok && try < 20; try++ {
		time.Sleep(10 * time.Millisecond)
		p, ok = processByID(pid)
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
	if err := target.SignalPID(p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, fmt.Errorf("could not stop %s: %w", p.program, err)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, ok := r.running(); !ok {
			return true, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return false, fmt.Errorf("%s is still running", p.program)
		}
	}
}
