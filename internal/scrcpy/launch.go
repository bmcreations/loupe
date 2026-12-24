package scrcpy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/extrelay"
)

// devicePath is where the server jar is staged on the device. It matches
// upstream scrcpy so a stale jar from a normal scrcpy run gets overwritten
// rather than sitting alongside ours.
const devicePath = "/data/local/tmp/scrcpy-server.jar"

// secondaryJarPath is where a Secondary launch stages its own copy of the jar.
// The server deletes the jar it ran from (cleanup defaults to true, trap 17;
// on a Seeker the file is already gone while the server runs), so a second
// session sharing devicePath could delete the jar a main Launch had just
// pushed, and that Launch would abort with ClassNotFoundException.
func secondaryJarPath(scid string) string {
	return "/data/local/tmp/scrcpy-server-" + scid + ".jar"
}

// Config describes one scrcpy-server launch.
type Config struct {
	// ADBPath is the adb binary to invoke. Empty means "adb" on PATH.
	ADBPath string
	// Serial selects the device. Empty means adb's default, which fails when
	// more than one device is attached, so callers should always set it.
	Serial string
	// ServerJar is the host path to scrcpy-server matching ServerVersion.
	ServerJar string
	// ServerVersion must equal the jar's version string exactly. The server
	// aborts on mismatch, which surfaces here as a connect timeout rather than
	// a useful message, so it is worth getting right.
	ServerVersion string

	// VideoCodec selects the device-side encoder. Empty means DefaultVideoCodec.
	// h265 and av1 are accepted by this server build, but nothing here has
	// verified that the browser decodes them, so changing it is an experiment.
	VideoCodec string
	// KeyframeIntervalSec bounds the GOP, in seconds. Zero means
	// DefaultKeyframeIntervalSec.
	KeyframeIntervalSec int

	MaxSize int
	MaxFPS  int
	BitRate int

	// LogLevel is scrcpy-server's own log level. Empty means
	// DefaultLogLevel. "verbose" is the only way to see the server report an
	// input event it discarded, which is what cmd/touchrotprobe reads.
	LogLevel string

	// Secondary marks a session that runs beside another one on the same
	// device, like the remote track's. It stages its own copy of the jar
	// (see secondaryJarPath), leaves the screen's power alone, so starting
	// one cannot wake a screen the user turned off, and does not sync the
	// clipboard, which the main session already reports.
	Secondary bool
}

// DefaultVideoCodec is the one codec the client is known to decode.
const DefaultVideoCodec = "h264"

// DefaultKeyframeIntervalSec bounds the GOP at one second.
//
// scrcpy does not emit keyframes on a timer and the encoder's own default
// interval is effectively unbounded: an idle emulator produced exactly one
// keyframe in six seconds, the initial one. Every place loupe holds frames
// back until a keyframe arrives -- the viewer loop when it sheds, the fan-out
// when a viewer's channel fills, a viewer that has just joined mid-GOP -- then
// waits forever rather than stalling, because nothing was ever going to
// arrive. Each of those paths asks for a keyframe explicitly, but that request
// travels over the control socket and can fail; this is the floor underneath
// them, and it costs one extra I-frame per second of bitrate.
const DefaultKeyframeIntervalSec = 1

// DefaultLogLevel is what scrcpy-server logs at.
//
// "verbose" additionally reports every input event the server discarded, which
// it does silently otherwise: an event whose screen size does not match the
// encoder's current one is dropped rather than misplaced, and at info level the
// only symptom is a device that stops responding. cmd/touchrotprobe raises it
// for exactly that reason. It is too noisy to leave on for a real session.
const DefaultLogLevel = "info"

// withDefaults fills the fields that have one, so a zero Config still
// describes a working launch and serverOptions can stay free of fallbacks.
func (c Config) withDefaults() Config {
	if c.ADBPath == "" {
		c.ADBPath = "adb"
	}
	if c.VideoCodec == "" {
		c.VideoCodec = DefaultVideoCodec
	}
	if c.KeyframeIntervalSec <= 0 {
		c.KeyframeIntervalSec = DefaultKeyframeIntervalSec
	}
	if c.LogLevel == "" {
		c.LogLevel = DefaultLogLevel
	}
	return c
}

// serverOptions is every option Launch passes to scrcpy-server, as key=value
// in the order the server reads them.
//
// It is a function rather than an inline slice so the names can be checked
// against the jar that has to parse them, without a second copy of the list to
// drift. scrcpy warns on an unknown option and carries on, so a rename lands
// as changed behaviour and no error at all.
func serverOptions(cfg Config, scid string) []string {
	return serverOptionsWithTunnel(cfg, scid, true)
}

func serverOptionsWithTunnel(cfg Config, scid string, tunnelForward bool) []string {
	clipboard := "clipboard_autosync=true"
	if cfg.Secondary {
		clipboard = "clipboard_autosync=false"
	}
	tf := "true"
	dummy := "true"
	if !tunnelForward {
		tf = "false"
		dummy = "false"
	}
	opts := []string{
		"scid=" + scid,
		"log_level=" + cfg.LogLevel,
		"tunnel_forward=" + tf,
		"control=true",
		"cleanup=true",
		"audio=false",
		"video=true",
		"send_device_meta=true",
		"send_frame_meta=true",
		"send_codec_meta=true",
		"send_dummy_byte=" + dummy,
		// The default, spelled out because target.ClipboardWatcher depends
		// on it: the server sends the clipboard each time it changes.
		clipboard,
		"video_codec=" + cfg.VideoCodec,
		"video_codec_options=i-frame-interval:int=" + strconv.Itoa(cfg.KeyframeIntervalSec),
		"max_size=" + strconv.Itoa(cfg.MaxSize),
		"max_fps=" + strconv.Itoa(cfg.MaxFPS),
		"video_bit_rate=" + strconv.Itoa(cfg.BitRate),
	}
	if cfg.Secondary {
		opts = append(opts, "power_on=false")
	}
	return opts
}

// OptionNames returns the option keys Launch sends. It exists so the package
// that embeds the jar can assert them against its dex.
func OptionNames() []string {
	var names []string
	seen := map[string]bool{}
	for _, cfg := range []Config{{}, {Secondary: true}} {
		for _, opt := range serverOptions(cfg.withDefaults(), "0") {
			k, _, _ := strings.Cut(opt, "=")
			if !seen[k] {
				seen[k] = true
				names = append(names, k)
			}
		}
	}
	return names
}

// Frame is one encoded access unit read off the video socket.
type Frame struct {
	PTS      time.Duration
	Key      bool
	Config   bool
	Data     []byte
	Captured time.Time
}

// Session is a running scrcpy-server with its video and control sockets open.
type Session struct {
	cfg         Config
	header      StreamHeader
	frames      chan Frame
	clipboard   chan string
	video       net.Conn
	control     net.Conn
	shell       *exec.Cmd
	relayBridge *extrelay.Bridge
	relayCmd    *exec.Cmd
	localSock   string

	controlMu sync.Mutex

	closeOnce sync.Once
	closed    chan struct{}

	errMu sync.Mutex
	err   error
}

// Launch pushes the server jar, starts it on the device, and connects both
// sockets. On success the caller owns the Session and must Close it.
//
// The ctx governs setup only. Once Launch returns, the stream runs until Close
// or until the device goes away.
func Launch(ctx context.Context, cfg Config) (*Session, error) {
	cfg = cfg.withDefaults()
	if cfg.ServerJar == "" {
		return nil, errors.New("scrcpy: ServerJar is required")
	}
	if cfg.ServerVersion == "" {
		return nil, errors.New("scrcpy: ServerVersion is required and must match the jar")
	}

	s := &Session{
		cfg:       cfg,
		frames:    make(chan Frame, 64),
		clipboard: make(chan string, clipboardQueue),
		closed:    make(chan struct{}),
	}

	scid, err := newSCID()
	if err != nil {
		return nil, err
	}
	jarPath := devicePath
	if cfg.Secondary {
		jarPath = secondaryJarPath(scid)
	}

	if out, err := s.adb(ctx, "push", cfg.ServerJar, jarPath); err != nil {
		return nil, fmt.Errorf("push server jar: %w (%s)", err, strings.TrimSpace(out))
	}
	launched := false
	if cfg.Secondary {
		// A server that ran deletes its own copy; one that never got going
		// would leave it behind, one per failed launch.
		defer func() {
			if !launched {
				_, _ = s.adb(context.Background(), "shell", "rm", "-f", jarPath)
			}
		}()
	}
	socketName := "localabstract:scrcpy_" + scid

	sock := forwardSocket(scid)
	s.localSock = sock
	// A leftover from a killed run would make adb refuse to bind.
	_ = os.Remove(sock)
	dialNet, dialAddr := "unix", sock
	local := "localfilesystem:" + sock
	useRelay := false

	if out, err := s.adb(ctx, "forward", local, socketName); err != nil {
		// External ADB bridges (such as AWS devicefarm-connect) reject
		// localfilesystem: and sometimes localabstract: as well. First try an
		// OS-chosen loopback port (`tcp:0`); if the bridge also rejects
		// localabstract:, fall back to running loupe-relay over `adb shell -T`
		// with scrcpy in reverse mode (`tunnel_forward=false`).
		if !isUnsupportedSocketSpec(out) {
			return nil, fmt.Errorf("adb forward: %w (%s)", err, strings.TrimSpace(out))
		}
		portOut, tcpErr := s.adbStdout(ctx, "forward", "tcp:0", socketName)
		if tcpErr != nil {
			if !isUnsupportedSocketSpec(portOut) {
				return nil, fmt.Errorf("adb forward: %w (%s); tcp:0 fallback: %v (%s)", err, strings.TrimSpace(out), tcpErr, strings.TrimSpace(portOut))
			}
			useRelay = true
			s.localSock = ""
		} else {
			port := lastNonEmptyLine(portOut)
			if n, perr := strconv.Atoi(port); perr != nil || n <= 0 || n > 65535 {
				return nil, fmt.Errorf("adb forward tcp:0: invalid port %q", port)
			}
			local = "tcp:" + port
			dialNet, dialAddr = "tcp", "127.0.0.1:"+port
			s.localSock = ""
		}
	}

	var (
		cleanupForward func()
		videoCh        chan net.Conn
		controlCh      chan net.Conn
		cleanupRelay   func()
	)
	if useRelay {
		var rerr error
		videoCh, controlCh, cleanupRelay, rerr = s.startRelay(ctx, scid)
		if rerr != nil {
			return nil, fmt.Errorf("scrcpy relay fallback: %w", rerr)
		}
		cleanupForward = func() {}
	} else {
		// From here on any failure must undo the forward, or the port leaks for
		// the lifetime of the adb server.
		cleanupForward = func() {
			_, _ = s.adb(context.Background(), "forward", "--remove", local)
			if dialNet == "unix" {
				_ = os.Remove(sock)
			}
		}
		cleanupRelay = func() {}
	}

	args := append(s.adbArgs(
		"shell",
		"CLASSPATH="+jarPath,
		"app_process", "/", "com.genymobile.scrcpy.Server",
		cfg.ServerVersion,
	), serverOptionsWithTunnel(cfg, scid, !useRelay)...)
	shell := exec.Command(cfg.ADBPath, args...)
	shellOut, err := shell.StdoutPipe()
	if err != nil {
		cleanupForward()
		cleanupRelay()
		return nil, err
	}
	shell.Stderr = shell.Stdout
	if err := shell.Start(); err != nil {
		cleanupForward()
		cleanupRelay()
		return nil, fmt.Errorf("start scrcpy server: %w", err)
	}
	s.shell = shell
	// The server's own log is the only place a version mismatch or a permission
	// failure is explained, so keep it flowing rather than letting the pipe fill
	// and block the server.
	go drainServerLog(shellOut)

	var video, control net.Conn
	if useRelay {
		video, err = acceptRelayConn(ctx, videoCh, s.relayBridge.Done(), 15*time.Second)
		if err != nil {
			_ = shell.Process.Kill()
			go func() { _ = shell.Wait() }()
			cleanupRelay()
			if ctx.Err() != nil {
				return nil, fmt.Errorf("connect video socket: %w (caller went away before the server was reachable)", err)
			}
			return nil, fmt.Errorf("connect video socket: %w (server may have exited; check version %q matches the jar)", err, cfg.ServerVersion)
		}
		s.video = video

		control, err = acceptRelayConn(ctx, controlCh, s.relayBridge.Done(), 5*time.Second)
		if err != nil {
			_ = video.Close()
			_ = shell.Process.Kill()
			go func() { _ = shell.Wait() }()
			cleanupRelay()
			return nil, fmt.Errorf("connect control socket: %w", err)
		}
		s.control = control
	} else {
		// The server needs a moment between process start and socket listen. Dial in
		// a retry loop rather than sleeping a fixed amount, which is either slow or
		// flaky depending on the device.
		// send_dummy_byte makes the first accepted socket carry one leading byte,
		// whose only purpose is to prove the tunnel is real before the server does
		// any expensive setup. Connecting and consuming it is one operation: see
		// dialVideo for why they cannot be separated.
		video, err = dialVideo(ctx, dialNet, dialAddr, 15*time.Second)
		if err != nil {
			_ = shell.Process.Kill()
			cleanupForward()
			// The version hint is only earned when the dial itself failed. Safari
			// routinely opens a WebTransport connection, abandons it and opens
			// another, which cancels the acquire already running for the first; the
			// hint then sends the reader to check a jar that is working fine.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("connect video socket: %w (caller went away before the server was reachable)", err)
			}
			return nil, fmt.Errorf("connect video socket: %w (server may have exited; check version %q matches the jar)", err, cfg.ServerVersion)
		}
		s.video = video

		control, err = dialRetry(ctx, dialNet, dialAddr, 5*time.Second)
		if err != nil {
			_ = video.Close()
			_ = shell.Process.Kill()
			cleanupForward()
			return nil, fmt.Errorf("connect control socket: %w", err)
		}
		s.control = control

		// The forward has done its job once both sockets are established.
		cleanupForward()
	}

	// Read the header straight off the socket: ReadStreamHeader uses exact-size
	// reads, so no buffering layer can swallow frame bytes behind it.
	header, err := ReadStreamHeader(video)
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("read stream header: %w", err)
	}
	s.header = header
	launched = true

	go s.readFrames()
	go s.readDeviceMessages()
	return s, nil
}

// clipboardQueue bounds the device clipboards waiting for a reader. Only the
// newest matters, so a full queue drops its oldest.
const clipboardQueue = 4

// Clipboard yields the device's clipboard each time the server sends it:
// when it changes on the device (clipboard_autosync), and in answer to a
// get-clipboard message. It closes when the control socket does.
func (s *Session) Clipboard() <-chan string { return s.clipboard }

// offerLatest sends v on ch, dropping the oldest queued value to make room.
// This goroutine is the only sender, so one drop is always enough.
func offerLatest(ch chan string, v string) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- v:
	default:
	}
}

// readDeviceMessages reads what the server writes up the control socket.
//
// Nothing read it before clipboards were wanted, which was harmless only
// because nothing the server sends was ever asked for. A socket nobody reads
// fills its buffer and then blocks the server's sender thread.
func (s *Session) readDeviceMessages() {
	defer close(s.clipboard)
	r := bufio.NewReader(s.control)
	for {
		m, err := ReadDeviceMessage(r)
		if err != nil {
			if !isExpectedClose(err, s.closed) && !errors.Is(err, io.EOF) {
				fmt.Printf("[scrcpy] control socket: %v\n", err)
			}
			return
		}
		if !m.IsClipboard() {
			continue
		}
		offerLatest(s.clipboard, m.Text)
	}
}

// Header returns the stream metadata read during Launch.
func (s *Session) Header() StreamHeader { return s.header }

// Frames yields encoded access units until the stream ends.
func (s *Session) Frames() <-chan Frame { return s.frames }

// SendControl writes a pre-encoded control message to the device.
func (s *Session) SendControl(msg []byte) error {
	s.controlMu.Lock()
	defer s.controlMu.Unlock()
	if s.control == nil {
		return errors.New("scrcpy: control socket not open")
	}
	// A slow or wedged control socket must not stall the caller's request
	// handler indefinitely; input that is seconds late is worse than dropped.
	_ = s.control.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := s.control.Write(msg)
	return err
}

// Err reports why the frame channel closed, or nil on a clean shutdown.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *Session) setErr(err error) {
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

// Close tears down the session. It is safe to call more than once.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		if s.video != nil {
			_ = s.video.Close()
		}
		if s.control != nil {
			s.controlMu.Lock()
			_ = s.control.Close()
			s.controlMu.Unlock()
		}
		if s.relayBridge != nil {
			_ = s.relayBridge.Close()
		}
		if s.relayCmd != nil && s.relayCmd.Process != nil {
			_ = s.relayCmd.Process.Kill()
			go func() { _ = s.relayCmd.Wait() }()
		}
		if s.shell != nil && s.shell.Process != nil {
			_ = s.shell.Process.Kill()
			// Reap so the adb child does not linger as a zombie for the life of
			// the server process.
			go func() { _ = s.shell.Wait() }()
		}
	})
	return nil
}

// readFrames is the video socket pump. It owns s.frames and closes it on exit.
func (s *Session) readFrames() {
	defer close(s.frames)
	r := bufio.NewReaderSize(s.video, 1<<20)
	for {
		select {
		case <-s.closed:
			return
		default:
		}

		hdr, err := ReadPacketHeader(r)
		if err != nil {
			if !isExpectedClose(err, s.closed) {
				s.setErr(fmt.Errorf("read packet header: %w", err))
			}
			return
		}
		// A corrupt header reads as an enormous size. Reject it here rather than
		// attempting a multi-gigabyte allocation.
		if hdr.Size == 0 || hdr.Size > 32<<20 {
			s.setErr(fmt.Errorf("implausible packet size %d, stream desynchronized", hdr.Size))
			return
		}

		data := make([]byte, hdr.Size)
		if _, err := io.ReadFull(r, data); err != nil {
			if !isExpectedClose(err, s.closed) {
				s.setErr(fmt.Errorf("read packet body: %w", err))
			}
			return
		}

		frame := Frame{
			PTS:      hdr.PTS,
			Key:      hdr.Key,
			Config:   hdr.Config,
			Data:     data,
			Captured: time.Now(),
		}

		select {
		case s.frames <- frame:
		case <-s.closed:
			return
		default:
			// The consumer is behind. Dropping a frame here is correct: this is a
			// live stream, and a backlog would show up as growing latency that
			// never recovers. Parameter sets and keyframes are the exception,
			// since dropping those corrupts everything after them.
			if frame.Config || frame.Key {
				select {
				case s.frames <- frame:
				case <-s.closed:
					return
				}
			}
		}
	}
}

func (s *Session) adbArgs(args ...string) []string {
	if s.cfg.Serial != "" {
		return append([]string{"-s", s.cfg.Serial}, args...)
	}
	return args
}

func (s *Session) adb(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.cfg.ADBPath, s.adbArgs(args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// adbStdout returns stdout on success, or stderr+stdout on failure, so adb
// daemon startup notices on stderr cannot corrupt structured output like the
// port printed by `adb forward tcp:0`.
func (s *Session) adbStdout(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.cfg.ADBPath, s.adbArgs(args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		combined := strings.TrimSpace(stderr.String() + "\n" + string(out))
		return combined, err
	}
	return string(out), nil
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// dialVideo connects the video socket and consumes the dummy byte, retrying
// both together.
//
// With tunnel_forward=true the host end of the forward is adbd, not the server.
// adbd accepts a TCP connection straight away and only then tries to reach
// localabstract:scrcpy_<scid> on the device; while the server is still starting
// that fails and adbd closes the connection. So a successful dial proves
// nothing, and reading the dummy byte outside the retry turns a normal startup
// delay into a hard failure about 200ms in -- long before the server would have
// been ready. The device says so plainly in logcat:
//
//	E adbd: failed to connect to socket 'localabstract:scrcpy_<scid>':
//	        could not connect to localabstract address
//
// Retrying is safe because the two outcomes are distinguishable. EOF means adbd
// rejected us and the server accepted nothing, so no server-side socket slot
// was consumed. A dummy byte means the server accepted, and that connection is
// the video socket and is kept.
func dialVideo(ctx context.Context, network, addr string, budget time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(budget)
	var lastErr error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr == nil {
				lastErr = errors.New("timed out waiting for the server to listen")
			}
			return nil, lastErr
		}
		conn, err := dialRetry(ctx, network, addr, remaining)
		if err != nil {
			return nil, err
		}
		// A short deadline, not the whole budget: the server writes the dummy
		// byte immediately once it has accepted, so anything slower is adbd
		// holding a connection it cannot complete.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var dummy [1]byte
		if _, err := io.ReadFull(conn, dummy[:]); err != nil {
			_ = conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			time.Sleep(50 * time.Millisecond)
			continue
		}
		_ = conn.SetReadDeadline(time.Time{})
		return conn, nil
	}
}

// dialRetry connects to the forwarded socket, retrying until the server is
// listening or the budget expires.
func dialRetry(ctx context.Context, network, addr string, budget time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(budget)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		conn, err := net.DialTimeout(network, addr, time.Second)
		if err == nil {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			return conn, nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	return nil, lastErr
}

// forwardSocket names the host end of the adb forward.
//
// A unix socket rather than a loopback port, because the port was pure cost.
// Both ends are on this machine, so TCP bought nothing, and allocating one
// meant asking the kernel for a free port and then racing adb to bind it --
// a window trap 12 already recorded, where lsof reports a port free while the
// kernel is still tearing the listener down. It also made every launch depend
// on the host's ephemeral range, which trap 33 emptied: with 9 of 16384 ports
// left, freePort and the dial both failed and every target died at acquire.
// A path has no such range to exhaust, and the scid already makes it unique.
func forwardSocket(scid string) string {
	return filepath.Join(os.TempDir(), "loupe-scrcpy-"+scid+".sock")
}

// newSCID generates the server's session id, a 31-bit value rendered as eight
// hex digits. The high bit stays clear because the server parses it as a
// signed int.
func newSCID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[0] &= 0x7f
	return hex.EncodeToString(b[:]), nil
}

func drainServerLog(r io.ReadCloser) {
	defer r.Close()
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			fmt.Printf("[scrcpy-server] %s\n", line)
		}
	}
}

// isExpectedClose reports whether an error is just the consequence of our own
// Close, so shutdown does not get logged as a failure.
func isExpectedClose(err error, closed <-chan struct{}) bool {
	select {
	case <-closed:
		return true
	default:
	}
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

func isUnsupportedSocketSpec(out string) bool {
	low := strings.ToLower(out)
	return strings.Contains(low, "unknown socket specification") ||
		strings.Contains(low, "unsupported socket specification")
}

// startRelay stages loupe-relay on the device and runs it over `adb shell -T`
// so scrcpy-server (in tunnel_forward=false mode) can connect to
// localabstract:scrcpy_<scid> without adb forward or adb reverse support.
func (s *Session) startRelay(ctx context.Context, scid string) (videoCh, controlCh chan net.Conn, cleanup func(), err error) {
	abiOut, err := s.adb(ctx, "shell", "getprop", "ro.product.cpu.abi")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read device ABI: %w (%s)", err, strings.TrimSpace(abiOut))
	}
	abi := strings.TrimSpace(abiOut)
	bin, err := extrelay.Binary(abi)
	if err != nil {
		return nil, nil, nil, err
	}

	tmp, err := os.CreateTemp("", "loupe-scrcpy-relay-*")
	if err != nil {
		return nil, nil, nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(bin); err != nil {
		_ = tmp.Close()
		return nil, nil, nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, nil, nil, err
	}

	remotePath := "/data/local/tmp/loupe-relay-" + scid
	removeRemote := func() {
		_, _ = s.adb(context.Background(), "shell", "rm", "-f", remotePath)
	}
	if out, err := s.adb(ctx, "push", tmpPath, remotePath); err != nil {
		removeRemote()
		return nil, nil, nil, fmt.Errorf("push loupe-relay: %w (%s)", err, strings.TrimSpace(out))
	}
	if out, err := s.adb(ctx, "shell", "chmod", "755", remotePath); err != nil {
		removeRemote()
		return nil, nil, nil, fmt.Errorf("chmod loupe-relay: %w (%s)", err, strings.TrimSpace(out))
	}

	cmd := exec.Command(s.cfg.ADBPath, s.adbArgs("shell", "-T", remotePath+" scrcpy_"+scid)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		removeRemote()
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		removeRemote()
		return nil, nil, nil, err
	}
	var stderr cappedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		removeRemote()
		return nil, nil, nil, fmt.Errorf("start loupe-relay: %w", err)
	}

	videoCh = make(chan net.Conn, 1)
	controlCh = make(chan net.Conn, 1)
	var (
		mu             sync.Mutex
		gotVideo       bool
		gotControl     bool
		relayUnwrapped bool
	)
	dial := func(_ context.Context, id uint32) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		if relayUnwrapped {
			return nil, errors.New("scrcpy relay closed")
		}
		switch id {
		case 1:
			if gotVideo {
				return nil, errors.New("duplicate video stream")
			}
			gotVideo = true
			hostEnd, bridgeEnd := net.Pipe()
			videoCh <- hostEnd
			return bridgeEnd, nil
		case 2:
			if gotControl {
				return nil, errors.New("duplicate control stream")
			}
			gotControl = true
			hostEnd, bridgeEnd := net.Pipe()
			controlCh <- hostEnd
			return bridgeEnd, nil
		default:
			return nil, fmt.Errorf("unexpected scrcpy stream id %d", id)
		}
	}

	stopCancel := context.AfterFunc(ctx, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	br, err := extrelay.StartStream(stdout, stdin, dial, 8*time.Second)
	stopCancel()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		removeRemote()
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, nil, nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, nil, nil, err
	}
	// The relay binary is already mapped into the running process; unlink it
	// now so a crash or kill leaves nothing behind on the device.
	removeRemote()

	s.relayBridge = br
	s.relayCmd = cmd
	cleanup = func() {
		mu.Lock()
		relayUnwrapped = true
		mu.Unlock()
		_ = br.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			go func() { _ = cmd.Wait() }()
		}
		select {
		case c := <-videoCh:
			_ = c.Close()
		default:
		}
		select {
		case c := <-controlCh:
			_ = c.Close()
		default:
		}
	}
	return videoCh, controlCh, cleanup, nil
}

func acceptRelayConn(ctx context.Context, ch <-chan net.Conn, relayDone <-chan struct{}, budget time.Duration) (net.Conn, error) {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case c := <-ch:
		return c, nil
	case <-relayDone:
		return nil, errors.New("relay exited before socket connected")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("timed out waiting for scrcpy-server to connect via relay")
	}
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const maxBytes = 4096
	if b.buf.Len() < maxBytes {
		n := maxBytes - b.buf.Len()
		if len(p) < n {
			n = len(p)
		}
		_, _ = b.buf.Write(p[:n])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
