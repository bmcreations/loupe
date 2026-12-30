package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/bmcreations/loupe/internal/target"
)

func TestSyncCameraEnv(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldPaths := target.CameraDir, loupecamPaths
	t.Cleanup(func() { target.CameraDir, loupecamPaths = oldDir, oldPaths })
	target.CameraDir = func() (string, error) { return dir, nil }
	lib := filepath.Join(dir, "loupecam-0123456789ab.dylib")
	if err := os.WriteFile(lib, nil, 0600); err != nil {
		t.Fatal(err)
	}
	loupecamPaths = map[string]string{"iphonesimulator": lib}
	s := NewSimulator(SimInfo{UDID: "TEST"}, "")
	file, err := target.CameraFile("sim-" + s.UDID())
	if err != nil {
		t.Fatal(err)
	}
	const insert, image = "DYLD_INSERT_LIBRARIES", "LOUPE_CAMERA_FILE"
	set := []string{"setenv", image, file, insert, lib}
	unset := []string{"unsetenv", insert, image}
	env := map[string]string{}
	fail := errors.New("launchctl failed")
	check := func(name string, want []string, failAt string) {
		t.Helper()
		var mu sync.Mutex
		var reads, write []string
		traces := 0
		s.trace = func(m map[string]any) {
			if m["kind"] == "camera-env" {
				traces++
			}
		}
		err := s.syncCameraEnvWith(t.Context(), func(_ context.Context, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if args[0] == "getenv" {
				reads = append(reads, args[1])
				if failAt == args[1] {
					return nil, fail
				}
				return []byte(env[args[1]] + "\n"), nil
			}
			if write != nil {
				t.Errorf("%s: extra write %q", name, args)
			}
			write = args
			if failAt == args[0] {
				return nil, fail
			}
			switch args[0] {
			case "setenv":
				for i := 1; i < len(args); i += 2 {
					env[args[i]] = args[i+1]
				}
			case "unsetenv":
				for _, key := range args[1:] {
					delete(env, key)
				}
			}
			return nil, nil
		})
		var wantErr error
		if failAt != "" {
			wantErr = fail
		}
		wantTraces := 0
		if want != nil && wantErr == nil {
			wantTraces = 1
		}
		slices.Sort(reads)
		if !slices.Equal(reads, []string{insert, image}) {
			t.Errorf("%s: reads %v, want both variables", name, reads)
		}
		if !slices.Equal(write, want) || err != wantErr || traces != wantTraces {
			t.Errorf("%s: write %q, error %v, traces %d; want %q, %v, %d", name, write, err, traces, want, wantErr, wantTraces)
		}
	}

	stage := func() {
		t.Helper()
		if err := target.WriteCameraFile(file, []byte("image")); err != nil {
			t.Fatal(err)
		}
	}
	stage()
	check("first stage", set, "")
	stage()
	check("replace", nil, "")
	// Another server can set its own file and fail before setting its shim.
	env[image] = "/other/home/sim-TEST.png"
	check("different home", set, "")
	env[image] = file + " "
	check("trailing space in file", set, "")
	// A clear overlapping a set can leave the shim without its file.
	delete(env, image)
	check("clear overlaps set", set, "")
	clear(env)
	check("reboot", set, "")
	env[insert] = "/old/loupecam-ffffffffffff.dylib"
	check("stale shim", set, "")
	env[insert] = "/x/other.dylib"
	check("foreign shim", nil, "")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	check("clear foreign shim", nil, "")
	env[insert] = lib
	check("clear", unset, "")
	check("already clear", nil, "")
	stage()
	check("restage", set, "")
	clear(env)
	check("insert read fails", nil, insert)
	check("file read fails", nil, image)
	check("write fails", set, "setenv")
	check("retry", set, "")
}

func TestCameraEnvReadsOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSimulator(SimInfo{UDID: "TEST"}, "")
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		go func() {
			err := s.syncCameraEnvWith(t.Context(), func(_ context.Context, _ string, args ...string) ([]byte, error) {
				entered <- struct{}{}
				<-release
				return []byte("/foreign.dylib"), nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if len(entered) != 2 {
			t.Errorf("got %d blocked reads, want 2", len(entered))
		}
		close(release)
	})
}

// An app started from its icon loads the shim through the simulator's
// launchd and writes the marker, without passing through Launch.
func TestShimMarkerCountsAsLive(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sim-UDID.png")
	if markerAlive(file) {
		t.Fatal("no marker should not be live")
	}
	if err := os.WriteFile(file+".loaded", []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !markerAlive(file) {
		t.Error("a marker naming a running pid should be live")
	}
	if err := os.WriteFile(file+".loaded", []byte("999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if markerAlive(file) {
		t.Error("a marker naming a gone pid should not be live")
	}
}
