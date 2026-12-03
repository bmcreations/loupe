package revyl

import (
	"errors"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// A Revyl device cannot hold a modifier. A modified Return answers with an
// error rather than a plain ENTER job, which would send what Shift+Return
// exists to avoid.
func TestRevylKeyWithModifiersIsRefused(t *testing.T) {
	in := &revylInput{platform: "ios"}
	err := in.key(target.Key{Action: target.KeyDown, Keycode: keycodeEnter, Mods: target.ModShift})
	if !errors.Is(err, target.ErrModsUnsupported) {
		t.Fatalf("key with shift = %v; want ErrModsUnsupported", err)
	}
	if n := in.queued(); n != 0 {
		t.Fatalf("%d jobs queued for a refused key", n)
	}
}
