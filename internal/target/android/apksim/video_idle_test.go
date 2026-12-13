//go:build !windows

package apksim

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const apksimIdleCaps = "health remove bitrate resize snapshot idle"

// A simulator booted with no app has no engine and so no ring. Open used to
// ask -health until its caller gave up; with the idle helper it returns at
// once on a black picture, and the stream moves to the engine's frames, in
// the same helper, once the ring holds one.
func TestApksimOpenIdleBeforeEngine(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring,no_ring,no_ring,no_ring,frames:1080x2400")
	var engineAt atomic.Pointer[time.Time]
	cfg.EngineUp = func() time.Time {
		if p := engineAt.Load(); p != nil {
			return *p
		}
		return time.Time{}
	}
	var beforeAttach atomic.Int32
	cfg.BeforeAttach = func(_ context.Context, attach func()) {
		if f.count("enc.log", "attach") != 0 {
			t.Error("BeforeAttach ran after 0x82")
		}
		beforeAttach.Add(1)
		attach()
	}
	cfg.BeforeStart = func(context.Context) { t.Error("BeforeStart ran on an idle open") }

	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// One -health call that does not wait and one helper start; the bound
	// leaves room for the fakes being re-runs of this test binary.
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Open took %s with no ring", took)
	}
	if got := f.lines("enc.log"); got[0] != "health no_ring wait=" {
		t.Errorf("first call = %q, want a -health that does not wait", got[0])
	}
	if m := s.Meta(); m.Width != 1080 || m.Height != 2400 {
		t.Errorf("Meta = %dx%d, want the profile's 1080x2400", m.Width, m.Height)
	}
	if got := f.lines("enc.log"); len(got) < 2 || !strings.Contains(strings.Join(got, "\n"), "-idle 1080x2400") {
		t.Errorf("enc.log = %q, want a stream helper started with -idle 1080x2400", got)
	}
	if s.holdsRing() {
		t.Error("an idle stream holds the ring before it attaches")
	}
	// The engine comes up with the first app; the ring holds a frame soon after.
	now := time.Now()
	engineAt.Store(&now)

	frames := takeFrames(t, s, 4) // two idle, two after attach
	for i, fr := range frames {
		if !fr.Key {
			t.Errorf("frame %d is not a keyframe", i)
		}
	}
	if n := f.count("enc.log", "attach"); n != 1 {
		t.Errorf("attach logged %d times, want 1", n)
	}
	if n := f.count("enc.log", "stream "); n != 1 {
		t.Errorf("%d stream helpers started, want 1", n)
	}
	if beforeAttach.Load() != 1 {
		t.Errorf("BeforeAttach ran %d times, want 1", beforeAttach.Load())
	}
	if !s.holdsRing() {
		t.Error("an attached stream does not hold the ring")
	}
	if why := v.NoVideo(cfg.PackDir); why != "" {
		t.Errorf("NoVideo = %q after an idle start", why)
	}
	if err := s.Err(); err != nil {
		t.Errorf("Err = %v", err)
	}
}

// Idle with no engine is not a failure, however long it lasts: the stream
// stays open and video stays on for the pack.
func TestApksimOpenIdleKeepsVideoOn(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	cfg.EngineUp = func() time.Time { return time.Time{} }
	cfg.Foreground = func() bool { return false }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	takeFrames(t, s, 2)
	time.Sleep(time.Second)
	if why := v.NoVideo(cfg.PackDir); why != "" {
		t.Errorf("NoVideo = %q while idle", why)
	}
	if n := f.count("enc.log", "attach"); n != 0 {
		t.Errorf("attached %d times with no ring", n)
	}
	if n := f.count("enc.log", "health "); n < 3 {
		t.Errorf("%d health calls in a second idle, want it still asking", n)
	}
	s.Close()
	drain(t, s)
	if err := s.Err(); err != nil {
		t.Errorf("Err after Close = %v", err)
	}
	asked := f.count("enc.log", "health ")
	time.Sleep(300 * time.Millisecond)
	if n := f.count("enc.log", "health "); n != asked {
		t.Errorf("health asked %d more times after Close", n-asked)
	}
}

// The pack check still runs behind an idle stream: an engine that runs with
// an app in the foreground but publishes no frame ends the stream with
// ErrNoVideo and turns video off for the pack, as Open would have.
func TestApksimOpenIdleEngineWithoutFramesFails(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames")
	up := time.Now()
	cfg.EngineUp = func() time.Time { return up }
	cfg.Foreground = func() bool { return true }
	cfg.BeforeAttach = func(context.Context, func()) { t.Error("BeforeAttach ran with no frame") }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if err := s.Err(); !errors.Is(err, ErrNoVideo) {
		t.Fatalf("Err = %v, want ErrNoVideo", err)
	}
	if why := v.NoVideo(cfg.PackDir); !strings.Contains(why, "with an app in the foreground") {
		t.Errorf("NoVideo = %q", why)
	}
	if n := f.count("enc.log", "attach"); n != 0 {
		t.Errorf("attached %d times with no frame", n)
	}
	// The next open fails at once from the cache.
	if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNoVideo) {
		t.Errorf("reopen: %v, want ErrNoVideo", err)
	}
}

// No ring past the load bound after the engine came up fails the same way.
func TestApksimOpenIdleNoRingAfterEngineFails(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	shortLoadBound(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	up := time.Now()
	cfg.EngineUp = func() time.Time { return up }
	// Open fails itself when its first look comes after the bound, and the
	// stream fails when a later one does; either is the same failure.
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err == nil {
		drain(t, s)
		err = s.Err()
	}
	if !errors.Is(err, ErrNoVideo) {
		t.Fatalf("err = %v, want ErrNoVideo", err)
	}
	if why := v.NoVideo(cfg.PackDir); !strings.Contains(why, "load check") {
		t.Errorf("NoVideo = %q", why)
	}
}

// A ring that already holds a frame opens as before: no -idle, and
// BeforeStart, not BeforeAttach, runs the real-frame check.
func TestApksimOpenIdleCapWithFrameOpensLive(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	var before atomic.Int32
	cfg.BeforeStart = func(context.Context) { before.Add(1) }
	cfg.BeforeAttach = func(context.Context, func()) { t.Error("BeforeAttach ran on a live open") }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	takeFrames(t, s, 2)
	if strings.Contains(strings.Join(f.lines("enc.log"), "\n"), "-idle") {
		t.Errorf("enc.log = %q, want no -idle", f.lines("enc.log"))
	}
	if before.Load() != 1 {
		t.Errorf("BeforeStart ran %d times", before.Load())
	}
}

// A helper that ends after the stream attached starts again on the ring, not
// on black.
func TestApksimOpenIdleRestartAfterAttachIsLive(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring,frames:1080x2400")
	cfg.EngineUp = func() time.Time { return time.Time{} }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	takeFrames(t, s, 4)
	s.inMu.Lock()
	h := s.helper
	s.inMu.Unlock()
	_ = h.stdin.Close() // the fake exits 0 on EOF; pump starts another
	takeFrames(t, s, 2)
	var streams []string
	for _, l := range f.lines("enc.log") {
		if strings.HasPrefix(l, "stream ") {
			streams = append(streams, l)
		}
	}
	if len(streams) != 2 || !strings.Contains(streams[0], "-idle") || strings.Contains(streams[1], "-idle") {
		t.Errorf("stream helpers = %q, want one -idle then one without", streams)
	}
}
