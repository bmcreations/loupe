package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// macOS may purge ~/Library/Caches at any time. Freeze state kept there
// would go with it, and a thaw would then find no marker and return into a
// tree still stopped, so the call behind it hangs.
func TestFreezeStateSurvivesACachePurge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("LOUPE_SIMFREEZE_DIR", "")
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeProcs(t, twoSims()...)
	readyToFreeze(t, udidA, 100)
	mustFreeze(t, udidA, minute)

	if err := os.RemoveAll(filepath.Join(cache, "loupe")); err != nil {
		t.Fatal(err)
	}
	if err := wakeSim(context.Background(), udidA); err != nil {
		t.Fatalf("wake after the purge = %v", err)
	}
	if f.stat(100) != "S" || f.stat(101) != "S" {
		t.Fatalf("wake returned with the tree still stopped (root %q, child %q)", f.stat(100), f.stat(101))
	}
	if strings.HasPrefix(freezeDir(), cache) {
		t.Errorf("freezeDir %s is under the cache %s", freezeDir(), cache)
	}
}

// A marker that does not parse names no launchd_sim. It must not read as a
// stale marker, which drops it and reports the simulator awake.
func TestThawOfAMalformedMarker(t *testing.T) {
	ctx := context.Background()
	t.Run("the boot record names the stopped root", func(t *testing.T) {
		f := newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		mustFreeze(t, udidA, minute)
		if err := os.WriteFile(freezeFile(udidA, ".frozen"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := wakeSim(ctx, udidA); err != nil {
			t.Fatalf("wake = %v", err)
		}
		if f.stat(100) != "S" || f.stat(101) != "S" || Paused(udidA) {
			t.Fatalf("root %q, child %q, paused %v; want thawed and marker gone", f.stat(100), f.stat(101), Paused(udidA))
		}
	})
	t.Run("a stopped root nobody here booted", func(t *testing.T) {
		f := newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		mustFreeze(t, udidA, minute)
		if err := os.WriteFile(freezeFile(udidA, ".frozen"), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(freezeFile(udidA, ".booted"), bootRecord{Root: 999, Slim: true}); err != nil {
			t.Fatal(err)
		}
		n := len(f.signalled())
		err := wakeSim(ctx, udidA)
		if !errors.Is(err, ErrNotThawed) {
			t.Fatalf("wake = %v, want ErrNotThawed", err)
		}
		if !Paused(udidA) {
			t.Error("the marker was dropped")
		}
		if got := f.signalled()[n:]; len(got) != 0 {
			t.Errorf("signalled %v", got)
		}
	})
	t.Run("a running root", func(t *testing.T) {
		f := newFakeProcs(t, twoSims()...)
		readyToFreeze(t, udidA, 100)
		os.Remove(freezeFile(udidA, ".booted"))
		if err := os.WriteFile(freezeFile(udidA, ".frozen"), []byte(`{"root":0}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := wakeSim(ctx, udidA); err != nil {
			t.Fatalf("wake = %v", err)
		}
		if Paused(udidA) || len(f.signalled()) != 0 {
			t.Fatalf("paused %v, signalled %v; want marker gone, nothing signalled", Paused(udidA), f.signalled())
		}
	})
}
