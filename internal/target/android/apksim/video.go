package apksim

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/scrcpy"
	"github.com/bmcreations/loupe/internal/target"
)

const apksimEncName = "loupe-apksim-enc"

// apksimHelperPath finds a helper file: the environment override, then
// beside the running loupe (Loupe.app bundles them in Contents/Helpers), then
// loupe's bin in the user config dir (apksimConfigBin, where Loupe.app links
// its copies so a brew or dev loupe finds them too), then a checkout's
// .build. It returns an absolute path, or "". A var so tests can point it at
// fakes.
var apksimHelperPath = func(name, env string) string {
	if p := os.Getenv(env); p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), name))
	}
	if bin := apksimConfigBin(); bin != "" {
		candidates = append(candidates, filepath.Join(bin, name))
	}
	candidates = append(candidates, filepath.Join(".build", name))
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}

// apksimConfigBin is <user config dir>/loupe/bin, the directory loupe
// already keeps downloaded tools in, or "" when there is no config dir.
func apksimConfigBin() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "loupe", "bin")
}

// apksimLookupOrder is the lookup order a not-found error names.
const apksimLookupOrder = "beside loupe, loupe/bin in the user config dir, or .build"

// The encoder's exit codes.
const (
	apksimExitNoFrames     = 3
	apksimExitNoRing       = 4
	apksimExitProducerGone = 6
)

// apksimLoadBound is how long after the listening line the ring must exist
// for the load check to pass.
var apksimLoadBound = 5 * time.Second

// apksimHealthWait is the -wait a stream's health call passes: the call
// returns at once on a frame.
var apksimHealthWait = 10 * time.Second

// apksimHelperStartBudget bounds the wait for the stream helper's header.
var apksimHelperStartBudget = 15 * time.Second

// ErrNoVideo is wrapped when video is off for a simulator: the helper
// files failed their check, or a check failed for the pack in use.
var ErrNoVideo = errors.New("apksim video is unavailable")

// ErrNotRunning is wrapped when the engine behind a ring is gone.
var ErrNotRunning = errors.New("apksim simulator is not running")

// Health is one line of `loupe-apksim-enc -health`.
type Health struct {
	OK              bool   `json:"ok"`
	State           string `json:"state"`
	Ring            string `json:"ring"`
	ProducerPID     int    `json:"producer_pid"`
	ProducerAlive   bool   `json:"producer_alive"`
	Frames          uint64 `json:"frames"`
	LastFrameAgeMS  int64  `json:"last_frame_age_ms"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	TexturesCreated uint64 `json:"textures_created"`
	IgnoredFormat   uint64 `json:"ignored_format"`
	IgnoredSmall    uint64 `json:"ignored_small"`
	PartialUpdates  uint64 `json:"partial_updates"`
	RingsReplaced   uint64 `json:"rings_replaced"`
	RingAgeMS       int64  `json:"ring_age_ms"`
	Error           string `json:"error"`
}

// Video holds what every simulator's video shares: where the two helper
// files are, the result of the files check, and the noVideo result cached per
// pack path. One per loupe.
type Video struct {
	mu       sync.Mutex
	checked  bool
	encPath  string
	capPath  string
	filesErr error
	caps     map[string]bool
	noVideo  map[string]string // pack path → why
	verified map[string]bool   // packs whose picture matched a screenshot
}

// NewVideo returns video state with no check run yet.
func NewVideo() *Video {
	return &Video{noVideo: map[string]string{}, verified: map[string]bool{}}
}

// CheckFiles runs the files check: both files exist, `-caps` lists health,
// remove and snapshot, and `-check` exits 0. Run at loupe start and when the setting turns on; a
// failure is noVideo on every row. It returns the check's error.
func (v *Video) CheckFiles(ctx context.Context) error {
	enc := apksimHelperPath(apksimEncName, "LOUPE_APKSIM_ENC")
	capLib := apksimHelperPath(apksimCaptureName, "LOUPE_APKSIM_CAPTURE")
	caps, err := checkApksimFiles(ctx, enc, capLib)
	if err != nil && ctx.Err() != nil {
		// The caller gave up, which says nothing about the files: check again
		// next time instead of turning video off.
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.checked = true
	v.encPath, v.capPath, v.caps, v.filesErr = enc, capLib, caps, err
	if err != nil {
		log.Printf("apksim: video files check failed: %v", err)
	}
	return err
}

func checkApksimFiles(ctx context.Context, enc, capLib string) (map[string]bool, error) {
	if enc == "" {
		return nil, fmt.Errorf("%s not found (LOUPE_APKSIM_ENC, %s)", apksimEncName, apksimLookupOrder)
	}
	if capLib == "" {
		return nil, fmt.Errorf("%s not found (LOUPE_APKSIM_CAPTURE, %s)", apksimCaptureName, apksimLookupOrder)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, enc, "-caps").Output()
	if err != nil {
		return nil, fmt.Errorf("%s -caps: %w", enc, err)
	}
	caps := map[string]bool{}
	for _, c := range strings.Fields(string(out)) {
		caps[c] = true
	}
	for _, need := range []string{"health", "remove", "snapshot"} {
		if !caps[need] {
			return nil, fmt.Errorf("%s -caps lists no %q: %q", enc, need, strings.TrimSpace(string(out)))
		}
	}
	kctx, kcancel := context.WithTimeout(ctx, 20*time.Second)
	defer kcancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(kctx, enc, "-check")
	cmd.Stderr = &stderr
	if out, err := cmd.Output(); err != nil {
		return nil, fmt.Errorf("%s -check: %w: %s%s", enc, err, strings.TrimSpace(string(out)), encErrorSuffix(stderr.Bytes()))
	}
	return caps, nil
}

func (v *Video) ensureChecked(ctx context.Context) {
	v.mu.Lock()
	checked := v.checked
	v.mu.Unlock()
	if !checked {
		_ = v.CheckFiles(ctx)
	}
}

// FilesErr is the last files check's error, nil when it passed or has not
// run.
func (v *Video) FilesErr() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.filesErr
}

// NoVideo reports why video is off for a simulator on packDir, or "" when it
// is on. It covers both the files check and the per-pack checks.
func (v *Video) NoVideo(packDir string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.filesErr != nil {
		return v.filesErr.Error()
	}
	return v.noVideo[packDir]
}

// MarkNoVideo turns video off for packDir. L4 calls it when a check it runs
// fails; the runtime calls it for the load, frames and size checks.
func (v *Video) MarkNoVideo(packDir, why string) {
	if packDir == "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.noVideo[packDir]; !ok {
		log.Printf("apksim: video off for pack %s: %s", packDir, why)
		v.noVideo[packDir] = why
	}
}

// paths returns the encoder and capture library, empty when the files check
// failed.
func (v *Video) paths() (enc, capLib string, caps map[string]bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.filesErr != nil {
		return "", "", nil
	}
	return v.encPath, v.capPath, v.caps
}

// Health runs `-health -ring dir`, with -wait when wait > 0. The helper prints
// its JSON line on every exit it has a state for, so a non-zero exit with a
// line is not an error.
func (v *Video) Health(ctx context.Context, dir string, wait time.Duration) (Health, error) {
	enc, _, _ := v.paths()
	if enc == "" {
		return Health{}, fmt.Errorf("%w: %v", ErrNoVideo, v.FilesErr())
	}
	return apksimHealth(ctx, enc, dir, wait)
}

func apksimHealth(ctx context.Context, enc, dir string, wait time.Duration) (Health, error) {
	args := []string{"-health", "-ring", dir}
	if wait > 0 {
		args = append(args, "-wait", strconv.FormatInt(wait.Milliseconds(), 10))
	}
	cctx, cancel := context.WithTimeout(ctx, wait+5*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, enc, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var h Health
	line := strings.TrimSpace(stdout.String())
	if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	if line == "" || json.Unmarshal([]byte(line), &h) != nil || h.State == "" {
		if ctx.Err() != nil {
			return Health{}, ctx.Err()
		}
		return Health{}, fmt.Errorf("%s -health: %v: %q%s", enc, runErr, line, encErrorSuffix(stderr.Bytes()))
	}
	return h, nil
}

// RemoveRing unlinks the ring for instance directory dir. A ring that is not
// there is not an error. Without an encoder there is nothing that could have
// made one.
func (v *Video) RemoveRing(ctx context.Context, dir string) error {
	enc, _, _ := v.paths()
	if enc == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, enc, "-remove", "-ring", dir)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s -remove: %w%s", enc, err, encErrorSuffix(stderr.Bytes()))
	}
	return nil
}

// encErrorLine is the helper's `loupe-apksim-enc: error:` line in stderr, the
// last one if there are several, or "".
func encErrorLine(stderr []byte) string {
	const prefix = apksimEncName + ": error:"
	found := ""
	for _, line := range strings.Split(string(stderr), "\n") {
		if strings.HasPrefix(line, prefix) {
			found = strings.TrimSpace(line)
		}
	}
	return found
}

func encErrorSuffix(stderr []byte) string {
	if l := encErrorLine(stderr); l != "" {
		return ": " + l
	}
	return ""
}

// apksimSizeMatches is the size half of the real-frame check: a frame is the
// profile's size in either orientation.
func apksimSizeMatches(p Profile, w, h int) bool {
	return w == p.Width && h == p.Height || w == p.Height && h == p.Width
}

// apksimVerdict is what one -health answer means for a simulator's video.
type apksimVerdict int

const (
	apksimWait    apksimVerdict = iota // no ring yet, and the load bound has not passed
	apksimEmpty                        // a ring with no frame yet
	apksimFrame                        // a frame of the profile's size
	apksimFail                         // the pack cannot show video; the reason says why
	apksimGone                         // the engine that made the ring is gone
	apksimUnknown                      // a state this loupe does not know
)

// apksimJudge reads one -health answer. The load check and Open both decide
// through it, so they fail a pack for the same reasons. engineAt is when the
// engine was first seen, zero while it is not up: the engine makes the ring
// only once the first app launches, so a missing ring before then, or within
// apksimLoadBound after, is a wait and not a failure. ringSeen says an earlier
// answer in the same wait found this boot's ring: a ring that goes away after
// that was removed with a stopped engine, which is gone and not a failure.
func apksimJudge(h Health, p Profile, engineAt, now time.Time, ringSeen bool) (apksimVerdict, string) {
	switch h.State {
	case "frames":
		if apksimSizeMatches(p, h.Width, h.Height) {
			return apksimFrame, ""
		}
		return apksimFail, fmt.Sprintf("frame is %dx%d, profile %s is %dx%d", h.Width, h.Height, p.ID, p.Width, p.Height)
	case "no_frames":
		return apksimEmpty, ""
	case "producer_gone":
		return apksimGone, "the engine that made the ring is gone"
	case "no_ring", "bad_ring", "bad_dir":
		if ringSeen {
			return apksimGone, "the ring went away (" + h.State + ")"
		}
		if engineAt.IsZero() || now.Before(engineAt.Add(apksimLoadBound)) {
			return apksimWait, ""
		}
		what, state := "no ring", h.State
		if h.State != "no_ring" {
			what = "no usable ring"
		}
		if h.Error != "" {
			state += ": " + h.Error
		}
		return apksimFail, fmt.Sprintf("load check: %s %s after the engine started (%s)", what, apksimLoadBound, state)
	}
	return apksimUnknown, fmt.Sprintf("apksim ring: unknown health state %q", h.State)
}

// apksimFormatRose reports whether cur shows texture updates in a format the
// library does not capture rising since prev, with no frame published, from
// the same live producer and ring. That is the engine presenting in a changed
// format. A count that only carries over, a new producer, a replaced ring
// (which starts its counts again) and a frame all say nothing.
func apksimFormatRose(prev, cur Health) bool {
	return prev.State == "no_frames" && cur.State == "no_frames" && cur.Frames == 0 &&
		prev.ProducerAlive && cur.ProducerAlive && cur.ProducerPID != 0 &&
		cur.ProducerPID == prev.ProducerPID && cur.Ring == prev.Ring &&
		cur.RingsReplaced == prev.RingsReplaced &&
		cur.IgnoredFormat > prev.IgnoredFormat
}

// apksimNoRingWait is the -wait for a health call while there is no ring:
// up to the load bound once the engine is up, so the bound is judged on time,
// and a short poll while it is not, never past full (apksimHealthWait, read
// once by the caller so a stream's goroutine does not read the global).
func apksimNoRingWait(engineAt, now time.Time, full time.Duration) time.Duration {
	w := time.Second
	if !engineAt.IsZero() {
		w = engineAt.Add(apksimLoadBound).Sub(now)
	}
	return min(max(w, 100*time.Millisecond), full)
}

// apksimCLIVersion is the android CLI version a pack directory belongs to,
// from PackDir's <packs>/<version>/apksim layout, or "".
func apksimCLIVersion(packDir string) string {
	if packDir == "" || filepath.Base(packDir) != "apksim" {
		return ""
	}
	v := filepath.Base(filepath.Dir(packDir))
	if v == "." || v == string(filepath.Separator) {
		return ""
	}
	return v
}

// apksimNoVideoErr is the error a stream open returns when video is off for
// packDir. It names the android CLI version, since a pack is that version's.
func apksimNoVideoErr(packDir, why string) error {
	if v := apksimCLIVersion(packDir); v != "" {
		return fmt.Errorf("%w: %s (android CLI %s)", ErrNoVideo, why, v)
	}
	return fmt.Errorf("%w: %s", ErrNoVideo, why)
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// loadCheck is the load check and the size half of the real-frame check, run
// once the engine is up. Within apksimLoadBound of engineAt, -health must find
// a ring with a live engine behind it. The engine, and so the ring, starts
// with the first app, not with the listening line. A ring is this boot's
// because the runtime removed any earlier one first. It then waits for the
// boot's first frame, however late, and checks its size. It reports whether
// that frame came and has the profile's size; a failure turns video off for
// the pack, and so does a failure another check recorded meanwhile.
func (v *Video) loadCheck(ctx context.Context, dir, packDir string, p Profile, engineAt time.Time) bool {
	enc, _, _ := v.paths()
	if enc == "" {
		return false
	}
	var wait time.Duration
	ringSeen := false
	for {
		asked := time.Now()
		h, err := apksimHealth(ctx, enc, dir, wait)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			log.Printf("apksim: load check on %s: %v", dir, err)
			return false
		}
		verdict, why := apksimJudge(h, p, engineAt, time.Now(), ringSeen)
		switch verdict {
		case apksimFail:
			v.MarkNoVideo(packDir, why)
			return false
		case apksimUnknown:
			log.Printf("apksim: load check on %s: %s", dir, why)
			return false
		case apksimGone:
			return false // a gone engine is its own exit's business
		case apksimFrame:
			return true
		case apksimEmpty:
			ringSeen = true
			wait = apksimHealthWait // the load check passed; wait for the first frame
		case apksimWait:
			wait = 0
		}
		if v.NoVideo(packDir) != "" {
			return false
		}
		if time.Since(asked) < 50*time.Millisecond {
			sleepCtx(ctx, 100*time.Millisecond)
		}
	}
}

// The full real-frame check: up to apksimRealFrameTries compares of the
// ring's newest frame with the engine's screenshot, passing when at least
// apksimRealFrameMatch of the pixels are equal.
const (
	apksimRealFrameTries = 3
	apksimRealFrameMatch = 0.99
)

// apksimSnapshotWait is the -wait a -snapshot call passes.
var apksimSnapshotWait = 2 * time.Second

// apksimSnapshot runs `-snapshot -ring dir -wait`, the ring's newest frame as
// a PNG.
func apksimSnapshot(ctx context.Context, enc, dir string, wait time.Duration) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, wait+5*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(cctx, enc, "-snapshot", "-ring", dir, "-wait", strconv.FormatInt(wait.Milliseconds(), 10))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s -snapshot: %w%s", enc, err, encErrorSuffix(stderr.Bytes()))
	}
	if !bytes.HasPrefix(stdout.Bytes(), target.PNGMagic) {
		return nil, fmt.Errorf("%s -snapshot: output is not a PNG", enc)
	}
	return stdout.Bytes(), nil
}

// apksimPicture is a decoded PNG's RGB, 8 bits a channel, row by row.
type apksimPicture struct {
	w, h int
	rgb  []byte
}

func apksimDecode(b []byte) (apksimPicture, error) {
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return apksimPicture{}, err
	}
	r := img.Bounds()
	if r.Empty() {
		return apksimPicture{}, errors.New("empty picture")
	}
	p := apksimPicture{w: r.Dx(), h: r.Dy(), rgb: make([]byte, 0, 3*r.Dx()*r.Dy())}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			p.rgb = append(p.rgb, byte(cr>>8), byte(cg>>8), byte(cb>>8))
		}
	}
	return p, nil
}

func (p apksimPicture) sameSize(q apksimPicture) bool { return p.w == q.w && p.h == q.h }

// apksimDiff counts the pixels where two pictures of the same size differ in
// any of R, G or B.
func apksimDiff(a, b apksimPicture) int {
	n := a.w * a.h
	count := 0
	for i := 0; i < n; i++ {
		j := 3 * i
		if a.rgb[j] != b.rgb[j] || a.rgb[j+1] != b.rgb[j+1] || a.rgb[j+2] != b.rgb[j+2] {
			count++
		}
	}
	return count
}

// apksimMatches is the real-frame rule: at least apksimRealFrameMatch of
// total pixels are equal, off being the ones that are not.
func apksimMatches(off, total int) bool {
	return float64(total-off) >= apksimRealFrameMatch*float64(total)
}

// realFrameCheck is the full real-frame check, run on the first frame after
// the pack changes and before a stream holds the ring: in up to
// apksimRealFrameTries tries, the ring's newest frame must match the engine's
// screenshot on at least apksimRealFrameMatch of its pixels, RGB for RGB.
// shot takes that screenshot. A match is remembered for the pack, for as long
// as loupe runs. A try that could not get or read a picture decides nothing:
// unless another try matches, the check ends undecided and the next first
// frame tries again. When every try compared and none matched, video turns
// off for the pack, whatever moved on the screen between tries; a ring frame
// of another size than the screenshot is a miss. The files check requires
// -snapshot, so a helper without it turns video off here too.
func (v *Video) realFrameCheck(ctx context.Context, dir, packDir string, shot func(context.Context) ([]byte, error)) {
	enc, _, caps := v.paths()
	if enc == "" || packDir == "" || shot == nil {
		return
	}
	v.mu.Lock()
	done := v.verified[packDir]
	v.mu.Unlock()
	if done || v.NoVideo(packDir) != "" {
		return
	}
	if !caps["snapshot"] {
		v.MarkNoVideo(packDir, fmt.Sprintf("real frame check: %s -caps lists no %q", enc, "snapshot"))
		return
	}
	differ, last := 0, ""
	for i := 0; i < apksimRealFrameTries && ctx.Err() == nil; i++ {
		ringPNG, err := apksimSnapshot(ctx, enc, dir, apksimSnapshotWait)
		if err != nil {
			last = err.Error()
			continue
		}
		shotPNG, err := shot(ctx)
		if err != nil {
			last = "screenshot: " + err.Error()
			continue
		}
		ring, err := apksimDecode(ringPNG)
		if err != nil {
			last = "ring frame: " + err.Error()
			continue
		}
		screen, err := apksimDecode(shotPNG)
		if err != nil {
			last = "screenshot: " + err.Error()
			continue
		}
		if !ring.sameSize(screen) {
			differ++
			last = fmt.Sprintf("ring frame is %dx%d, screenshot is %dx%d", ring.w, ring.h, screen.w, screen.h)
			continue
		}
		off, total := apksimDiff(ring, screen), ring.w*ring.h
		if apksimMatches(off, total) {
			v.mu.Lock()
			v.verified[packDir] = true
			v.mu.Unlock()
			log.Printf("apksim: real frame check passed for pack %s on attempt %d of %d", packDir, i+1, apksimRealFrameTries)
			return
		}
		differ++
		last = fmt.Sprintf("%.1f%% of pixels differ from the screenshot", 100*float64(off)/float64(total))
	}
	if differ < apksimRealFrameTries {
		if ctx.Err() == nil {
			log.Printf("apksim: real frame check on %s decided nothing: %s", dir, last)
		}
		return
	}
	v.MarkNoVideo(packDir, "real frame check: "+last)
}

// StreamConfig is what OpenStream needs about one running
// simulator.
type StreamConfig struct {
	// Dir is the resolved instance directory, the ring's -ring.
	Dir string
	// PackDir keys the noVideo cache.
	PackDir string
	Profile Profile
	// Name is the stream's device name.
	Name string
	// Foreground reports whether an app is in the foreground, from the
	// `windows` reply L4 keeps. Nil counts as never.
	Foreground func() bool
	// OnError is told each helper error line, for the row's lastError.
	OnError func(string)
	// EngineUp reports when the engine was first seen, zero while it is not
	// up yet. The load bound counts from then. Nil counts as up when Open is
	// called.
	EngineUp func() time.Time
	// BeforeStart runs once the ring holds a frame, before the stream helper
	// starts, for the real-frame check. Nil skips it.
	BeforeStart func(context.Context)
	// BeforeAttach does BeforeStart's job for a stream that opened idle: it
	// runs once the ring holds a frame, on a goroutine of the stream's own.
	// OpenStream's caller has returned by then, so it takes whatever lock
	// BeforeStart relies on that caller to hold, and calls attach before it
	// lets that lock go: attach marks the stream as holding the ring and
	// tells the helper to open it, so nothing that checks holdsRing under
	// the same lock can take the ring in between. A hook that returns
	// without calling attach leaves the stream idle. Nil attaches at once.
	BeforeAttach func(ctx context.Context, attach func())
}

// VideoStream is a simulator's H.264 picture from loupe-apksim-enc.
// It carries video only: Meta, Frames, Err, Close, RequestKeyframe and the
// live bitrate and size changes. L4's target wraps it with input.
type VideoStream struct {
	v    *Video
	cfg  StreamConfig
	opts target.Options
	enc  string
	caps map[string]bool

	frames chan target.Frame

	metaMu sync.RWMutex
	meta   target.Meta

	inMu    sync.Mutex // the current helper and stdin writes
	helper  *apksimHelper
	bitRate int
	maxSize int

	errMu sync.Mutex
	err   error

	closeOnce sync.Once
	closing   atomic.Bool
	quit      chan struct{} // closed by Close, so a blocked send gives up

	// idle says the stream opened before the ring held a frame: the helper
	// sends a black picture of the profile's size until attached is set and
	// 0x82 tells it to open the ring. attached is set under inMu, before the
	// write, so a helper started after it opens the ring at once.
	idle       bool
	attached   atomic.Bool
	stopAttach context.CancelFunc // ends the attach goroutine; nil when not idle
}

type apksimHelper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    io.Reader
	stderr *apksimTail
	exited chan struct{}
}

// OpenStream opens a simulator's picture. It asks -health until the
// ring holds a frame, and only then starts the stream helper, which would
// otherwise exit with no frame. It judges each answer as the load check does
// (apksimJudge): no ring is a wait until apksimLoadBound after the engine came
// up, then a failure. On no_frames it asks again, waiting apksimHealthWait,
// while ctx lasts; if an app was in the foreground for a whole wait, the
// frames check fails instead. A no_frames answer that shows apksimFormatRose
// over the previous no_frames answer, with an app in the foreground as it
// arrives, fails the real-frame check. The rise is checked on the next health
// answer, which a published frame ends early and otherwise comes after the
// same -wait; it needs no app in the foreground for the whole wait. A ring
// that goes away after it was seen means the engine stopped, and wraps
// ErrNotRunning. A failure turns video off for the pack, and a failure
// another check caches meanwhile ends the wait. producer_gone wraps
// ErrNotRunning.
//
// A helper with the idle capability does not make Open wait for that: unless
// the first answer is already a frame or a failure, the stream opens at once
// on a black picture of the profile's size, and the same wait runs behind it
// (openIdle). The engine starts with the first app, so a simulator with none
// would otherwise keep Open waiting until its caller gave up.
func (v *Video) OpenStream(ctx context.Context, cfg StreamConfig, opts target.Options) (*VideoStream, error) {
	v.ensureChecked(ctx)
	if why := v.NoVideo(cfg.PackDir); why != "" {
		return nil, apksimNoVideoErr(cfg.PackDir, why)
	}
	enc, _, caps := v.paths()
	opened := time.Now()
	engineUp := cfg.EngineUp
	if engineUp == nil {
		engineUp = func() time.Time { return opened }
	}
	w := &apksimFrameWait{v: v, enc: enc, cfg: cfg, engineUp: engineUp, full: apksimHealthWait, wait: apksimNoRingWait(engineUp(), opened, apksimHealthWait)}
	s := &VideoStream{
		v:       v,
		cfg:     cfg,
		opts:    opts,
		enc:     enc,
		caps:    caps,
		frames:  make(chan target.Frame, 64),
		quit:    make(chan struct{}),
		bitRate: opts.BitRate,
		maxSize: opts.MaxSize,
	}

	if caps["idle"] {
		// One look without waiting: a ring that already holds a frame opens
		// as before. Anything short of a failure opens idle.
		w.wait = 0
		frame, err := w.step(ctx)
		if err != nil {
			return nil, err
		}
		if !frame {
			return s.openIdle(ctx, w)
		}
	} else if err := w.run(ctx); err != nil {
		return nil, err
	}

	if cfg.BeforeStart != nil {
		cfg.BeforeStart(ctx)
		if why := v.NoVideo(cfg.PackDir); why != "" {
			return nil, apksimNoVideoErr(cfg.PackDir, why)
		}
	}
	h, hdr, err := s.startHelper(ctx)
	if err != nil {
		return nil, err
	}
	s.helper = h
	s.setMeta(hdr)
	go s.pump()
	return s, nil
}

// openIdle starts the helper with -idle at the profile's size, so the stream
// has a header and a picture at once, and leaves w to wait for the ring's
// first frame on the stream's own goroutine. That goroutine runs the checks
// OpenStream would have run before returning: a check that fails ends the
// stream with the error OpenStream would have returned, and turns video off
// for the pack as it would have. On a frame it runs BeforeAttach and sends
// 0x82, and the helper goes on with the engine's frames in the same stream.
func (s *VideoStream) openIdle(ctx context.Context, w *apksimFrameWait) (*VideoStream, error) {
	s.idle = true
	h, hdr, err := s.startHelper(ctx)
	if err != nil {
		return nil, err
	}
	s.helper = h
	s.setMeta(hdr)
	actx, cancel := context.WithCancel(context.Background())
	s.stopAttach = cancel
	go s.pump()
	go s.attach(actx, w)
	return s, nil
}

// attach is openIdle's goroutine.
func (s *VideoStream) attach(ctx context.Context, w *apksimFrameWait) {
	if err := w.run(ctx); err != nil {
		s.failAttach(ctx, err)
		return
	}
	send := func() {
		if why := s.v.NoVideo(s.cfg.PackDir); why != "" {
			s.failAttach(ctx, apksimNoVideoErr(s.cfg.PackDir, why))
			return
		}
		s.inMu.Lock()
		defer s.inMu.Unlock()
		if s.closing.Load() || ctx.Err() != nil {
			return
		}
		s.attached.Store(true)
		// A helper that has exited is started again by pump, now without -idle.
		_, _ = s.helper.stdin.Write([]byte{0x82})
	}
	if s.cfg.BeforeAttach != nil {
		s.cfg.BeforeAttach(ctx, send)
		return
	}
	send()
}

// failAttach ends an idle stream whose checks failed, unless it is closing
// already.
func (s *VideoStream) failAttach(ctx context.Context, err error) {
	if s.closing.Load() || ctx.Err() != nil {
		return
	}
	log.Printf("apksim: idle stream on %s: %v", s.cfg.Dir, err)
	s.closeWith(err)
}

// holdsRing reports whether the stream's helper has the ring, or opens it as
// it starts. An idle stream does not until it attaches, so the real-frame
// check's -snapshot can take the ring meanwhile.
func (s *VideoStream) holdsRing() bool { return !s.idle || s.attached.Load() }

// apksimFrameWait is OpenStream's -health loop: it asks until the ring holds
// a frame of the profile's size, and judges each answer as the load check
// does (apksimJudge).
type apksimFrameWait struct {
	v        *Video
	enc      string
	cfg      StreamConfig
	engineUp func() time.Time
	full     time.Duration // apksimHealthWait when the wait began
	wait     time.Duration // the next call's -wait
	ringSeen bool
	empty    Health // the last no_frames answer, for apksimFormatRose
}

// run asks until the ring holds a frame (nil) or the open fails.
func (w *apksimFrameWait) run(ctx context.Context) error {
	for {
		asked := time.Now()
		frame, err := w.step(ctx)
		if err != nil || frame {
			return err
		}
		if time.Since(asked) < 50*time.Millisecond {
			sleepCtx(ctx, 100*time.Millisecond)
		}
	}
}

// step asks -health once. It reports a frame, or an error that ends the wait;
// neither means ask again.
func (w *apksimFrameWait) step(ctx context.Context) (bool, error) {
	cfg := w.cfg
	// fg is read only for a full apksimHealthWait, the one wait it judges.
	// Asking `windows` waits for the control turn, which a first adb launch
	// holds while the engine starts, so OpenStream's zero-wait probe must
	// not ask.
	fg := w.wait == w.full && cfg.Foreground != nil && cfg.Foreground()
	h, err := apksimHealth(ctx, w.enc, cfg.Dir, w.wait)
	if err != nil {
		return false, err
	}
	engineAt := w.engineUp()
	verdict, why := apksimJudge(h, cfg.Profile, engineAt, time.Now(), w.ringSeen)
	switch verdict {
	case apksimFrame:
		return true, nil
	case apksimFail:
		w.v.MarkNoVideo(cfg.PackDir, why)
		return false, apksimNoVideoErr(cfg.PackDir, why)
	case apksimGone:
		return false, fmt.Errorf("%w: %s", ErrNotRunning, why)
	case apksimUnknown:
		return false, errors.New(why)
	case apksimEmpty:
		if apksimFormatRose(w.empty, h) && cfg.Foreground != nil && cfg.Foreground() {
			why := fmt.Sprintf("real frame check: texture updates in an unsupported format rose from %d to %d with no frame published", w.empty.IgnoredFormat, h.IgnoredFormat)
			w.v.MarkNoVideo(cfg.PackDir, why)
			return false, apksimNoVideoErr(cfg.PackDir, why)
		}
		w.empty = h
		if fg && w.wait == w.full {
			why := fmt.Sprintf("no frame in %s with an app in the foreground", w.full)
			w.v.MarkNoVideo(cfg.PackDir, why)
			return false, apksimNoVideoErr(cfg.PackDir, why)
		}
		w.ringSeen = true
		w.wait = w.full
	case apksimWait:
		w.wait = apksimNoRingWait(engineAt, time.Now(), w.full)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if why := w.v.NoVideo(cfg.PackDir); why != "" {
		return false, apksimNoVideoErr(cfg.PackDir, why)
	}
	return false, nil
}

// apksimKeyframeIntervalSec is the simulator stream's keyframe interval,
// ios.simKeyframeIntervalSec's value; the helper's own default is 1 s.
const apksimKeyframeIntervalSec = 5

func (s *VideoStream) args() []string {
	fps := s.opts.MaxFPS
	if fps <= 0 {
		fps = target.DefaultMaxFPS
	}
	args := []string{"-ring", s.cfg.Dir, "-fps", strconv.Itoa(fps), "-keyint", strconv.Itoa(apksimKeyframeIntervalSec)}
	if s.cfg.Name != "" {
		args = append(args, "-name", s.cfg.Name)
	}
	if s.bitRate > 0 {
		args = append(args, "-bitrate", strconv.Itoa(s.bitRate))
	}
	if s.maxSize > 0 {
		args = append(args, "-maxsize", strconv.Itoa(s.maxSize))
	}
	if s.idle && !s.attached.Load() {
		args = append(args, "-idle", fmt.Sprintf("%dx%d", s.cfg.Profile.Width, s.cfg.Profile.Height))
	}
	return args
}

// startHelper starts one stream helper and reads its header. Called with
// inMu held or before the stream is shared.
func (s *VideoStream) startHelper(ctx context.Context) (*apksimHelper, scrcpy.StreamHeader, error) {
	cmd := exec.Command(s.enc, s.args()...)
	cmd.SysProcAttr = target.ProcGroupAttr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, scrcpy.StreamHeader{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, scrcpy.StreamHeader{}, err
	}
	tail := &apksimTail{max: 4096}
	cmd.Stderr = tail
	if err := cmd.Start(); err != nil {
		return nil, scrcpy.StreamHeader{}, fmt.Errorf("start %s: %w", s.enc, err)
	}
	h := &apksimHelper{cmd: cmd, stdin: stdin, out: stdout, stderr: tail, exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(h.exited) }()

	type result struct {
		hdr scrcpy.StreamHeader
		err error
	}
	got := make(chan result, 1)
	go func() {
		hdr, err := scrcpy.ReadStreamHeader(stdout)
		got <- result{hdr, err}
	}()
	var r result
	select {
	case r = <-got:
	case <-h.exited:
		// The header may have been the last thing written before an exit:
		// the read ends at the pipe's EOF, which a child holding it delays.
		select {
		case r = <-got:
			if r.err != nil {
				r.err = fmt.Errorf("exited before its header (%s)", h.cmd.ProcessState)
			}
		case <-time.After(time.Second):
			r.err = fmt.Errorf("exited before its header (%s)", h.cmd.ProcessState)
		}
	case <-ctx.Done():
		r.err = ctx.Err()
	case <-time.After(apksimHelperStartBudget):
		r.err = fmt.Errorf("no stream header in %s", apksimHelperStartBudget)
	}
	if r.err != nil {
		h.stop()
		line := encErrorLine(tail.bytes())
		if line != "" && s.cfg.OnError != nil {
			s.cfg.OnError(line)
		}
		if code := h.cmd.ProcessState.ExitCode(); code == apksimExitProducerGone {
			return nil, scrcpy.StreamHeader{}, fmt.Errorf("%w: %s", ErrNotRunning, line)
		}
		return nil, scrcpy.StreamHeader{}, fmt.Errorf("%s: %w%s", apksimEncName, r.err, encErrorSuffix(tail.bytes()))
	}
	return h, r.hdr, nil
}

// stop closes the helper's stdin, which it exits on, and kills it if it has
// not gone within a second.
func (h *apksimHelper) stop() {
	_ = h.stdin.Close()
	select {
	case <-h.exited:
	case <-time.After(time.Second):
		_ = target.SignalGroup(h.cmd.Process.Pid, syscall.SIGKILL)
		<-h.exited
	}
}

func (s *VideoStream) setMeta(hdr scrcpy.StreamHeader) {
	name := s.cfg.Name
	if hdr.DeviceName != "" {
		name = hdr.DeviceName
	}
	s.metaMu.Lock()
	s.meta = target.Meta{Codec: hdr.Codec, Width: hdr.Width, Height: hdr.Height, Name: name}
	s.metaMu.Unlock()
}

// apksimClock keeps a stream's media timestamps going forward across a helper
// restart. A replacement helper's clock starts at zero inside the same stream,
// so its first media packet is placed after the last one sent by the wall time
// between them, and its later packets keep their own spacing from there.
// Parameter sets carry PTS 0 from the helper and are moved by the same offset;
// one that comes before the replacement's first media packet takes the last
// media time. Only pump's goroutine uses it.
type apksimClock struct {
	offset  time.Duration // added to the current helper's PTS
	last    time.Duration // the last media PTS sent
	lastAt  time.Time     // when that packet arrived; zero before the first
	pending bool          // a helper was replaced and has sent no media yet
}

// apksimMinRestartGap is the least a restart moves media time on, as
// session.minRelaunchPTSGap is for a replaced stream.
const apksimMinRestartGap = time.Millisecond

// restart notes that the next packets come from a new helper.
func (c *apksimClock) restart() {
	c.pending = !c.lastAt.IsZero()
}

// pts is where a packet the helper stamped pts, arriving at, goes on the
// stream.
func (c *apksimClock) pts(pts time.Duration, config bool, at time.Time) time.Duration {
	if config {
		if c.pending {
			return c.last
		}
		return pts + c.offset
	}
	if c.pending {
		c.pending = false
		gap := max(at.Sub(c.lastAt), apksimMinRestartGap)
		c.offset = c.last + gap - pts
	}
	out := pts + c.offset
	if !c.lastAt.IsZero() && out <= c.last {
		out = c.last + time.Microsecond
	}
	c.last, c.lastAt = out, at
	return out
}

// pump copies packets to Frames. When a helper ends while the stream is open
// it starts one more, unless the helper said the engine is gone (exit 6). A
// second end closes the stream with the helper's error.
func (s *VideoStream) pump() {
	defer close(s.frames)
	restarted := false
	var clock apksimClock
	for {
		s.inMu.Lock()
		h := s.helper
		s.inMu.Unlock()
		readErr := s.copyPackets(h.out, &clock)
		if s.closing.Load() {
			return
		}
		<-h.exited
		line := encErrorLine(h.stderr.bytes())
		if line != "" && s.cfg.OnError != nil {
			s.cfg.OnError(line)
		}
		code := h.cmd.ProcessState.ExitCode()
		if code == apksimExitProducerGone {
			s.setErr(fmt.Errorf("%w: %s", ErrNotRunning, line))
			return
		}
		if restarted {
			s.setErr(fmt.Errorf("%s ended twice: %v (exit %d)%s", apksimEncName, readErr, code, encErrorSuffix(h.stderr.bytes())))
			return
		}
		restarted = true
		log.Printf("apksim: %s ended (exit %d)%s; starting it again", apksimEncName, code, encErrorSuffix(h.stderr.bytes()))
		s.inMu.Lock()
		if s.closing.Load() {
			s.inMu.Unlock()
			return
		}
		nh, hdr, err := s.startHelper(context.Background())
		if err != nil {
			s.inMu.Unlock()
			s.setErr(err)
			return
		}
		s.helper = nh
		s.inMu.Unlock()
		s.setMeta(hdr)
		clock.restart()
	}
}

func (s *VideoStream) copyPackets(out io.Reader, clock *apksimClock) error {
	for {
		ph, err := scrcpy.ReadPacketHeader(out)
		if err != nil {
			return err
		}
		buf := make([]byte, ph.Size)
		if _, err := io.ReadFull(out, buf); err != nil {
			return err
		}
		if ph.Config {
			s.noteConfig(buf)
		}
		now := time.Now()
		pts := clock.pts(ph.PTS, ph.Config, now)
		select {
		case s.frames <- target.Frame{PTS: pts, Key: ph.Key, Config: ph.Config, Data: buf, Captured: now}:
		case <-s.quit:
			return net.ErrClosed
		}
	}
}

// noteConfig follows the picture's size from each parameter set: the helper
// sends a new one when the frame changes shape (a rotation).
func (s *VideoStream) noteConfig(data []byte) {
	sps := h264.FindSPS(data)
	if sps == nil {
		return
	}
	w, h, err := h264.SPSDimensions(sps)
	if err != nil {
		return
	}
	s.metaMu.Lock()
	s.meta.Width, s.meta.Height = w, h
	s.metaMu.Unlock()
}

func (s *VideoStream) setErr(err error) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

// Meta is the stream's codec and current picture size.
func (s *VideoStream) Meta() target.Meta {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.meta
}

// Frames is closed when the stream ends; Err then says why.
func (s *VideoStream) Frames() <-chan target.Frame { return s.frames }

// Err is why the stream ended, or nil.
func (s *VideoStream) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *VideoStream) write(b []byte) error {
	s.inMu.Lock()
	defer s.inMu.Unlock()
	_, err := s.helper.stdin.Write(b)
	return err
}

// RequestKeyframe sends the helper byte 17, scrcpy's reset-video message.
func (s *VideoStream) RequestKeyframe() error {
	var buf [scrcpy.ResetVideoMessageLen]byte
	n, err := scrcpy.EncodeResetVideo(buf[:])
	if err != nil {
		return err
	}
	return s.write(buf[:n])
}

// LiveBitRate is whether the helper takes a bitrate change on stdin.
func (s *VideoStream) LiveBitRate() bool { return s.caps["bitrate"] }

// SetBitRate sends 0x80 and the rate as a big-endian u32. A restarted helper
// starts at the last rate set.
func (s *VideoStream) SetBitRate(bps int) error {
	if !s.LiveBitRate() {
		return fmt.Errorf("%s: %w", apksimEncName, errors.ErrUnsupported)
	}
	if bps <= 0 || bps > math.MaxUint32 {
		return fmt.Errorf("apksim: bitrate %d out of range", bps)
	}
	var buf [5]byte
	buf[0] = 0x80
	binary.BigEndian.PutUint32(buf[1:], uint32(bps))
	s.inMu.Lock()
	defer s.inMu.Unlock()
	if _, err := s.helper.stdin.Write(buf[:]); err != nil {
		return err
	}
	s.bitRate = bps
	return nil
}

// LiveResize is whether the helper takes a size change on stdin.
func (s *VideoStream) LiveResize() bool { return s.caps["resize"] }

// SetMaxSize sends 0x81 and the longest edge as a big-endian u16; 0 restores
// the size the stream was opened with.
func (s *VideoStream) SetMaxSize(px int) error {
	if !s.LiveResize() {
		return fmt.Errorf("%s: %w", apksimEncName, errors.ErrUnsupported)
	}
	if px < 0 || px > math.MaxUint16 {
		return fmt.Errorf("apksim: maxsize %d out of range", px)
	}
	var buf [3]byte
	buf[0] = 0x81
	binary.BigEndian.PutUint16(buf[1:], uint16(px))
	s.inMu.Lock()
	defer s.inMu.Unlock()
	if _, err := s.helper.stdin.Write(buf[:]); err != nil {
		return err
	}
	s.maxSize = px
	if px == 0 {
		s.maxSize = s.opts.MaxSize
	}
	return nil
}

// Close ends the helper and returns once it has exited, so another helper can
// open the ring, which admits one encoder.
func (s *VideoStream) Close() error {
	s.closeWith(nil)
	return nil
}

// closeWith ends the stream with err as its Err, when err is not nil and the
// stream has no error yet.
func (s *VideoStream) closeWith(err error) {
	if err != nil {
		s.setErr(err)
	}
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		if s.stopAttach != nil {
			s.stopAttach()
		}
		close(s.quit)
		s.inMu.Lock()
		h := s.helper
		s.inMu.Unlock()
		h.stop()
	})
}

// apksimTail keeps the last max bytes a helper wrote to stderr, as
// ios.tailBuffer does, so an error can quote the helper's error line.
type apksimTail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *apksimTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = t.b[over:]
	}
	return len(p), nil
}

func (t *apksimTail) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.b...)
}
