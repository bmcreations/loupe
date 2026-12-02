package extmgr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Entry is one installed managed extension, as managed-extensions.json
// keeps it.
type Entry struct {
	Name     string `json:"name"`
	Official bool   `json:"official"`
	URL      string `json:"url,omitempty"`
	// Track is "pin" for an official extension installed without --ref,
	// else the --ref given.
	Track string `json:"track"`
	// Ref is the ref it was installed at: the index's ref for Track "pin",
	// else the --ref given.
	Ref string `json:"ref"`
	// PinFrom is where a pin's Ref came from: "remote" for the index on
	// loupe's main, "embedded" for the one built into loupe. An offline start
	// moves only an embedded pin, so it never downgrades a remote one.
	PinFrom string `json:"pinFrom,omitempty"`
	Commit  string `json:"commit"`
	Port    int    `json:"port"`
	// Env is the environment captured at ext add, from EnvAllowlist only.
	Env map[string]string `json:"env,omitempty"`
}

// Store reads and writes managed-extensions.json.
type Store struct {
	Path string
}

type storeFile struct {
	Extensions []Entry `json:"extensions"`
}

// Load answers the stored entries; a missing file holds none.
func (s Store) Load() ([]Entry, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	return f.Extensions, nil
}

// Save replaces the stored entries. It writes a temporary file beside Path,
// mode 0600 since entries hold paths from the user's shell, and renames it.
func (s Store) Save(entries []Entry) error {
	b, err := json.MarshalIndent(storeFile{Extensions: entries}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(s.Path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

// EnvAllowlist is the environment ext add may capture and loupe sets when it
// starts the extension: the toolchains an extension's builds need.
var EnvAllowlist = []string{"JAVA_HOME", "ANDROID_HOME", "ANDROID_SDK_ROOT", "ANDROID_NDK_HOME", "PATH"}

// FilterEnv answers a copy of env, or an error naming the first key, sorted,
// that EnvAllowlist doesn't hold.
func FilterEnv(env map[string]string) (map[string]string, error) {
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if !slices.Contains(EnvAllowlist, k) {
			return nil, fmt.Errorf("env %q is not accepted; only JAVA_HOME, ANDROID_HOME, ANDROID_SDK_ROOT, ANDROID_NDK_HOME and PATH are", k)
		}
	}
	return maps.Clone(env), nil
}
