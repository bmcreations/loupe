package main

import (
	"path/filepath"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/awsdf"
)

// AWS Device Farm: an ADB-tunnel provider on the aws and devicefarm-connect CLIs,
// wrapped by cloud.ADBTunnelManager. Its state lives in cloud-aws.json next
// to the other cloud state.
func init() {
	addCloudProvider("aws", func(d cloudDeps) (cloud.Provider, error) {
		p, err := awsdf.NewProvider(awsdf.Config{
			Creds:     d.Creds,
			StatePath: filepath.Join(d.Dir, "cloud-aws.json"),
			Presence:  d.Presence,
			EndTarget: d.Unregister,
			Trace:     d.Trace,
			ADBBin:    d.ADBBin,
		})
		if p == nil {
			// A nil *ADBTunnelManager must not become a non-nil interface.
			return nil, err
		}
		return p, err
	})
}
