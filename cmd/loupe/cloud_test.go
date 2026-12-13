package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// fakeCloudProvider implements only what registration touches; the embedded
// interface panics on anything else.
type fakeCloudProvider struct {
	cloud.Provider
	id      string
	watched chan string
}

func (f *fakeCloudProvider) Meta() cloud.ProviderMeta  { return cloud.ProviderMeta{ID: f.id} }
func (f *fakeCloudProvider) Watch(ctx context.Context) { f.watched <- f.id }

func TestRegisterCloudFactoriesOrderErrorsAndWatch(t *testing.T) {
	watched := make(chan string, 8)
	var mu sync.Mutex
	var order []string
	mk := func(id string, withProvider bool, err error) cloudFactory {
		return func(d cloudDeps) (cloud.Provider, error) {
			if d.Dir != "/state" {
				t.Errorf("%s got Dir %q", id, d.Dir)
			}
			mu.Lock()
			order = append(order, id)
			mu.Unlock()
			if !withProvider {
				return nil, err
			}
			return &fakeCloudProvider{id: id, watched: watched}, err
		}
	}
	factories := map[string]cloudFactory{
		"zeta":  mk("zeta", true, nil),
		"alpha": mk("alpha", true, cloud.ErrStateUnreadable),
		"mid":   mk("mid", false, errors.New("no binary")),
		"nilptr": func(cloudDeps) (cloud.Provider, error) {
			var p *fakeCloudProvider
			return p, errors.New("requires Driver")
		},
	}
	reg := cloud.NewRegistry()
	var log strings.Builder
	started := registerCloudFactories(context.Background(), reg, cloudDeps{Dir: "/state"}, factories, &log)

	if got := strings.Join(order, ","); got != "alpha,mid,zeta" {
		t.Fatalf("factories ran in order %q, want alpha,mid,zeta", got)
	}
	if len(started) != 2 {
		t.Fatalf("started %d providers, want 2", len(started))
	}
	if _, ok := reg.Get("alpha"); !ok {
		t.Fatal("a provider returned with an error was not registered")
	}
	if _, ok := reg.Get("zeta"); !ok {
		t.Fatal("zeta not registered")
	}
	if _, ok := reg.Get("mid"); ok {
		t.Fatal("a nil provider was registered")
	}
	if strings.Contains(log.String(), "warning: cloud provider nilptr") ||
		!strings.Contains(log.String(), "error: cloud provider nilptr not started") {
		t.Fatalf("a typed nil provider was not treated as nil; log = %q", log.String())
	}
	if !strings.Contains(log.String(), "warning: cloud provider alpha") ||
		!strings.Contains(log.String(), "error: cloud provider mid not started") {
		t.Fatalf("log = %q", log.String())
	}
	seen := map[string]bool{}
	for range 2 {
		select {
		case id := <-watched:
			seen[id] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("Watch not started for every registered provider; saw %v", seen)
		}
	}
	if !seen["alpha"] || !seen["zeta"] {
		t.Fatalf("watched %v", seen)
	}
}

func TestAddCloudProviderRejectsDuplicates(t *testing.T) {
	const name = "test-dup-provider"
	fn := func(cloudDeps) (cloud.Provider, error) { return nil, nil }
	addCloudProvider(name, fn)
	t.Cleanup(func() {
		cloudFactoriesMu.Lock()
		delete(cloudFactories, name)
		cloudFactoriesMu.Unlock()
	})
	if _, ok := snapshotCloudFactories()[name]; !ok {
		t.Fatal("addCloudProvider did not record the factory")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a duplicate name did not panic")
		}
	}()
	addCloudProvider(name, fn)
}

// A provider that drives adb gets the -adb binary main runs, so a custom
// adb is not swapped for whatever adb is first on PATH.
func TestCloudDepsCarryTheADBFlag(t *testing.T) {
	mgr := httpapi.NewManager(target.Options{})
	creds, _ := cloud.NewCredStore("")
	deps := newCloudDeps(t.TempDir(), creds, mgr, func(map[string]any) {}, "/opt/sdk/platform-tools/adb")

	var got cloudDeps
	factories := map[string]cloudFactory{"adbuser": func(d cloudDeps) (cloud.Provider, error) {
		got = d
		return nil, nil
	}}
	registerCloudFactories(t.Context(), cloud.NewRegistry(), deps, factories, &strings.Builder{})
	if got.ADBBin != "/opt/sdk/platform-tools/adb" {
		t.Errorf("ADBBin = %q", got.ADBBin)
	}
	if got.Creds != creds || got.Register == nil || got.Unregister == nil || got.Presence == nil || got.Trace == nil || got.Dir == "" {
		t.Errorf("deps = %+v, want every field set", got)
	}
}
