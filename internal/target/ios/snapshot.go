package ios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/simsnap"
	"github.com/bmcreations/loupe/internal/target"
)

// Seams so tests can redirect simulator data and snapshot storage to temp dirs.
var (
	simDataDir = defaultSimDataDir
	simSnapDir = defaultSimSnapDir
)

func defaultSimDataDir(udid string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices", udid, "data"), nil
}

func defaultSimSnapDir(udid string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "loupe", "simsnap", udid), nil
}

func (s *Simulator) snapStore() (*simsnap.Store, error) {
	dir, err := simSnapDir(s.UDID())
	if err != nil {
		return nil, err
	}
	return simsnap.NewStore(dir, simsnap.DefaultMaxSnapshots), nil
}

func (s *Simulator) appDataContainer(ctx context.Context, bundle string) (string, error) {
	if !bundleIDRE.MatchString(bundle) {
		return "", fmt.Errorf("invalid bundle ID %q", bundle)
	}
	out, err := simctlCmd(ctx, s.UDID(), "get_app_container", s.UDID(), bundle, "data").Output()
	if err != nil {
		if appContainerMissing(err) && ctx.Err() == nil {
			return "", fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
		}
		return "", fmt.Errorf("simctl get_app_container %s: %w", bundle, err)
	}
	root := strings.TrimSpace(string(out))
	if root == "" || root == "(null)" || !filepath.IsAbs(root) {
		return "", fmt.Errorf("app %s has no writable data container (%q)", bundle, root)
	}
	return root, nil
}

// SnapshotKind implements target.Snapshotter.
func (s *Simulator) SnapshotKind() string { return target.SnapshotKindDevice }

// MaxSnapshots implements target.Snapshotter.
func (s *Simulator) MaxSnapshots() int { return simsnap.DefaultMaxSnapshots }

// NeedsStreamReset implements target.Snapshotter. Full device snapshots stop
// and reboot the simulator (requiring a stream swap); app-scoped snapshots keep
// the simulator booted and simcap streaming uninterrupted.
func (s *Simulator) NeedsStreamReset(_ context.Context, name string) bool {
	st, err := s.snapStore()
	if err != nil {
		return true
	}
	m, err := st.GetMeta(name)
	if err != nil {
		return true
	}
	return m.App == ""
}

// ListSnapshots implements target.Snapshotter.
func (s *Simulator) ListSnapshots(_ context.Context) ([]target.SnapshotInfo, error) {
	st, err := s.snapStore()
	if err != nil {
		return nil, err
	}
	metas, err := st.List()
	if err != nil {
		return nil, err
	}
	out := make([]target.SnapshotInfo, 0, len(metas))
	for _, m := range metas {
		kind := target.SnapshotKindDevice
		if m.App != "" {
			kind = target.SnapshotKindApp
		}
		out = append(out, target.SnapshotInfo{
			Name:      m.Name,
			Kind:      kind,
			App:       m.App,
			SizeBytes: m.SizeBytes,
			CreatedAt: m.CreatedAt,
		})
	}
	return out, nil
}

// SaveSnapshot implements target.Snapshotter using APFS CoW cloning via simsnap.
//
// When opts.App is set, only that app's Data container is snapshotted: the app
// is terminated to flush SQLite/UserDefaults, cloned via clonefile(2), and
// relaunched while the simulator and live stream stay up (~200–600 ms).
//
// When opts.App is empty, the entire simulator data/ directory is snapshotted
// (shutting down and rebooting if currently booted).
func (s *Simulator) SaveSnapshot(ctx context.Context, name string, opts target.SnapshotSaveOptions) (target.SnapshotSaveResult, error) {
	if err := target.ValidateSnapshotName(name); err != nil {
		return target.SnapshotSaveResult{}, err
	}
	st, err := s.snapStore()
	if err != nil {
		return target.SnapshotSaveResult{}, err
	}

	if opts.App != "" {
		return s.saveAppSnapshot(ctx, st, name, opts.App)
	}

	dataDir, err := simDataDir(s.UDID())
	if err != nil {
		return target.SnapshotSaveResult{}, err
	}

	wasBooted := s.booted.Load()
	if wasBooted {
		if err := s.Stop(ctx); err != nil {
			return target.SnapshotSaveResult{}, fmt.Errorf("snapshot save %s: stop simulator: %w", name, err)
		}
	}
	res, saveErr := st.Save(name, dataDir)
	if wasBooted {
		if bootErr := s.Boot(ctx); bootErr != nil && saveErr == nil {
			return target.SnapshotSaveResult{}, fmt.Errorf("snapshot save %s: reboot simulator: %w", name, bootErr)
		}
	}
	if saveErr != nil {
		return target.SnapshotSaveResult{}, saveErr
	}
	return target.SnapshotSaveResult{
		Snapshot: target.SnapshotInfo{
			Name:      res.Meta.Name,
			Kind:      target.SnapshotKindDevice,
			SizeBytes: res.Meta.SizeBytes,
			CreatedAt: res.Meta.CreatedAt,
		},
		Evicted: res.Evicted,
	}, nil
}

func (s *Simulator) saveAppSnapshot(ctx context.Context, st *simsnap.Store, name, bundle string) (target.SnapshotSaveResult, error) {
	containerDir, err := s.appDataContainer(ctx, bundle)
	if err != nil {
		return target.SnapshotSaveResult{}, err
	}
	wasBooted := s.booted.Load()
	if wasBooted {
		if err := s.Terminate(ctx, bundle); err != nil {
			return target.SnapshotSaveResult{}, fmt.Errorf("snapshot save %s: terminate %s: %w", name, bundle, err)
		}
	}
	res, saveErr := st.SaveWithApp(name, bundle, containerDir)
	if wasBooted {
		if _, launchErr := s.Launch(ctx, bundle, ""); launchErr != nil && saveErr == nil {
			return target.SnapshotSaveResult{}, fmt.Errorf("snapshot save %s: relaunch %s: %w", name, bundle, launchErr)
		}
	}
	if saveErr != nil {
		return target.SnapshotSaveResult{}, saveErr
	}
	return target.SnapshotSaveResult{
		Snapshot: target.SnapshotInfo{
			Name:      res.Meta.Name,
			Kind:      target.SnapshotKindApp,
			App:       bundle,
			SizeBytes: res.Meta.SizeBytes,
			CreatedAt: res.Meta.CreatedAt,
		},
		Evicted: res.Evicted,
	}, nil
}

// LoadSnapshot implements target.Snapshotter using APFS CoW restore via simsnap.
// App-scoped snapshots terminate the app, swap its Data container via RENAME_SWAP,
// and relaunch it without rebooting the simulator. Device-scoped snapshots shut
// down, swap data/, and reboot if booted.
func (s *Simulator) LoadSnapshot(ctx context.Context, name string) error {
	if err := target.ValidateSnapshotName(name); err != nil {
		return err
	}
	st, err := s.snapStore()
	if err != nil {
		return err
	}
	meta, err := st.GetMeta(name)
	if err != nil {
		if errors.Is(err, simsnap.ErrNotFound) {
			return fmt.Errorf("%s: %w", name, target.ErrSnapshotNotFound)
		}
		return err
	}

	if meta.App != "" {
		return s.loadAppSnapshot(ctx, st, name, meta.App)
	}

	dataDir, err := simDataDir(s.UDID())
	if err != nil {
		return err
	}

	wasBooted := s.booted.Load()
	if wasBooted {
		if err := s.Stop(ctx); err != nil {
			return fmt.Errorf("snapshot load %s: stop simulator: %w", name, err)
		}
	}
	restoreErr := st.Restore(name, dataDir)
	if errors.Is(restoreErr, simsnap.ErrNotFound) {
		restoreErr = fmt.Errorf("%s: %w", name, target.ErrSnapshotNotFound)
	}
	if wasBooted {
		if bootErr := s.Boot(ctx); bootErr != nil && restoreErr == nil {
			return fmt.Errorf("snapshot load %s: reboot simulator: %w", name, bootErr)
		}
	}
	return restoreErr
}

func (s *Simulator) loadAppSnapshot(ctx context.Context, st *simsnap.Store, name, bundle string) error {
	containerDir, err := s.appDataContainer(ctx, bundle)
	if err != nil {
		return err
	}
	wasBooted := s.booted.Load()
	if wasBooted {
		if err := s.Terminate(ctx, bundle); err != nil {
			return fmt.Errorf("snapshot load %s: terminate %s: %w", name, bundle, err)
		}
	}
	restoreErr := st.Restore(name, containerDir)
	if errors.Is(restoreErr, simsnap.ErrNotFound) {
		restoreErr = fmt.Errorf("%s: %w", name, target.ErrSnapshotNotFound)
	}
	if wasBooted {
		if _, launchErr := s.Launch(ctx, bundle, ""); launchErr != nil && restoreErr == nil {
			return fmt.Errorf("snapshot load %s: relaunch %s: %w", name, bundle, launchErr)
		}
	}
	return restoreErr
}

// DeleteSnapshot implements target.Snapshotter.
func (s *Simulator) DeleteSnapshot(_ context.Context, name string) error {
	if err := target.ValidateSnapshotName(name); err != nil {
		return err
	}
	st, err := s.snapStore()
	if err != nil {
		return err
	}
	if err := st.Delete(name); err != nil {
		if errors.Is(err, simsnap.ErrNotFound) {
			return fmt.Errorf("%s: %w", name, target.ErrSnapshotNotFound)
		}
		return err
	}
	return nil
}

func (s *Simulator) deleteAllSnapshots() {
	if st, err := s.snapStore(); err == nil {
		_ = st.DeleteAll()
	}
}
