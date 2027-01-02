// Package simsnap provides copy-on-write APFS filesystem snapshots for iOS
// Simulator data directories. It is deliberately self-contained (zero loupe
// HTTP, session, or xcrun dependencies) so it can be extracted into a
// standalone library/CLI if another consumer needs it.
package simsnap

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// DefaultMaxSnapshots is the per-simulator snapshot cap. APFS CoW clones share
// unmodified blocks so 8 snapshots add near-zero baseline disk overhead.
const DefaultMaxSnapshots = 8

// ErrNotFound is returned when a named snapshot does not exist in the store.
var ErrNotFound = errors.New("snapshot not found")

// ErrUnsupported is returned on non-macOS platforms where APFS clonefile is unavailable.
var ErrUnsupported = errors.New("simsnap requires macOS APFS")

var namePattern = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Global bounded background reaper for displaced APFS directory trees.
// Moving a directory to a hidden trash path takes ~1 ms, while os.RemoveAll on
// thousands of cloned inodes takes ~1.3–1.5 s; reaping asynchronously keeps
// Restore, Save (overwrite), and Delete off that critical path.
const reapQueueCap = 64

var (
	reapOnce sync.Once
	reapCh   chan string
	reapWG   sync.WaitGroup
)

func initReaper() {
	reapOnce.Do(func() {
		reapCh = make(chan string, reapQueueCap)
		go func() {
			for p := range reapCh {
				_ = os.RemoveAll(p)
				reapWG.Done()
			}
		}()
	})
}

func enqueueReap(path string) {
	initReaper()
	reapWG.Add(1)
	select {
	case reapCh <- path:
	default:
		// Queue full: apply backpressure by reaping synchronously.
		_ = os.RemoveAll(path)
		reapWG.Done()
	}
}

// WaitReaper blocks until all asynchronously queued trash removals finish.
// Intended for tests and clean shutdown.
func WaitReaper() {
	reapWG.Wait()
}

func randHex() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Meta describes one saved simulator snapshot.
type Meta struct {
	Name      string    `json:"name"`
	App       string    `json:"app,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
}

// SaveResult is returned by Store.Save.
type SaveResult struct {
	Meta    Meta
	Evicted []string
}

// Store manages APFS CoW snapshots for a single simulator under Root.
// Layout:
//
//	<Root>/<name>/meta.json
//	<Root>/<name>/data/...
//	<Root>/.trash/<id>/...   (reaped asynchronously)
type Store struct {
	Root         string
	MaxSnapshots int
}

// NewStore creates a Store rooted at dir. If maxSnapshots <= 0, DefaultMaxSnapshots is used.
func NewStore(dir string, maxSnapshots int) *Store {
	if maxSnapshots <= 0 {
		maxSnapshots = DefaultMaxSnapshots
	}
	return &Store{Root: dir, MaxSnapshots: maxSnapshots}
}

func validateName(name string) error {
	if !namePattern.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid snapshot name %q", name)
	}
	return nil
}

func (s *Store) trashDir() string {
	return filepath.Join(s.Root, ".trash")
}

// moveToTrash renames path into <Root>/.trash/<rand> and schedules async removal.
// If cross-device rename fails, it schedules async removal of path in place.
func (s *Store) moveToTrash(path string) {
	tdir := s.trashDir()
	if os.MkdirAll(tdir, 0o755) == nil {
		dst := filepath.Join(tdir, randHex())
		if os.Rename(path, dst) == nil {
			enqueueReap(dst)
			return
		}
	}
	enqueueReap(path)
}

// List returns all valid snapshots in the store, newest first.
func (s *Store) List() ([]Meta, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Meta
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		meta, ok := s.readMeta(ent.Name())
		if !ok {
			continue
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *Store) readMeta(name string) (Meta, bool) {
	dir := filepath.Join(s.Root, name)
	dataDir := filepath.Join(dir, "data")
	fi, err := os.Stat(dataDir)
	if err != nil || !fi.IsDir() {
		return Meta{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err == nil {
		var m Meta
		if json.Unmarshal(raw, &m) == nil && m.Name != "" {
			return m, true
		}
	}
	return Meta{Name: name, CreatedAt: fi.ModTime().UTC()}, true
}

// GetMeta returns the metadata for a single snapshot, or ErrNotFound.
func (s *Store) GetMeta(name string) (Meta, error) {
	if err := validateName(name); err != nil {
		return Meta{}, err
	}
	m, ok := s.readMeta(name)
	if !ok {
		return Meta{}, fmt.Errorf("simsnap %s: %w", name, ErrNotFound)
	}
	return m, nil
}

// Save clones dataDir into a named device-scoped APFS CoW snapshot.
func (s *Store) Save(name, dataDir string) (SaveResult, error) {
	return s.SaveWithApp(name, "", dataDir)
}

// SaveWithApp clones dataDir into a named APFS CoW snapshot (recording app when
// non-empty for app-container snapshots), atomically replacing any existing
// snapshot of the same name via RENAME_SWAP and LRU-evicting the oldest
// snapshots past MaxSnapshots.
func (s *Store) SaveWithApp(name, app, dataDir string) (SaveResult, error) {
	if err := validateName(name); err != nil {
		return SaveResult{}, err
	}
	fi, err := os.Stat(dataDir)
	if err != nil || !fi.IsDir() {
		return SaveResult{}, fmt.Errorf("simsnap save %s: simulator data dir %q not found", name, dataDir)
	}
	if err := os.MkdirAll(s.Root, 0o755); err != nil {
		return SaveResult{}, fmt.Errorf("simsnap save %s: %w", name, err)
	}

	// Stage into a hidden temp sibling inside s.Root so a failed clone never
	// corrupts an existing snapshot of the same name and never collides with
	// valid user snapshot names.
	stage, err := os.MkdirTemp(s.Root, ".stage-")
	if err != nil {
		return SaveResult{}, fmt.Errorf("simsnap save %s: %w", name, err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			s.moveToTrash(stage)
		}
	}()

	if err := cloneDir(dataDir, filepath.Join(stage, "data")); err != nil {
		return SaveResult{}, fmt.Errorf("simsnap save %s: %w", name, err)
	}

	meta := Meta{
		Name:      name,
		App:       app,
		CreatedAt: time.Now().UTC(),
		SizeBytes: 0, // APFS CoW shares blocks with live data; logical size is not extra disk used
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return SaveResult{}, fmt.Errorf("simsnap save %s: %w", name, err)
	}
	if err := os.WriteFile(filepath.Join(stage, "meta.json"), raw, 0o644); err != nil {
		return SaveResult{}, fmt.Errorf("simsnap save %s: %w", name, err)
	}

	dst := filepath.Join(s.Root, name)
	if _, err := os.Stat(dst); err == nil {
		// Atomic RENAME_SWAP: dst gets the new snapshot, stage gets the displaced old one.
		if err := swapDirs(stage, dst); err != nil {
			return SaveResult{}, fmt.Errorf("simsnap save %s: swap existing: %w", name, err)
		}
		cleanupStage = false
		s.moveToTrash(stage)
	} else {
		if err := os.Rename(stage, dst); err != nil {
			return SaveResult{}, fmt.Errorf("simsnap save %s: commit: %w", name, err)
		}
		cleanupStage = false
	}

	evicted := s.prune(name)
	return SaveResult{Meta: meta, Evicted: evicted}, nil
}

// Restore atomically replaces dataDir with a fresh APFS CoW clone of the named
// snapshot using RENAME_SWAP and reaps the displaced live directory asynchronously.
// The snapshot itself remains intact for repeated restores.
// The caller must ensure the simulator is shut down before calling Restore.
func (s *Store) Restore(name, dataDir string) error {
	if err := validateName(name); err != nil {
		return err
	}
	snapData := filepath.Join(s.Root, name, "data")
	if fi, err := os.Stat(snapData); err != nil || !fi.IsDir() {
		return fmt.Errorf("simsnap restore %s: %w", name, ErrNotFound)
	}

	parent := filepath.Dir(dataDir)
	base := filepath.Base(dataDir)
	tmpNew := filepath.Join(parent, "."+base+".simsnap-"+randHex())

	if err := cloneDir(snapData, tmpNew); err != nil {
		_ = os.RemoveAll(tmpNew)
		return fmt.Errorf("simsnap restore %s: clone: %w", name, err)
	}

	if _, err := os.Stat(dataDir); err == nil {
		// Single atomic kernel swap: dataDir becomes the restored clone,
		// tmpNew becomes the displaced old live data.
		if err := swapDirs(tmpNew, dataDir); err != nil {
			s.moveToTrash(tmpNew)
			return fmt.Errorf("simsnap restore %s: swap: %w", name, err)
		}
		s.moveToTrash(tmpNew)
		return nil
	}
	if err := os.Rename(tmpNew, dataDir); err != nil {
		s.moveToTrash(tmpNew)
		return fmt.Errorf("simsnap restore %s: install: %w", name, err)
	}
	return nil
}

// Delete removes one named snapshot from the store by moving it to hidden trash
// and reaping asynchronously.
func (s *Store) Delete(name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	dst := filepath.Join(s.Root, name)
	if _, err := os.Stat(dst); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("simsnap delete %s: %w", name, ErrNotFound)
		}
		return err
	}
	s.moveToTrash(dst)
	return nil
}

// DeleteAll removes every snapshot in the store.
func (s *Store) DeleteAll() error {
	return os.RemoveAll(s.Root)
}

func (s *Store) prune(keep string) []string {
	if s.MaxSnapshots <= 0 {
		return nil
	}
	list, err := s.List()
	if err != nil || len(list) <= s.MaxSnapshots {
		return nil
	}
	var evicted []string
	// list is newest-first; evict from the tail.
	for i := len(list) - 1; i >= 0 && len(list)-len(evicted) > s.MaxSnapshots; i-- {
		if list[i].Name == keep {
			continue
		}
		s.moveToTrash(filepath.Join(s.Root, list[i].Name))
		evicted = append(evicted, list[i].Name)
	}
	return evicted
}
