package android

import (
	"os"
	"runtime"
)

// noDisplay reports whether goos is Linux and getenv names neither an X11 nor
// a Wayland display, as under a systemd user unit or on a server. The
// emulator's Qt window then has nowhere to open. On a GitHub ubuntu-latest
// runner with emulator 37.3.10, the default xcb platform made the emulator
// exit at once, and QT_QPA_PLATFORM=offscreen with -gpu host failed with
// "Could not initialize emulated framebuffer".
func noDisplay(goos string, getenv func(string) string) bool {
	return goos == "linux" && getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == ""
}

// DefaultGPU is the -gpu mode a boot uses unless told otherwise: host, the
// only mode that reaches 60fps, or software rendering through
// swiftshader_indirect on a Linux host with no display, where host fails.
func DefaultGPU() string { return defaultGPU(runtime.GOOS, os.Getenv) }

func defaultGPU(goos string, getenv func(string) string) string {
	if noDisplay(goos, getenv) {
		return "swiftshader_indirect"
	}
	return "host"
}

// emulatorEnv is the environment for an emulator this server starts. It is
// nil, meaning this process's own, except on a Linux host with no display,
// where QT_QPA_PLATFORM=offscreen lets the hidden window start without one.
// A QT_QPA_PLATFORM already set is left alone.
func emulatorEnv(goos string, getenv func(string) string, environ []string) []string {
	if !noDisplay(goos, getenv) || getenv("QT_QPA_PLATFORM") != "" {
		return nil
	}
	return append(environ, "QT_QPA_PLATFORM=offscreen")
}
