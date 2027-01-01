package ios

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"howett.net/plist"
)

//go:embed loupenet/loupenet.m
var netSource []byte

//go:embed loupenet/addresses.h
var addressSource []byte

func loupenetDylib(ctx context.Context) (string, error) {
	dir, err := target.CameraDir()
	if err != nil {
		return "", err
	}
	ver, err := exec.CommandContext(ctx, "xcrun", "--sdk", "iphonesimulator", "--show-sdk-version").Output()
	if err != nil {
		return "", fmt.Errorf("loupenet SDK: %w", err)
	}
	hash := sha256.New()
	hash.Write(netSource)
	hash.Write(addressSource)
	hash.Write(ver)
	out := filepath.Join(dir, fmt.Sprintf("loupenet-%x.dylib", hash.Sum(nil)[:8]))
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	build, err := os.MkdirTemp(dir, "loupenet-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(build)
	src := filepath.Join(build, "loupenet.m")
	if err := os.WriteFile(src, netSource, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(build, "addresses.h"), addressSource, 0600); err != nil {
		return "", err
	}
	tmp := filepath.Join(build, "loupenet.dylib")
	cmd := exec.CommandContext(ctx, "xcrun", "--sdk", "iphonesimulator", "clang", "-dynamiclib", "-arch", "arm64", "-arch", "x86_64", "-mios-simulator-version-min=15.0", "-fobjc-arc", "-O2", "-framework", "Foundation", "-framework", "CFNetwork", "-framework", "Network", "-framework", "SystemConfiguration", "-o", tmp, src)
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("loupenet build: %w: %s", err, b)
	}
	return out, os.Rename(tmp, out)
}

// A simulator stores its entitlements in the executable. Only a user-installed
// debug build can opt in. Never relaunch SpringBoard or a system app.
func (s *Simulator) checkOfflineApp(ctx context.Context, bundle string) error {
	if !ValidBundleID(bundle) || strings.HasPrefix(strings.ToLower(bundle), "com.apple.") {
		return fmt.Errorf("%w: select your simulator debug app", target.ErrBadLaunchOptions)
	}
	apps, err := simListApps(ctx, s.UDID())
	if err != nil {
		return err
	}
	for _, app := range apps {
		if app.BundleID != bundle {
			continue
		}
		b, err := machoEntitlements(app.Executable)
		if err != nil {
			return err
		}
		var ent struct {
			Debug bool `plist:"get-task-allow"`
		}
		if _, err := plist.Unmarshal(b, &ent); err == nil && ent.Debug {
			return nil
		}
		return fmt.Errorf("%w: offline requires a debug build with get-task-allow", target.ErrBadLaunchOptions)
	}
	return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
}

// A fresh inode per launch keeps a dying process from answering for its
// successor. The file survives a server restart. Only the shim writes the
// last two words (the command it applied and its PID).
func (s *Simulator) offlineFile(bundle string) (string, error) {
	dir, err := target.CameraDir()
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(s.UDID() + "\x00" + bundle))
	return filepath.Join(dir, fmt.Sprintf("offline-%x", key[:16])), nil
}

func offlineState(file string, pid int) (on, confirmed bool) {
	var b [24]byte
	f, err := os.Open(file)
	if err != nil {
		return false, false
	}
	defer f.Close()
	if _, err = io.ReadFull(f, b[:]); err != nil {
		return false, false
	}
	cmd := binary.LittleEndian.Uint64(b[:])
	if pid <= 0 || binary.LittleEndian.Uint64(b[16:]) != uint64(pid) || binary.LittleEndian.Uint64(b[8:]) != cmd {
		return false, false
	}
	return cmd&1 == 1, true
}

func offlineCommand(on bool) [8]byte {
	var b [8]byte
	rand.Read(b[:])
	b[0] &= 0xfe
	if on {
		b[0] |= 1
	}
	return b
}

func awaitOffline(ctx context.Context, file string, pid int, cmd [8]byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if b, err := os.ReadFile(file); err == nil && len(b) == 24 && pid > 0 &&
			[8]byte(b) == cmd && [8]byte(b[8:]) == cmd && binary.LittleEndian.Uint64(b[16:]) == uint64(pid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return target.ErrOfflineUnconfirmed
		case <-tick.C:
		}
	}
}

func toggleOffline(ctx context.Context, file string, pid int, on bool) error {
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := offlineCommand(on)
	if _, err := f.WriteAt(cmd[:], 0); err != nil {
		return err
	}
	if err := awaitOffline(ctx, file, pid, cmd); err != nil {
		// A suspended app may not process the command until it resumes.
		online := offlineCommand(false)
		_, _ = f.WriteAt(online[:], 0)
		return err
	}
	return nil
}

type offlineLaunchKey struct{}

func WithOfflineLaunch(ctx context.Context) context.Context {
	return context.WithValue(ctx, offlineLaunchKey{}, true)
}

// Prepare the control file before simctl starts the app, so even requests
// made during app initialization see the requested state.
func (s *Simulator) prepareOffline(ctx context.Context, bundle string) (lib, file string, err error) {
	if err = s.checkOfflineApp(ctx, bundle); err != nil {
		return
	}
	if lib, err = loupenetDylib(ctx); err != nil {
		return
	}
	dest, err := s.offlineFile(bundle)
	if err != nil {
		return "", "", err
	}
	f, err := os.CreateTemp(filepath.Dir(dest), "offline-launch-")
	if err != nil {
		return "", "", err
	}
	cmd := offlineCommand(true)
	_, err = f.Write(cmd[:])
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return lib, f.Name(), nil
}

func (s *Simulator) confirmOffline(ctx context.Context, bundle, file string, pid int) error {
	b, err := os.ReadFile(file)
	if err != nil || len(b) < 8 || b[0]&1 == 0 {
		return target.ErrOfflineUnconfirmed
	}
	if err := awaitOffline(ctx, file, pid, [8]byte(b)); err != nil {
		return err
	}
	alive, err := s.AppAlive(ctx, bundle, pid)
	if err != nil || !alive {
		return target.ErrOfflineUnconfirmed
	}
	dest, err := s.offlineFile(bundle)
	if err != nil {
		return err
	}
	return os.Rename(file, dest)
}

func (s *Simulator) offlineSetting(ctx context.Context) target.Setting {
	v := target.Setting{ID: "offline", Type: target.SettingBool, Value: false, Applies: "relaunch"}
	if s.simcap == "" {
		v.Reason = "needs simcap"
		return v
	}
	bundle, err := s.FrontApp(ctx)
	if err != nil {
		v.Reason = err.Error()
		v.Unread = true
		return v
	}
	v.Package = bundle
	if err := s.checkOfflineApp(ctx, bundle); err != nil {
		v.Reason = err.Error()
		return v
	}
	pid, err := s.AppPID(ctx, bundle)
	if err != nil {
		v.Reason = err.Error()
		v.Unread = true
		return v
	}
	file, err := s.offlineFile(bundle)
	if err != nil {
		v.Reason = err.Error()
		return v
	}
	v.Supported = true
	if on, ok := offlineState(file, pid); ok {
		v.Value = on
		v.Applies = "immediately"
	}
	return v
}

// Restore only a live shim. Reopening an app normally must never cause a
// later release to launch it again.
func (s *Simulator) RestoreOffline(ctx context.Context, bundle string, before, last any) (bool, error) {
	pid, err := s.AppPID(ctx, bundle)
	if errors.Is(err, target.ErrAppNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	file, err := s.offlineFile(bundle)
	if err != nil {
		return false, err
	}
	on, ok := offlineState(file, pid)
	if !ok || on != last || on == before {
		return false, nil
	}
	original, ok := before.(bool)
	if !ok {
		return false, target.ErrInvalidSetting
	}
	return true, toggleOffline(ctx, file, pid, original)
}

func (s *Simulator) setOffline(ctx context.Context, v target.Setting, on bool, launch target.OfflineLaunch) (bool, error) {
	if v.Applies == "immediately" {
		pid, err := s.AppPID(ctx, v.Package)
		if err != nil {
			return false, err
		}
		file, err := s.offlineFile(v.Package)
		if err != nil {
			return false, err
		}
		if _, ok := offlineState(file, pid); !ok {
			return false, target.ErrOfflineUnconfirmed
		}
		return false, toggleOffline(ctx, file, pid, on)
	}
	if !on {
		return false, nil
	}
	err := launch(WithOfflineLaunch(ctx), v.Package)
	return err == nil, err
}
