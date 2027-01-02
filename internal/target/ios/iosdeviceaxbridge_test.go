package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// frame length-prefixes payload the way simcap-bridge does.
func frame(payload []byte) []byte {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(payload)))
	return append(hdr[:], payload...)
}

func TestReadAXFrames(t *testing.T) {
	a, b := []byte("initial-dump"), []byte("additional-data")
	r := bytes.NewReader(append(frame(a), frame(b)...))
	got, err := readAXFrames(r)
	if err != nil {
		t.Fatalf("readAXFrames: %v", err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], a) || !bytes.Equal(got[1], b) {
		t.Fatalf("frames = %q, want [%q %q]", got, a, b)
	}
}

func TestReadAXFramesEmpty(t *testing.T) {
	got, err := readAXFrames(bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("readAXFrames(empty): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("frames = %q, want none", got)
	}
}

func TestReadAXFramesTruncatedHeader(t *testing.T) {
	// A length prefix cut short is a desynced pipe, not a clean EOF.
	_, err := readAXFrames(bytes.NewReader([]byte{0x10, 0x00}))
	if err == nil || err == io.EOF {
		t.Fatalf("err = %v, want a non-EOF error", err)
	}
}

func TestReadAXFramesTruncatedBody(t *testing.T) {
	// Header promises 16 bytes, body has 3.
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], 16)
	_, err := readAXFrames(bytes.NewReader(append(hdr[:], []byte("abc")...)))
	if err == nil {
		t.Fatalf("err = nil, want a short-read error")
	}
}

func TestAXDaemonFraming(t *testing.T) {
	first := append(frame([]byte("initial")), frame([]byte("roles"))...)
	r := bytes.NewReader(bytes.Join([][]byte{first, frame(nil), frame([]byte("new")), frame(nil)}, nil))
	for _, want := range []string{"initial,roles", "new"} {
		got, err := readAXDump(r, true)
		if err != nil || string(bytes.Join(got, []byte(","))) != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	for name, data := range map[string][]byte{
		"empty": frame(nil), "unterminated": first, "short header": {1, 0},
		"short body": {3, 0, 0, 0, 'a'}, "oversized": {1, 0, 0, 4},
	} {
		if _, err := readAXDump(bytes.NewReader(data), true); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := readAXFrames(bytes.NewReader(frame(nil))); err == nil {
		t.Error("one-shot accepted a daemon terminator")
	}
}

const axReply = `printf '\001\000\000\000x\001\000\000\000y\000\000\000\000'`

func fakeAXBridge(t *testing.T, script string) (*Device, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "simcap")
	d := NewDevice(DeviceInfo{UDID: dir, Transport: "wired"})
	d.SetSimcap(bin)
	t.Cleanup(d.StopAppFiles)
	body := "#!/bin/sh\ncd \"${0%/*}\" || exit 3\nprintf '%s %s\\n' \"$$\" \"$*\" >> starts\n" + script
	if err := os.WriteFile(filepath.Join(dir, simcapBridgeName), []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return d, dir
}

func dumpAX(ctx context.Context, d *Device, dir string, idle time.Duration) error {
	got, err := d.axBridgeDump(ctx, filepath.Join(dir, "simcap"), dir, idle)
	if err != nil {
		return err
	}
	if len(got) != 2 || string(got[0]) != "x" || string(got[1]) != "y" {
		return fmt.Errorf("unexpected dump %q", got)
	}
	return nil
}

func axStarts(t *testing.T, dir string, want int) int {
	t.Helper()
	lines := strings.Split(readTrim(t, filepath.Join(dir, "starts")), "\n")
	if len(lines) != want {
		t.Fatalf("got %q, want %d starts", lines, want)
	}
	pid, err := strconv.Atoi(strings.Fields(lines[0])[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func awaitAXExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !errors.Is(target.SignalGroup(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = target.SignalGroup(pid, syscall.SIGKILL)
			t.Fatalf("bridge group %d still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAXBridgeReuseAndIdle(t *testing.T) {
	d, dir := fakeAXBridge(t, `
[ "$1" = -daemon ] && [ "$2" = "$PWD" ] || exit 3
while read -r line; do
  [ "$line" = dump ] || exit 4
  `+axReply+`
done
`)
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- dumpAX(t.Context(), d, dir, simInputIdle) }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := dumpAX(t.Context(), d, dir, 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	awaitAXExit(t, axStarts(t, dir, 1))
	if err := dumpAX(t.Context(), d, dir, simInputIdle); err != nil {
		t.Fatal(err)
	}
	axStarts(t, dir, 2)
}

func TestAXBridgeRestartsAfterPartialEOF(t *testing.T) {
	d, dir := fakeAXBridge(t, `
read -r line
if [ ! -f dropped ]; then
  touch dropped
  printf '\001\000\000\000z'
  exit 1
fi
`+axReply+`
while read -r line; do `+axReply+`; done
`)
	for range 2 {
		if err := dumpAX(t.Context(), d, dir, simInputIdle); err != nil {
			t.Fatal(err)
		}
	}
	axStarts(t, dir, 2)
}

func TestAXBridgeOneShotFallback(t *testing.T) {
	d, dir := fakeAXBridge(t, `
if [ "$1" = -daemon ]; then echo "usage: simcap-bridge <udid> [--follow]" >&2; exit 2; fi
[ "$#" = 1 ] && [ "$1" = "$PWD" ] || exit 3
printf '\001\000\000\000x\001\000\000\000y'
`)
	for range 2 {
		if err := dumpAX(t.Context(), d, dir, simInputIdle); err != nil {
			t.Fatal(err)
		}
	}
	axStarts(t, dir, 3)
}

func TestAXBridgeStopsGroup(t *testing.T) {
	for _, mode := range []string{"shutdown", "disconnect", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			d, dir := fakeAXBridge(t, `
read -r line
sleep 30 &
`+axReply+`
read -r line
touch blocked
wait
`)
			if err := dumpAX(t.Context(), d, dir, simInputIdle); err != nil {
				t.Fatal(err)
			}
			pid := axStarts(t, dir, 1)
			switch mode {
			case "shutdown":
				d.StopAppFiles()
			case "disconnect":
				d.Update(DeviceInfo{UDID: dir, Transport: "localNetwork"})
			case "cancel":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- dumpAX(ctx, d, dir, simInputIdle) }()
				deadline := time.Now().Add(3 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(dir, "blocked")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("second dump did not reach helper")
					}
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want canceled", err)
				}
			}
			awaitAXExit(t, pid)
		})
	}
}

func TestAXBridgeWarmEOFNeverBecomesOneShot(t *testing.T) {
	d, dir := fakeAXBridge(t, `
read -r line
`+axReply+`
read -r line
printf '\001\000\000\000z'
exit 0
`)
	for range 2 {
		if err := dumpAX(t.Context(), d, dir, simInputIdle); err != nil {
			t.Fatal(err)
		}
	}
	axStarts(t, dir, 2)
}
