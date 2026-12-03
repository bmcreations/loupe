package android

import (
	"slices"
	"testing"
)

func envOf(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestDefaultGPU(t *testing.T) {
	cases := []struct {
		goos string
		env  map[string]string
		want string
	}{
		{"darwin", nil, "host"},
		{"linux", map[string]string{"DISPLAY": ":0"}, "host"},
		{"linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, "host"},
		{"linux", nil, "swiftshader_indirect"},
	}
	for _, c := range cases {
		if got := defaultGPU(c.goos, envOf(c.env)); got != c.want {
			t.Errorf("defaultGPU(%s, %v) = %q, want %q", c.goos, c.env, got, c.want)
		}
	}
}

func TestEmulatorEnv(t *testing.T) {
	base := []string{"HOME=/home/me", "PATH=/usr/bin"}
	if got := emulatorEnv("darwin", envOf(nil), base); got != nil {
		t.Errorf("darwin: %q, want nil so the emulator inherits this process's environment", got)
	}
	if got := emulatorEnv("linux", envOf(map[string]string{"DISPLAY": ":1"}), base); got != nil {
		t.Errorf("linux with DISPLAY: %q, want nil", got)
	}
	got := emulatorEnv("linux", envOf(nil), base)
	if !slices.Equal(got, append(slices.Clone(base), "QT_QPA_PLATFORM=offscreen")) {
		t.Errorf("linux with no display: %q", got)
	}
	if got := emulatorEnv("linux", envOf(map[string]string{"QT_QPA_PLATFORM": "vnc"}), base); got != nil {
		t.Errorf("linux with QT_QPA_PLATFORM set: %q, want it left alone", got)
	}
}
