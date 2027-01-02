package target

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// StateSaver saves a running virtual device's state so its next boot resumes
// it. Optional, as Stopper is: only an Emulator has a snapshot to save into.
type StateSaver interface {
	SaveState(ctx context.Context) (bool, error)
}

// WarmSaver saves a running emulator's state as the one every later boot
// starts from, whatever KeepState says.
type WarmSaver interface {
	SaveWarm(ctx context.Context) error
}

// StartStater reports when a start state was last saved on purpose.
type StartStater interface {
	StartSavedAt() time.Time
}

// SnapshotKind identifies the snapshot mechanism a target provides.
const (
	SnapshotKindVM     = "vm"     // live VM RAM + disk snapshot (Android AVD)
	SnapshotKindDevice = "device" // APFS CoW device data snapshot (iOS Simulator)
	SnapshotKindApp    = "app"    // APFS CoW single-app container snapshot (iOS Simulator, no reboot)
)

// ErrSnapshotNotFound is returned when loading or deleting a snapshot that does not exist.
var ErrSnapshotNotFound = errors.New("snapshot not found")

// SnapshotInfo describes one user-managed snapshot of a target.
type SnapshotInfo struct {
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	App       string    `json:"app,omitempty"`
	SizeBytes int64     `json:"sizeBytes"`
	CreatedAt time.Time `json:"createdAt"`
}

// SnapshotSaveOptions configures SaveSnapshot.
type SnapshotSaveOptions struct {
	// App restricts the snapshot to one installed app's data container
	// (iOS Simulator only; skips simulator shutdown/reboot).
	App string
}

// SnapshotSaveResult is returned by Snapshotter.SaveSnapshot.
type SnapshotSaveResult struct {
	Snapshot SnapshotInfo `json:"snapshot"`
	Evicted  []string     `json:"evicted,omitempty"`
}

// Snapshotter is an optional target capability for named state snapshots.
type Snapshotter interface {
	SnapshotKind() string
	MaxSnapshots() int
	ListSnapshots(ctx context.Context) ([]SnapshotInfo, error)
	SaveSnapshot(ctx context.Context, name string, opts SnapshotSaveOptions) (SnapshotSaveResult, error)
	LoadSnapshot(ctx context.Context, name string) error
	DeleteSnapshot(ctx context.Context, name string) error
	// NeedsStreamReset reports whether loading name disrupts an active video
	// stream (true for AVD VM loads and full iOS device loads; false for iOS
	// app-scoped container restores).
	NeedsStreamReset(ctx context.Context, name string) bool
}

var snapshotNamePattern = lazyregexp.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// reservedSnapshots are internal emulator snapshot names that user snapshot
// operations never list, overwrite, load or delete.
var reservedSnapshots = map[string]bool{
	"loupe-warm":   true,
	"default_boot": true,
}

// ValidateSnapshotName checks that name is a safe, non-reserved snapshot slug.
func ValidateSnapshotName(name string) error {
	if !snapshotNamePattern.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid snapshot name %q: want 1-64 characters [A-Za-z0-9._-] starting with a letter or digit", name)
	}
	if reservedSnapshots[name] {
		return fmt.Errorf("snapshot name %q is reserved", name)
	}
	return nil
}

// IsReservedSnapshot reports whether name is a reserved internal snapshot name.
func IsReservedSnapshot(name string) bool {
	return reservedSnapshots[name]
}
