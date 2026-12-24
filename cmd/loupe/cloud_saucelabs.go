package main

import (
	"path/filepath"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/saucelabs"
)

func init() {
	addExperimentalCloudProvider(saucelabs.ProviderID, func(d cloudDeps) (cloud.Provider, error) {
		p, err := saucelabs.NewProvider(saucelabs.Config{
			Creds:     d.Creds,
			StatePath: filepath.Join(d.Dir, "cloud-saucelabs.json"),
			Presence:  d.Presence,
			EndTarget: d.Unregister,
			Trace:     d.Trace,
			// Connect and Preflight run adb themselves; use the -adb binary
			// main runs so they share its adb server.
			ADBBin: d.ADBBin,
		})
		if p == nil {
			// Avoid a typed-nil cloud.Provider; err says why.
			return nil, err
		}
		// An unreadable state file returns a usable manager with the error:
		// the registrar logs it as a warning.
		return p, err
	})
}
