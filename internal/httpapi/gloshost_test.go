package httpapi

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func glosRows(t *testing.T, s *Server) map[string]bool {
	rows := map[string]bool{}
	for _, ti := range s.mgr.Targets(t.Context()) {
		if len(ti.ID) > 5 && ti.ID[:5] == "glos:" {
			rows[ti.ID] = true
		}
	}
	return rows
}

func TestGlosHostListsAPKsWhileOn(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.apk", "b.apk", "bad name.apk", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "d.apk"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(target.Options{})
	t.Cleanup(m.Shutdown)
	s := &Server{mgr: m, token: "secret"}
	// Bin names an existing file so the test does not need apksim installed;
	// nothing is launched until a row is opened.
	h := NewGlosHost(dir)
	h.Bin = os.Args[0]
	s.SetGlosHost(h)

	if got := glosRows(t, s); len(got) != 0 {
		t.Fatalf("off: rows = %v, want none", got)
	}
	s.SetGlos(true)
	got := glosRows(t, s)
	if len(got) != 2 || !got["glos:a"] || !got["glos:b"] {
		t.Fatalf("on: rows = %v, want glos:a and glos:b", got)
	}
	for _, ti := range s.mgr.Targets(t.Context()) {
		if ti.ID == "glos:a" && !slices.Contains(ti.Limitations, "singleApp") {
			t.Fatalf("glos:a limitations = %v, want singleApp", ti.Limitations)
		}
	}
	s.SetGlos(false)
	if got := glosRows(t, s); len(got) != 0 {
		t.Fatalf("off again: rows = %v, want none", got)
	}
}
