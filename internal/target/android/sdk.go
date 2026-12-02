package android

import (
	"os"
	"os/exec"
	"path/filepath"
)

// SDKRoot finds the Android SDK: the explicit path if one was given, then
// ANDROID_HOME, then ANDROID_SDK_ROOT, then Android Studio's default install
// on macOS, then its default on Linux. It returns "" if none of them is a
// directory.
//
// Both variables are unset on the machine this runs on, and launchd's PATH
// does not reach the SDK, which is why a bare "emulator" could never start an
// AVD under the supervisor. Nothing here derives the SDK from adb: the adb on
// PATH is Homebrew's platform-tools cask, whose parent is not an SDK.
func SDKRoot(explicit string) string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		explicit,
		os.Getenv("ANDROID_HOME"),
		os.Getenv("ANDROID_SDK_ROOT"),
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Library", "Android", "sdk"),
			filepath.Join(home, "Android", "Sdk"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && fi.IsDir() {
			return c
		}
	}
	return ""
}

// EmulatorBinary is the emulator inside an SDK, or plain "emulator" when no
// SDK was found, leaving PATH as the last resort it always was.
func EmulatorBinary(sdk string) string {
	if sdk == "" {
		return "emulator"
	}
	p := filepath.Join(sdk, "emulator", "emulator")
	if _, err := os.Stat(p); err != nil {
		return "emulator"
	}
	return p
}

// PrivateCLI is where loupe puts an android CLI it downloads itself,
// for a Mac without Homebrew. It needs no admin rights to write.
func PrivateCLI() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "loupe", "bin", "android")
}

// FindCLI finds Google's `android` command-line tool, which creates an AVD
// from a profile. The explicit path wins, then the two places its installer
// and Homebrew put it, since launchd's PATH reaches neither, then loupe's own
// download. It returns "" when none exists, and creation is then not offered.
func FindCLI(explicit string) string {
	for _, c := range []string{explicit, "/usr/local/bin/android", "/opt/homebrew/bin/android", PrivateCLI()} {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// FindADB is the adb loupe would run, resolved the way exec resolves it: the
// explicit -adb when it is an executable file or a name on PATH, else adb on
// PATH. It returns "" when that finds nothing. It does not look in
// the SDK: ADB runs a bare "adb" when no path is given, so an adb only under
// platform-tools would be reported here yet fail every call.
func FindADB(explicit string) string {
	name := "adb"
	if explicit != "" {
		name = explicit
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return p
}
