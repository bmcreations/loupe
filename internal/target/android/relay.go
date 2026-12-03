package android

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/extrelay"
)

// An extension's reverse through loupe-relay, for a device where adb
// reverse cannot serve it: on Firebase Device Streaming the adb proxy's
// reverse daemon runs as shell, and SELinux lets no app connect to a shell
// socket. The relay runs under run-as, in the app's own runas_app domain,
// listens on the same abstract name, and carries each connection to the
// extension's port on this Mac over its adb shell. See docs/extensions.md,
// "Reverse on Firebase devices".

const (
	// relayName is the relay's file name, in launchExtTmp and the app's
	// launchExtDir.
	relayName = "loupe-relay"
	// relayReadyWait bounds the wait for the relay to listen. It retries a
	// name still held by the relay it replaces for up to 3 seconds.
	relayReadyWait = 8 * time.Second
	// relayStopWait bounds the wait for a replaced relay to exit.
	relayStopWait = 3 * time.Second
)

// relayKey is one relay: a device and the socket name it serves.
type relayKey struct{ serial, name string }

// runningRelay is a relay and the adb shell that carries it.
type runningRelay struct {
	bridge *extrelay.Bridge
	exited chan struct{}
}

// relays is every running relay, by device and name. Package-level rather
// than on Device, which loupe makes again when adb reconnects a device, so
// a replaced Device's relay is still found and stopped.
var relays = struct {
	sync.Mutex
	m map[relayKey]*runningRelay
}{m: map[relayKey]*runningRelay{}}

// stopRelay stops the relay serving key, if one runs, and waits briefly for
// it to exit so its name is free.
func stopRelay(key relayKey) {
	relays.Lock()
	r := relays.m[key]
	delete(relays.m, key)
	relays.Unlock()
	if r == nil {
		return
	}
	r.bridge.Close()
	select {
	case <-r.exited:
	case <-time.After(relayStopWait):
	}
}

// startRelay serves the abstract socket name in pkg with a relay to port on
// this Mac's loopback, replacing the relay that served it before. pkg must
// be debuggable. The relay outlives the launch: it runs until the next
// launch replaces it, the device goes, or loupe exits.
func (t *Device) startRelay(ctx context.Context, pkg, name string, port int) error {
	serial := t.info.Serial
	sh := func(ctx context.Context, args ...string) (string, error) {
		return t.adb.Shell(ctx, serial, args...)
	}
	out, err := sh(ctx, "getprop ro.product.cpu.abi")
	if err != nil {
		return fmt.Errorf("reading the ABI: %w: %s", err, strings.TrimSpace(out))
	}
	bin, err := extrelay.Binary(strings.TrimSpace(out))
	if err != nil {
		return err
	}
	if err := t.pushRelay(ctx, sh, pkg, bin); err != nil {
		return err
	}
	key := relayKey{serial, name}
	stopRelay(key)
	// An adb reverse of the same name, made by an earlier launch or by
	// hand, would hold the name the relay binds.
	_ = t.adb.RemoveReverse(ctx, serial, "localabstract:"+name)

	path := "/data/data/" + pkg + "/" + launchExtDir + "/" + relayName
	cmd := t.adb.ShellStream(serial, "run-as "+shellQuote(pkg)+" "+shellQuote(path)+" "+shellQuote(name))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// run-as says why it refused on stderr, which shell -T keeps apart.
	var stderr capped
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the relay: %w", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	br, err := extrelay.Start(stdout, stdin, func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}, relayReadyWait)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("serving %s in %s: %w: %s", name, pkg, err, msg)
		}
		return fmt.Errorf("serving %s in %s: %w", name, pkg, err)
	}
	r := &runningRelay{bridge: br, exited: make(chan struct{})}
	go func() {
		<-br.Done()
		cmd.Wait()
		close(r.exited)
		relays.Lock()
		if relays.m[key] == r {
			delete(relays.m, key)
		}
		relays.Unlock()
	}()
	relays.Lock()
	relays.m[key] = r
	relays.Unlock()
	return nil
}

// pushRelay puts the relay in pkg's code_cache/loupe-ext, where run-as may
// run it: a run-as process may execute only from the app's own data. The
// copy is removed first, as attach does with the agent, since the relay it
// replaces may still be running from it.
func (t *Device) pushRelay(ctx context.Context, sh shellFunc, pkg string, bin []byte) error {
	f, err := os.CreateTemp("", relayName+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(bin)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	tmp := launchExtTmp + "/" + relayName
	if err := t.adb.Push(ctx, t.info.Serial, f.Name(), tmp); err != nil {
		return err
	}
	q := shellQuote
	script := "mkdir -p " + q(launchExtDir) + " && cd " + q(launchExtDir) +
		" && rm -f " + q(relayName) + " && cp " + q(tmp) + " . && chmod 700 " + q(relayName)
	if out, err := runAsPkg(ctx, sh, pkg, script); err != nil || strings.TrimSpace(out) != "" {
		return fmt.Errorf("copying the relay into %s: %v %s", pkg, err, strings.TrimSpace(out))
	}
	return nil
}

// capped keeps the first 4 KiB written to it.
type capped struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := 4096 - c.b.Len(); room > 0 {
		c.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}
