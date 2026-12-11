package main

import (
	"path/filepath"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/limrun"
)

func init() {
	addCloudProvider("limrun", func(d cloudDeps) (cloud.Provider, error) {
		return limrun.NewProvider(limrun.Config{
			Creds:      d.Creds,
			StatePath:  filepath.Join(d.Dir, "cloud-limrun.json"),
			Register:   d.Register,
			Unregister: d.Unregister,
			Presence:   d.Presence,
			Trace:      d.Trace,
		})
	})
}
