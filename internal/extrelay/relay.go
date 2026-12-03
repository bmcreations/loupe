package extrelay

import (
	"embed"
	"fmt"
)

// SHA256 pins the committed `make extrelay` output, by file name. A rebuild
// that changes a file fails TestRelayFilesArePinned until repinned.
var SHA256 = map[string]string{
	"loupe-relay-arm64-v8a": "12c73f7537b682ef1463fdcb219cc164b8214df886a72c272360a0fdc4fb6182",
	"loupe-relay-x86_64":    "4715c53748600ac2b4261ed553a6be207700cd39dd885af389e7134c33f020c3",
}

//go:embed relay/*
var relay embed.FS

// FileName is the relay binary's file name for an ABI.
func FileName(abi string) string { return "loupe-relay-" + abi }

// Binary is the relay for abi, as an Android ABI names it.
func Binary(abi string) ([]byte, error) {
	if _, ok := SHA256[FileName(abi)]; !ok {
		return nil, fmt.Errorf("extension relay: unsupported ABI %q", abi)
	}
	return relay.ReadFile("relay/" + FileName(abi))
}
