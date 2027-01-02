package ios

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// simcapBridgeName is the AX bridge binary, shipped beside simcap. It builds
// its own CoreDevice tunnel over USB and streams the phone's accessibility
// dump archives; iosdeviceax.go decodes them.
const simcapBridgeName = "simcap-bridge"

var _ target.Inspector = (*Device)(nil)

// maxAXFrame caps a single dump archive. Real trees are a few MiB (the lock
// screen is ~1.6MB); this is only a guard against a desynced pipe.
const maxAXFrame = 64 << 20

// Inspect implements Inspector for a physical iPhone. CoreDevice refuses its
// remoteAXService to a plain CoreDevice client, so the tree comes over
// simcap-bridge's own tunnel instead. It covers the frontmost application
// only -- what is on screen -- the same as a simulator's Inspect, and reports
// device pixels, from CoreDevice's display size (ScreenSize).
//
// The phone's own path is untouched: ScreenSize and Tap still go through
// simcap and CoreDevice; only the tree is new.
func (d *Device) Inspect(ctx context.Context) (*target.UI, error) {
	ui, _, err := d.phoneTree(ctx, d.ScreenSize)
	return ui, err
}

// phoneTree dumps the tree once, in the device pixels size reports, with the
// pid of the app in front, or 0.
func (d *Device) phoneTree(ctx context.Context, size func(context.Context) (int, int, error)) (*target.UI, int, error) {
	d.mu.Lock()
	info, bin := d.info, d.simcap
	d.mu.Unlock()
	if bin == "" {
		return nil, 0, fmt.Errorf("simcap is not built (make simcap); it is what reaches a physical iPhone")
	}
	if info.Transport != "wired" {
		return nil, 0, fmt.Errorf("%w: the accessibility tree comes over USB", ErrIOSStreamNeedsCable)
	}
	w, h, err := size(ctx)
	if err != nil {
		return nil, 0, err
	}
	frames, err := d.axBridgeDump(ctx, bin, info.UDID, simInputIdle)
	if err != nil {
		return nil, 0, err
	}
	root, pid, err := decodePhoneAXFront(frames...)
	if err != nil {
		return nil, 0, err
	}
	ui, err := phoneAXToUI(root, w, h)
	if err != nil {
		return nil, 0, err
	}
	return ui, pid, nil
}

// Each UDID has one command slot. Waiting for it is cancellable, and a
// slow phone never holds up a dump on another phone.
var axBridges sync.Map // UDID -> *axBridge

type axBridge struct {
	slot       chan struct{}
	proc       *axProcess
	idle       *time.Timer
	legacy     os.FileInfo
	legacyPath string
}

type axProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *io.PipeReader
	stderr tailBuffer
	cancel context.CancelFunc
	done   chan struct{}
}

func acquireAXBridge(ctx context.Context, udid string) (*axBridge, error) {
	for {
		v, _ := axBridges.LoadOrStore(udid, &axBridge{slot: make(chan struct{}, 1)})
		b := v.(*axBridge)
		select {
		case b.slot <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// The timer may have retired this slot while we waited.
		if b.idle != nil && !b.idle.Stop() {
			<-b.slot
			continue
		}
		return b, nil
	}
}

func (b *axBridge) release(udid string, idle time.Duration) {
	b.idle = time.AfterFunc(idle, func() {
		b.slot <- struct{}{}
		b.stop()
		axBridges.CompareAndDelete(udid, b)
		<-b.slot
	})
	<-b.slot
}

func (d *Device) axBridgeDump(ctx context.Context, bin, udid string, idle time.Duration) ([][]byte, error) {
	bridge := filepath.Join(filepath.Dir(bin), simcapBridgeName)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := acquireAXBridge(ctx, udid)
	if err != nil {
		return nil, err
	}
	defer b.release(udid, idle)
	if b.proc != nil && b.proc.cmd.Path != bridge {
		b.stop()
	}
	if b.legacy != nil && b.legacyPath == bridge {
		if !d.axConnected(bin, udid) {
			return nil, ErrIOSStreamNeedsCable
		}
		if fi, err := os.Stat(bridge); err == nil && os.SameFile(fi, b.legacy) {
			return axOneShot(ctx, bridge, udid)
		}
		b.legacy = nil
	}
	// A dropped tunnel can race the next write. A dump is read-only,
	// so retry once on a fresh connection, discarding partial frames.
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !d.axConnected(bin, udid) {
			return nil, ErrIOSStreamNeedsCable
		}
		fresh := b.proc == nil
		if fresh {
			p, err := d.startAXProcess(bin, bridge, udid)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", simcapBridgeName, err)
			}
			b.proc = p
		}
		p := b.proc
		stop := context.AfterFunc(ctx, p.stop)
		_, err := io.WriteString(p.stdin, "dump\n")
		var frames [][]byte
		if err == nil {
			frames, err = readAXDump(p.stdout, true)
		}
		stop()
		if err == nil && ctx.Err() == nil {
			return frames, nil
		}
		b.stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Old builds reject the flag with exit 2. A one-shot wrapper can
		// also ignore it and exit successfully after writing whole frames.
		// Only the first reply can establish this. Once a daemon has
		// answered, EOF always means we lost the tunnel.
		code := p.cmd.ProcessState.ExitCode()
		if fresh && (code == 2 || (code == 0 && err == io.EOF && len(frames) > 0)) {
			b.legacyPath = bridge
			b.legacy, _ = os.Stat(bridge)
			if code == 0 {
				return frames, nil
			}
			return axOneShot(ctx, bridge, udid)
		}
		// A failed initial open has no stale connection to replace. Let
		// the next sample try again instead of taking a second sample.
		if attempt == 1 || (fresh && code == 1 && len(frames) == 0) {
			return nil, fmt.Errorf("%s: %w%s", simcapBridgeName, err, p.stderr.suffix())
		}
	}
}

func (b *axBridge) stop() {
	if b.proc != nil {
		b.proc.stop()
		b.proc = nil
	}
}

func (p *axProcess) stop() {
	p.cancel()
	_ = p.stdout.Close()
	<-p.done
}

func (d *Device) axConnected(bin, udid string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads.mu.Lock()
	defer d.reads.mu.Unlock()
	return !d.reads.stopped && d.simcap == bin && d.info.UDID == udid && d.info.Transport == "wired"
}

func (d *Device) startAXProcess(bin, bridge, udid string) (*axProcess, error) {
	// Manager.Shutdown calls StopAppFiles on each phone. Join its shutdown
	// barrier before starting, so even a concurrent Inspect cannot outlive it.
	k := &d.reads
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped {
		return nil, context.Canceled
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := axCommand(ctx, bridge, "-daemon", udid)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	reader, writer := io.Pipe()
	p := &axProcess{cmd: cmd, stdin: stdin, stdout: reader, stderr: tailBuffer{max: 4096}, cancel: cancel, done: make(chan struct{})}
	cmd.Stderr = &p.stderr
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		_ = writer.Close()
		close(p.done)
		cancel()
	}()
	k.opening.Go(func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-p.done:
				return
			case <-tick.C:
				if !d.axConnected(bin, udid) {
					p.stop()
					return
				}
			}
		}
	})
	return p, nil
}

func axCommand(ctx context.Context, bridge string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bridge, args...)
	// A child of the bridge could hold stdout open after the bridge is
	// killed, which would outlast ctx, so the whole process group goes.
	cmd.SysProcAttr = target.ProcGroupAttr()
	cmd.Cancel = func() error { return target.SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func axOneShot(ctx context.Context, bridge, udid string) ([][]byte, error) {
	cmd := axCommand(ctx, bridge, udid)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", simcapBridgeName, err)
	}
	frames, readErr := readAXFrames(stdout)
	// Drain any remaining stdout so the child never blocks on a full pipe,
	// then reap it.
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", simcapBridgeName, ctx.Err())
	}
	if waitErr != nil {
		return nil, fmt.Errorf("%s: %v: %s", simcapBridgeName, waitErr, strings.TrimSpace(stderr.String()))
	}
	if readErr != nil {
		return nil, fmt.Errorf("%s: read frames: %w", simcapBridgeName, readErr)
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("%s: no accessibility dump: %s", simcapBridgeName, strings.TrimSpace(stderr.String()))
	}
	return frames, nil
}

// readAXFrames reads length-prefixed frames ([u32 LE length][bytes]) until EOF.
func readAXFrames(r io.Reader) ([][]byte, error) {
	return readAXDump(r, false)
}

// A daemon terminates each nonempty dump with a zero-length frame.
// EOF before that point invalidates the whole reply, even between frames.
func readAXDump(r io.Reader, daemon bool) ([][]byte, error) {
	var frames [][]byte
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if !daemon && errors.Is(err, io.EOF) {
				return frames, nil
			}
			return frames, err
		}
		n := binary.LittleEndian.Uint32(hdr[:])
		if daemon && n == 0 && len(frames) > 0 {
			return frames, nil
		}
		if n == 0 || n > maxAXFrame {
			return frames, fmt.Errorf("frame length %d out of range", n)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return frames, err
		}
		frames = append(frames, buf)
	}
}
