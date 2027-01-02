package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"

	"github.com/bmcreations/loupe/internal/h264"
	"github.com/bmcreations/loupe/internal/scrcpy"
)

// SimInfo is one Apple simulator as `simctl list` reports it.
type SimInfo struct {
	UDID      string
	Name      string
	State     string // simctl's word: Booted, Shutdown, Booting, ...
	OSVersion string // "27.0"; the Duo runtime iOS-27-2-iPhone19-4 is "27.2"
	Form      string // phone, tablet, tv or wear
	// DeviceType is CoreSimulator's device type identifier, which is what
	// leads to the bezel art (see simframe.go).
	DeviceType string
	// Runtime is the runtime's identifier, as `simctl list runtimes` has it.
	Runtime string
}

// Booted reports whether simctl says the simulator is running.
func (s SimInfo) Booted() bool { return s.State == "Booted" }

// ListSimulators returns available iOS, tvOS and watchOS simulators.
func ListSimulators(ctx context.Context) ([]SimInfo, error) {
	out, err := simctlList(ctx, "-j", "devices", "available")
	if err != nil {
		return nil, fmt.Errorf("simctl list: %w%s", err, exitStderr(err))
	}
	return parseSimctlList(out)
}

// exitStderr is ": " and the first line of a failed command's stderr, cut at
// 200 bytes, or "" when there is none. Output's error alone reads "exit
// status 1", which says nothing about why.
func exitStderr(err error) string {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(ee.Stderr)), "\n")
	if line = strings.TrimSpace(line); line == "" {
		return ""
	}
	if len(line) > 200 {
		line = line[:200]
	}
	return ": " + line
}

func parseSimctlList(raw []byte) ([]SimInfo, error) {
	var doc struct {
		Devices map[string][]struct {
			UDID        string `json:"udid"`
			Name        string `json:"name"`
			State       string `json:"state"`
			IsAvailable bool   `json:"isAvailable"`
			DeviceType  string `json:"deviceTypeIdentifier"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("simctl list: %w", err)
	}
	var out []SimInfo
	for runtime, devs := range doc.Devices {
		family, version := RuntimePlatform(runtime)
		if family == "" {
			continue
		}
		for _, d := range devs {
			if !d.IsAvailable {
				continue
			}
			var form string
			switch family {
			case "iOS":
				form = target.GroupPhone
				if strings.Contains(d.DeviceType, ".iPad") {
					form = target.GroupTablet
				}
			case "tvOS":
				form = target.GroupTV
			case "watchOS":
				form = target.GroupWear
			default:
				continue
			}
			out = append(out, SimInfo{UDID: d.UDID, Name: d.Name, State: d.State, OSVersion: version, Form: form, DeviceType: d.DeviceType, Runtime: runtime})
		}
	}
	return out, nil
}

// runtimeVersion turns the part of a runtime identifier after "iOS-" into a
// dotted version: "27-0" is "27.0" and "27-2-iPhone19-4", the Duo runtime, is
// "27.2". Only the leading all-digit segments are the version. A suffix that
// does not start with a digit keeps every segment, so no simulator is dropped
// and the version is never empty.
func runtimeVersion(suffix string) string {
	parts := strings.Split(suffix, "-")
	n := 0
	for n < len(parts) && allDigits(parts[n]) {
		n++
	}
	if n == 0 {
		return strings.ReplaceAll(suffix, "-", ".")
	}
	return strings.Join(parts[:n], ".")
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Simulator is one iOS simulator, booted or not, streamed through
// simcap. simcap writes scrcpy's video wire format, so the stream is
// read with the same parser a device's is and nothing above this file knows
// the frames came from CoreSimulator.
//
// Input goes through a second simcap, in -input mode; see siminput.go.
type Simulator struct {
	hardware testConnection
	checkout target.CheckoutSession
	simcap   string

	inputOnce sync.Once
	in        *simInput

	hubMu      sync.Mutex
	hubChecked time.Time
	hubHeld    bool

	// claimed is set once this server has booted the simulator or taken its
	// input back from Device Hub. From then on a hold is taken back without
	// asking, since whoever is driving it is already doing so through here.
	// reclaimMu keeps two presses that both find it held from restarting
	// SpringBoard twice.
	claimed     atomic.Bool
	reclaimMu   sync.Mutex
	lastReclaim atomic.Pointer[target.ReclaimRecord]

	mu   sync.Mutex
	info SimInfo
	// gen counts the listings Update has applied, guarded by mu. A probe is
	// applied only if none has landed since it started (simstate.go).
	gen uint64

	// framePanels is the screen IDs that have a bezel, read once. The
	// rasterised bezels themselves are shared per device type (frameArt).
	frameMu     sync.Mutex
	framePanels []int // nil until read

	// bootMu serializes boots, so two viewers opening a shut-down simulator at
	// once do not both run simctl boot.
	bootMu sync.Mutex
	booted atomic.Bool
	// boot tracks a boot this server started, for readers that must not wait
	// on bootMu (bootstatus.go).
	boot bootTrack
	// slimWanted, slimRec and ownBoot are the slim check of a boot whose
	// wait ran out, and whether this server's simctl boot started it, for
	// the Boot that waits it out. bootRoot is the launchd_sim that boot
	// started, 0 if none was found. Guarded by bootMu.
	slimWanted []string
	slimRec    map[string]any
	ownBoot    bool
	bootRoot   int

	// slim reports, at each boot this target starts, whether the boot should
	// be slim (simslim.go). trace receives what that boot did. Nil skips both.
	// Both are guarded by bootMu.
	slim  func() bool
	trace func(map[string]any)
	// probeMu serializes probes, so RefreshState waits out one already running
	// instead of returning on a flag it is about to correct. probedState is the
	// state RefreshState last read, probedAt when and probedGen the listing
	// count then, for the Boot that follows it (simstate.go). Guarded by probeMu.
	probeMu     sync.Mutex
	probedState string
	probedAt    time.Time
	probedGen   uint64

	// panels is the device type's built-in panel count once simcap has
	// answered it, and 0 before. Two makes it foldable (simposture.go).
	panels atomic.Int32
	// hinge coalesces hingeAngle writes, and hingeSent is the last angle
	// sent (simposture.go).
	hinge     target.HingeCoalescer
	hingeSent simHinge
	// displayMu serializes display-setting writes, so one call's rollback
	// never restores over another's change (simsettings.go).
	displayMu sync.Mutex
	// panelsRead is set once Describe has started the capabilities.plist
	// read, so a single-panel device type is read once, not every listing.
	panelsRead atomic.Bool

	capsOnce   sync.Once
	liveCaps   bool
	pbWatcher  bool
	liveResize bool
	remoteCap  bool

	// pbImage is whether simcap's -caps lists pasteboardimage, nil until
	// it has answered (simdrop.go). Guarded by pbImageMu.
	pbImageMu sync.Mutex
	pbImage   *bool
	// hitCap is whether simcap's -caps lists hit, nil until it has
	// answered (simhit.go). Guarded by pbImageMu.
	hitCap *bool
	// shotCap is whether simcap's -caps lists screenshot, nil until it has
	// answered (siminput.go). Guarded by pbImageMu.
	shotCap *bool

	// pbSet is the text a viewer last set on the pasteboard, so the watcher
	// does not hand it straight back to them as a copy on the simulator.
	pbSet atomic.Pointer[string]

	// shimmed is the pid of each app this server launched with the camera
	// shim, by bundle ID, so a launch only relaunches an app that does not
	// have it. Guarded by shimMu.
	shimMu  sync.Mutex
	shimmed map[string]int
}

// NewSimulator returns a target for info, streamed by the simcap binary at
// simcapPath.
func NewSimulator(info SimInfo, simcapPath string) *Simulator {
	s := &Simulator{simcap: simcapPath, info: info}
	s.booted.Store(info.Booted())
	return s
}

// SetBootHooks sets what a boot this target starts reads and reports: slim
// is asked at each boot whether to boot slim, trace gets one record of it.
func (s *Simulator) SetBootHooks(slim func() bool, trace func(map[string]any)) {
	s.bootMu.Lock()
	defer s.bootMu.Unlock()
	s.slim, s.trace = slim, trace
}

// SimulatorID is the target id for a simulator's UDID.
func SimulatorID(udid string) string { return "sim:" + udid }

func (s *Simulator) ID() string        { return SimulatorID(s.UDID()) }
func (s *Simulator) Kind() target.Kind { return target.KindSimulator }
func (s *Simulator) Label() string     { return s.Info().Name }

// UDID is the simulator's CoreSimulator id.
func (s *Simulator) UDID() string { return s.Info().UDID }

// Info is what simctl last said about this simulator.
func (s *Simulator) Info() SimInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// Update records a fresh listing, so the drawer's "Boots on open" follows a
// simulator booted or shut down from Xcode.
func (s *Simulator) Update(info SimInfo) { s.UpdateListed(info, time.Now()) }

// UpdateListed is Update for a listing whose simctl call began at listedAt.
func (s *Simulator) UpdateListed(info SimInfo, listedAt time.Time) {
	in := s.input() // before s.mu: the first call reads the UDID under it
	b := info.Booted()
	s.mu.Lock()
	prev := s.info.State
	s.info = info
	s.gen++
	// The flag moves with the listing count, so a probe cannot apply between
	// them and be overwritten by an older listing.
	was := s.booted.Swap(b)
	var stale uint64
	if was && !b {
		stale = in.invalidate()
	}
	s.mu.Unlock()
	s.boot.sawShutdown(info.State, listedAt)
	if was != b {
		s.bootedChanged(b, in, stale)
	}
	s.outsideBootOrShutdown(prev, info.State, was, b, in)
	if b {
		runThawed(s.UDID())
	}
}

// outsideBootOrShutdown keeps the freeze state right when someone other
// than this server boots or shuts the simulator down. A boot beside a frozen
// simulator stalls, so the first sign of one thaws every frozen simulator;
// the input helper from before the boot cannot drive the new one. Entering
// and leaving Shutting Down run Forget, to thaw a tree and then drop files.
// Both run off the listing, which holds the manager's lock.
func (s *Simulator) outsideBootOrShutdown(prev, state string, was, b bool, in *simInput) {
	udid := s.UDID()
	inFlight, _ := s.boot.snapshot()
	switch {
	case inFlight:
	case (state == "Booting" && prev != "Booting") || (!was && b):
		in.closeBefore(in.invalidate())
		if AnyFrozen() {
			goBG(func() { _, _ = ThawAll(context.Background(), "outside-boot") })
		}
	case was && !b, (state == "Shutting Down") != (prev == "Shutting Down"),
		!b && state != "Booting" && Paused(udid): // a thaw that failed, again
		goBG(func() { Forget(context.Background(), udid) })
	}
}

// setBooted records whether the simulator is up.
func (s *Simulator) setBooted(b bool) {
	if s.booted.Swap(b) != b {
		in := s.input()
		var stale uint64
		if !b {
			stale = in.invalidate()
		}
		s.bootedChanged(b, in, stale)
	}
}

// bootedChanged runs after the flag moved. A boot or a shutdown leaves the
// hinge wherever the next boot puts it, so the last angle sent no longer says
// anything. stale is the invalidate epoch taken when the flag went down.
func (s *Simulator) bootedChanged(b bool, in *simInput, stale uint64) {
	s.hingeSent.reset()
	if b {
		s.syncCameraEnvSoon()
	} else {
		// simcap's input helper looks up the framebuffer once, so one
		// that outlives a shutdown reads none after the next boot.
		// Async because Update holds the manager's lock and close waits
		// out a command in flight.
		in.closeBefore(stale)
	}
}

// bootedHere records a boot this server ran. The input helper from before
// the shutdown is stopped first, so nothing after the boot talks to it.
func (s *Simulator) bootedHere() {
	s.input().close()
	s.setBooted(true)
	s.claimed.Store(true)
}

// BootsOnOpen implements Booter.
func (s *Simulator) BootsOnOpen() bool { return !s.booted.Load() }

// Describe implements Describer from the listing, with no subprocess: simctl
// already said everything else the picker shows. A Duo is foldable once
// simcap or the device type's capabilities.plist has counted its panels;
// the first Describe starts that read in the background and says phone.
func (s *Simulator) Describe(context.Context) (target.Description, error) {
	i := s.Info()
	d := target.Description{OS: "ios", OSVersion: i.OSVersion, Form: i.Form, Transport: "simulator"}
	switch i.Form {
	case target.GroupTV:
		d.OS = "tvos"
		return d, nil
	case target.GroupWear:
		d.OS = "watchos"
		return d, nil
	}
	s.frameMu.Lock()
	panels := len(s.framePanels)
	s.frameMu.Unlock()
	if s.panels.Load() > 1 || panels > 1 {
		d.Form = "foldable"
	} else if panels == 0 && i.DeviceType != "" && s.panelsRead.CompareAndSwap(false, true) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s.chromePanels(ctx)
		}()
	}
	return d, nil
}

// Open boots the simulator if it is not running, then starts simcap on it.
// Nothing shuts it down afterwards, the same as an AVD: a simulator someone
// else booted is theirs, and one this server booted costs nothing to leave.
func (s *Simulator) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	if err := s.ensureBooted(ctx); err != nil {
		return nil, err
	}
	live := s.liveBitRate(ctx)
	st, err := openSimcapTracks(ctx, s.simcap, s.UDID(), s.Label(), opts, simcapTracks{remote: RemoteTrackWanted(s.remoteCap)})
	if err != nil {
		return nil, err
	}
	st.sim, st.in = s, s.input()
	st.live = live
	st.resize = s.liveResize
	if s.pbWatcher {
		st.clip = watchSimPasteboard(s.simcap, s.UDID(), s.echoOfSet)
	}
	return st, nil
}

// liveBitRate asks simcap's -caps once whether it takes a bitrate change on
// stdin. A build from before it would read the command's bytes as noise, and
// one of them could be 17 and force a keyframe, so an older build is left on
// the bitrate it was launched with.
func (s *Simulator) liveBitRate(ctx context.Context) bool {
	s.capsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, s.simcap, "-caps").Output()
		if err != nil {
			return
		}
		for _, c := range strings.Fields(string(out)) {
			switch c {
			case "bitrate":
				s.liveCaps = true
			case "pasteboard":
				s.pbWatcher = true
			case "resize":
				s.liveResize = true
			case "remote":
				s.remoteCap = true
			}
		}
	})
	return s.liveCaps
}

// Boot boots the simulator if it is not running and waits for SpringBoard,
// without opening a stream.
func (s *Simulator) Boot(ctx context.Context) error { return s.ensureBooted(ctx) }

func (s *Simulator) ensureBooted(ctx context.Context) error {
	s.bootMu.Lock()
	defer s.bootMu.Unlock()
	udid := s.UDID()
	// A frozen simulator is booted: thaw it, and the probe below finds it
	// up and returns without a boot. The stamp comes first, so a server
	// freezing during the probe sees the use.
	defer holdOn(udid)()
	if err := wake(ctx, udid); err != nil {
		return err
	}
	// The cached flag is up to 5s old, so one probe decides (simstate.go).
	state := s.liveState(ctx)
	// A boot this server started and a caller's wait ran out on is not done
	// because simctl lists it Booted: that comes before bootstatus returns.
	unfinished := s.boot.unfinished()
	// Read after the probe: a booted listing that landed during it is newer than
	// a flag read before, and must not send a healthy simulator down the boot path.
	if !unfinished && s.booted.Load() && (state == "Booted" || state == "") {
		return nil
	}
	// Everything past here waits on a boot or starts one. A caller that asked
	// for a running simulator only is refused under bootMu, so a shutdown
	// between its own check and this lock cannot become a boot.
	if target.RunningOnly(ctx) {
		return fmt.Errorf("%s: %w", s.Label(), target.ErrNotRunning)
	}
	if state == "Shutting Down" {
		var err error
		if state, err = s.settleShutdown(ctx); err != nil {
			return err
		}
	}
	began := time.Now()
	s.boot.begin()
	defer s.boot.end()
	// A boot beside a frozen simulator stalls in CoreSimulator, whoever
	// froze it, so every frozen simulator thaws first, and no server
	// freezes one until the boot is up.
	unboot, err := holdBoots(ctx)
	if err != nil {
		return s.bootFailed(ctx, began, fmt.Errorf("boot %s: %w", s.Label(), err))
	}
	defer unboot()
	if _, err := ThawAll(ctx, "boot"); err != nil {
		return s.bootFailed(ctx, began, fmt.Errorf("boot %s: %w", s.Label(), err))
	}
	// A failed probe during an unfinished boot leaves it to bootstatus -b,
	// which boots it if needed.
	if state != "Booted" && state != "Booting" && !(unfinished && state == "") {
		s.slimWanted, s.slimRec = s.prepareSlim()
		// "Unable to boot device in current state: Booted" is the listing being
		// stale, not a failure; bootstatus below settles it either way.
		out, err := simctlOn(ctx, udid, "boot", udid)
		if err != nil && !strings.Contains(string(out), "current state: Booted") {
			return s.bootFailed(ctx, began, fmt.Errorf("boot %s: %v: %s", s.Label(), err, strings.TrimSpace(string(out))))
		}
		s.ownBoot, s.bootRoot = err == nil, 0
		if s.ownBoot {
			// Read at once, so an outside shutdown and boot later in the wait
			// or the read back leaves a different root than the one pinned.
			s.bootRoot = liveRoot(ctx, udid)
		}
	} else if !unfinished {
		s.slimWanted, s.slimRec, s.ownBoot, s.bootRoot = nil, nil, false, 0
	}
	// -b boots it if needed. SpringBoard can still be starting when it returns.
	if out, err := simctlOn(ctx, udid, "bootstatus", udid, "-b"); err != nil {
		return s.bootFailed(ctx, began, fmt.Errorf("wait for %s to boot: %v: %s", s.Label(), err, strings.TrimSpace(string(out))))
	}
	unboot()
	s.boot.finish()
	wanted, slimRec, own, pin := s.slimWanted, s.slimRec, s.ownBoot, s.bootRoot
	s.slimWanted, s.slimRec, s.ownBoot, s.bootRoot = nil, nil, false, 0
	// Only a boot this server ran, and that came up slim by the read back,
	// may freeze or idle-stop later; the preference alone proves nothing.
	slim := false
	if len(wanted) > 0 {
		n, err := slimReadback(ctx, udid, wanted)
		slim = err == nil && n == len(wanted)
		if slimRec != nil {
			slimRec["honoured"] = n
			if err != nil {
				slimRec["error"] = err.Error()
			}
		}
	}
	if own {
		recordBoot(ctx, udid, slim, pin)
	}
	s.bootedHere()
	if slimRec != nil {
		s.trace(slimRec)
	}
	s.reclaimAfterBoot(ctx)
	return nil
}

// prepareSlim sets the store for the boot about to start and returns the
// labels it should come up with disabled, plus the trace record to finish
// once it has. The store is read only at boot, so a simulator simctl does not
// list as shut down is left alone, as is a runtime that ignores the store.
func (s *Simulator) prepareSlim() ([]string, map[string]any) {
	if s.slim == nil {
		return nil, nil
	}
	info := s.Info()
	if info.Form == target.GroupTV || info.Form == target.GroupWear {
		return nil, nil
	}
	if info.State != "Shutdown" || !slimPersists(info.OSVersion) {
		return nil, nil
	}
	on := s.slim()
	wanted, err := setSlim(info.UDID, on)
	if s.trace == nil || (!on && wanted == nil && err == nil) {
		return wanted, nil
	}
	rec := map[string]any{
		"kind": "simulator", "action": "slim", "target": s.ID(),
		"on": on, "wanted": len(wanted),
	}
	if err != nil {
		rec["error"] = err.Error()
	}
	return wanted, rec
}

// simcapStartBudget bounds the wait for simcap's stream header. It was 625-790ms
// on an iPhone 17 simulator, so this is only reached when simcap is stuck.
const simcapStartBudget = 10 * time.Second

// simKeyframeIntervalSec is a simulator's GOP when Options leaves it at zero.
// Longer than Android's one second because simcap's keyframe request cannot
// get lost: it is a byte on simcap's stdin, answered within 17ms. Behind a 6
// Mbps, 30ms shaped link a 5s GOP cut hitches from 21 to 6 in 22s for the
// same bytes; at 1s the five frames after each keyframe landed 65-72ms late.
const simKeyframeIntervalSec = 5

func openSimcap(ctx context.Context, bin, udid, name string, opts target.Options, extra ...string) (*simStream, error) {
	return openSimcapWith(ctx, bin, udid, name, opts, false, extra...)
}

// openSimcapWith is openSimcap, and with passthrough also reads the phone's
// own HEVC from simcap's fd 3 (`-hevc`) as a second track.
func openSimcapWith(ctx context.Context, bin, udid, name string, opts target.Options, passthrough bool, extra ...string) (*simStream, error) {
	return openSimcapTracks(ctx, bin, udid, name, opts, simcapTracks{passthrough: passthrough}, extra...)
}

// simcapTracks says which extra outputs simcap is asked for besides stdout.
type simcapTracks struct {
	// passthrough is the phone's own HEVC on fd 3 (`-hevc`).
	passthrough bool
	// remote is the gated second H.264 encode on fd 4 (`-remote`).
	remote bool
	// remoteQuality is the remote encode's quality target, 1-100, sent as
	// `-remote-quality`; zero means simRemoteQuality. Read only with remote.
	remoteQuality int
}

// simRemoteQuality is the -remote-quality simcap is started with: the remote
// encoder's quality ceiling, 1 to 100 (simcap's default is 60). The data-rate
// cap rate control sets is what holds the track to a slow link; the quality
// target only decides how much of a fast one it uses.
const simRemoteQuality = 80

// simcapArgs is simcap's argv for a stream: the udid first, then the flags.
func simcapArgs(udid string, opts target.Options, tracks simcapTracks, extra ...string) []string {
	args := []string{udid}
	if opts.BitRate > 0 {
		args = append(args, "-bitrate", fmt.Sprint(opts.BitRate))
	}
	if opts.MaxFPS > 0 {
		args = append(args, "-fps", fmt.Sprint(opts.MaxFPS))
	}
	// Without it a simulator streamed its whole framebuffer, 1206x2622 on an
	// iPhone 17, against 484x1080 for an Acme One under the same setting.
	if opts.MaxSize > 0 {
		args = append(args, "-maxsize", fmt.Sprint(opts.MaxSize))
	}
	args = append(args, extra...)
	// After extra: simcap reads -phone at args[1] once it has taken the flags
	// it knows, so a build without -keyint must still find it there.
	keyint := opts.KeyframeIntervalSec
	if keyint <= 0 {
		keyint = simKeyframeIntervalSec
	}
	args = append(args, "-keyint", fmt.Sprint(keyint))
	if tracks.passthrough {
		args = append(args, "-hevc")
	}
	if tracks.remote {
		args = append(args, "-remote")
		quality := tracks.remoteQuality
		if quality <= 0 {
			quality = simRemoteQuality
		}
		args = append(args, "-remote-quality", fmt.Sprint(quality))
	}
	return args
}

func openSimcapTracks(ctx context.Context, bin, udid, name string, opts target.Options, tracks simcapTracks, extra ...string) (*simStream, error) {
	passthrough := tracks.passthrough
	args := simcapArgs(udid, opts, tracks, extra...)
	// Not CommandContext: ctx is the open request's, and the stream outlives
	// it. Close ends simcap by closing its stdin.
	cmd := exec.Command(bin, args...)
	// Its own process group, so Close's kill reaches the child -phone
	// re-spawns for TCC (disclaimResponsibility) as well: a SIGKILL to the
	// parent alone left that child holding the phone's capture device.
	cmd.SysProcAttr = target.ProcGroupAttr()
	stderr := simcapStderr(udid)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var altR, remoteR *os.File
	if passthrough {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.ExtraFiles = []*os.File{w} // fd 3
		altR = r
		defer w.Close() // the child holds its own copy once started
	}
	if tracks.remote {
		if !passthrough {
			// fd 4 is ExtraFiles[1], so fd 3 needs something in it. simcap
			// does not open fd 3 without -hevc.
			null, err := os.Open(os.DevNull)
			if err != nil {
				return nil, err
			}
			defer null.Close()
			cmd.ExtraFiles = []*os.File{null}
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, w) // fd 4
		remoteR = r
		defer w.Close()
	}
	if err := cmd.Start(); err != nil {
		if altR != nil {
			altR.Close()
		}
		if remoteR != nil {
			remoteR.Close()
		}
		return nil, fmt.Errorf("start simcap %s: %w", bin, err)
	}

	s := &simStream{
		cmd:    cmd,
		stdin:  stdin,
		out:    stdout,
		stderr: stderr,
		frames: make(chan target.Frame, 64),
		exited: make(chan struct{}),
	}
	go func() { _ = cmd.Wait(); close(s.exited) }()
	// fd 3 is drained from the start. simcap writes the phone's first
	// keyframe there before it has decoded anything, and that keyframe is
	// larger than a pipe's buffer: unread, it blocks simcap, so the H.264
	// header this function waits for below never comes.
	if altR != nil {
		s.alt = make(chan target.Frame, 64)
		go s.pumpPassthrough(altR)
	}

	// fd 4 likewise: its first keyframe fills a pipe before the H.264 header
	// below has been read.
	if remoteR != nil {
		s.remote = make(chan target.Frame, 64)
		go s.pumpRemote(remoteR)
	}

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
	case <-ctx.Done():
		r.err = ctx.Err()
	case <-time.After(simcapStartBudget):
		r.err = fmt.Errorf("no stream header in %s", simcapStartBudget)
	}
	if r.err != nil {
		s.Close()
		return nil, fmt.Errorf("simcap %s: %w%s", udid, r.err, stderr.suffix())
	}
	if r.hdr.DeviceName != "" {
		name = r.hdr.DeviceName
	}
	s.meta = target.Meta{Codec: r.hdr.Codec, Width: r.hdr.Width, Height: r.hdr.Height, Name: name}
	go s.pump()
	return s, nil
}

// pumpPassthrough reads the second track. Its header comes with the phone's
// first keyframe, after Open has returned, and its size is not used: a viewer
// is told the H.264 track's, which is the space touches are in, and decodes
// the picture at whatever size its own parameter sets give.
func (s *simStream) pumpPassthrough(r *os.File) {
	defer close(s.alt)
	defer r.Close()
	hdr, err := scrcpy.ReadStreamHeader(r)
	if err != nil {
		return
	}
	fmt.Fprintf(simcapLog, "simcap passthrough: %s %dx%d\n", hdr.Codec, hdr.Width, hdr.Height)
	waitKey := false
	for {
		ph, err := scrcpy.ReadPacketHeader(r)
		if err != nil {
			return
		}
		buf := make([]byte, ph.Size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return
		}
		// Never blocks: a stalled reader here stalls simcap's receive
		// queue, and with it the H.264 track every other viewer is on. A
		// stream nobody reads (one the session relaunched onto) drops
		// everything; a reader that fell behind resumes at a keyframe.
		f := target.Frame{PTS: ph.PTS, Key: ph.Key, Config: ph.Config, Data: buf, Captured: time.Now()}
		if waitKey && !f.Key && !f.Config {
			continue
		}
		select {
		case s.alt <- f:
			waitKey = false
		default:
			waitKey = true
		}
	}
}

// Passthrough implements PassthroughStream.
func (s *simStream) Passthrough() <-chan target.Frame {
	if s.alt == nil {
		return nil
	}
	return s.alt
}

// PassthroughCodec implements PassthroughStream.
func (s *simStream) PassthroughCodec() string { return "h265" }

// simStream is simcap's stdout read as a scrcpy video socket.
type simStream struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    io.Reader
	stderr *tailBuffer
	frames chan target.Frame
	exited chan struct{}
	// alt is the passthrough track from fd 3, nil when simcap was not asked
	// for one.
	alt chan target.Frame
	// remote is the remote track from fd 4, nil when simcap was not asked
	// for one (remote.go).
	remote chan target.Frame

	metaMu sync.RWMutex
	meta   target.Meta

	inMu sync.Mutex // serializes writes to stdin

	errMu sync.Mutex
	err   error

	closeOnce sync.Once
	closing   atomic.Bool

	// sim and in are the device's input, shared with /api/input: a
	// simulator's or a physical iPhone's. Nil when the stream was opened
	// without one.
	sim simcapInputOwner
	in  *simInput
	// route, when set, is what input lines go through instead of in: a
	// physical iPhone's, which sends touches below iOS 27 to the XCUITest
	// runner. oneFinger drops a second finger, which that runner lacks.
	route     func(ctx context.Context, budget time.Duration, format string, a ...any) (string, error)
	oneFinger bool

	// live is whether this simcap build takes simcapSetBitRate on stdin.
	live bool
	// resize is whether it takes simcapSetMaxSize, and maxSize the last size
	// sent, 0 for the one it was opened with. maxSize is guarded by inMu.
	resize  bool
	maxSize int

	// clip is the pasteboard watcher running beside the video, nil for a
	// simcap build without one.
	clip *simPasteboard

	touchMu sync.Mutex
	fingers []finger // down, in the order they landed; at most two

	// screenW and screenH are the framebuffer's size as simcap's `size`
	// answered it, read against a picture of forW x forH. Under touchMu.
	screenW, screenH int
	forW, forH       int

	// wheel is the finger a wheel or trackpad scroll holds down
	// (simscroll.go). Under touchMu.
	wheel wheelFinger
}

type finger struct {
	id   uint64
	x, y int32
}

func (s *simStream) Meta() target.Meta {
	s.metaMu.RLock()
	defer s.metaMu.RUnlock()
	return s.meta
}

func (s *simStream) Frames() <-chan target.Frame { return s.frames }

func (s *simStream) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

func (s *simStream) pump() {
	defer close(s.frames)
	for {
		ph, err := scrcpy.ReadPacketHeader(s.out)
		if err == nil {
			buf := make([]byte, ph.Size)
			if _, err = io.ReadFull(s.out, buf); err == nil {
				if ph.Config {
					s.noteConfig(buf)
				}
				s.frames <- target.Frame{PTS: ph.PTS, Key: ph.Key, Config: ph.Config, Data: buf, Captured: time.Now()}
				continue
			}
		}
		if !s.closing.Load() {
			<-s.exited
			s.errMu.Lock()
			s.err = fmt.Errorf("simcap ended: %w%s", err, s.stderr.suffix())
			s.errMu.Unlock()
		}
		return
	}
}

// noteConfig follows the picture's size from each parameter set, as a
// device stream does: simcap starts a new encoder session when the
// framebuffer changes shape and sends a fresh SPS rather than a new header.
func (s *simStream) noteConfig(data []byte) {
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

// RequestKeyframe sends simcap scrcpy's TYPE_RESET_VIDEO byte.
func (s *simStream) RequestKeyframe() error {
	var buf [scrcpy.ResetVideoMessageLen]byte
	n, err := scrcpy.EncodeResetVideo(buf[:])
	if err != nil {
		return err
	}
	s.inMu.Lock()
	defer s.inMu.Unlock()
	_, err = s.stdin.Write(buf[:n])
	return err
}

// simcapSetBitRate is simcap's stdin command for a live bitrate change: this
// byte, then the rate as a big-endian u32 in bits per second. It sits outside
// scrcpy's opcodes, 0 to 22 as of 4.1, so it cannot be mistaken for one.
const simcapSetBitRate = 0x80

func (s *simStream) LiveBitRate() bool { return s.live }

// SetBitRate changes the encoder's average bitrate without restarting it, so
// no viewer waits for a keyframe and nothing overlaps.
func (s *simStream) SetBitRate(bps int) error {
	if !s.live {
		return fmt.Errorf("simcap %s: %w", s.cmd.Path, errors.ErrUnsupported)
	}
	if bps <= 0 || bps > math.MaxUint32 {
		return fmt.Errorf("simcap: bitrate %d out of range", bps)
	}
	var buf [5]byte
	buf[0] = simcapSetBitRate
	binary.BigEndian.PutUint32(buf[1:], uint32(bps))
	s.inMu.Lock()
	defer s.inMu.Unlock()
	_, err := s.stdin.Write(buf[:])
	return err
}

// simcapSetMaxSize is simcap's stdin command for a live size change: this
// byte, then the longest edge as a big-endian u16, 0 for the -maxsize flag's.
const simcapSetMaxSize = 0x81

func (s *simStream) LiveResize() bool { return s.resize }

// SetMaxSize changes the longest edge simcap encodes at. simcap rebuilds its
// encoder only when the size changes, and the next frame is a keyframe with
// the new SPS; noteConfig and the input rescale follow it as they do a
// rotation. A size equal to the last one sent writes nothing.
func (s *simStream) SetMaxSize(px int) error {
	if !s.resize {
		return fmt.Errorf("simcap %s: %w", s.cmd.Path, errors.ErrUnsupported)
	}
	if px < 0 || px > math.MaxUint16 {
		return fmt.Errorf("simcap: maxsize %d out of range", px)
	}
	s.inMu.Lock()
	defer s.inMu.Unlock()
	if px == s.maxSize {
		return nil
	}
	var buf [3]byte
	buf[0] = simcapSetMaxSize
	binary.BigEndian.PutUint16(buf[1:], uint16(px))
	if _, err := s.stdin.Write(buf[:]); err != nil {
		return err
	}
	s.maxSize = px
	return nil
}

// Close ends simcap by closing its stdin, which it exits on in under 10ms, and
// kills it if it has not gone within a second.
func (s *simStream) Close() error {
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		if s.clip != nil {
			s.clip.stop()
		}
		s.inMu.Lock()
		_ = s.stdin.Close()
		s.inMu.Unlock()
		select {
		case <-s.exited:
		case <-time.After(time.Second):
			_ = target.SignalGroup(s.cmd.Process.Pid, syscall.SIGKILL)
			<-s.exited
		}
	})
	return nil
}

// simcapLog is where simcap's stderr is echoed: the server's own stderr,
// which is loupe-run.log under launchd.
var simcapLog io.Writer = os.Stderr

// simcapStderr is a simcap process's stderr: kept for errors and echoed to
// simcapLog a line at a time under the device's id. Kept only, a -phone
// waiting on the camera prompt said so nowhere a person could read while
// it waited.
func simcapStderr(id string) *tailBuffer {
	return &tailBuffer{max: 4096, echo: simcapLog, id: id}
}

// tailBuffer keeps the last max bytes written to it, so an error can quote
// what simcap said last without holding a long session's log.
type tailBuffer struct {
	mu   sync.Mutex
	max  int
	b    []byte
	echo io.Writer // nil keeps the tail only
	id   string
	part []byte // an echoed line not yet ended
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = t.b[over:]
	}
	if t.echo != nil {
		t.part = append(t.part, p...)
		for {
			i := bytes.IndexByte(t.part, '\n')
			if i < 0 {
				break
			}
			line := strings.TrimPrefix(string(t.part[:i]), "simcap: ")
			fmt.Fprintf(t.echo, "simcap %s: %s\n", t.id, line)
			t.part = t.part[i+1:]
		}
		if len(t.part) > t.max {
			t.part = t.part[:0]
		}
	}
	return len(p), nil
}

// suffix is the last line simcap wrote, as ": line", or "".
func (t *tailBuffer) suffix() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.b)), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return ": " + last
	}
	return ""
}

var (
	_ target.Target    = (*Simulator)(nil)
	_ target.Booter    = (*Simulator)(nil)
	_ target.Describer = (*Simulator)(nil)

	_ target.Actuator      = (*Simulator)(nil)
	_ target.ButtonPresser = (*Simulator)(nil)
	_ target.ScreenSizer   = (*Simulator)(nil)
	_ target.Screenshotter = (*Simulator)(nil)
	_ target.Inspector     = (*Simulator)(nil)
	_ target.Launcher      = (*Simulator)(nil)
	_ target.URLOpener     = (*Simulator)(nil)
	_ target.Stream        = (*simStream)(nil)
	_ target.LiveBitRater  = (*simStream)(nil)
	_ target.LiveResizer   = (*simStream)(nil)
)
