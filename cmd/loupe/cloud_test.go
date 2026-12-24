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
	factories := map[string]cloudRegistration{
		"zeta":  {build: mk("zeta", true, nil)},
		"alpha": {build: mk("alpha", true, cloud.ErrStateUnreadable)},
		"mid":   {build: mk("mid", false, errors.New("no binary"))},
		"nilptr": {build: func(cloudDeps) (cloud.Provider, error) {
			var p *fakeCloudProvider
			return p, errors.New("requires Driver")
		}},
	}
	reg := cloud.NewRegistry()
	var log strings.Builder
	started := registerCloudFactories(context.Background(), reg, cloudDeps{Dir: "/state"}, factories, "", &log)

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
	factories := map[string]cloudRegistration{"adbuser": {build: func(d cloudDeps) (cloud.Provider, error) {
		got = d
		return nil, nil
	}}}
	registerCloudFactories(t.Context(), cloud.NewRegistry(), deps, factories, "", &strings.Builder{})
	if got.ADBBin != "/opt/sdk/platform-tools/adb" {
		t.Errorf("ADBBin = %q", got.ADBBin)
	}
	if got.Creds != creds || got.Register == nil || got.Unregister == nil || got.Presence == nil || got.Trace == nil || got.Dir == "" {
		t.Errorf("deps = %+v, want every field set", got)
	}
}

func TestBrowserStackRequiresOptIn(t *testing.T) {
	if !snapshotCloudFactories()["browserstack"].experimental {
		t.Fatal("browserstack must be registered as experimental")
	}
}

func TestSauceLabsRequiresOptIn(t *testing.T) {
	if !snapshotCloudFactories()["saucelabs"].experimental {
		t.Fatal("saucelabs must be registered as an experimental provider")
	}
}

func TestExperimentalCloudProviders(t *testing.T) {
	var built []string
	factory := func(id string) cloudFactory {
		return func(cloudDeps) (cloud.Provider, error) {
			built = append(built, id)
			return &fakeCloudProvider{id: id, watched: make(chan string, 1)}, nil
		}
	}
	addExperimentalCloudProvider("test-one", factory("test-one"))
	addExperimentalCloudProvider("test-two", factory("test-two"))
	addCloudProvider("stable-test", factory("stable-test"))
	t.Cleanup(func() {
		cloudFactoriesMu.Lock()
		defer cloudFactoriesMu.Unlock()
		for _, id := range []string{"test-one", "test-two", "stable-test"} {
			delete(cloudFactories, id)
		}
	})
	all := snapshotCloudFactories()
	factories := map[string]cloudRegistration{"test-one": all["test-one"], "test-two": all["test-two"], "stable-test": all["stable-test"]}
	for _, tc := range []struct{ setting, want string }{
		{"", "stable-test"},
		{"unknown", "stable-test"},
		{"test-two", "stable-test,test-two"},
		{"test-one,test-two", "stable-test,test-one,test-two"},
		{"all", "stable-test,test-one,test-two"},
		{"  AlL ", "stable-test,test-one,test-two"},
		{" , TeSt-OnE ,unknown,test-one, ", "stable-test,test-one"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			built = nil
			reg := cloud.NewRegistry()
			registerCloudFactories(t.Context(), reg, cloudDeps{}, factories, tc.setting, &strings.Builder{})
			if got := strings.Join(built, ","); got != tc.want {
				t.Errorf("built %q, want %q", got, tc.want)
			}
			var registered []string
			for _, m := range reg.List() {
				registered = append(registered, m.ID)
				if m.Experimental != (m.ID != "stable-test") {
					t.Errorf("unexpected metadata %+v", m)
				}
				if p, _ := reg.Get(m.ID); p != nil {
					if _, ok := p.(*fakeCloudProvider); !ok {
						t.Errorf("%s lost its concrete type", m.ID)
					}
				}
			}
			if got := strings.Join(registered, ","); got != tc.want {
				t.Errorf("registered %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExperimentalCloudProviderGuards(t *testing.T) {
	fn := func(cloudDeps) (cloud.Provider, error) { return nil, nil }
	addCloudProvider("test-guard", fn)
	t.Cleanup(func() {
		cloudFactoriesMu.Lock()
		delete(cloudFactories, "test-guard")
		cloudFactoriesMu.Unlock()
	})
	for _, tc := range []struct {
		id    string
		build cloudFactory
	}{{"", fn}, {"test-nil", nil}, {"test-guard", fn}} {
		t.Run(tc.id, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid registration did not panic")
				}
			}()
			addExperimentalCloudProvider(tc.id, tc.build)
		})
	}
}
