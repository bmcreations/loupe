package target

import (
	"context"
)

// BootStatus is a snapshot of an AVD's or a simulator's boot, for a caller
// polling a boot it started with `wait=0` or one that timed out. It reads no
// lock a boot holds.
type BootStatus struct {
	// Target is the target id, avd:<name> or sim:<udid>.
	Target string `json:"target"`
	// AVD is the AVD's name; absent for a simulator.
	AVD string `json:"avd,omitempty"`
	// State is "up", "booting" or "stopped".
	State string `json:"state"`
	// SimState is simctl's word for a simulator ("Shutdown", "Booting",
	// "Booted"); absent for an AVD.
	SimState string `json:"simState,omitempty"`
	// ProcessAlive is whether an emulator process for this AVD exists, one
	// this server started or not. For a simulator, whether simctl says
	// Booting or Booted.
	ProcessAlive bool `json:"processAlive"`
	// PID is that process, or 0.
	PID int `json:"pid,omitempty"`
	// Serial is the adb serial it appears (or will appear) as.
	Serial string `json:"serial,omitempty"`
	// ADBState is adb's word for the serial ("device", "offline",
	// "unauthorized"), or "absent" when adb answered and does not list it.
	// Empty when there is no serial yet or adb did not answer.
	ADBState string `json:"adbState,omitempty"`
	// BootCompleted is sys.boot_completed. Read only while adb says the
	// device is ready and it is not paused, since getprop hangs on a
	// paused VM. For a simulator, whether State is up.
	BootCompleted bool `json:"bootCompleted"`
	// ElapsedMs is how long this server's boot has run, 0 when it started
	// none.
	ElapsedMs int64 `json:"elapsedMs,omitempty"`
	// UnreadyForSec is how long the emulator process has been alive while adb
	// lists it as not ready ("offline", "authorizing"), once that has lasted
	// two minutes. Absent before then, for a ready emulator, and when the
	// time was counted for another process under the same name.
	UnreadyForSec int `json:"unreadyForSec,omitempty"`
	// LogPath is where the emulator's stdout and stderr go.
	LogPath string `json:"logPath,omitempty"`
	// Stage names a step of the boot a caller may wait through, such as an
	// apksim's "downloadingPack" while its first boot fetches the engine.
	// Absent for the other kinds.
	Stage string `json:"stage,omitempty"`
	// LastError is why the last boot failed, for a kind that keeps it on
	// the target (apksim). Absent otherwise.
	LastError string `json:"lastError,omitempty"`
	// Paused is set for a simulator loupe froze while idle. It is up, and
	// the next call into it thaws it.
	Paused bool `json:"paused,omitempty"`
}

// BootReporter is a target that can say how its boot is going.
type BootReporter interface {
	BootStatus(ctx context.Context) BootStatus
}
