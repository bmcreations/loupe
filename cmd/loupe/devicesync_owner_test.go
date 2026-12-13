package main

import (
	"context"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// fakeOwner is an apksim row: it owns no serial until it adopts an engine,
// and remembers what the last device sync told it, as apksim.Process does.
type fakeOwner struct {
	mu     sync.Mutex
	serial string
	adb    android.DeviceInfo
	listed bool
}

func (o *fakeOwner) ID() string { return "apksim:Pixel" }
func (o *fakeOwner) Kind() target.Kind {
	return target.KindAPKSim
}
func (o *fakeOwner) Label() string { return "Pixel" }
func (o *fakeOwner) Open(context.Context, target.Options) (target.Stream, error) {
	return nil, target.ErrNoControl
}

func (o *fakeOwner) OwnedSerial() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.serial
}

func (o *fakeOwner) SyncSerial(d android.DeviceInfo, listed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d.Serial == o.serial {
		o.adb, o.listed = d, listed
	}
}

// adopt publishes serial the way apksim.Process.Adopt does: owned, and not
// yet listed until a device sync says so.
func (o *fakeOwner) adopt(serial string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.serial, o.adb, o.listed = serial, android.DeviceInfo{}, false
}

func (o *fakeOwner) state() (android.DeviceInfo, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.adb, o.listed
}

// classify stands in for the AVD resolver: droidsim by adb's listing, and
// pending for any other emulator.
func classify(_ context.Context, ds []android.DeviceInfo) []android.DeviceInfo {
	out := append([]android.DeviceInfo(nil), ds...)
	for i := range out {
		if !out[i].Emulator {
			continue
		}
		if out[i].Device == "droidsim" {
			out[i].Class = android.EmulatorDroidsim
		}
	}
	return out
}

func managerFeed(t *testing.T) (*httpapi.Manager, *deviceSync) {
	t.Helper()
	m := httpapi.NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	build := func(d android.DeviceInfo) target.Target { return android.NewDevice(android.ADB{}, d, "", "") }
	return m, &deviceSync{names: classify, apply: func(ds []android.DeviceInfo) int { return m.SyncDevices(ds, build) }}
}

// Both adb listings at startup arrive before the apksim setting adopts the
// engine a previous loupe left running. The manager drops that serial as an
// external droidsim instance and holds nothing pending, so no retry runs.
// The replay after adoption is what tells the row adb lists its serial;
// install and logcat refuse until then.
func TestAdoptionAfterDiscoveryIsListedByReplay(t *testing.T) {
	m, feed := managerFeed(t)
	owner := &fakeOwner{}
	m.Register(owner)
	ctx := context.Background()

	listing := []android.DeviceInfo{adoptedEmu}
	feed.listed(ctx, listing) // adb devices at startup
	if got := feed.retry(ctx); got != 0 {
		t.Fatalf("pending = %d, want 0: an external droidsim instance is not held", got)
	}
	feed.listed(ctx, listing) // the first track-devices listing
	owner.adopt(adoptedEmu.Serial)
	feed.retry(ctx)
	if _, listed := owner.state(); listed {
		t.Fatal("a retry listed the adopted serial; the replay is not what this tests")
	}

	feed.replay(ctx)
	d, listed := owner.state()
	if !listed || d.Serial != adoptedEmu.Serial || !d.Ready() {
		t.Errorf("after replay: listed %v, adb %+v; want listed and ready", listed, d)
	}
	if m.Registered(adoptedEmu.Serial) {
		t.Errorf("the adopted serial is also a device row")
	}
}

// An emulator nothing has classified stays pending, offline or not, and is
// retried for as long as it is; an external droidsim instance is not
// pending, so it costs no retries.
func TestPendingRetriesExcludeExternalDroidsim(t *testing.T) {
	_, feed := managerFeed(t)
	ctx := context.Background()

	feed.listed(ctx, []android.DeviceInfo{pendingEmu, adoptedEmu})
	for i := 0; i < 10; i++ {
		if got := feed.retry(ctx); got != 1 {
			t.Fatalf("retry %d: pending = %d, want 1 (the offline emulator only)", i, got)
		}
	}
	feed.listed(ctx, []android.DeviceInfo{adoptedEmu})
	if got := feed.retry(ctx); got != 0 {
		t.Errorf("pending = %d with only an external droidsim listed, want 0", got)
	}
}

// Adoption replays beside the track callback, the retry ticker and the end of
// a tracking session; the owner ends listed once a listing names its serial.
func TestAdoptionReplayRacesListings(t *testing.T) {
	for i := 0; i < 20; i++ {
		m, feed := managerFeed(t)
		owner := &fakeOwner{}
		m.Register(owner)
		ctx := context.Background()
		feed.listed(ctx, []android.DeviceInfo{adoptedEmu})

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				feed.listed(ctx, []android.DeviceInfo{adoptedEmu, pendingEmu})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				feed.retry(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			owner.adopt(adoptedEmu.Serial)
			feed.replay(ctx)
		}()
		wg.Wait()
		// Whatever the order, the last apply ran after adoption was
		// published: either the replay or a later listing.
		if _, listed := owner.state(); !listed {
			t.Fatalf("round %d: the adopted serial is not listed", i)
		}
	}
}
