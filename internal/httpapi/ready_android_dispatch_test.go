package httpapi

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// Use Android's launcher and frame reader with the fake install, tree and
// foreground reads. The running app draws at 1100 ms while resolve-activity
// is working. By the time am runs, device uptime has reached 1200 ms.
type dispatchTarget struct {
	*readyFake
	device *android.Device
}

func (f *dispatchTarget) WatchDraw(ctx context.Context, pkg string) (target.DrawWatch, error) {
	return f.device.WatchDraw(ctx, pkg)
}

func (f *dispatchTarget) Launch(ctx context.Context, pkg, activity string) (*target.LaunchResult, error) {
	return f.device.Launch(ctx, pkg, activity)
}

func TestReadyDatesFramesAtAndroidDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, dispatch  string
		install, failed bool
	}{
		{name: "input", dispatch: "6.20"},
		{name: "install", dispatch: "6.20", install: true},
		{name: "unreadable dispatch clock", dispatch: "bad", failed: true},
		{name: "clock went backwards", dispatch: "5.99", install: true, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			adb := filepath.Join(dir, "adb")
			script := `#!/bin/sh
cd "${0%/*}" || exit 1
shift 3
pidof() { echo 4242; }
getprop() { echo 36; }
cmd() { echo '` + tc.dispatch + ` 0.00' > uptime; echo com.example.pr/.Main; }
am() { echo 'Status: ok'; }
dumpsys() {
  echo 'Applications Graphics Acceleration Info:'
  case "$*" in
  'gfxinfo com.android.systemui') echo 'Uptime: 1000 Realtime: 6000' ;;
  'gfxinfo com.example.pr framestats')
    echo 'Uptime: 1500 Realtime: 6500'
    echo '** Graphics info for pid 4242 [com.example.pr] **'
    echo '---PROFILEDATA---'
    echo 'Flags,FrameCompleted,'
    echo '0,1100000000,'
    echo '---PROFILEDATA---' ;;
  esac
}
eval "$(printf %s "$*" | sed 's|/proc/uptime|uptime|g')"
`
			if err := os.WriteFile(adb, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "uptime"), []byte("6.00 0.00\n"), 0644); err != nil {
				t.Fatal(err)
			}
			device := android.NewDevice(android.ADB{Path: adb}, android.DeviceInfo{Serial: "dev1", State: "device"}, "", "")
			s := newReadyServer(t, &dispatchTarget{newReadyFake(), device})
			var a readyAnswer
			if tc.install {
				a = installReadyQuery(t, s, "&launch=1&ready=1&readyMs=600")
			} else {
				a = launchReady(t, s, `{"ms":600}`)
			}
			if tc.failed {
				if a.status != http.StatusGatewayTimeout || !a.failed.Launched || a.failed.Code != ErrCodeNotDrawn {
					t.Fatalf("invalid baseline: status %d, failure %+v", a.status, a.failed)
				}
				return
			}
			if a.status != http.StatusOK || a.ready == nil || a.ready.Signals.Drawn != nil || a.ready.DrawnOmitted != "alreadyRunning" {
				t.Fatalf("frame during resolve-activity: status %d, ready %+v, failure %+v", a.status, a.ready, a.failed)
			}
		})
	}
}
