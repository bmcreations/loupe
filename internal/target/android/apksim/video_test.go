//go:build !windows

package apksim

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

func newApksimVideoTest(t *testing.T) (*apksimFakes, *Video, StreamConfig) {
	t.Helper()
	f := newApksimFakes(t)
	oldWait := apksimHealthWait
	apksimHealthWait = 200 * time.Millisecond
	t.Cleanup(func() { apksimHealthWait = oldWait })
	dir := t.TempDir()
	p, _ := ProfileByID("phone")
	return f, NewVideo(), StreamConfig{Dir: dir, PackDir: "/packs/1/apksim", Profile: p, Name: "phone"}
}

func (f *apksimFakes) count(name, prefix string) int {
	n := 0
	for _, l := range f.lines(name) {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func drain(t *testing.T, s *VideoStream) int {
	t.Helper()
	n := 0
	timeout := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-s.Frames():
			if !ok {
				return n
			}
			n++
		case <-timeout:
			t.Fatal("Frames never closed")
		}
	}
}

func TestApksimFilesCheck(t *testing.T) {
	f, v, _ := newApksimVideoTest(t)
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	enc, capLib, caps := v.paths()
	if enc != f.enc || capLib != f.capl || !caps["bitrate"] || !caps["resize"] || !caps["snapshot"] {
		t.Errorf("paths = %q %q %v", enc, capLib, caps)
	}
	if v.NoVideo("/p") != "" {
		t.Errorf("NoVideo = %q", v.NoVideo("/p"))
	}

	t.Setenv("LOUPE_APKSIM_FAKE_CHECK", "fail")
	if err := v.CheckFiles(context.Background()); err == nil || !strings.Contains(err.Error(), "no screen capture") {
		t.Fatalf("CheckFiles = %v, want the helper's error line", err)
	}
	if v.NoVideo("/any/pack") == "" {
		t.Error("a failed files check leaves video on")
	}

	t.Setenv("LOUPE_APKSIM_FAKE_CHECK", "")
	t.Setenv("LOUPE_APKSIM_CAPTURE", "")
	old := apksimHelperPath
	apksimHelperPath = func(name, env string) string {
		if name == apksimCaptureName {
			return ""
		}
		return old(name, env)
	}
	t.Cleanup(func() { apksimHelperPath = old })
	if err := v.CheckFiles(context.Background()); err == nil || !strings.Contains(err.Error(), apksimCaptureName) {
		t.Errorf("CheckFiles without a capture library = %v", err)
	}
}

// A helper whose -caps lists no snapshot cannot run the real-frame check, so
// the files check fails and video is off with that reason, not left on with
// the check skipped.
func TestApksimFilesCheckNeedsSnapshot(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_CAPS", "health remove bitrate resize")
	err := v.CheckFiles(context.Background())
	if err == nil || !strings.Contains(err.Error(), `"snapshot"`) {
		t.Fatalf("CheckFiles = %v, want a missing snapshot capability", err)
	}
	if why := v.NoVideo(cfg.PackDir); !strings.Contains(why, `"snapshot"`) {
		t.Errorf("NoVideo = %q, want the missing snapshot capability", why)
	}
	_, err = v.OpenStream(context.Background(), cfg, target.Options{})
	if !errors.Is(err, ErrNoVideo) || !strings.Contains(err.Error(), `"snapshot"`) {
		t.Errorf("Open = %v, want ErrNoVideo naming snapshot", err)
	}
	if n := f.count("enc.log", "stream"); n != 0 {
		t.Errorf("%d stream helpers started without a snapshot-capable helper", n)
	}
}

func TestApksimFilesCheckCutShortIsNotAResult(t *testing.T) {
	_, v, _ := newApksimVideoTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.CheckFiles(ctx); err == nil {
		t.Fatal("CheckFiles on a cancelled context passed")
	}
	if v.NoVideo("/p") != "" || v.FilesErr() != nil {
		t.Errorf("a cancelled check turned video off: %q", v.NoVideo("/p"))
	}
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Errorf("the next check = %v", err)
	}
}

func TestApksimHelperPathOverrideIsAbsolute(t *testing.T) {
	t.Setenv("LOUPE_APKSIM_ENC", "rel/loupe-apksim-enc")
	got := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC")
	if !strings.HasPrefix(got, "/") || !strings.HasSuffix(got, "rel/loupe-apksim-enc") {
		t.Errorf("got %q, want an absolute path", got)
	}
}

func TestApksimOpenWaitsForFrames(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring,no_frames,frames:2400x1080")
	s, err := v.OpenStream(context.Background(), cfg, target.Options{MaxFPS: 30, BitRate: 4000000})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := f.count("enc.log", "health"); n != 3 {
		t.Errorf("%d health calls, want 3", n)
	}
	if !strings.Contains(f.read("enc.log"), "wait=200") {
		t.Errorf("health calls lack -wait: %q", f.read("enc.log"))
	}
	stream := f.lines("enc.log")[3]
	for _, want := range []string{"-ring " + cfg.Dir, "-fps 30", "-keyint 5", "-name phone", "-bitrate 4000000"} {
		if !strings.Contains(stream, want) {
			t.Errorf("stream args %q lack %q", stream, want)
		}
	}
	if err := s.RequestKeyframe(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBitRate(0x01020304); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMaxSize(0x0500); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if got := strings.TrimSpace(f.read("stdin.log")); got != "11"+"8001020304"+"810500" {
		t.Errorf("helper stdin = %s", got)
	}
}

func TestApksimOpenNoFramesWithAppIsNoVideo(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames")
	cfg.Foreground = func() bool { return true }
	if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNoVideo) {
		t.Fatalf("Open = %v, want ErrNoVideo", err)
	}
	if v.NoVideo(cfg.PackDir) == "" {
		t.Error("frames check failure not cached for the pack")
	}
	if v.NoVideo("/packs/2/apksim") != "" {
		t.Error("noVideo leaked to another pack")
	}
	// The cache answers the next open without a health call.
	if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNoVideo) || !strings.Contains(err.Error(), "android CLI 1") {
		t.Errorf("second Open = %v, want ErrNoVideo naming the android CLI version", err)
	}
}

func TestApksimOpenNoFramesWithoutAppKeepsAsking(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames")
	// Check the files first, so the deadline below covers only the health loop.
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	if _, err := v.OpenStream(ctx, cfg, target.Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Open = %v, want the caller's deadline", err)
	}
	if v.NoVideo(cfg.PackDir) != "" {
		t.Error("no_frames with no app in front turned video off")
	}
}

func TestApksimOpenWrongSizeIsNoVideo(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "frames:1080x1920")
	if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNoVideo) {
		t.Fatalf("Open = %v", err)
	}
	if !strings.Contains(v.NoVideo(cfg.PackDir), "1080x1920") {
		t.Errorf("NoVideo = %q", v.NoVideo(cfg.PackDir))
	}
}

func shortLoadBound(t *testing.T) {
	t.Helper()
	old := apksimLoadBound
	apksimLoadBound = 300 * time.Millisecond
	t.Cleanup(func() { apksimLoadBound = old })
}

func TestApksimOpenNoRingAfterEngineUpIsBounded(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	shortLoadBound(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err := v.OpenStream(ctx, cfg, target.Options{})
	if !errors.Is(err, ErrNoVideo) {
		t.Fatalf("Open = %v, want ErrNoVideo at the load bound", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Open took %s, bound is %s", d, apksimLoadBound)
	}
	if !strings.Contains(err.Error(), "android CLI 1") {
		t.Errorf("Open = %v, want the android CLI version", err)
	}
	if !strings.Contains(v.NoVideo(cfg.PackDir), "no ring") {
		t.Errorf("NoVideo = %q", v.NoVideo(cfg.PackDir))
	}
}

// An engine that crashed before it made a ring says nothing about the pack:
// the open ends as not running and video stays on for the next engine.
func TestApksimOpenNoRingAfterEngineExitedIsNotRunning(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	shortLoadBound(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	cfg.EngineAlive = func() bool { return false }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := v.OpenStream(ctx, cfg, target.Options{})
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Open = %v, want ErrNotRunning for an engine that exited", err)
	}
	if why := v.NoVideo(cfg.PackDir); why != "" {
		t.Errorf("an engine that exited turned video off: %q", why)
	}
}

func TestApksimOpenNoRingBeforeEngineUpWaits(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	shortLoadBound(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_ring")
	cfg.EngineUp = func() time.Time { return time.Time{} }
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := v.OpenStream(ctx, cfg, target.Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Open = %v, want the caller's deadline", err)
	}
	if v.NoVideo(cfg.PackDir) != "" {
		t.Errorf("no ring before the engine started turned video off: %q", v.NoVideo(cfg.PackDir))
	}
}

func TestApksimOpenRingGoneAfterSeenIsNotRunning(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	shortLoadBound(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames,no_ring")
	up := time.Now().Add(-time.Hour)
	cfg.EngineUp = func() time.Time { return up }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := v.OpenStream(ctx, cfg, target.Options{})
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Open = %v, want ErrNotRunning for a ring removed after it was seen", err)
	}
	if v.NoVideo(cfg.PackDir) != "" {
		t.Errorf("a stopped engine turned video off: %q", v.NoVideo(cfg.PackDir))
	}
}

func TestApksimOpenStopsOnAFailureCachedMeanwhile(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := v.OpenStream(ctx, cfg, target.Options{})
		done <- err
	}()
	apksimWaitFor(t, func() bool { return f.count("enc.log", "health") >= 2 })
	v.MarkNoVideo(cfg.PackDir, "load check: first frame is 1080x1920")
	select {
	case err := <-done:
		if !errors.Is(err, ErrNoVideo) || !strings.Contains(err.Error(), "1080x1920") {
			t.Errorf("Open = %v, want the cached failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Open kept asking after the pack's video was turned off")
	}
}

func TestApksimOpenProducerGone(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "producer_gone")
	if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Open = %v, want ErrNotRunning", err)
	}
}

// formatRiseConfig starts the engine an hour ago, so the first health call is
// a short poll, and puts an app in the foreground from the second health
// answer on: up when that answer arrives, not when its wait started.
func formatRiseConfig(t *testing.T, f *apksimFakes, cfg StreamConfig) StreamConfig {
	t.Helper()
	up := time.Now().Add(-time.Hour)
	cfg.EngineUp = func() time.Time { return up }
	cfg.Foreground = func() bool { return f.count("enc.log", "health") >= 2 }
	return cfg
}

func TestApksimOpenFormatRiseWithAppIsNoVideo(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames:pid=7:fmt=1,no_frames:pid=7:fmt=4")
	cfg = formatRiseConfig(t, f, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := v.OpenStream(ctx, cfg, target.Options{})
	if !errors.Is(err, ErrNoVideo) {
		t.Fatalf("Open = %v, want ErrNoVideo", err)
	}
	if why := v.NoVideo(cfg.PackDir); !strings.Contains(why, "unsupported format") || !strings.Contains(why, "1 to 4") {
		t.Errorf("NoVideo = %q, want the passed-over format count", why)
	}
	if n := f.count("enc.log", "health"); n != 2 {
		t.Errorf("%d health calls, want 2: the rising answer fails at once", n)
	}
	if !strings.Contains(f.read("enc.log"), "wait=200") {
		t.Errorf("health calls lost the frames wait: %q", f.read("enc.log"))
	}
}

func TestApksimOpenFormatCountWithoutRiseKeepsGoing(t *testing.T) {
	for _, tc := range []struct{ name, health string }{
		{"count not rising", "no_frames:pid=7:fmt=4,no_frames:pid=7:fmt=4,frames:1080x2400"},
		{"smaller textures", "no_frames:pid=7:small=1,no_frames:pid=7:small=9,frames:1080x2400"},
		{"engine restarted", "no_frames:pid=7:fmt=1,no_frames:pid=8:fmt=4,frames:1080x2400"},
		{"ring replaced", "no_frames:pid=7:fmt=1,no_frames:pid=7:fmt=4:replaced=1,frames:1080x2400"},
		{"engine publishing", "no_frames:pid=7:fmt=1,frames:1080x2400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v, cfg := newApksimVideoTest(t)
			t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", tc.health)
			cfg = formatRiseConfig(t, f, cfg)
			s, err := v.OpenStream(context.Background(), cfg, target.Options{})
			if err != nil {
				t.Fatalf("Open = %v; NoVideo = %q", err, v.NoVideo(cfg.PackDir))
			}
			s.Close()
			drain(t, s)
		})
	}
	t.Run("engine stopped", func(t *testing.T) {
		f, v, cfg := newApksimVideoTest(t)
		t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames:pid=7:fmt=1,producer_gone")
		cfg = formatRiseConfig(t, f, cfg)
		if _, err := v.OpenStream(context.Background(), cfg, target.Options{}); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("Open = %v, want ErrNotRunning", err)
		}
		if v.NoVideo(cfg.PackDir) != "" {
			t.Errorf("a stopped engine turned video off: %q", v.NoVideo(cfg.PackDir))
		}
	})
}

func TestApksimOpenFormatRiseWithoutAppKeepsAsking(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames:pid=7:fmt=1,no_frames:pid=7:fmt=4,no_frames:pid=7:fmt=9")
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	if _, err := v.OpenStream(ctx, cfg, target.Options{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Open = %v, want the caller's deadline", err)
	}
	if v.NoVideo(cfg.PackDir) != "" {
		t.Errorf("a format rise with no app up turned video off: %q", v.NoVideo(cfg.PackDir))
	}
}

func TestApksimStreamRestartsOnce(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_STREAM", "exit1,exit1")
	var mu sync.Mutex
	var errLines []string
	cfg.OnError = func(s string) { mu.Lock(); errLines = append(errLines, s); mu.Unlock() }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if n := drain(t, s); n != 4 {
		t.Errorf("%d frames, want 2 from each helper", n)
	}
	if s.Err() == nil || !strings.Contains(s.Err().Error(), "ended twice") {
		t.Errorf("Err = %v", s.Err())
	}
	if n := f.count("enc.log", "stream"); n != 2 {
		t.Errorf("%d helpers, want 2", n)
	}
}

// takeFrames reads n frames from s.
func takeFrames(t *testing.T, s *VideoStream, n int) []target.Frame {
	t.Helper()
	var got []target.Frame
	for i := 0; i < n; i++ {
		select {
		case fr, ok := <-s.Frames():
			if !ok {
				t.Fatalf("Frames closed after %d frames: %v", i, s.Err())
			}
			got = append(got, fr)
		case <-time.After(5 * time.Second):
			t.Fatalf("frame %d never came", i)
		}
	}
	return got
}

// Each fake helper sends a parameter set at PTS 0, then key frames at 0 and
// 1 ms. The replacement helper's clock starts at zero again, inside the same
// stream: its media times must carry on past the first helper's, by at least
// the wall time between the two, with the flags untouched.
func TestApksimStreamRestartKeepsGoing(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_STREAM", "config-exit1,config-wait")
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := takeFrames(t, s, 6)
	apksimWaitFor(t, func() bool { return f.count("enc.log", "stream") == 2 })
	if s.Err() != nil {
		t.Errorf("Err = %v after one restart", s.Err())
	}
	_ = s.Close()
	drain(t, s)

	for i, fr := range got {
		wantConfig := i%3 == 0
		if fr.Config != wantConfig || fr.Key == wantConfig {
			t.Errorf("frame %d: config %v key %v, want config %v key %v", i, fr.Config, fr.Key, wantConfig, !wantConfig)
		}
	}
	var last target.Frame
	for i, fr := range got {
		if fr.Config {
			continue
		}
		if last.Data != nil && fr.PTS <= last.PTS {
			t.Errorf("frame %d: media PTS %s after %s", i, fr.PTS, last.PTS)
		}
		last = fr
	}
	if got[1].PTS != 0 || got[2].PTS != time.Millisecond {
		t.Errorf("first helper's PTS = %s, %s; want 0, 1ms unchanged", got[1].PTS, got[2].PTS)
	}
	jump, wall := got[4].PTS-got[2].PTS, got[4].Captured.Sub(got[2].Captured)
	if jump < wall || jump < time.Millisecond {
		t.Errorf("PTS moved %s across the restart, wall clock %s", jump, wall)
	}
	if d := got[5].PTS - got[4].PTS; d != time.Millisecond {
		t.Errorf("second helper's frames are %s apart, want its own 1ms", d)
	}
	if got[3].PTS < got[2].PTS {
		t.Errorf("replacement parameter set at %s, before the last frame at %s", got[3].PTS, got[2].PTS)
	}
}

// Without a restart the helper's timestamps pass through as they are.
func TestApksimStreamPTSPassesThrough(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_STREAM", "config-wait")
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := takeFrames(t, s, 3)
	_ = s.Close()
	drain(t, s)
	want := []struct {
		pts         time.Duration
		key, config bool
	}{{0, false, true}, {0, true, false}, {time.Millisecond, true, false}}
	for i, w := range want {
		if got[i].PTS != w.pts || got[i].Key != w.key || got[i].Config != w.config {
			t.Errorf("frame %d = PTS %s key %v config %v, want %s %v %v", i, got[i].PTS, got[i].Key, got[i].Config, w.pts, w.key, w.config)
		}
	}
}

func TestApksimStreamDoesNotRestartWhenEngineGone(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_STREAM", "exit6,wait")
	var mu sync.Mutex
	var errLines []string
	cfg.OnError = func(s string) { mu.Lock(); errLines = append(errLines, s); mu.Unlock() }
	s, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	drain(t, s)
	if !errors.Is(s.Err(), ErrNotRunning) {
		t.Errorf("Err = %v, want ErrNotRunning", s.Err())
	}
	if n := f.count("enc.log", "stream"); n != 1 {
		t.Errorf("%d helpers, want no restart", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errLines) != 1 || !strings.Contains(errLines[0], "producer is gone") {
		t.Errorf("OnError lines = %q", errLines)
	}
}

func TestApksimHelperExitBeforeHeaderDoesNotHang(t *testing.T) {
	_, v, cfg := newApksimVideoTest(t)
	t.Setenv("LOUPE_APKSIM_FAKE_STREAM", "noheader")
	var got string
	cfg.OnError = func(s string) { got = s }
	start := time.Now()
	_, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if err == nil || !strings.Contains(err.Error(), "encoder failed to start") {
		t.Fatalf("Open = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Open took %s", d)
	}
	if !strings.Contains(got, "encoder failed to start") {
		t.Errorf("OnError = %q", got)
	}
}

func TestApksimLoadCheck(t *testing.T) {
	old := apksimLoadBound
	apksimLoadBound = 300 * time.Millisecond
	t.Cleanup(func() { apksimLoadBound = old })
	p, _ := ProfileByID("phone")
	for _, tc := range []struct {
		health  string
		noVideo string // a substring, "" for video still on
		frame   bool   // loadCheck reports a first frame of the right size
		dead    bool   // the engine no longer runs when the bound passes
	}{
		{"frames:1080x2400", "", true, false},
		{"frames:1080x1920", "1080x1920", false, false},
		// An empty ring is a pass for the load check; the size check still
		// waits for the first frame, however late it comes.
		{"no_frames", "", false, false},
		{"no_frames,no_frames,frames:1080x2400", "", true, false},
		{"no_frames,no_frames,frames:1080x1920", "1080x1920", false, false},
		{"producer_gone", "", false, false},
		{"no_ring,no_ring,frames:1080x2400", "", true, false},
		{"no_ring", "no ring", false, false},
		{"bad_dir", "not 0700", false, false},
		// A ring that goes away after it was seen means the engine stopped;
		// that is the run's business, not the pack's.
		{"no_frames,no_ring", "", false, false},
		{"no_frames,bad_ring", "", false, false},
		// An engine that exited before it made a ring, as an app that
		// crashes at launch takes its engine down, says nothing about the
		// pack: video stays on for the next engine. A bad directory is the
		// host's either way.
		{"no_ring", "", false, true},
		{"bad_ring", "", false, true},
		{"bad_dir", "not 0700", false, true},
	} {
		name := tc.health
		if tc.dead {
			name += "/dead"
		}
		t.Run(name, func(t *testing.T) {
			_, v, _ := newApksimVideoTest(t)
			if err := v.CheckFiles(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", tc.health)
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			frame := v.loadCheck(ctx, t.TempDir(), "/pack", p, time.Now(), func() bool { return !tc.dead })
			got := v.NoVideo("/pack")
			if tc.noVideo == "" && got != "" || tc.noVideo != "" && !strings.Contains(got, tc.noVideo) {
				t.Errorf("NoVideo = %q, want %q", got, tc.noVideo)
			}
			if frame != tc.frame {
				t.Errorf("loadCheck = %v, want %v", frame, tc.frame)
			}
		})
	}
}

// shotOf is an engine screenshot that answers with fakePNG(spec). spec may be
// a comma list, one per call, the last repeated.
func shotOf(spec string) func(context.Context) ([]byte, error) {
	shot, _ := countedShot(spec)
	return shot
}

// countedShot is shotOf that also reports how many times it was called.
func countedShot(spec string) (func(context.Context) ([]byte, error), func() int) {
	specs := strings.Split(spec, ",")
	var mu sync.Mutex
	n := 0
	shot := func(context.Context) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		s := specs[min(n, len(specs)-1)]
		n++
		return fakePNG(s), nil
	}
	calls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
	return shot, calls
}

// captureLog sends the log package's output to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	b := &lockedBuffer{}
	old, flags := log.Writer(), log.Flags()
	log.SetOutput(b)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(flags) })
	return b
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The screen in these cases is black with a top band of 10 rows (5% of
// 100x200) that changes colour between screenshots, as an animation or an
// fps counter does.
const (
	movingScreen = "100x200:000000:10:ffffff,100x200:000000:10:ff0000,100x200:000000:10:ffffff"
	stillScreen  = "100x200:000000"
)

// The check passes only on a compare where at least 99% of pixels have the
// same RGB, in up to three tries. Three compares that all miss turn video off
// however much the screen moved between screenshots or changed size.
func TestApksimRealFrameCheckMotionIsNoExcuse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot string // LOUPE_APKSIM_FAKE_SNAPSHOT
		shot     string
		noVideo  string // a substring, "" for video still on
		verified bool
		logged   string // a substring of the log, "" for none wanted
	}{
		// Every try misses by the 5% band, which moved.
		{"moving screen", stillScreen, movingScreen, "5.0% of pixels differ", false, ""},
		// A solid green ring against full-screen black, white, black: every
		// pixel moved, and every compare misses by 100%.
		{"wrong picture, every pixel moving", "100x200:00ff00", "100x200:000000,100x200:ffffff,100x200:000000", "100.0% of pixels differ", false, ""},
		{"broken while moving", "100x200:00ff00", movingScreen, "differ", false, ""},
		{"differs beyond the moving band", "100x200:000000:20:ffffff", movingScreen, "differ", false, ""},
		{"still corruption", "100x200:000000:10:ffffff", stillScreen, "differ", false, ""},
		{"other size while moving", "100x150:000000", movingScreen, "100x150", false, ""},
		{"match after motion", "100x200:000000,100x200:000000,100x200:000000:10:ffffff", movingScreen, "", true, "passed for pack /packs/1/apksim on attempt 3"},
		// The screen rotates after the first screenshot, then animates at the
		// new size, and the ring never matches.
		{"screen resized, then moving", "100x150:000000", "100x200:000000,100x150:ffffff,100x150:ff0000", "differ", false, ""},
		// A resize between screenshots excuses no same-size miss.
		{"screen resized, then wrong", "100x150:00ff00", "100x200:000000,100x150:000000,100x150:000000", "differ", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v, cfg := newApksimVideoTest(t)
			logs := captureLog(t)
			t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", tc.snapshot)
			if err := v.CheckFiles(context.Background()); err != nil {
				t.Fatal(err)
			}
			shot, calls := countedShot(tc.shot)
			v.realFrameCheck(context.Background(), cfg.Dir, cfg.PackDir, shot)
			got := v.NoVideo(cfg.PackDir)
			if tc.noVideo == "" && got != "" || tc.noVideo != "" && !strings.Contains(got, tc.noVideo) {
				t.Errorf("NoVideo = %q, want %q", got, tc.noVideo)
			}
			if n := f.count("enc.log", "snapshot"); n != 3 {
				t.Errorf("%d snapshots, want 3", n)
			}
			if n := calls(); n != 3 {
				t.Errorf("%d screenshots, want 3", n)
			}
			v.mu.Lock()
			verified := v.verified[cfg.PackDir]
			v.mu.Unlock()
			if verified != tc.verified {
				t.Errorf("verified = %v, want %v", verified, tc.verified)
			}
			if tc.logged != "" && !strings.Contains(logs.String(), tc.logged) {
				t.Errorf("log %q does not say %q", logs.String(), tc.logged)
			}
			if !tc.verified && strings.Contains(logs.String(), "passed") {
				t.Errorf("log %q reports a pass without a match", logs.String())
			}
			if strings.Contains(logs.String(), "decided nothing") {
				t.Errorf("log %q: three compares decided nothing", logs.String())
			}
		})
	}
}

// A try that could not get or read a picture decides nothing, so a check with
// one leaves the pack unverified and video on, and the next first frame
// compares again; a match then verifies it.
func TestApksimRealFrameCheckInconclusiveIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot string // the first check's three tries
	}{
		{"no frame on any try", "exit4,exit4,exit4"},
		{"misses around an unreadable try", "100x200:00ff00,exit4,100x200:00ff00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v, cfg := newApksimVideoTest(t)
			logs := captureLog(t)
			t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", tc.snapshot+","+stillScreen)
			if err := v.CheckFiles(context.Background()); err != nil {
				t.Fatal(err)
			}
			v.realFrameCheck(context.Background(), cfg.Dir, cfg.PackDir, shotOf(stillScreen))
			if got := v.NoVideo(cfg.PackDir); got != "" {
				t.Fatalf("NoVideo = %q after an unreadable try", got)
			}
			v.realFrameCheck(context.Background(), cfg.Dir, cfg.PackDir, shotOf(stillScreen))
			if n := f.count("enc.log", "snapshot"); n != 4 {
				t.Errorf("%d snapshots, want 3 then 1", n)
			}
			v.mu.Lock()
			verified := v.verified[cfg.PackDir]
			v.mu.Unlock()
			if !verified {
				t.Error("a match on the second check did not verify the pack")
			}
			if !strings.Contains(logs.String(), "passed for pack /packs/1/apksim on attempt 1") {
				t.Errorf("log %q has no pass on attempt 1", logs.String())
			}
		})
	}
}

func TestApksimRealFrameCheck(t *testing.T) {
	for _, tc := range []struct {
		name      string
		snapshot  string // LOUPE_APKSIM_FAKE_SNAPSHOT
		shot      string
		noVideo   string // a substring, "" for video still on
		snapshots int    // -snapshot calls in the check
		verified  bool   // a second check skips the compare
	}{
		{"same picture", "100x200:000000:20:ffffff", "100x200:000000:20:ffffff", "", 1, true},
		{"under 1% differs", "100x200:000000:1:ffffff", "100x200:000000", "", 1, true},
		{"over 1% differs", "100x200:000000:5:ffffff", "100x200:000000", "differ", 3, false},
		{"wrong picture", "100x200:000000", "100x200:ff0000", "differ", 3, false},
		{"other size", "100x200:000000", "100x150:000000", "100x150", 3, false},
		{"screen changed once", "100x200:ffffff,100x200:000000", "100x200:000000", "", 2, true},
		{"no frame to compare", "exit4", "100x200:000000", "", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v, cfg := newApksimVideoTest(t)
			t.Setenv("LOUPE_APKSIM_FAKE_SNAPSHOT", tc.snapshot)
			if err := v.CheckFiles(context.Background()); err != nil {
				t.Fatal(err)
			}
			v.realFrameCheck(context.Background(), cfg.Dir, cfg.PackDir, shotOf(tc.shot))
			got := v.NoVideo(cfg.PackDir)
			if tc.noVideo == "" && got != "" || tc.noVideo != "" && !strings.Contains(got, tc.noVideo) {
				t.Errorf("NoVideo = %q, want %q", got, tc.noVideo)
			}
			if n := f.count("enc.log", "snapshot"); n != tc.snapshots {
				t.Errorf("%d snapshots, want %d", n, tc.snapshots)
			}
			if tc.noVideo != "" {
				return
			}
			before := f.count("enc.log", "snapshot")
			v.realFrameCheck(context.Background(), cfg.Dir, cfg.PackDir, shotOf(tc.shot))
			again := f.count("enc.log", "snapshot") > before
			if tc.verified && again {
				t.Error("a verified pack was compared again")
			}
			if !tc.verified && tc.snapshots > 0 && !again {
				t.Error("an unverified pack was not compared again")
			}
		})
	}
}

func TestApksimOpenStopsWhenBeforeStartTurnsVideoOff(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	cfg.BeforeStart = func(context.Context) { v.MarkNoVideo(cfg.PackDir, "real frame check: pictures differ") }
	_, err := v.OpenStream(context.Background(), cfg, target.Options{})
	if !errors.Is(err, ErrNoVideo) || !strings.Contains(err.Error(), "pictures differ") {
		t.Fatalf("Open = %v, want the real frame check's failure", err)
	}
	if n := f.count("enc.log", "stream"); n != 0 {
		t.Errorf("%d stream helpers started after the check failed", n)
	}
}

func TestApksimRemoveRing(t *testing.T) {
	f, v, cfg := newApksimVideoTest(t)
	if err := v.RemoveRing(context.Background(), cfg.Dir); err != nil {
		t.Fatal(err)
	}
	// Without a files check, RemoveRing does nothing: no encoder is known.
	if f.count("enc.log", "remove") != 0 {
		t.Error("RemoveRing ran before a files check")
	}
	if err := v.CheckFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveRing(context.Background(), cfg.Dir); err != nil {
		t.Fatal(err)
	}
	if got := f.lines("enc.log"); len(got) != 1 || got[0] != "remove "+cfg.Dir {
		t.Errorf("enc.log = %q", got)
	}
	_ = os.Remove(cfg.Dir)
}

// isolateApksimLookup points the user config dir at a temp dir and runs from
// another, so what this Mac has in Application Support or a checkout's
// .build cannot decide the result. It returns the config dir's loupe/bin.
func isolateApksimLookup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))
	t.Setenv("LOUPE_APKSIM_ENC", "")
	t.Chdir(t.TempDir())
	bin := apksimConfigBin()
	if bin == "" || !strings.HasPrefix(bin, home) {
		t.Fatalf("apksimConfigBin = %q, want a dir under %s", bin, home)
	}
	return bin
}

func writeApksimFake(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestApksimHelperPathFindsTheConfigBin is the step that lets a brew or dev
// loupe use Loupe.app's helpers: nothing beside the test binary, nothing in
// .build, the file in loupe/bin under the user config dir.
func TestApksimHelperPathFindsTheConfigBin(t *testing.T) {
	bin := isolateApksimLookup(t)
	want := filepath.Join(bin, apksimEncName)
	writeApksimFake(t, want)
	if got := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestApksimHelperPathConfigBinBeatsBuild pins the order: the config dir's
// copy is tried before a checkout's .build.
func TestApksimHelperPathConfigBinBeatsBuild(t *testing.T) {
	bin := isolateApksimLookup(t)
	want := filepath.Join(bin, apksimEncName)
	writeApksimFake(t, want)
	writeApksimFake(t, filepath.Join(".build", apksimEncName))
	if got := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC"); got != want {
		t.Fatalf("got %q, want the config bin's %q", got, want)
	}
}

// TestApksimHelperPathEnvBeatsConfigBin keeps the override first.
func TestApksimHelperPathEnvBeatsConfigBin(t *testing.T) {
	bin := isolateApksimLookup(t)
	writeApksimFake(t, filepath.Join(bin, apksimEncName))
	override := filepath.Join(t.TempDir(), "enc")
	t.Setenv("LOUPE_APKSIM_ENC", override)
	if got := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC"); got != override {
		t.Fatalf("got %q, want the override %q", got, override)
	}
}

// TestApksimHelperPathFallsBackToBuild keeps a checkout working with an
// empty config bin.
func TestApksimHelperPathFallsBackToBuild(t *testing.T) {
	isolateApksimLookup(t)
	writeApksimFake(t, filepath.Join(".build", apksimEncName))
	got := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC")
	if !filepath.IsAbs(got) || !strings.HasSuffix(got, filepath.Join(".build", apksimEncName)) {
		t.Fatalf("got %q, want the absolute .build path", got)
	}
}

// TestApksimNotFoundNamesTheConfigBin keeps the error a user reads in step
// with the lookup.
func TestApksimNotFoundNamesTheConfigBin(t *testing.T) {
	_, err := checkApksimFiles(context.Background(), "", "")
	if err == nil || !strings.Contains(err.Error(), "loupe/bin in the user config dir") {
		t.Fatalf("err = %v, want it to name loupe/bin", err)
	}
}
