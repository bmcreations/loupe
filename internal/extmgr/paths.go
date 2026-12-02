package extmgr

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Paths lays out managed extensions on disk for one loupe server, keyed by
// its port, so a spare server never touches another server's copy.
type Paths struct {
	// Root is <cache>/loupe/ext/<loupe port>.
	Root string
}

// NewPaths answers the layout under cacheDir for the server on loupePort.
func NewPaths(cacheDir string, loupePort int) Paths {
	return Paths{Root: filepath.Join(cacheDir, "loupe", "ext", strconv.Itoa(loupePort))}
}

// Dir is everything name keeps: its sources, binaries, data, log and pid file.
func (p Paths) Dir(name string) string { return filepath.Join(p.Root, name) }

// Src is name's source tree at sha.
func (p Paths) Src(name, sha string) string { return filepath.Join(p.Dir(name), "src-"+sha12(sha)) }

// Bin is name's binary built from sha.
func (p Paths) Bin(name, sha string) string { return filepath.Join(p.Dir(name), name+"-"+sha12(sha)) }

// Data is the -data-dir name runs with.
func (p Paths) Data(name string) string { return filepath.Join(p.Dir(name), "data") }

// Log is where name's stdout and stderr go.
func (p Paths) Log(name string) string { return filepath.Join(p.Dir(name), name+".log") }

// PID holds name's pid and binary path while it runs.
func (p Paths) PID(name string) string { return filepath.Join(p.Dir(name), name+".pid") }

func sha12(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// Prune removes name's sources and binaries other than keepSHA's, with any
// temporary ones a failed fetch or build left. Its data, log and pid file stay.
func Prune(p Paths, name, keepSHA string) error {
	ents, err := os.ReadDir(p.Dir(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := map[string]bool{
		filepath.Base(p.Src(name, keepSHA)): true,
		filepath.Base(p.Bin(name, keepSHA)): true,
	}
	var errs []error
	for _, e := range ents {
		n := e.Name()
		if keep[n] || !(strings.HasPrefix(n, "src-") || strings.HasPrefix(n, name+"-")) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(p.Dir(name), n)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
