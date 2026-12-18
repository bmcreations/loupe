package android

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeSlimADB(t *testing.T, enabledPkgs []string) (ADB, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "adb.log")
	listOut := ""
	for _, p := range enabledPkgs {
		listOut += "package:" + p + "\n"
	}
	listFile := filepath.Join(dir, "enabled.txt")
	if err := os.WriteFile(listFile, []byte(listOut), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "adb")
	body := `#!/bin/sh
echo "$@" >> "` + logPath + `"
case "$*" in
  *"pm list packages -e"*)
    cat "` + listFile + `"
    exit 0
    ;;
  *"pm disable-user"*|*"pm enable"*|*"am force-stop"*)
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: script}, logPath
}

func TestApplySlimPackagesDisablesAndReenablesOnlyOurs(t *testing.T) {
	adb, logPath := fakeSlimADB(t, []string{
		"com.google.android.googlequicksearchbox",
		"com.google.android.apps.photos",
		"com.android.chrome", // not in emuSlimPackages; must stay enabled
	})
	dir := t.TempDir()

	// Off with no marker is a no-op (no adb calls).
	changed, err := applySlimPackages(context.Background(), adb, "emulator-5554", dir, false)
	if err != nil || changed != 0 {
		t.Fatalf("off with no marker: changed=%d err=%v", changed, err)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("expected no adb calls when off with no marker")
	}

	// Turning on disables only matching enabled packages and writes loupe-slim.txt.
	changed, err = applySlimPackages(context.Background(), adb, "emulator-5554", dir, true)
	if err != nil || changed != 2 {
		t.Fatalf("on: changed=%d err=%v, want 2", changed, err)
	}
	ours, err := readSlimMarker(filepath.Join(dir, emuSlimMarker))
	if err != nil {
		t.Fatal(err)
	}
	if !ours["com.google.android.googlequicksearchbox"] || !ours["com.google.android.apps.photos"] || ours["com.android.chrome"] {
		t.Fatalf("marker = %v", ours)
	}

	// Turning off re-enables only our marker entries and removes loupe-slim.txt.
	changed, err = applySlimPackages(context.Background(), adb, "emulator-5554", dir, false)
	if err != nil || changed != 2 {
		t.Fatalf("off: changed=%d err=%v, want 2", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, emuSlimMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker still exists after turning slim off")
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "pm enable --user 0 com.google.android.apps.photos") ||
		!strings.Contains(logStr, "pm enable --user 0 com.google.android.googlequicksearchbox") {
		t.Fatalf("expected pm enable calls in log:\n%s", logStr)
	}
	if strings.Contains(logStr, "com.android.chrome") {
		t.Fatalf("chrome must not be touched:\n%s", logStr)
	}
}

func TestApplySlimPackagesHealsDroppedEntry(t *testing.T) {
	adb, logPath := fakeSlimADB(t, nil)
	dir := t.TempDir()
	// Pretend an older slim list disabled com.android.chrome.
	if err := writeSlimMarker(filepath.Join(dir, emuSlimMarker), map[string]bool{
		"com.android.chrome": true,
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := applySlimPackages(context.Background(), adb, "emulator-5554", dir, true)
	if err != nil || changed != 1 {
		t.Fatalf("heal: changed=%d err=%v, want 1", changed, err)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logBytes), "pm enable --user 0 com.android.chrome") {
		t.Fatalf("expected dropped package to be re-enabled:\n%s", string(logBytes))
	}
}
