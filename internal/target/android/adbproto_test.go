package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type adbExchange struct{ request, reply string }

func framed(s string) string { return hex4(len(s)) + s }

func service(s, reply string) adbExchange { return adbExchange{framed(s), reply} }

// Each script runs on exactly one socket. Match the wire bytes independently
// of the client's decoder and keep fallback away from the host adb binary.
func fakeADBServer(t *testing.T, scripts ...[]adbExchange) context.Context {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANDROID_ADB_SERVER_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	t.Setenv("ANDROID_ADB_SERVER_ADDRESS", "")
	t.Setenv("ADB_SERVER_SOCKET", "")
	t.Setenv("ANDROID_SERIAL", "")
	t.Setenv("PATH", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	deadline, _ := ctx.Deadline()
	l.SetDeadline(deadline)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer l.Close()
		for i, script := range scripts {
			c, err := l.Accept()
			if err != nil {
				t.Errorf("connection %d: %v", i, err)
				return
			}
			if i == len(scripts)-1 {
				l.Close()
			}
			c.SetDeadline(deadline)
			for _, step := range script {
				if step.request == "" {
					if _, err := c.Read(make([]byte, 1)); err != io.EOF {
						t.Errorf("connection %d: waiting for cancel: %v", i, err)
					}
					break
				}
				buf := make([]byte, len(step.request))
				if _, err := io.ReadFull(c, buf); err != nil || string(buf) != step.request {
					t.Errorf("connection %d: got %.100q, want %.100q (read error %v)", i, buf, step.request, err)
					c.Close()
					return
				}
				for _, part := range []string{step.reply[:len(step.reply)/2], step.reply[len(step.reply)/2:]} {
					if _, err := io.WriteString(c, part); err != nil {
						t.Errorf("connection %d: write: %v", i, err)
						c.Close()
						return
					}
				}
			}
			c.Close()
		}
	}()
	t.Cleanup(func() {
		cancel()
		l.Close()
		<-done
	})
	return ctx
}

func TestADBListsAndTracksOnOneSubscription(t *testing.T) {
	ctx := fakeADBServer(t,
		[]adbExchange{service("host:devices-l", "OKAY"+framed("phone unauthorized usb:3 transport_id:7\n"))},
		[]adbExchange{service("host:track-devices-l", "OKAY"+trackCapture)},
	)
	got, err := (ADB{Path: "adb"}).Devices(ctx)
	if err != nil || len(got) != 1 || got[0].Serial != "phone" || got[0].Ready() || !got[0].USB || got[0].TransportID != "7" {
		t.Fatalf("devices = %+v, %v", got, err)
	}
	var updates [][]DeviceInfo
	err = (ADB{}).TrackDevices(ctx, func(d []DeviceInfo) { updates = append(updates, d) })
	if !errors.Is(err, io.EOF) || len(updates) != 2 || len(updates[0]) != 1 || !updates[0][0].Ready() || len(updates[1]) != 0 {
		t.Fatalf("updates = %+v, %v", updates, err)
	}
}

func TestADBTrackingCancellationClosesSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(fakeADBServer(t, []adbExchange{
		service("host:track-devices-l", "OKAY0000"),
		// Wait for the client to close instead of sending another update.
		{"", ""},
	}))
	defer cancel()
	err := (ADB{}).TrackDevices(ctx, func([]DeviceInfo) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TrackDevices = %v", err)
	}
}

func transport(s string) adbExchange { return service("host:transport:"+s, "OKAY") }

const closeStdin = "\x04\x00\x00\x00\x00"

func TestADBShell(t *testing.T) {
	const packets = "\x01\x03\x00\x00\x00out\x02\x03\x00\x00\x00err\x01\x01\x00\x00\x00!"
	for _, tc := range []struct{ name, exit, wantErr string }{
		{"success", "\x03\x01\x00\x00\x00\x00", ""},
		{"failure", "\x03\x01\x00\x00\x00\x89", "exit status 137"},
		{"lost exit", "", "missing exit status"},
		{"bad exit", "\x03\x00\x00\x00\x00", "bad exit status"},
		{"bad id", "\xff\x00\x00\x00\x00", "unknown packet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := fakeADBServer(t, []adbExchange{
				transport("s"), service("shell,v2:echo 'a b' | cat", "OKAY"), {closeStdin, packets + tc.exit},
			})
			out, err := (ADB{}).Shell(ctx, "s", "echo", ShellQuote("a b"), "| cat")
			if out != "outerr!" || (err != nil) != (tc.wantErr != "") || !strings.Contains(fmt.Sprint(err), tc.wantErr) {
				t.Fatalf("Shell = %q, %v", out, err)
			}
		})
	}
}

func TestADBLegacyShell(t *testing.T) {
	ctx := fakeADBServer(t,
		[]adbExchange{transport("s"), service("shell,v2:id", "FAIL"+framed("unknown service"))},
		[]adbExchange{transport("s"), service("shell:id", "OKAYuid=2000\r\n")},
	)
	t.Setenv("ANDROID_SERIAL", "s")
	if out, err := (ADB{}).Shell(ctx, "", "id"); err != nil || out != "uid=2000\r\n" {
		t.Fatalf("Shell = %q, %v", out, err)
	}
}

func TestADBExecOut(t *testing.T) {
	const data = "\x00\xff\r\n\x00"
	ctx := fakeADBServer(t, []adbExchange{
		service("host:transport-any", "OKAY"),
		service("exec:cat | grep 'it'\\''s $x'", "OKAY"+data),
	})
	out, err := (ADB{}).ExecOut(ctx, "", "cat | grep", "it's $x")
	if err != nil || string(out) != data {
		t.Fatalf("ExecOut = %q, %v", out, err)
	}
}

func TestADBPortMappings(t *testing.T) {
	ctx := fakeADBServer(t,
		[]adbExchange{service("host-serial:localhost:5555:forward:tcp:0;localabstract:x", "OKAYOKAY000531234")},
		[]adbExchange{service("host-serial:localhost:5555:killforward:tcp:31234", "OKAYOKAY")},
		[]adbExchange{transport("s"), service("reverse:forward:localabstract:y;tcp:31234", "OKAYOKAY")},
		[]adbExchange{transport("s"), service("reverse:killforward:localabstract:y", "OKAYOKAY")},
		[]adbExchange{transport("s"), service("reverse:forward:localabstract:y;tcp:31234", "OKAYFAIL"+framed("cannot bind"))},
		[]adbExchange{service("host-serial:s:forward:tcp:0;localabstract:x", "OKAYOKAY000599999")},
	)
	a := ADB{}
	port, err := a.Forward(ctx, "localhost:5555", "localabstract:x")
	if err != nil || port != 31234 {
		t.Fatalf("Forward = %d, %v", port, err)
	}
	if err := a.RemoveForward(ctx, "localhost:5555", port); err != nil {
		t.Fatal(err)
	}
	if err := a.Reverse(ctx, "s", "localabstract:y", port); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveReverse(ctx, "s", "localabstract:y"); err != nil {
		t.Fatal(err)
	}
	if err := a.Reverse(ctx, "s", "localabstract:y", port); err == nil || !strings.Contains(err.Error(), "cannot bind") {
		t.Fatalf("Reverse = %v", err)
	}
	if _, err := a.Forward(ctx, "s", "localabstract:x"); err == nil {
		t.Fatal("accepted invalid port")
	}
}

func TestADBSyncPush(t *testing.T) {
	for _, tc := range []struct{ name, data, reply, wantErr string }{
		{"empty", "", "OKAY\x00\x00\x00\x00", ""},
		{"chunked", strings.Repeat("x", 65536) + "\x00z", "OKAY\x00\x00\x00\x00", ""},
		{"refused", "x", "FAIL\x04\x00\x00\x00full", "full"},
		{"oversize", "", "FAIL\xff\xff\xff\xff", "bad failure length"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := filepath.Join(t.TempDir(), "src")
			if err := os.WriteFile(local, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			mtime := time.Unix(0x12345678, 0)
			if err := os.Chtimes(local, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			wire := "SEND\x08\x00\x00\x00/x,33152"
			switch len(tc.data) {
			case 65538:
				wire += "DATA\x00\x00\x01\x00" + tc.data[:65536] + "DATA\x02\x00\x00\x00\x00z"
			case 1:
				wire += "DATA\x01\x00\x00\x00x"
			}
			ctx := fakeADBServer(t, []adbExchange{
				transport("s"), service("sync:", "OKAY"), {wire + "DONE\x78\x56\x34\x12", tc.reply},
			})
			err := (ADB{}).Push(ctx, "s", local, "/x")
			if (err != nil) != (tc.wantErr != "") || !strings.Contains(fmt.Sprint(err), tc.wantErr) {
				t.Fatalf("Push = %v", err)
			}
		})
	}
}

func TestADBFailuresDoNotReplay(t *testing.T) {
	ctx := fakeADBServer(t,
		[]adbExchange{service("host:transport:s", "FAIL"+framed("device offline"))},
		[]adbExchange{service("host:devices-l", "OKAY0005bad")},
		[]adbExchange{service("host:devices-l", "oops")},
		[]adbExchange{transport("s"), service("shell,v2:input tap 1 2", "OKAY"), {closeStdin, ""}},
	)
	writeStub(t, os.Getenv("PATH"), "adb", "exit 0")
	a := ADB{}
	if _, err := a.Shell(ctx, "s", "true"); err == nil || !strings.Contains(err.Error(), "device offline") {
		t.Fatalf("transport failure = %v", err)
	}
	if _, err := a.Devices(ctx); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated block = %v", err)
	}
	if _, err := a.Devices(ctx); err == nil || !strings.Contains(err.Error(), "bad status") {
		t.Fatalf("bad status = %v", err)
	}
	if _, err := a.Shell(ctx, "s", "input tap 1 2"); !errors.Is(err, io.EOF) {
		t.Fatalf("lost reply = %v", err)
	}
}

func TestADBCLIFallback(t *testing.T) {
	ctx := fakeADBServer(t,
		[]adbExchange{transport("s"), service("exec:id", "FAIL"+framed("unknown service"))},
		[]adbExchange{service("host:transport:s", "FAIL"+framed("unknown host service"))},
		[]adbExchange{service("host:track-devices-l", "")},
	)
	writeStub(t, os.Getenv("PATH"), "adb", `case "$*" in
		"-s s exec-out id") printf fallback ;;
		"track-devices -l") printf 'reset by peer' >&2; exit 1 ;;
		"devices -l") printf 'started device\n' ;;
		*) exit 2 ;;
	esac`)
	a := ADB{}
	for _, rejected := range []string{"exec", "transport"} {
		if out, err := a.ExecOut(ctx, "s", "id"); err != nil || string(out) != "fallback" {
			t.Fatalf("ExecOut after rejected %s = %q, %v", rejected, out, err)
		}
	}
	var exit *exec.ExitError
	if err := a.TrackDevices(ctx, func([]DeviceInfo) {}); !errors.As(err, &exit) || !strings.Contains(err.Error(), "reset by peer") {
		t.Fatalf("TrackDevices = %v", err)
	}
	// The listener has closed. Only the CLI can start a missing server.
	if ds, err := a.Devices(ctx); err != nil || len(ds) != 1 || ds[0].Serial != "started" {
		t.Fatalf("Devices = %+v, %v", ds, err)
	}
	t.Cleanup(RegisterExternalADBBridge("test", func() bool { return true }))
	if _, err := a.Devices(ctx); err == nil {
		t.Fatal("started adb over a registered bridge")
	}
}
