package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"sync"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

// cloudDeps is what a cloud device provider gets from the server when it is
// built: where to keep its state, the shared credential store, the manager
// hooks for the targets it adds and removes, and the adb loupe runs.
type cloudDeps struct {
	Dir        string
	Creds      *cloud.CredStore
	Register   func(target.Target)
	Unregister func(id, reason string)
	Presence   func(id string) string
	Trace      func(map[string]any)
	// ADBBin is the -adb flag as given, as android.ADB.Path takes it: empty
	// means adb on PATH. A provider that runs adb itself uses this one, so it
	// talks to the same adb server as loupe.
	ADBBin string
}

// newCloudDeps builds the deps main hands every self-registered provider.
func newCloudDeps(dir string, creds *cloud.CredStore, mgr *httpapi.Manager, trace func(map[string]any), adbBin string) cloudDeps {
	return cloudDeps{
		Dir:        dir,
		Creds:      creds,
		Register:   mgr.Register,
		Unregister: mgr.UnregisterAs,
		Presence:   mgr.Presence,
		Trace:      trace,
		ADBBin:     adbBin,
	}
}

// cloudFactory builds one provider. It may return a usable provider together
// with an error (NewADBTunnelManager does for an unreadable state file); the
// provider is registered and the error logged. A nil provider, including a
// nil pointer such as `return cloud.NewADBTunnelManager(cfg)` gives on a hard
// failure, is skipped.
type cloudFactory func(cloudDeps) (cloud.Provider, error)

var (
	cloudFactoriesMu sync.Mutex
	cloudFactories   = map[string]cloudFactory{}
)

// addCloudProvider records a provider factory under name. Provider files
// (cmd/loupe/cloud_<provider>.go) call it from init(), so adding a provider
// touches no shared file. A second call with the same name panics: two files
// claiming one name is a build mistake.
func addCloudProvider(name string, fn func(cloudDeps) (cloud.Provider, error)) {
	if name == "" || fn == nil {
		panic("addCloudProvider: empty name or nil factory")
	}
	cloudFactoriesMu.Lock()
	defer cloudFactoriesMu.Unlock()
	if _, dup := cloudFactories[name]; dup {
		panic("addCloudProvider: duplicate provider " + name)
	}
	cloudFactories[name] = fn
}

// registerCloudProviders builds every provider added with addCloudProvider,
// in name order, registers each one that came back non-nil (even with an
// error), and starts its Watch loop. Firebase and Revyl are not in this set:
// main wires them and runs their Watch loops itself.
func registerCloudProviders(ctx context.Context, reg *cloud.Registry, deps cloudDeps) []cloud.Provider {
	return registerCloudFactories(ctx, reg, deps, snapshotCloudFactories(), os.Stderr)
}

func snapshotCloudFactories() map[string]cloudFactory {
	cloudFactoriesMu.Lock()
	defer cloudFactoriesMu.Unlock()
	out := make(map[string]cloudFactory, len(cloudFactories))
	for k, v := range cloudFactories {
		out[k] = v
	}
	return out
}

func registerCloudFactories(ctx context.Context, reg *cloud.Registry, deps cloudDeps, factories map[string]cloudFactory, logw io.Writer) []cloud.Provider {
	names := make([]string, 0, len(factories))
	for name := range factories {
		names = append(names, name)
	}
	sort.Strings(names)
	var started []cloud.Provider
	for _, name := range names {
		p, err := factories[name](deps)
		if nilProvider(p) {
			p = nil
		}
		switch {
		case err != nil && p != nil:
			fmt.Fprintf(logw, "warning: cloud provider %s: %v\n", name, err)
		case err != nil:
			fmt.Fprintf(logw, "error: cloud provider %s not started: %v\n", name, err)
		}
		if p == nil {
			continue
		}
		reg.Register(p)
		started = append(started, p)
		go p.Watch(ctx)
	}
	return started
}

// nilProvider reports p == nil, or an interface holding a nil pointer.
func nilProvider(p cloud.Provider) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	return v.Kind() == reflect.Pointer && v.IsNil()
}
