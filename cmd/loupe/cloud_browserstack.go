package main

import (
	"path/filepath"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/browserstack"
)

func init() {
	addExperimentalCloudProvider("browserstack", func(d cloudDeps) (cloud.Provider, error) {
		return browserstack.NewProvider(browserstack.Config{
			Creds:     d.Creds,
			StatePath: filepath.Join(d.Dir, "cloud-browserstack.json"),
			Presence:  d.Presence,
			EndTarget: d.Unregister,
			Trace:     d.Trace,
			ADBBin:    d.ADBBin,
		})
	})
}
