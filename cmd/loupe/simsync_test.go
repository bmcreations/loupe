package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

var simA = ios.SimInfo{UDID: "A", Name: "A", OSVersion: "27.0", State: "Shutdown"}

// A lookup's rescan can list simctl while a delete runs. simctl still names
// the simulator, but the listing began first, so it must not come back.
func TestSyncSimulatorsDoesNotBringBackASimulatorDeletedDuringTheListing(t *testing.T) {
	mgr := httpapi.NewManager(target.Options{})
	mgr.SyncSimulatorsAt(time.Now().Add(-time.Second), []ios.SimInfo{simA}, "simcap")
	list := func(context.Context) ([]ios.SimInfo, error) {
		mgr.Unregister("sim:A")
		return []ios.SimInfo{simA}, nil
	}
	syncSimulators(context.Background(), mgr, "simcap", list)
	if _, ok := mgr.Target("sim:A"); ok {
		t.Fatal("a listing that began before the delete registered sim:A again")
	}
}

// A failed listing is not every simulator deleted.
func TestSyncSimulatorsKeepsTheListWhenTheListingFails(t *testing.T) {
	mgr := httpapi.NewManager(target.Options{})
	mgr.SyncSimulatorsAt(time.Now().Add(-time.Second), []ios.SimInfo{simA}, "simcap")
	list := func(context.Context) ([]ios.SimInfo, error) { return nil, errors.New("simctl: timed out") }
	syncSimulators(context.Background(), mgr, "simcap", list)
	if _, ok := mgr.Target("sim:A"); !ok {
		t.Fatal("a failed listing dropped sim:A")
	}
	if p := mgr.Presence("sim:A"); p == "missing" {
		t.Fatalf("presence %q after a failed listing", p)
	}
}

func TestSyncSimulatorsReturnsTheListingError(t *testing.T) {
	mgr := httpapi.NewManager(target.Options{})
	boom := errors.New("simctl: timed out")
	failing := func(context.Context) ([]ios.SimInfo, error) { return nil, boom }
	if err := syncSimulators(context.Background(), mgr, "simcap", failing); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	ok := func(context.Context) ([]ios.SimInfo, error) { return []ios.SimInfo{simA}, nil }
	if err := syncSimulators(context.Background(), mgr, "simcap", ok); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
}
