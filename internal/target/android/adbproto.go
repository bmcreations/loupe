package android

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

// Only fall back before the server accepts a service. Losing the reply to
// an accepted shell command or forward is not permission to run it twice.
var (
	errADBCLI      = errors.New("use the adb client")
	errLegacyShell = errors.New("adb shell v2 unavailable")
)

func (a ADB) nativeADB() bool {
	return a.bin() == "adb" && os.Getenv("ADB_SERVER_SOCKET") == "" && os.Getenv("ANDROID_ADB_SERVER_ADDRESS") == ""
}

// adbService owns a smart socket for the lifetime of one service, including
// every update of track-devices. Closing it interrupts both reads and writes.
func (a ADB) adbService(ctx context.Context, serial, service string, run func(io.ReadWriter) error) (err error) {
	if !a.nativeADB() {
		return errADBCLI
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp4", "127.0.0.1:"+strconv.Itoa(serverPort()))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The CLI starts a missing server. Never start one over a bridge.
		if ActiveExternalADBBridge() != "" {
			return err
		}
		return errADBCLI
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer func() {
		stop()
		c.Close()
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()

	if !strings.HasPrefix(service, "host:") && !strings.HasPrefix(service, "host-serial:") {
		if serial == "" {
			serial = os.Getenv("ANDROID_SERIAL")
		}
		transport := "host:transport-any"
		if serial != "" {
			transport = "host:transport:" + serial
		}
		if err := adbRequest(c, transport); err != nil {
			return err
		}
	}
	if err := adbRequest(c, service); err != nil {
		return err
	}
	return run(c)
}

func adbRequest(c io.ReadWriter, service string) error {
	if len(service) > 0xffff || strings.IndexByte(service, 0) >= 0 {
		return errors.New("invalid adb service request")
	}
	if _, err := fmt.Fprintf(c, "%04x%s", len(service), service); err != nil {
		return err
	}
	err := adbStatus(c)
	var failure adbFailure
	if err == nil || !errors.As(err, &failure) || !failure.unsupported() {
		return err
	}
	if strings.HasPrefix(service, "shell,v2:") {
		return errLegacyShell
	}
	if ActiveExternalADBBridge() != "" {
		return err
	}
	return errADBCLI
}

type adbFailure string

func (e adbFailure) Error() string { return string(e) }

// Only an explicit rejection of a service is safe to retry. A short read,
// a transport going offline, or a FAIL inside an open service is final.
func (e adbFailure) unsupported() bool {
	msg := strings.ToLower(string(e))
	return strings.HasPrefix(msg, "unknown service") || strings.HasPrefix(msg, "unknown host service") ||
		strings.HasPrefix(msg, "unknown command") || strings.HasPrefix(msg, "unsupported") ||
		strings.HasPrefix(msg, "not supported") || msg == "closed"
}

func adbStatus(r io.Reader) error {
	var status [4]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return err
	}
	switch string(status[:]) {
	case "OKAY":
		return nil
	case "FAIL":
		msg, err := adbBlock(r)
		if err != nil {
			return err
		}
		return adbFailure(msg)
	default:
		return fmt.Errorf("adb: bad status %q", status)
	}
}

func adbBlock(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
	if err != nil {
		return nil, fmt.Errorf("adb: bad length %q", hdr)
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return body, err
}

func (a ADB) shell(ctx context.Context, serial, command string) (string, error) {
	var out bytes.Buffer
	err := a.shellTo(ctx, serial, command, &out)
	return out.String(), err
}

// shellTo is shell with the output written to out as it arrives. ctx ending
// closes the socket, and adbd hangs up the command when that happens.
func (a ADB) shellTo(ctx context.Context, serial, command string, out io.Writer) error {
	err := a.adbService(ctx, serial, "shell,v2:"+command, func(c io.ReadWriter) error {
		// Like exec.Command with nil Stdin, send EOF even if the command
		// never asks for input. Packet 4 closes only the child's stdin.
		if _, err := c.Write([]byte{4, 0, 0, 0, 0}); err != nil {
			return err
		}
		for {
			var hdr [5]byte
			if _, err := io.ReadFull(c, hdr[:]); err != nil {
				return fmt.Errorf("adb shell: missing exit status: %w", err)
			}
			n := binary.LittleEndian.Uint32(hdr[1:])
			switch hdr[0] {
			case 1, 2: // stdout and stderr, in arrival order
				if _, err := io.CopyN(out, c, int64(n)); err != nil {
					return err
				}
			case 3:
				if n != 1 {
					return fmt.Errorf("adb shell: bad exit status length %d", n)
				}
				var code [1]byte
				if _, err := io.ReadFull(c, code[:]); err != nil {
					return err
				}
				if code[0] != 0 {
					return fmt.Errorf("exit status %d", code[0])
				}
				return nil
			default:
				return fmt.Errorf("adb shell: unknown packet %d", hdr[0])
			}
		}
	})
	if err == errLegacyShell {
		// Old adbd sends one stream without a remote exit status.
		err = a.adbService(ctx, serial, "shell:"+command, func(c io.ReadWriter) error {
			_, err := io.Copy(out, c)
			return err
		})
	}
	return err
}

// Both forward and reverse acknowledge the request twice. The first OKAY
// opens the service and the second reports the result of binding the port.
func (a ADB) mapping(ctx context.Context, serial, direction, from, to string) ([]byte, error) {
	prefix := "host-serial:" + serial + ":"
	if direction == "reverse" {
		prefix = "reverse:"
	}
	service := prefix + "forward:" + from + ";" + to
	if from == "--remove" {
		service = prefix + "killforward:" + to
	}
	var port []byte
	err := a.adbService(ctx, serial, service, func(c io.ReadWriter) error {
		if err := adbStatus(c); err != nil {
			return err
		}
		if direction == "forward" && from == "tcp:0" {
			var err error
			port, err = adbBlock(c)
			return err
		}
		return nil
	})
	if err == errADBCLI {
		return a.runCLI(ctx, serial, direction, from, to)
	}
	return port, err
}

func (a ADB) pushFile(ctx context.Context, serial, local, remote string) error {
	if !a.nativeADB() || strings.HasSuffix(remote, "/") {
		return errADBCLI
	}
	info, err := os.Lstat(local)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errADBCLI
	}
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	return a.adbService(ctx, serial, "sync:", func(c io.ReadWriter) error {
		return adbSend(c, f, info, remote)
	})
}

// sync v1 works without negotiating compression or features. Its headers
// use little-endian integers, including the mtime in place of DONE's size.
func adbSend(c io.ReadWriter, f *os.File, info os.FileInfo, remote string) error {
	const chunk = 64 * 1024
	name := fmt.Sprintf("%s,%d", remote, 0100000|info.Mode().Perm())
	if len(name) > 1024 || strings.IndexByte(name, 0) >= 0 {
		return errors.New("invalid adb sync path")
	}
	buf := make([]byte, 8+chunk)
	write := func(id string, size uint32, dataLen int) error {
		copy(buf, id)
		binary.LittleEndian.PutUint32(buf[4:], size)
		_, err := c.Write(buf[:8+dataLen])
		return err
	}
	copy(buf[8:], name)
	if err := write("SEND", uint32(len(name)), len(name)); err != nil {
		return err
	}
	for {
		n, err := f.Read(buf[8:])
		if n > 0 {
			if err := write("DATA", uint32(n), n); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := write("DONE", uint32(info.ModTime().Unix()), 0); err != nil {
		return err
	}
	if _, err := io.ReadFull(c, buf[:8]); err != nil {
		return err
	}
	n := binary.LittleEndian.Uint32(buf[4:])
	switch string(buf[:4]) {
	case "OKAY":
		return nil
	case "FAIL":
		if n > chunk {
			return fmt.Errorf("adb sync: bad failure length %d", n)
		}
		if _, err := io.ReadFull(c, buf[:n]); err != nil {
			return err
		}
		return errors.New(string(buf[:n]))
	default:
		return fmt.Errorf("adb sync: bad status %q", buf[:4])
	}
}
