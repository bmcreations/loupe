package android

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// touchPhone is an adb server with one phone behind it: enough of `input`,
// `log` and `logcat` to run touchInput's scripts, several sockets at once.
type touchPhone struct {
	readCost time.Duration // what any logcat spends finding its start time

	mute        bool              // followers print nothing
	dropMarkers bool              // `log` writes nothing once a touch is sent
	hangUp      bool              // followers die as a touch is sent
	badClock    bool              // `date` prints nothing usable
	reject      func(n int) bool  // whether the dispatcher refuses the nth touch
	closed      chan struct{}     // one value per follower socket closed
	mu          sync.Mutex        // guards what is below
	touches     int               // `input`s run
	reads       int               // one-shot log reads
	follows     int               // followers started
	log         []touchPhoneEntry // the main buffer
	followers   map[net.Conn]bool
}

type touchPhoneEntry struct {
	at   float64
	line string
}

var (
	followScript = regexp.MustCompile(`log -t loupe_touch (\w+); exec logcat -b main -v epoch -T "\$s" `)
	touchScript  = regexp.MustCompile(`; input (tap|swipe) [\d ]+; r=\$\?; log -t loupe_touch (\w+); exit \$r$`)
	plainScript  = regexp.MustCompile(`; input (tap|swipe) [\d ]+; r=\$\?; echo ` + touchLogMarker + `; logcat .* -d .*-T "\$s" `)
	readScript   = regexp.MustCompile(`^logcat -b main -d -v epoch -T '?([\d.]+)'? `)
)

// startTouchPhone serves p and returns a device on it.
func startTouchPhone(t testing.TB, p *touchPhone) *Device {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANDROID_ADB_SERVER_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	t.Setenv("ANDROID_ADB_SERVER_ADDRESS", "")
	t.Setenv("ADB_SERVER_SOCKET", "")
	t.Setenv("ANDROID_SERIAL", "")
	t.Setenv("PATH", t.TempDir())
	p.closed = make(chan struct{}, 16)
	p.followers = map[net.Conn]bool{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				if err := p.serve(c); err != nil {
					t.Errorf("fake phone: %v", err)
				}
			}()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		p.dropFollowers()
		wg.Wait()
	})
	return NewDevice(ADB{Path: "adb"}, DeviceInfo{Serial: "phone", State: "device"}, "", "")
}

func (p *touchPhone) serve(c net.Conn) error {
	r := bufio.NewReader(c)
	var script string
	for script == "" {
		var size [4]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return err
		}
		n, err := strconv.ParseUint(string(size[:]), 16, 16)
		if err != nil {
			return err
		}
		req := make([]byte, n)
		if _, err := io.ReadFull(r, req); err != nil {
			return err
		}
		if _, err := io.WriteString(c, "OKAY"); err != nil {
			return err
		}
		script, _ = strings.CutPrefix(string(req), "shell,v2:")
		if script == string(req) {
			script = ""
		}
	}
	if _, err := io.ReadFull(r, make([]byte, len(closeStdin))); err != nil {
		return err
	}
	switch {
	case followScript.MatchString(script):
		p.follow(c, r, followScript.FindStringSubmatch(script)[1])
		return nil
	case touchScript.MatchString(script):
		clock := p.clock()
		p.touch()
		if p.hangUp {
			p.dropFollowers()
		}
		if !p.dropMarkers {
			p.write("I loupe_touch: " + touchScript.FindStringSubmatch(script)[2])
		}
		if p.badClock {
			clock = "date: bad format"
		}
		return exitShell(c, clock+"\n")
	case plainScript.MatchString(script):
		clock := p.clock()
		p.touch()
		return exitShell(c, touchLogMarker+"\n"+p.read(clock))
	case readScript.MatchString(script):
		return exitShell(c, p.read(readScript.FindStringSubmatch(script)[1]))
	}
	return fmt.Errorf("unexpected script %q", script)
}

func (p *touchPhone) clock() string {
	return fmt.Sprintf("%.3f", float64(time.Now().UnixMilli())/1000)
}

func (p *touchPhone) follow(c net.Conn, r io.Reader, nonce string) {
	time.Sleep(p.readCost)
	p.mu.Lock()
	p.follows++
	if !p.mute {
		// Split mid-line, as a socket may.
		line := "--------- beginning of main\n 1.000  1  1 I loupe_touch: " + nonce + "\n"
		shellPacket(c, line[:40])
		shellPacket(c, line[40:])
		p.followers[c] = true
	}
	p.mu.Unlock()
	io.Copy(io.Discard, r) // until either side closes the socket
	p.mu.Lock()
	delete(p.followers, c)
	p.mu.Unlock()
	p.closed <- struct{}{}
}

func (p *touchPhone) touch() {
	p.mu.Lock()
	p.touches++
	n := p.touches
	p.mu.Unlock()
	if p.reject != nil && p.reject(n) {
		p.write(fmt.Sprintf("E InputDispatcher: Inconsistent event: MotionEvent { action=DOWN }, reason: Injection on 0: refused touch %d", n))
	}
}

// write appends one line to the main buffer and to every follower.
func (p *touchPhone) write(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := float64(time.Now().UnixMilli()) / 1000
	line = fmt.Sprintf("%14.3f  656  787 %s\n", now, line)
	p.log = append(p.log, touchPhoneEntry{now, line})
	for c := range p.followers {
		shellPacket(c, line)
	}
}

func (p *touchPhone) read(since string) string {
	time.Sleep(p.readCost)
	from, _ := strconv.ParseFloat(since, 64)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	var b strings.Builder
	for _, e := range p.log {
		if e.at >= from && strings.Contains(e.line, "InputDispatcher") {
			b.WriteString(e.line)
		}
	}
	return b.String()
}

func (p *touchPhone) dropFollowers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.followers {
		c.Close()
		delete(p.followers, c)
	}
}

func (p *touchPhone) want(t *testing.T, touches, follows, reads int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.touches != touches || p.follows != follows || p.reads != reads {
		t.Errorf("touches, followers, log reads = %d, %d, %d, want %d, %d, %d",
			p.touches, p.follows, p.reads, touches, follows, reads)
	}
}

func shellPacket(w io.Writer, s string) error {
	_, err := w.Write(append(binary.LittleEndian.AppendUint32([]byte{1}, uint32(len(s))), s...))
	return err
}

func exitShell(w io.Writer, out string) error {
	if err := shellPacket(w, out); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\x03\x01\x00\x00\x00\x00")
	return err
}

func setFor[T any](t testing.TB, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

func wantTap(t *testing.T, d *Device, refusal string) {
	t.Helper()
	err := d.Tap(t.Context(), 1, 2)
	if refusal == "" {
		if err != nil {
			t.Errorf("Tap = %v, want nil", err)
		}
		return
	}
	if !errors.Is(err, ErrTouchRejected) || !strings.HasSuffix(err.Error(), ": "+refusal) {
		t.Errorf("Tap = %v, want ErrTouchRejected with %q", err, refusal)
	}
}

// Reading the log for each tap cost the Seeker most of a second a tap, so
// taps share one follower. A refusal belongs to the tap it was logged for,
// not to the next one.
func TestTouchesShareOneLogFollower(t *testing.T) {
	p := &touchPhone{reject: func(n int) bool { return n == 2 }}
	d := startTouchPhone(t, p)
	wantTap(t, d, "")
	wantTap(t, d, "refused touch 2")
	wantTap(t, d, "")
	if err := d.Swipe(t.Context(), 1, 2, 3, 4, 10); err != nil {
		t.Errorf("Swipe = %v", err)
	}
	if err := d.LongPress(t.Context(), 1, 2, 10); err != nil {
		t.Errorf("LongPress = %v", err)
	}
	p.want(t, 5, 1, 0)
}

// A follower that ends under a touch leaves it unchecked. The log is read
// for it, the touch is not repeated, and the next touch gets a new follower.
func TestTouchReadsTheLogWhenTheFollowerEnds(t *testing.T) {
	p := &touchPhone{hangUp: true, reject: func(n int) bool { return n == 1 }}
	d := startTouchPhone(t, p)
	wantTap(t, d, "refused touch 1")
	p.want(t, 1, 1, 1)
	wantTap(t, d, "")
	p.want(t, 2, 2, 2)
}

// A phone whose follower never shows the touch's own line costs one wait.
// After it each tap reads the log itself, as all of them used to.
func TestTouchReadsTheLogWhenItsLineNeverComesBack(t *testing.T) {
	setFor(t, &touchLogWait, 50*time.Millisecond)
	p := &touchPhone{dropMarkers: true, reject: func(n int) bool { return n != 2 }}
	d := startTouchPhone(t, p)
	wantTap(t, d, "refused touch 1")
	<-p.closed
	p.want(t, 1, 1, 1)
	wantTap(t, d, "")
	wantTap(t, d, "refused touch 3")
	p.want(t, 3, 1, 3)
}

func TestTouchReadsTheLogWhenTheFollowerNeverStarts(t *testing.T) {
	setFor(t, &touchLogStart, 50*time.Millisecond)
	setFor(t, &touchLogRetry, 200*time.Millisecond)
	p := &touchPhone{mute: true, reject: func(n int) bool { return n == 1 }}
	d := startTouchPhone(t, p)
	wantTap(t, d, "refused touch 1")
	<-p.closed
	p.want(t, 1, 1, 1)
	// Once the backoff is over a touch tries a follower again.
	time.Sleep(touchLogRetry)
	wantTap(t, d, "")
	p.want(t, 2, 2, 2)
}

// A touch whose log cannot be checked must not read as one that landed.
func TestTouchFailsWhenItsLogCannotBeRead(t *testing.T) {
	p := &touchPhone{hangUp: true, badClock: true}
	d := startTouchPhone(t, p)
	if err := d.Tap(t.Context(), 1, 2); err == nil || errors.Is(err, ErrTouchRejected) {
		t.Errorf("Tap = %v, want an error that is not ErrTouchRejected", err)
	}
	p.want(t, 1, 1, 0)
}

func TestTouchFollowerStopsWhenIdle(t *testing.T) {
	setFor(t, &touchLogIdle, 100*time.Millisecond)
	p := &touchPhone{}
	d := startTouchPhone(t, p)
	wantTap(t, d, "")
	select {
	case <-p.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the follower outlived its idle time")
	}
	wantTap(t, d, "")
	p.want(t, 2, 2, 0)
}

// BenchmarkTap taps a phone where a pass over the log takes 50ms.
func BenchmarkTap(b *testing.B) {
	for _, bc := range []struct {
		name    string
		retryAt time.Time
	}{
		{"follower", time.Time{}},
		{"read per tap", time.Now().Add(time.Hour)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			d := startTouchPhone(b, &touchPhone{readCost: 50 * time.Millisecond})
			d.touches.retryAt = bc.retryAt
			if err := d.Tap(b.Context(), 1, 2); err != nil { // starts the follower
				b.Fatal(err)
			}
			for b.Loop() {
				if err := d.Tap(b.Context(), 1, 2); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
