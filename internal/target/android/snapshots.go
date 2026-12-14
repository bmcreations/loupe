package android

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// DefaultMaxAVDSnapshots caps user-managed QEMU RAM snapshots per AVD.
// Each snapshot writes uncompressed guest RAM (~2.5 GiB on a 2 GiB AVD), so 4
// keeps worst-case disk usage around ~10 GiB while covering branching test loops.
const DefaultMaxAVDSnapshots = 4

// LoadSnapshot restores a named snapshot on a running emulator through the
// emulator console. Like SaveSnapshot, the verdict is in-band OK/KO.
func (a ADB) LoadSnapshot(ctx context.Context, serial, name string) error {
	out, err := exec.CommandContext(ctx, a.bin(), "-s", serial, "emu", "avd", "snapshot", "load", name).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("load snapshot %s on %s: %w: %s", name, serial, err, text)
	}
	if strings.Contains(text, "KO") || !strings.Contains(text, "OK") {
		return fmt.Errorf("load snapshot %s on %s: %s", name, serial, text)
	}
	return nil
}

// DeleteSnapshot deletes a named snapshot on a running emulator through the
// emulator console.
func (a ADB) DeleteSnapshot(ctx context.Context, serial, name string) error {
	out, err := exec.CommandContext(ctx, a.bin(), "-s", serial, "emu", "avd", "snapshot", "delete", name).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("delete snapshot %s on %s: %w: %s", name, serial, err, text)
	}
	if strings.Contains(text, "KO") || !strings.Contains(text, "OK") {
		return fmt.Errorf("delete snapshot %s on %s: %s", name, serial, text)
	}
	return nil
}

// SnapshotKind implements target.Snapshotter.
func (e *Emulator) SnapshotKind() string { return target.SnapshotKindVM }

// MaxSnapshots implements target.Snapshotter.
func (e *Emulator) MaxSnapshots() int { return DefaultMaxAVDSnapshots }

// NeedsStreamReset implements target.Snapshotter. QEMU snapshot load resets
// guest ADB sockets so an active scrcpy stream must be swapped.
func (e *Emulator) NeedsStreamReset(_ context.Context, _ string) bool { return true }

// ListSnapshots implements target.Snapshotter. It excludes reserved internal
// snapshots (loupe-warm, default_boot) and returns valid snapshots newest-first.
func (e *Emulator) ListSnapshots(_ context.Context) ([]target.SnapshotInfo, error) {
	if e.cfg.Dir == "" {
		return nil, nil
	}
	snapsDir := filepath.Join(e.cfg.Dir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list snapshots on %s: %w", e.cfg.AVD, err)
	}
	var out []target.SnapshotInfo
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() || target.IsReservedSnapshot(name) || !hasSnapshot(e.cfg.Dir, name) {
			continue
		}
		dir := filepath.Join(snapsDir, name)
		size, mod := snapshotDirStats(dir)
		out = append(out, target.SnapshotInfo{
			Name:      name,
			Kind:      target.SnapshotKindVM,
			SizeBytes: size,
			CreatedAt: mod,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// SaveSnapshot implements target.Snapshotter. The AVD must be running.
// After saving, oldest user snapshots beyond MaxSnapshots are evicted (never
// loupe-warm or default_boot).
func (e *Emulator) SaveSnapshot(ctx context.Context, name string, opts target.SnapshotSaveOptions) (target.SnapshotSaveResult, error) {
	if opts.App != "" {
		return target.SnapshotSaveResult{}, fmt.Errorf("app-scoped snapshots are not supported on Android AVDs (QEMU snapshots capture the entire VM)")
	}
	if err := target.ValidateSnapshotName(name); err != nil {
		return target.SnapshotSaveResult{}, err
	}
	if e.cfg.Dir == "" {
		return target.SnapshotSaveResult{}, fmt.Errorf("save snapshot %s on %s: no AVD directory", name, e.cfg.AVD)
	}
	in := e.current()
	if in == nil {
		return target.SnapshotSaveResult{}, fmt.Errorf("save snapshot %s on %s: emulator is not running", name, e.cfg.AVD)
	}
	serial := in.Info().Serial
	defer e.hold()()
	if err := e.wake(ctx, serial); err != nil {
		return target.SnapshotSaveResult{}, err
	}

	started := time.Now()
	err := e.adb.SaveSnapshot(ctx, serial, name)
	e.traceWith("snapshot_save", serial, started, err, map[string]any{"snapshot": name})
	if err != nil {
		return target.SnapshotSaveResult{}, err
	}

	evicted := e.pruneSnapshots(ctx, serial, name)
	dir := filepath.Join(e.cfg.Dir, "snapshots", name)
	size, mod := snapshotDirStats(dir)
	if mod.IsZero() {
		mod = time.Now().UTC()
	}
	return target.SnapshotSaveResult{
		Snapshot: target.SnapshotInfo{
			Name:      name,
			Kind:      target.SnapshotKindVM,
			SizeBytes: size,
			CreatedAt: mod,
		},
		Evicted: evicted,
	}, nil
}

// LoadSnapshot implements target.Snapshotter. The AVD must be running.
func (e *Emulator) LoadSnapshot(ctx context.Context, name string) error {
	if err := target.ValidateSnapshotName(name); err != nil {
		return err
	}
	if e.cfg.Dir == "" {
		return fmt.Errorf("load snapshot %s on %s: no AVD directory", name, e.cfg.AVD)
	}
	if !hasSnapshot(e.cfg.Dir, name) {
		return fmt.Errorf("load snapshot %s on %s: %w", name, e.cfg.AVD, target.ErrSnapshotNotFound)
	}
	in := e.current()
	if in == nil {
		return fmt.Errorf("load snapshot %s on %s: emulator is not running", name, e.cfg.AVD)
	}
	serial := in.Info().Serial
	defer e.hold()()
	if err := e.wake(ctx, serial); err != nil {
		return err
	}

	started := time.Now()
	err := e.adb.LoadSnapshot(ctx, serial, name)
	e.traceWith("snapshot_load", serial, started, err, map[string]any{"snapshot": name})
	return err
}

// DeleteSnapshot implements target.Snapshotter. Works whether the AVD is
// running (via emulator console) or stopped (removes snapshot dir directly).
func (e *Emulator) DeleteSnapshot(ctx context.Context, name string) error {
	if err := target.ValidateSnapshotName(name); err != nil {
		return err
	}
	if e.cfg.Dir == "" {
		return fmt.Errorf("delete snapshot %s on %s: no AVD directory", name, e.cfg.AVD)
	}
	dir := filepath.Join(e.cfg.Dir, "snapshots", name)
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("delete snapshot %s on %s: %w", name, e.cfg.AVD, target.ErrSnapshotNotFound)
		}
		return err
	}
	if in := e.current(); in != nil {
		serial := in.Info().Serial
		defer e.hold()()
		if err := e.adb.DeleteSnapshot(ctx, serial, name); err != nil {
			return err
		}
		_ = os.RemoveAll(dir)
		return nil
	}
	return os.RemoveAll(dir)
}

func (e *Emulator) pruneSnapshots(ctx context.Context, serial, keep string) []string {
	max := e.MaxSnapshots()
	if max <= 0 {
		return nil
	}
	list, err := e.ListSnapshots(ctx)
	if err != nil || len(list) <= max {
		return nil
	}
	var evicted []string
	for i := len(list) - 1; i >= 0 && len(list)-len(evicted) > max; i-- {
		cand := list[i].Name
		if cand == keep || target.IsReservedSnapshot(cand) {
			continue
		}
		if err := e.adb.DeleteSnapshot(ctx, serial, cand); err == nil {
			_ = os.RemoveAll(filepath.Join(e.cfg.Dir, "snapshots", cand))
			evicted = append(evicted, cand)
		}
	}
	return evicted
}

// removeUserSnapshots deletes every non-reserved snapshot directory under
// <e.cfg.Dir>/snapshots. Called by ResetState because -wipe-data invalidates
// the qcow2 disk state those snapshots depend on.
func (e *Emulator) removeUserSnapshots() error {
	if e.cfg.Dir == "" {
		return nil
	}
	snapsDir := filepath.Join(e.cfg.Dir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, ent := range entries {
		if !ent.IsDir() || target.IsReservedSnapshot(ent.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(snapsDir, ent.Name())); err != nil {
			return err
		}
	}
	return nil
}

func snapshotDirStats(dir string) (int64, time.Time) {
	var total int64
	var latest time.Time
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
			if fi.ModTime().After(latest) {
				latest = fi.ModTime().UTC()
			}
		}
		return nil
	})
	return total, latest
}
