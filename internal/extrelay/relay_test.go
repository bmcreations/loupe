package extrelay

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestRelayFilesArePinned(t *testing.T) {
	for _, abi := range []string{"arm64-v8a", "x86_64"} {
		b, err := Binary(abi)
		if err != nil {
			t.Fatalf("Binary(%q): %v", abi, err)
		}
		if len(b) == 0 {
			t.Fatalf("%s is empty", FileName(abi))
		}
		h := sha256.Sum256(b)
		if got := hex.EncodeToString(h[:]); got != SHA256[FileName(abi)] {
			t.Fatalf("%s changed\n got %s\nwant %s", FileName(abi), got, SHA256[FileName(abi)])
		}
	}
	if _, err := Binary("armeabi-v7a"); err == nil || !strings.Contains(err.Error(), "unsupported ABI") {
		t.Fatalf("armeabi-v7a: err = %v, want unsupported ABI", err)
	}
}
