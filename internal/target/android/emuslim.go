package android

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Slim emulator boots: cap guest RAM at 2048 MB (matching config.ini's 2G so
// emulator 37+ does not silently double it to 4096 MB), run the headless
// binary (-no-window) when hidden, trim unused host subsystems, and disable
// non-essential background consumer/AI packages in the guest while keeping
// Play Services, Play Store, WebView, Chrome, Dialer, Files, Launcher, Gboard,
// and Settings intact.
//
// On a Pixel 9 API 37 Google Play AVD (Emulator 37.3.6, Apple M5 Pro), skipping
// automatic keepWarm plus slim flags cut footprint from 5.58 GB to ~2.0-2.4 GB
// with 60 Hz frame cadence unchanged.

const (
	// emuSlimMemoryMB is the guest RAM cap passed with -lowram -memory.
	// Emulator 37+ overrides hw.ramSize=2G up to 4096 MB unless -lowram is set.
	emuSlimMemoryMB = 2048

	// emuSlimMarker in an AVD's directory lists the guest packages loupe itself
	// disabled. Turning emulatorSlim off re-enables only those, so packages
	// disabled another way are left alone.
	emuSlimMarker = "loupe-slim.txt"
)

// emuSlimHostArgs are the host-side flags appended on a slim boot. Cores and
// -gpu host are left untouched so guest performance and 60 fps streaming do not
// regress.
var emuSlimHostArgs = []string{
	"-lowram", "-memory", strconv.Itoa(emuSlimMemoryMB),
	"-no-location-ui",
	"-no-metrics",
	"-no-sim",
	"-no-passive-gps",
	"-feature", "-VirtualScene,-ScreenRecording,-Uwb,-ModemSimulator,-CarVHalTable,-XrModeUI,-DeviceSkinOverlay",
}

// emuSlimPackages are non-essential background consumer/AI packages disabled on
// a slim boot. Core system, Play Services (gms), Play Store (vending), WebView,
// Chrome, Dialer, and Files stay enabled so app functionality is unaffected.
var emuSlimPackages = []string{
	// Search, Assistant & On-Device AI
	"com.google.android.googlequicksearchbox",
	"com.google.android.as",
	"com.google.android.as.oss",
	"com.google.android.aicore",
	"com.google.android.tts",
	// Media, Photos & Consumer Apps
	"com.google.android.apps.photos",
	"com.google.android.youtube",
	"com.google.android.apps.youtube.music",
	"com.google.android.videos",
	"com.google.android.apps.maps",
	"com.google.android.gm",
	"com.google.android.apps.docs",
	"com.google.android.calendar",
	"com.google.android.apps.tachyon",
	// Wellbeing, Wallpaper, Safety & Telemetry
	"com.google.android.apps.wellbeing",
	"com.google.android.apps.wallpaper",
	"com.google.android.apps.restore",
	"com.google.android.apps.safetyhub",
	"com.google.android.apps.turbo",
	"com.google.android.marvin.talkback",
	"com.google.android.feedback",
	"com.google.android.partnersetup",
	"com.google.android.setupwizard",
	"com.google.android.projection.gearhead",
}

// applySlimPackages disables emuSlimPackages in the guest when on is true, or
// re-enables only the packages loupe previously disabled when on is false.
// With on=false and no marker file, it runs no adb commands.
func applySlimPackages(ctx context.Context, adb ADB, serial, dir string, on bool) (int, error) {
	if dir == "" || serial == "" {
		return 0, nil
	}
	marker := filepath.Join(dir, emuSlimMarker)
	ours, err := readSlimMarker(marker)
	if err != nil {
		return 0, err
	}
	if !on && len(ours) == 0 {
		return 0, nil
	}

	var firstErr error
	changed := 0
	if on {
		out, err := adb.Shell(ctx, serial, "pm", "list", "packages", "-e", "--user", "0")
		if err != nil {
			return 0, fmt.Errorf("list enabled packages: %w", err)
		}
		enabled := parsePackageList(out)
		listed := make(map[string]bool, len(emuSlimPackages))
		for _, pkg := range emuSlimPackages {
			listed[pkg] = true
			if !enabled[pkg] {
				continue
			}
			if _, err := adb.Shell(ctx, serial, "pm", "disable-user", "--user", "0", pkg); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("disable %s: %w", pkg, err)
				}
				continue
			}
			_, _ = adb.Shell(ctx, serial, "am", "force-stop", pkg)
			ours[pkg] = true
			changed++
		}
		// Re-enable packages that an older slim list disabled and this one dropped.
		for pkg := range ours {
			if listed[pkg] {
				continue
			}
			if _, err := adb.Shell(ctx, serial, "pm", "enable", "--user", "0", pkg); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("enable %s: %w", pkg, err)
				}
				continue
			}
			delete(ours, pkg)
			changed++
		}
	} else {
		for _, pkg := range sortedTrue(ours) {
			if _, err := adb.Shell(ctx, serial, "pm", "enable", "--user", "0", pkg); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("enable %s: %w", pkg, err)
				}
				continue
			}
			delete(ours, pkg)
			changed++
		}
	}

	if len(ours) == 0 {
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
		return changed, firstErr
	}
	if err := writeSlimMarker(marker, ours); err != nil && firstErr == nil {
		firstErr = err
	}
	return changed, firstErr
}

func readSlimMarker(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, line := range strings.Fields(string(b)) {
		ours[line] = true
	}
	return ours, nil
}

func writeSlimMarker(path string, ours map[string]bool) error {
	content := strings.Join(sortedTrue(ours), "\n") + "\n"
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func sortedTrue(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k, v := range set {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func parsePackageList(out string) map[string]bool {
	pkgs := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "package:"); ok && name != "" {
			pkgs[strings.TrimSpace(name)] = true
		}
	}
	return pkgs
}

func (e *Emulator) clearSlimMarker() error {
	if e.cfg.Dir == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(e.cfg.Dir, emuSlimMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
