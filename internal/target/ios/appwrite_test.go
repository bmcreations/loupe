package ios

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"
)

// recordingFile stands in for the *os.File an entry is written to. It has
// ReadFrom, as a file does: taking it would skip the buffer.
type recordingFile struct {
	writes []int
	got    bytes.Buffer
}

func (r *recordingFile) Write(p []byte) (int, error) {
	r.writes = append(r.writes, len(p))
	return r.got.Write(p)
}

func (r *recordingFile) ReadFrom(src io.Reader) (int64, error) {
	return 0, errors.New("ReadFrom bypasses the write buffer")
}

// smallReads hands out what a flate reader does: a few KiB a call.
type smallReads struct{ r io.Reader }

func (s smallReads) Read(p []byte) (int, error) { return s.r.Read(p[:min(len(p), 4096)]) }

// A large entry reaches the disk in whole chunks, not in the decompressor's
// few KiB at a time: each write call can stall on a busy disk.
func TestCopyEntryWritesWholeChunks(t *testing.T) {
	src := bytes.Repeat([]byte("loupe"), (2*writeChunk+writeChunk/2)/5)
	w := bufio.NewWriterSize(nil, writeChunk)
	for range 2 { // the buffer is reused from one entry to the next
		var f recordingFile
		left := int64(len(src))
		if err := copyEntry(w, &f, smallReads{bytes.NewReader(src)}, &left); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(f.got.Bytes(), src) || left != 0 {
			t.Fatalf("wrote %d of %d bytes, left %d", f.got.Len(), len(src), left)
		}
		if len(f.writes) != 3 || f.writes[0] != writeChunk || f.writes[1] != writeChunk {
			t.Fatalf("writes = %v, want two of %d and the rest", f.writes, writeChunk)
		}
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// A write that fails only when the buffer is flushed is still the call's
// error, and still a disk error rather than a corrupt entry.
func TestCopyEntryReportsTheFlushError(t *testing.T) {
	left := int64(100)
	err := copyEntry(bufio.NewWriterSize(nil, writeChunk), fullDisk{}, bytes.NewReader([]byte("abc")), &left)
	var sr srcReadError
	if err == nil || errors.As(err, &sr) {
		t.Fatalf("err = %v, want the write error", err)
	}
}
