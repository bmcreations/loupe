package android

import (
	"bytes"
	"context"
	"crypto/rand"
	"log"
	"strings"
	"sync"
	"time"
)

// touchLogTag marks the log lines loupe writes to find its place in the log.
const touchLogTag = "loupe_touch"

// Variables so a test can shorten them.
var (
	// touchLogIdle is how long a follower outlives the last touch.
	touchLogIdle = 2 * time.Minute
	// touchLogStart bounds the wait for a new follower's first line. It is
	// one pass over the log, 0.77s on a phone with a full 16 MiB ring.
	touchLogStart = 3 * time.Second
	// touchLogWait bounds the wait for a touch's own line after it was sent.
	touchLogWait = time.Second
	// touchLogRetry is how long touches read the log themselves after a
	// follower did not work, so a phone that drops the lines pays the waits
	// above once and not on every tap.
	touchLogRetry = time.Minute
)

// touchLog keeps one logcat running on the device between touches, so that
// only the first pays for logd's pass over the buffer.
type touchLog struct {
	mu      sync.Mutex
	cur     *touchFollower
	retryAt time.Time
}

// watch returns a watch on the follower, starting one if needed, or nil when
// the caller has to read the log itself. It returns only once the follower is
// reading live: a tap sent before that would hold the next one back by the
// follower's start.
//
// Only over loupe's own adb socket. The socket closes with this process and
// takes the device's logcat with it; an adb client left behind would not.
func (l *touchLog) watch(ctx context.Context, adb ADB, serial string) *touchWatch {
	if !adb.nativeADB() {
		return nil
	}
	l.mu.Lock()
	if l.cur == nil || l.cur.ended() {
		if time.Now().Before(l.retryAt) {
			l.mu.Unlock()
			return nil
		}
		l.cur = followTouches(adb, serial)
	}
	f := l.cur
	l.mu.Unlock()

	timeout := time.NewTimer(touchLogStart)
	defer timeout.Stop()
	select {
	case <-f.ready:
		return f.watch(l, serial)
	case <-ctx.Done():
		return nil
	case <-f.done:
	case <-timeout.C:
	}
	l.giveUp(f, serial)
	return nil
}

// giveUp stops f and leaves the log to each touch for a while.
func (l *touchLog) giveUp(f *touchFollower, serial string) {
	f.stop()
	log.Printf("%s: following the log for rejected touches failed, so each tap reads it for %s", serial, touchLogRetry)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == f {
		l.cur = nil
		l.retryAt = time.Now().Add(touchLogRetry)
	}
}

// touchFollower is one running logcat. It is the io.Writer its output goes to.
type touchFollower struct {
	stop  context.CancelFunc
	start string        // the nonce it logs before reading
	ready chan struct{} // closed when start comes back
	done  chan struct{} // closed when logcat ends
	idle  *time.Timer

	// Only Write touches these.
	partial []byte // the unfinished last line
	live    bool   // ready is closed

	mu      sync.Mutex
	watches map[string]*touchWatch
}

func followTouches(adb ADB, serial string) *touchFollower {
	ctx, cancel := context.WithCancel(context.Background())
	f := &touchFollower{
		stop:    cancel,
		start:   rand.Text(),
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		idle:    time.AfterFunc(touchLogIdle, cancel),
		watches: map[string]*touchWatch{},
	}
	script := touchStart + `; log -t ` + touchLogTag + ` ` + f.start +
		`; exec logcat -b main -v epoch -T "$s" -s InputDispatcher:E ` + touchLogTag + `:I`
	go func() {
		defer close(f.done)
		defer cancel()
		defer f.idle.Stop()
		_ = adb.shellTo(ctx, serial, script, f)
	}()
	return f
}

func (f *touchFollower) ended() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func (f *touchFollower) watch(l *touchLog, serial string) *touchWatch {
	w := &touchWatch{nonce: rand.Text(), log: l, serial: serial, f: f, seen: make(chan struct{})}
	f.mu.Lock()
	f.watches[w.nonce] = w
	f.mu.Unlock()
	f.idle.Reset(touchLogIdle)
	return w
}

func (f *touchFollower) Write(p []byte) (int, error) {
	f.partial = append(f.partial, p...)
	for {
		line, rest, ok := bytes.Cut(f.partial, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		f.line(string(line))
		f.partial = append(f.partial[:0], rest...)
	}
}

func (f *touchFollower) line(line string) {
	if _, nonce, ok := strings.Cut(line, " "+touchLogTag+": "); ok {
		nonce = strings.TrimSpace(nonce)
		if nonce == f.start && !f.live {
			f.live = true
			close(f.ready)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if w := f.watches[nonce]; w != nil {
			delete(f.watches, nonce)
			close(w.seen)
		}
		return
	}
	if _, ok := touchRejection(line); !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.watches {
		if w.rejection == "" {
			w.rejection = line
		}
	}
}

// touchWatch collects what the follower reads from the moment it is taken
// until its nonce comes back.
type touchWatch struct {
	nonce     string
	log       *touchLog
	serial    string
	f         *touchFollower
	seen      chan struct{} // closed when nonce comes back
	rejection string        // the first refusal; f.mu until seen is closed
}

// wait returns the dispatcher's refusal, or "", once the follower has read
// past the touch. ok is false when it never did and the log is unread.
func (w *touchWatch) wait(ctx context.Context) (rejection string, ok bool) {
	timeout := time.NewTimer(touchLogWait)
	defer timeout.Stop()
	select {
	case <-w.seen:
		return w.rejection, true
	case <-ctx.Done():
	case <-w.f.done: // the phone went away, or logcat did: the next touch starts another
	case <-timeout.C:
		w.log.giveUp(w.f, w.serial)
	}
	return "", false
}

func (w *touchWatch) close() {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	delete(w.f.watches, w.nonce)
}
