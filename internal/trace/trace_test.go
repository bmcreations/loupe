package trace

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A deploy here is a restart: the supervisor notices a new binary and brings
// the server back within two seconds. Truncating at open meant building the
// fix for a trap destroyed the trace that demonstrated it.
func TestReopeningKeepsTheEarlierRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")

	first, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	first.Record(map[string]any{"kind": "client", "run": "first"})
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	second.Record(map[string]any{"kind": "client", "run": "second"})
	if err := second.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	recs := read(t, path)
	var runs []string
	opens := 0
	for _, r := range recs {
		switch r["kind"] {
		case "client":
			runs = append(runs, r["run"].(string))
		case "trace-open":
			opens++
		}
	}
	if got := strings.Join(runs, ","); got != "first,second" {
		t.Fatalf("runs %q, want \"first,second\"", got)
	}
	// Without a marker per open, the only thing separating two servers' rows is
	// a gap in the timestamps, which is also what a quiet minute looks like.
	if opens != 2 {
		t.Fatalf("trace-open records %d, want 2", opens)
	}
}

func TestEveryRecordIsStamped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	w, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w.Record(map[string]any{"kind": "bitrate", "gate": "window"})
	_ = w.Close()

	for _, r := range read(t, path) {
		if s, ok := r["t"].(string); !ok || s == "" {
			t.Fatalf("record %v has no timestamp", r)
		}
	}
}

// The roll bounds the file without costing the run that is starting: it moves
// what is there aside rather than deleting it, and the new run gets an empty
// file rather than appending to something already at the limit.
func TestAnOversizedTraceIsRolledAsideRatherThanAppendedTo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trace.jsonl")
	big := make([]byte, maxTraceBytes+1)
	for i := range big {
		big[i] = '\n'
	}
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	w, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w.Record(map[string]any{"kind": "client", "run": "fresh"})
	_ = w.Close()

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Size() > 4096 {
		t.Fatalf("trace is %d bytes, so it was appended to rather than rolled", st.Size())
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rolled-aside trace is missing: %v", err)
	}
}

func TestANilWriterIsANoOp(t *testing.T) {
	var w *Writer
	w.Record(map[string]any{"kind": "client"})
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func read(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// A trace holds request paths, peer names and device state, and before
// queries were redacted it held the token. Nobody but the owner reads it.
func TestTraceIsOwnerOnly(t *testing.T) {
	dir := t.TempDir()

	fresh := filepath.Join(dir, "fresh.jsonl")
	w, err := Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// One written by an older build, 0644.
	old := filepath.Join(dir, "old.jsonl")
	if err := os.WriteFile(old, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err = Open(old)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	// And one big enough to be rolled aside at open.
	rolled := filepath.Join(dir, "rolled.jsonl")
	if err := os.WriteFile(rolled, make([]byte, maxTraceBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err = Open(rolled)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	for _, p := range []string{fresh, old, rolled, rolled + ".1"} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if m := st.Mode().Perm(); m != 0o600 {
			t.Errorf("%s: mode %o, want 600", filepath.Base(p), m)
		}
	}
}

func TestCloseStopsRecording(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("second close: %v", err)
	}
	rec := map[string]any{"kind": "late"}
	w.Record(rec)
	if _, ok := rec["t"]; ok {
		t.Error("stamped a record after close")
	}
}

// The fake clock cannot advance to the first sync until the test blocks.
func openWithSync(t *testing.T, syncFile func() error) (*Writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.syncFile = syncFile
	w.mu.Unlock()
	return w, path
}

func TestRecordRacingClose(t *testing.T) {
	// synctest also waits for every writer's background goroutine to exit.
	synctest.Test(t, func(t *testing.T) {
		for range 32 {
			w, path := openWithSync(t, func() error { return nil })
			rec := map[string]any{"kind": "client"}
			go w.Record(rec)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			_, stamped := rec["t"]
			if rows := read(t, path); (len(rows) == 2) != stamped {
				t.Fatalf("stamped=%v, rows=%v", stamped, rows)
			}
		}
	})
}

func TestSyncBatchesWritesAndSkipsIdleSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var syncs atomic.Int32
		w, _ := openWithSync(t, func() error { syncs.Add(1); return nil })
		check := func(want int32) {
			t.Helper()
			synctest.Wait()
			if got := syncs.Load(); got != want {
				t.Errorf("got %d syncs, want %d", got, want)
			}
		}
		time.Sleep(time.Second)
		check(1) // trace-open
		time.Sleep(5 * time.Second)
		check(1)
		for range 10 {
			w.Record(map[string]any{"kind": "client"})
		}
		check(1)
		time.Sleep(time.Second)
		check(2)
		w.Record(map[string]any{"kind": "last"})
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		check(3)
	})
}

func TestRecordDuringSync(t *testing.T) {
	for _, n := range []int{1, 8, 64} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				syncs := 0
				w, path := openWithSync(t, func() error {
					syncs++
					<-release
					return nil
				})
				time.Sleep(time.Second)
				synctest.Wait()
				if syncs != 1 {
					close(release)
					w.Close()
					t.Fatal("sync did not start")
				}
				var writers sync.WaitGroup
				for i := range n {
					writers.Go(func() { w.Record(map[string]any{"id": i}) })
				}
				writers.Wait()
				// The rows must already be readable with the sync still blocked.
				if got := len(read(t, path)); got != n+1 {
					t.Errorf("got %d rows, want %d", got, n+1)
				}
				closed := make(chan error, 2)
				for range 2 {
					go func() { closed <- w.Close() }()
				}
				synctest.Wait()
				if len(closed) != 0 {
					t.Error("Close returned during sync")
				}
				w.Record(map[string]any{"kind": "late"})
				close(release)
				for range 2 {
					if err := <-closed; err != nil {
						t.Error(err)
					}
				}
				if syncs != 2 || len(read(t, path)) != n+1 {
					t.Errorf("want one final sync and no late rows, got %d syncs and %d rows", syncs, len(read(t, path)))
				}
			})
		})
	}
}
