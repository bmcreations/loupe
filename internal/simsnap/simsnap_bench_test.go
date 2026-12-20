package simsnap

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// makeFixtureTree creates a directory with nFiles files across subdirs to
// approximate a simulator data container.
func makeFixtureTree(b *testing.B, nFiles, fileSize int) string {
	b.Helper()
	dir := filepath.Join(b.TempDir(), "data")
	payload := make([]byte, fileSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	for i := 0; i < nFiles; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("dir_%02d", i%20))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f_%04d.bin", i)), payload, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	return dir
}

func BenchmarkSaveRestoreAPFS(b *testing.B) {
	if runtime.GOOS != "darwin" {
		b.Skip("APFS clonefile requires macOS")
	}

	cases := []struct {
		name     string
		nFiles   int
		fileSize int
	}{
		{"100files_4KB", 100, 4096},
		{"1000files_16KB", 1000, 16384},
	}

	for _, tc := range cases {
		b.Run("Save/"+tc.name, func(b *testing.B) {
			b.Cleanup(WaitReaper)
			dataDir := makeFixtureTree(b, tc.nFiles, tc.fileSize)
			st := NewStore(filepath.Join(b.TempDir(), "snaps"), 8)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := st.Save("bench", dataDir); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})

		b.Run("Restore/"+tc.name, func(b *testing.B) {
			b.Cleanup(WaitReaper)
			dataDir := makeFixtureTree(b, tc.nFiles, tc.fileSize)
			st := NewStore(filepath.Join(b.TempDir(), "snaps"), 8)
			if _, err := st.Save("bench", dataDir); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := st.Restore("bench", dataDir); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
