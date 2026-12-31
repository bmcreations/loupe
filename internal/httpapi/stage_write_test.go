package httpapi

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"
)

type stagedFile struct {
	writes []int
	got    bytes.Buffer
}

func (s *stagedFile) Write(p []byte) (int, error) {
	s.writes = append(s.writes, len(p))
	return s.got.Write(p)
}

func (s *stagedFile) ReadFrom(io.Reader) (int64, error) {
	return 0, errors.New("ReadFrom bypasses the write buffer")
}

type socketReads struct{ r io.Reader }

func (s socketReads) Read(p []byte) (int, error) { return s.r.Read(p[:min(len(p), 4096)]) }

// An upload arrives a few KiB at a time and is staged in whole chunks.
func TestCopyStagedWritesWholeChunks(t *testing.T) {
	body := bytes.Repeat([]byte("loupe"), (2*stageWriteChunk+stageWriteChunk/2)/5)
	br := bufio.NewReader(socketReads{bytes.NewReader(body)})
	if _, err := br.Peek(4); err != nil { // as stageAPK does before copying
		t.Fatal(err)
	}
	var f stagedFile
	if err := copyStaged(&f, br); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.got.Bytes(), body) {
		t.Fatalf("staged %d of %d bytes", f.got.Len(), len(body))
	}
	if len(f.writes) != 3 || f.writes[0] != stageWriteChunk || f.writes[1] != stageWriteChunk {
		t.Fatalf("writes = %v, want two of %d and the rest", f.writes, stageWriteChunk)
	}
}
