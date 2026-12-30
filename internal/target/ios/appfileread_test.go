package ios

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/usbmux"
)

// filePhone serves usbmuxd, lockdown, House Arrest and AFC on one Unix
// socket. The devicectl stand-in reads the same file and counts copies.
type filePhone struct {
	t *testing.T
	*Device
	fault           string
	closed, stalled chan struct{}
	copyError       string
	data            atomic.Value
	copies, opens   atomic.Int32
}

func newFilePhone(t *testing.T, fault string) *filePhone {
	t.Helper()
	p := &filePhone{
		t: t, fault: fault, Device: NewDevice(DeviceInfo{UDID: "phone", Transport: "wired"}),
		closed: make(chan struct{}, 10), stalled: make(chan struct{}, 10),
	}
	p.data.Store("first")
	old, sock := devicectl, usbmux.SocketPath
	devicectl = func(ctx context.Context, _ []string, args ...string) ([]byte, error) {
		p.copies.Add(1)
		dst := args[len(args)-1]
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Error("partial destination")
		}
		if p.copyError != "" {
			return []byte(p.copyError), errors.New("exit status 1")
		}
		return nil, os.WriteFile(dst, []byte(p.data.Load().(string)), 0600)
	}
	// macOS limits the socket path to 104 bytes.
	dir, err := os.MkdirTemp("", "mux")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	usbmux.SocketPath = filepath.Join(dir, "s")
	ln, err := net.Listen("unix", usbmux.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	pair := filePair(t)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { defer c.Close(); p.serve(c, pair) })
		}
	})
	t.Cleanup(func() {
		p.StopAppFiles()
		ln.Close()
		wg.Wait()
		devicectl, usbmux.SocketPath = old, sock
	})
	return p
}

func filePair(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1)}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data := func(kind string, b []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}))
	}
	xml := `<plist><dict><key>HostID</key><string>host</string><key>SystemBUID</key><string>id</string>
<key>HostCertificate</key><data>` + data("CERTIFICATE", cert) + `</data>
<key>HostPrivateKey</key><data>` + data("EC PRIVATE KEY", der) + `</data></dict></plist>`
	return base64.StdEncoding.EncodeToString([]byte(xml))
}

func (p *filePhone) serve(c net.Conn, pair string) {
	read := func(n int) []byte {
		b := make([]byte, n)
		if _, err := io.ReadFull(c, b); err != nil {
			return nil
		}
		return b
	}
	plist := func(reply string) string {
		h := read(4)
		if h == nil {
			return ""
		}
		req := string(read(int(binary.BigEndian.Uint32(h))))
		xml := "<plist><dict>" + reply + "</dict></plist>"
		binary.Write(c, binary.BigEndian, uint32(len(xml)))
		io.WriteString(c, xml)
		return req
	}
	h := read(16)
	if h == nil {
		return
	}
	req := string(read(int(binary.LittleEndian.Uint32(h)) - 16))
	reply := "<key>MessageType</key><string>Result</string><key>Number</key><integer>0</integer>"
	switch {
	case strings.Contains(req, "ListDevices"):
		p.opens.Add(1)
		reply = `<key>DeviceList</key><array><dict><key>DeviceID</key><integer>1</integer>
<key>Properties</key><dict><key>SerialNumber</key><string>phone</string>
<key>ConnectionType</key><string>USB</string></dict></dict></array>`
		if p.fault == "unlisted" {
			reply = "<key>DeviceList</key><array/>"
		}
	case strings.Contains(req, "ReadPairRecord"):
		if p.fault != "unpaired" {
			reply = "<key>PairRecordData</key><data>" + pair + "</data>"
		}
	}
	xml := "<plist><dict>" + reply + "</dict></plist>"
	binary.Write(c, binary.LittleEndian, [4]uint32{uint32(len(xml) + 16), 1, 8, 1})
	io.WriteString(c, xml)
	if !strings.Contains(req, "Connect") {
		return
	}
	if strings.Contains(req, "<integer>32498</integer>") { // lockdown port 62078 in network byte order
		if !strings.Contains(plist(""), "StartSession") ||
			!strings.Contains(plist("<key>Port</key><integer>50321</integer>"), "com.apple.mobile.house_arrest") {
			p.t.Error("wrong lockdown request")
		}
		return
	}
	if p.fault == "open stall" {
		p.stalled <- struct{}{}
		io.Copy(io.Discard, c)
		return
	}
	if p.fault == "refused" {
		plist("<key>Error</key><string>Denied</string>")
		return
	}
	if !strings.Contains(plist("<key>Status</key><string>Complete</string>"), "VendContainer") {
		return
	}
	defer func() { p.closed <- struct{}{} }()
	var data string
	for {
		h := read(40)
		if h == nil {
			return
		}
		args := read(int(binary.LittleEndian.Uint64(h[8:])) - 40)
		op := binary.LittleEndian.Uint64(h[32:])
		var body []byte
		split := uint64(40)
		request := op
		switch op {
		case 10:
			data = p.data.Load().(string)
			body = fmt.Appendf(nil, "st_size\x00%d\x00st_ifmt\x00S_IFREG\x00", len(data))
			op = 2
			switch p.fault {
			case "missing":
				op = 1
				split = 48
				body = binary.LittleEndian.AppendUint64(nil, 8)
			case "folder", "link":
				kind := map[string]string{"folder": "S_IFDIR", "link": "S_IFLNK"}[p.fault]
				body = fmt.Appendf(nil, "st_size\x00%d\x00st_ifmt\x00%s\x00", len(data), kind)
			case "large":
				body = fmt.Appendf(nil, "st_size\x00%d\x00st_ifmt\x00S_IFREG\x00", 4<<20+1)
			case "bad stat":
				body = []byte("st_size")
			case "growth":
				body = []byte("st_size\x001\x00st_ifmt\x00S_IFREG\x00")
			case "stall":
				p.stalled <- struct{}{}
				io.Copy(io.Discard, c)
				return
			}
		case 13:
			if binary.LittleEndian.Uint64(args) != 1 || string(args[8:]) != "Library/state\x00" {
				return
			}
			op = 14
			split = 48
			body = make([]byte, 8)
		case 15:
			op = 2
			n := min(len(data), int(binary.LittleEndian.Uint64(args[8:])))
			body = []byte(data[:n])
			data = data[n:]
			if p.fault == "short file" {
				body = nil
			}
		case 20:
			op = 1
			split = 48
			body = make([]byte, 8)
		default:
			return
		}
		binary.LittleEndian.PutUint64(h[8:], 40+uint64(len(body)))
		binary.LittleEndian.PutUint64(h[16:], split)
		binary.LittleEndian.PutUint64(h[32:], op)
		switch p.fault {
		case "magic":
			h[0] = 0
		case "number":
			h[24]++
		case "header":
			binary.LittleEndian.PutUint64(h[16:], 39)
		case "huge":
			binary.LittleEndian.PutUint64(h[8:], ^uint64(0))
		case "short":
			binary.LittleEndian.PutUint64(h[8:], 39)
		case "split":
			binary.LittleEndian.PutUint64(h[16:], 500)
		case "short handle":
			if request == 13 {
				binary.LittleEndian.PutUint64(h[8:], 47)
			}
		case "short status":
			if request == 20 {
				binary.LittleEndian.PutUint64(h[16:], 40)
			}
		case "close failed":
			if request == 20 {
				body[0] = 1
			}
		case "cut":
			if request == 15 {
				c.Write(append(h, body[:1]...))
				return
			}
		case "long chunk":
			if request == 15 {
				binary.LittleEndian.PutUint64(h[8:], 41+1<<20)
			}
		}
		if _, err := c.Write(append(h, body...)); err != nil {
			return
		}
	}
}

func (p *filePhone) await(event <-chan struct{}) {
	p.t.Helper()
	select {
	case <-event:
	case <-time.After(10 * time.Second):
		p.t.Fatal("no socket event")
	}
}

func (p *filePhone) get(t *testing.T, bundle string) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "file")
	if err := p.GetAppFile(t.Context(), bundle, "Library/state", dst); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dst)
	if err != nil || string(b) != p.data.Load().(string) {
		t.Fatalf("wrong data (%d bytes): %v", len(b), err)
	}
}

func TestAppFilePolling(t *testing.T) {
	p := newFilePhone(t, "")
	p.get(t, "com.example")
	if p.opens.Load() != 0 {
		t.Fatal("opened after one read")
	}
	p.get(t, "com.example")
	p.reads.opening.Wait()
	for _, s := range []string{"first", "first plus more", "replacement", "", strings.Repeat("a", 4<<20)} {
		p.data.Store(s)
		p.get(t, "com.example")
	}
	if n := p.copies.Load(); n != 2 {
		t.Fatalf("devicectl ran %d times", n)
	}
}

func (p *filePhone) warm(t *testing.T, bundle string) {
	t.Helper()
	p.get(t, bundle)
	p.get(t, bundle)
	p.reads.opening.Wait()
}

func TestAppFileFallback(t *testing.T) {
	for _, fault := range []string{
		"folder", "link", "large", "growth", "bad stat", "missing",
		"magic", "number", "header", "huge", "short", "split", "short handle",
		"short status", "close failed", "short file", "cut", "long chunk", "stall",
	} {
		t.Run(fault, func(t *testing.T) {
			p := newFilePhone(t, fault)
			p.warm(t, "com.example")
			if fault == "growth" {
				p.data.Store(strings.Repeat("x", 4<<20+1))
			}
			if fault == "missing" {
				p.copyError = "Failed to retrieve the file node"
				err := p.GetAppFile(t.Context(), "com.example", "Library/state", filepath.Join(t.TempDir(), "dst"))
				if !errors.Is(err, fs.ErrNotExist) || err.Error() != "Library/state in com.example: file does not exist" {
					t.Fatalf("error: %v", err)
				}
				p.copyError = ""
			} else {
				p.get(t, "com.example")
			}
			p.await(p.closed)
			p.get(t, "com.example")
			p.get(t, "com.example")
			p.reads.opening.Wait()
			if p.copies.Load() != 5 || p.opens.Load() != 1 {
				t.Fatalf("copies %d, opens %d", p.copies.Load(), p.opens.Load())
			}
		})
	}
}

func TestAppFileNeedsTwoRecentSuccesses(t *testing.T) {
	p := newFilePhone(t, "")
	p.get(t, "com.example")
	p.reads.opening.Wait()
	p.reads.apps["com.example"].last = time.Now().Add(-11 * time.Second)
	p.get(t, "com.example")
	p.copyError = "copy failed"
	if err := p.GetAppFile(t.Context(), "com.example", "Library/state", filepath.Join(t.TempDir(), "dst")); err == nil {
		t.Fatal("expected a failed copy")
	}
	p.reads.opening.Wait()
	if p.opens.Load() != 0 {
		t.Fatal("opened without two recent successes")
	}
}

func TestAppFileFailedOpen(t *testing.T) {
	for _, fault := range []string{"refused", "unlisted", "unpaired"} {
		t.Run(fault, func(t *testing.T) {
			p := newFilePhone(t, fault)
			p.warm(t, "com.example")
			a := p.reads.apps["com.example"]
			if a.retry.Before(a.last.Add(time.Minute)) {
				t.Fatal("short backoff")
			}
			p.warm(t, "com.example")
			if p.opens.Load() != 1 {
				t.Fatal("retried during backoff")
			}
			a.retry = a.retry.Add(-time.Minute)
			p.get(t, "com.example")
			p.reads.opening.Wait()
			if p.opens.Load() != 2 {
				t.Fatal("did not retry")
			}
		})
	}
}

func TestAppFileIdleAndLimit(t *testing.T) {
	p := newFilePhone(t, "")
	for _, id := range []string{"com.a", "com.b", "com.c", "com.d", "com.e"} {
		p.warm(t, id)
	}
	if p.opens.Load() != 4 {
		t.Fatal("connection limit")
	}
	p.reads.mu.Lock()
	p.reads.apps["com.a"].idle.Reset(0)
	p.reads.mu.Unlock()
	p.await(p.closed)
	p.get(t, "com.e")
	p.reads.opening.Wait()
	if p.opens.Load() != 5 {
		t.Fatal("idle socket still counted")
	}
	p.noteInstall("com.e", "team")
	p.await(p.closed)
	p.get(t, "com.e")
	if p.copies.Load() != 12 {
		t.Fatal("reused container after install")
	}
	p.Update(DeviceInfo{UDID: "phone"})
	for range 3 {
		p.await(p.closed)
	}
}

func TestAppFileShutdownDuringOpen(t *testing.T) {
	p := newFilePhone(t, "open stall")
	for range 4 {
		p.get(t, "com.example")
	}
	p.await(p.stalled)
	p.StopAppFiles()
	if p.opens.Load() != 1 {
		t.Fatal("duplicate opens")
	}
}

func TestAppFileConcurrent(t *testing.T) {
	p := newFilePhone(t, "stall")
	p.warm(t, "com.example")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	dst := filepath.Join(t.TempDir(), "f")
	go func() { done <- p.GetAppFile(ctx, "com.example", "Library/state", dst) }()
	p.await(p.stalled)
	p.get(t, "com.example")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	p.await(p.closed)
	if p.copies.Load() != 4 || p.opens.Load() != 1 {
		t.Fatal("unexpected copy or open count")
	}
}
