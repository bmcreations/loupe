package android

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ApksimStore is where loupe keeps its apksim simulators. Each simulator is
// one file, <ConfigDir>/<name>.json, which is also the engine's
// DROIDSIM_CONFIG; the directory listing is the list. Nothing else indexes
// them, so a restarted loupe reads the same list.
type ApksimStore struct {
	// ConfigDir holds the simulator files: <config dir>/loupe/apksim.
	ConfigDir string
	// CacheDir holds one instance directory per simulator, where its copy of
	// the capture library sits: <cache dir>/loupe/apksim.
	CacheDir string
	// RunRoot is the android CLI's run directory, ~/.apksim/run, where the
	// engine keeps instance loupe-<name>'s sandbox and control socket.
	RunRoot string
}

// DefaultApksimStore is the store under the user's own config, cache and home
// directories.
func DefaultApksimStore() (ApksimStore, error) {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return ApksimStore{}, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return ApksimStore{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ApksimStore{}, err
	}
	return ApksimStore{
		ConfigDir: filepath.Join(cfg, "loupe", "apksim"),
		CacheDir:  filepath.Join(cache, "loupe", "apksim"),
		RunRoot:   filepath.Join(home, ".apksim", "run"),
	}, nil
}

// ApksimSimulator is one simulator file.
type ApksimSimulator struct {
	Name    string
	Profile string
}

// apksimFile is the file's content. It holds only keys the tool documents for
// DROIDSIM_CONFIG. Headless is always written false, so nothing in a person's
// own droidsim config turns the presenter off.
type apksimFile struct {
	Profile  string `json:"profile"`
	Headless bool   `json:"headless"`
}

// The engine names an instance with up to 64 characters of [A-Za-z0-9._-];
// loupe's own carry the "loupe-" prefix, which leaves 58 for the name.
const (
	apksimInstancePrefix = "loupe-"
	ApksimMaxNameLen     = 64 - len(apksimInstancePrefix)
)

var (
	// ErrApksimExists is returned by Create for a name already taken, compared
	// without case because the default macOS volume ignores it.
	ErrApksimExists = errors.New("an apksim simulator with that name exists")
	// ErrApksimNotFound is returned for a name with no simulator file.
	ErrApksimNotFound = errors.New("no apksim simulator with that name")
)

// ApksimNameRule is the spec's nameRule: the tool's instance-name characters,
// starting with a letter or digit, at most ApksimMaxNameLen long.
const ApksimNameRule = `^[A-Za-z0-9][A-Za-z0-9._-]{0,57}$`

var apksimNameRE = regexp.MustCompile(ApksimNameRule)

// ValidApksimName reports why name cannot name a simulator, or nil.
func ValidApksimName(name string) error {
	if !apksimNameRE.MatchString(name) {
		return fmt.Errorf("apksim name %q must be 1 to %d of A-Z a-z 0-9 . _ -, starting with a letter or digit", name, ApksimMaxNameLen)
	}
	return nil
}

// InstanceName is the engine's name for simulator name: loupe-<name>.
func InstanceName(name string) string { return apksimInstancePrefix + name }

// ConfigPath is simulator name's file, its DROIDSIM_CONFIG.
func (s ApksimStore) ConfigPath(name string) string {
	return filepath.Join(s.ConfigDir, name+".json")
}

// InstanceDir is simulator name's instance directory, before symlinks are
// resolved. PrepareInstanceDir makes it and returns the resolved path.
func (s ApksimStore) InstanceDir(name string) string {
	return filepath.Join(s.CacheDir, name)
}

// SandboxDir is the engine's data directory for simulator name.
func (s ApksimStore) SandboxDir(name string) string {
	return filepath.Join(s.RunRoot, InstanceName(name))
}

// ControlSocket is simulator name's control.sock.
func (s ApksimStore) ControlSocket(name string) string {
	return filepath.Join(s.SandboxDir(name), "control.sock")
}

// Create writes simulator name's file and nothing else: it starts no process
// and downloads nothing. profile must be one of ApksimProfiles.
func (s ApksimStore) Create(name, profile string) (ApksimSimulator, error) {
	if err := ValidApksimName(name); err != nil {
		return ApksimSimulator{}, err
	}
	if _, ok := ApksimProfileByID(profile); !ok {
		return ApksimSimulator{}, fmt.Errorf("unknown apksim profile %q", profile)
	}
	if s.Exists(name) {
		return ApksimSimulator{}, fmt.Errorf("%w: %s", ErrApksimExists, name)
	}
	if err := os.MkdirAll(s.ConfigDir, 0o755); err != nil {
		return ApksimSimulator{}, err
	}
	data, err := json.Marshal(apksimFile{Profile: profile, Headless: false})
	if err != nil {
		return ApksimSimulator{}, err
	}
	if err := writeFileAtomic(s.ConfigPath(name), append(data, '\n')); err != nil {
		return ApksimSimulator{}, err
	}
	return ApksimSimulator{Name: name, Profile: profile}, nil
}

// Exists reports whether a simulator file has name, compared without case.
func (s ApksimStore) Exists(name string) bool {
	entries, err := os.ReadDir(s.ConfigDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".json"); ok && strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// Get reads simulator name's file.
func (s ApksimStore) Get(name string) (ApksimSimulator, error) {
	if err := ValidApksimName(name); err != nil {
		return ApksimSimulator{}, err
	}
	data, err := os.ReadFile(s.ConfigPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return ApksimSimulator{}, fmt.Errorf("%w: %s", ErrApksimNotFound, name)
	}
	if err != nil {
		return ApksimSimulator{}, err
	}
	return parseApksimFile(name, data)
}

// List reads every simulator file, sorted by name. A file that does not parse,
// or names no known profile, is skipped and logged.
func (s ApksimStore) List() ([]ApksimSimulator, error) {
	entries, err := os.ReadDir(s.ConfigDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ApksimSimulator
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || ValidApksimName(name) != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.ConfigDir, e.Name()))
		if err != nil {
			log.Printf("apksim: skipping %s: %v", e.Name(), err)
			continue
		}
		sim, err := parseApksimFile(name, data)
		if err != nil {
			log.Printf("apksim: skipping %s: %v", e.Name(), err)
			continue
		}
		out = append(out, sim)
	}
	return out, nil
}

func parseApksimFile(name string, data []byte) (ApksimSimulator, error) {
	var f apksimFile
	if err := json.Unmarshal(data, &f); err != nil {
		return ApksimSimulator{}, fmt.Errorf("apksim %s: %w", name, err)
	}
	if _, ok := ApksimProfileByID(f.Profile); !ok {
		return ApksimSimulator{}, fmt.Errorf("apksim %s: unknown profile %q", name, f.Profile)
	}
	return ApksimSimulator{Name: name, Profile: f.Profile}, nil
}

// PrepareInstanceDir makes simulator name's instance directory with mode 0700
// and returns its path with symlinks resolved. The capture library captures
// only from a directory that is this user's and closed to group and others,
// and the encoder finds the ring from the same resolved path.
func (s ApksimStore) PrepareInstanceDir(name string) (string, error) {
	dir := s.InstanceDir(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// MkdirAll leaves an existing directory's mode alone.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// apksimCaptureName is the capture library's file name, in .build/, beside
// loupe, and in each instance directory.
const apksimCaptureName = "loupe-apksim-capture.dylib"

// copyCaptureLib copies the capture library into instance directory dir and
// returns the copy's path. It writes a temporary file in dir and renames it
// over the old copy, so an engine that has the old one mapped keeps a whole
// file and a new loupe build replaces it.
func copyCaptureLib(src, dir string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(dir, ".capture-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, apksimCaptureName)
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", err
	}
	return dst, nil
}

// RemoveFiles removes simulator name's file, instance directory and sandbox.
// The ring is not a file; the runtime removes it with the encoder first.
func (s ApksimStore) RemoveFiles(name string) error {
	if err := ValidApksimName(name); err != nil {
		return err
	}
	var errs []error
	if err := os.Remove(s.ConfigPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, dir := range []string{s.InstanceDir(name), s.SandboxDir(name)} {
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
