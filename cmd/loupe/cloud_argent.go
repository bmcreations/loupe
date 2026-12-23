package main

import (
	"path/filepath"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/argent"
)

// Argent Cloud registers itself: the shared registerCloudProviders call in
// main builds it and starts its Watch loop.
func init() {
	addCloudProvider("argent", func(d cloudDeps) (cloud.Provider, error) {
		p, err := argent.NewProvider(argent.Config{
			FindCLI:    func() string { return argent.FindCLI("") },
			Creds:      d.Creds,
			StatePath:  filepath.Join(d.Dir, "cloud-argent.json"),
			Register:   d.Register,
			Unregister: d.Unregister,
			Presence:   d.Presence,
			ADBBin:     d.ADBBin,
			Trace:      d.Trace,
		})
		// A provider that came back with a warning still runs; the caller
		// logs the error and keeps it.
		return p, err
	})
}
