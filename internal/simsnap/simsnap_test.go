package simsnap

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestStoreSaveRestoreDeleteAndPrune(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clonefile requires macOS")
	}
	t.Cleanup(WaitReaper)

	root := t.TempDir()
	dataDir := filepath.Join(root, "device", "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "Library"), 0o755); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(dataDir, "Library", "state.txt")
	if err := os.WriteFile(fileA, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := NewStore(filepath.Join(root, "snaps"), 2)

	res1, err := st.Save("s1", dataDir)
	if err != nil {
		t.Fatalf("Save s1: %v", err)
	}
	if res1.Meta.Name != "s1" || len(res1.Evicted) != 0 {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// Mutate live data and add a new file.
	if err := os.WriteFile(fileA, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(dataDir, "Library", "extra.txt")
	if err := os.WriteFile(extra, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond)
	if _, err := st.Save("s2", dataDir); err != nil {
		t.Fatalf("Save s2: %v", err)
	}

	// Restore s1: state.txt reverts to v1 and extra.txt disappears.
	if err := st.Restore("s1", dataDir); err != nil {
		t.Fatalf("Restore s1: %v", err)
	}
	got, err := os.ReadFile(fileA)
	if err != nil || string(got) != "v1" {
		t.Fatalf("after restore s1: state.txt = %q (%v), want v1", got, err)
	}
	if _, err := os.Stat(extra); !os.IsNotExist(err) {
		t.Fatalf("after restore s1: extra.txt still exists (%v)", err)
	}

	// Restore s2: state.txt goes back to v2 and extra.txt returns.
	if err := st.Restore("s2", dataDir); err != nil {
		t.Fatalf("Restore s2: %v", err)
	}
	got, err = os.ReadFile(fileA)
	if err != nil || string(got) != "v2" {
		t.Fatalf("after restore s2: state.txt = %q (%v), want v2", got, err)
	}
	if _, err := os.Stat(extra); err != nil {
		t.Fatalf("after restore s2: extra.txt missing (%v)", err)
	}

	// Save s3 with MaxSnapshots=2 -> evicts oldest (s1).
	time.Sleep(5 * time.Millisecond)
	res3, err := st.Save("s3", dataDir)
	if err != nil {
		t.Fatalf("Save s3: %v", err)
	}
	if len(res3.Evicted) != 1 || res3.Evicted[0] != "s1" {
		t.Fatalf("evicted = %v, want [s1]", res3.Evicted)
	}
	if err := st.Restore("s1", dataDir); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore evicted s1 = %v, want ErrNotFound", err)
	}

	list, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].Name != "s3" || list[1].Name != "s2" {
		t.Fatalf("List = %+v, want [s3, s2]", list)
	}

	// Delete s2.
	if err := st.Delete("s2"); err != nil {
		t.Fatalf("Delete s2: %v", err)
	}
	if err := st.Delete("s2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete s2 = %v, want ErrNotFound", err)
	}

	// DeleteAll removes the rest.
	if err := st.DeleteAll(); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	list, err = st.List()
	if err != nil || len(list) != 0 {
		t.Fatalf("List after DeleteAll = %+v (%v), want empty", list, err)
	}
}

func TestStoreInvalidNames(t *testing.T) {
	st := NewStore(t.TempDir(), 4)
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", "-bad"} {
		if _, err := st.Save(bad, t.TempDir()); err == nil {
			t.Errorf("Save(%q) succeeded, want error", bad)
		}
		if err := st.Restore(bad, t.TempDir()); err == nil {
			t.Errorf("Restore(%q) succeeded, want error", bad)
		}
		if err := st.Delete(bad); err == nil {
			t.Errorf("Delete(%q) succeeded, want error", bad)
		}
	}
}
