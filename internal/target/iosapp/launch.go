package iosapp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	startLimit = 60 * time.Second
	logLimit   = 4 << 20
	tailSize   = 64 << 10
)

// Exit code of the launcher and the helper; see helper/selftest.c.
const exitIsolation = 78

// Options start one instance.
type Options struct {
	App  Prepared
	Data string   // the instance's home; kept between launches
	Args []string // the app's launch arguments
	Env  []string // added to its environment, "NAME=value"
}

// Instance is one running app. It exits when Close is called or Loupe goes.
type Instance struct {
	Log   string
	cmd   *exec.Cmd
	sock  string
	token string
	hold  net.Conn
	done  chan struct{}
}

// Info is the helper's account of the app.
type Info struct {
	BundleID     string   `json:"bundleId"`
	Version      string   `json:"version"`
	Build        string   `json:"build"`
	PID          int      `json:"pid"`
	Ready        bool     `json:"ready"` // its first window is up
	Width        float64  `json:"width"` // points
	Height       float64  `json:"height"`
	Scale        float64  `json:"scale"`
	SafeTop      float64  `json:"safeTop"`
	SafeBottom   float64  `json:"safeBottom"`
	SkippedHooks []string `json:"skippedHooks"`
	TestedOS     bool     `json:"testedOS"`
}

const accessibilityOn = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>AccessibilityEnabled</key><integer>1</integer>
<key>ApplicationAccessibilityEnabled</key><integer>1</integer>
<key>AutomationEnabled</key><integer>1</integer>
</dict></plist>
`

// logFile holds an app's output. At logLimit it drops the older half, so an
// app that logs without end cannot fill the disk and its last words stay.
type logFile struct {
	file *os.File
	size int
}

func createLog(path string) (*logFile, error) {
	f, err := os.Create(path)
	return &logFile{file: f}, err
}

func (l *logFile) Write(b []byte) (int, error) {
	if l.size+len(b) > logLimit {
		kept := make([]byte, min(l.size, logLimit/2))
		n, _ := l.file.ReadAt(kept, int64(l.size-len(kept)))
		if err := l.file.Truncate(0); err != nil {
			return 0, err
		}
		if _, err := l.file.WriteAt(kept[:n], 0); err != nil {
			return 0, err
		}
		l.size = n
	}
	n, err := l.file.WriteAt(b, int64(l.size))
	l.size += n
	return n, err
}

func (l *logFile) Close() error { return l.file.Close() }

func logTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > tailSize {
		_, _ = f.Seek(-tailSize, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, tailSize))
	return string(b)
}

// socketPath fails when the path does not fit a socket address, whose 104 bytes
// include the end mark: the system would cut it short.
func socketPath(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	if len(path) >= 104 {
		return "", fmt.Errorf("The path of the app's control socket is too long: %s has %d bytes, and must have fewer than 104.", path, len(path))
	}
	return path, nil
}

// Launch starts the app and waits for its first window.
func Launch(ctx context.Context, o Options) (*Instance, error) {
	helper, err := Helper(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range o.Env {
		// The launcher would load them before the sandbox is up.
		if strings.HasPrefix(v, "DYLD_") {
			return nil, fmt.Errorf("An app's environment cannot set %s.", v)
		}
	}
	cache, err := CacheDir()
	if err != nil {
		return nil, err
	}
	socks := filepath.Join(cache, "sock")
	for _, dir := range []string{socks, filepath.Join(o.Data, "tmp"), filepath.Join(o.Data, "Library", "Preferences")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	// The sandbox matches real paths, not links to them.
	paths := []*string{&o.App.App, &o.App.Executable, &o.Data, &socks, &helper}
	for _, p := range paths {
		if *p, err = filepath.EvalSymlinks(*p); err != nil {
			return nil, err
		}
	}
	// Keeps another Loupe from pruning the copy.
	now := time.Now()
	if err := os.Chtimes(o.App.App, now, now); err != nil {
		return nil, err
	}
	// The app builds its accessibility tree only while an assistive app is on.
	// This is the app's own copy of that setting; the Mac's is not touched.
	seed := filepath.Join(o.Data, "Library", "Preferences", "com.apple.Accessibility.plist")
	if err := os.WriteFile(seed, []byte(accessibilityOn), 0o600); err != nil {
		return nil, err
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	i := &Instance{
		Log: filepath.Join(o.Data, "app.log"), done: make(chan struct{}),
		token: hex.EncodeToString(secret[4:]),
	}
	if i.sock, err = socketPath(socks, hex.EncodeToString(secret[:4])); err != nil {
		return nil, err
	}
	// The launcher applies the sandbox and then becomes the app. There is no
	// other way in: the helper ends an app that starts outside the sandbox.
	i.cmd = exec.Command(launcherFor(helper), append([]string{o.App.Executable}, o.Args...)...)
	i.cmd.Dir = o.Data
	// Not Loupe's own environment, which can hold the user's keys.
	i.cmd.Env = append([]string{
		"PATH=/usr/bin:/bin", "USER=" + os.Getenv("USER"), "LANG=" + os.Getenv("LANG"),
		"HOME=" + o.Data, "CFFIXED_USER_HOME=" + o.Data, "TMPDIR=" + filepath.Join(o.Data, "tmp") + "/",
		// Preferences are read and written by the app itself. The system's
		// service would keep them in the user's folder, shared by every instance.
		"__CFPREFERENCES_AVOID_DAEMON=1",
	}, append(o.Env,
		"LOUPE_IOSAPP_HELPER="+helper,
		"LOUPE_IOSAPP_SOCKET="+i.sock, "LOUPE_IOSAPP_TOKEN="+i.token,
		"LOUPE_IOSAPP_APP="+o.App.App, "LOUPE_IOSAPP_DATA="+o.Data, "LOUPE_IOSAPP_NETWORK=blocked",
	)...)
	if err := i.start(); err != nil {
		return nil, err
	}
	if err := i.waitReady(ctx); err != nil {
		i.Close()
		return nil, err
	}
	return i, nil
}

// start runs i.cmd in a process group of its own, with its output in i.Log.
func (i *Instance) start() error {
	log, err := createLog(i.Log)
	if err != nil {
		return err
	}
	i.cmd.Stdout, i.cmd.Stderr = log, log
	i.cmd.SysProcAttr = target.ProcGroupAttr()
	i.cmd.WaitDelay = time.Second // for a child that keeps the output open
	if err := i.cmd.Start(); err != nil {
		log.Close()
		return err
	}
	go func() {
		_ = i.cmd.Wait()
		log.Close()
		os.Remove(i.sock)
		close(i.done)
	}()
	return nil
}

func (i *Instance) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, startLimit)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-i.done:
			return i.exitError()
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("The app did not start within %.0f s. See the log: %s.", startLimit.Seconds(), i.Log)
			}
			return ctx.Err()
		case <-tick.C:
		}
		if i.hold == nil {
			conn, err := i.Dial(ctx)
			if err != nil {
				continue
			}
			i.hold = conn
			if _, err := command(ctx, conn, "hold"); err != nil {
				return err
			}
		}
		if info, err := i.Info(ctx); err == nil && info.Ready {
			return nil
		}
	}
}

// exitError says why an app that has exited did.
func (i *Instance) exitError() error {
	if i.cmd.ProcessState.ExitCode() == exitIsolation {
		_, check, _ := strings.Cut(logTail(i.Log), "isolation check failed (")
		check, _, _ = strings.Cut(check, ")\n")
		return fmt.Errorf("The isolation check failed (%s), so the app was stopped before it ran.", check)
	}
	return fmt.Errorf("the app stopped (%s). See the log: %s", i.cmd.ProcessState, i.Log)
}

// Close stops the app, with any process it started, and waits until it is gone.
func (i *Instance) Close() {
	select {
	case <-i.done: // its process id may be another's by now
	default:
		_ = target.SignalGroup(i.cmd.Process.Pid, syscall.SIGKILL)
		<-i.done
	}
	if i.hold != nil {
		i.hold.Close()
	}
}

// Dial opens an authorised control connection, which a stream reader can use
// as it would apksim's.
func (i *Instance) Dial(ctx context.Context) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", i.sock)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, i.token+"\n"); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Do runs one control command; helper/control.m lists them.
func (i *Instance) Do(ctx context.Context, line string) ([]byte, error) {
	conn, err := i.Dial(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return command(ctx, conn, line)
}

func command(ctx context.Context, conn net.Conn, line string) ([]byte, error) {
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if _, err := io.WriteString(conn, line+"\n"); err != nil {
		return nil, err
	}
	r := bufio.NewReader(conn)
	head, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if message, failed := strings.CutPrefix(head, "error "); failed {
		return nil, errors.New(strings.TrimSpace(message))
	}
	var n int
	if _, err := fmt.Sscanf(head, "ok %d\n", &n); err != nil {
		return nil, fmt.Errorf("unexpected reply %q", head)
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return body, err
}

// Info asks the app about itself.
func (i *Instance) Info(ctx context.Context) (Info, error) {
	var info Info
	b, err := i.Do(ctx, "info")
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(b, &info)
}
