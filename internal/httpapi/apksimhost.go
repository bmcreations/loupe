package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"
)

// apksimPlatform is the platform id GET /api/devices/options lists and POST
// /api/devices takes for an apksim simulator.
const apksimPlatform = "apksim"

// apksimOSID is the one os id the apksim platform offers: the API level of
// the Android 17 image every simulator runs.
var apksimOSID = strconv.Itoa(android.ApksimAPILevel)

// APKSimHost connects loupe's apksim simulators to the manager: it lists a
// row per simulator file while the setting is on and the CLI supports
// apksim, creates new ones, and unlists and stops them all when the setting
// goes off. The files and sandboxes stay on disk throughout.
type APKSimHost struct {
	rt *android.ApksimRuntime
	// ctx outlives every request: stops and adoptions run on it.
	ctx context.Context
	// offered is AndroidTools.APKSimOffered: the setting is on and the CLI
	// has the apksim command.
	offered func() bool
	// support is offered and whether that answer is known: AndroidTools'
	// APKSimSupport once SetAPKSimHost wires it, otherwise offered, always
	// known. Rows are unlisted only on a known "not offered".
	support func() (offered, known bool)
	// packDir is the installed engine pack, "" while it is not on disk.
	packDir func() string
	// adopt picks up engines a previous loupe started. Tests replace it.
	adopt func(context.Context) ([]string, error)
	// spawn runs work that must not hold up its caller: the stop after the
	// setting goes off, and the first listing after it comes on. Tests run
	// it inline.
	spawn func(func())
	// onAdopt runs after each adoption pass, with mu released. Nil means
	// nothing runs.
	onAdopt func()

	// mu orders the setting's changes against listings, so a listing never
	// puts a row back while the setting goes off.
	mu sync.Mutex
	// on is the setting as last applied.
	on bool
	// adopted is true once this run of the setting has adopted engines.
	adopted bool
	// live is true while the runtime accepts boots for listed rows: from a
	// listing until the setting goes off or support goes away.
	live bool
	// run counts the setting's changes to on, so a files check knows whether
	// the run it started for is still the current one.
	run uint64
	// filesChecked is true once this run of the setting has checked the
	// video helper files.
	filesChecked bool
	// stopping is closed when the stop the last change to off started has
	// ended; nil when none is in flight.
	stopping chan struct{}
}

// NewAPKSimHost returns a host for rt with the setting off: no row lists and
// no simulator boots until SetAPKSim turns it on.
func NewAPKSimHost(ctx context.Context, rt *android.ApksimRuntime, offered func() bool, packDir func() string) *APKSimHost {
	if packDir == nil {
		packDir = func() string { return "" }
	}
	rt.SetEnabled(false)
	return &APKSimHost{
		rt:      rt,
		ctx:     ctx,
		offered: offered,
		support: func() (bool, bool) { return offered(), true },
		packDir: packDir,
		adopt:   rt.AdoptAll,
		spawn:   func(f func()) { go f() },
	}
}

// OnAdopt sets f to run after each adoption pass, whatever it adopted, with
// the host's lock released, and after each boot that adopts an engine. main
// passes adb's last listing through the device sync again: an adopted
// engine's serial was dropped as a droidsim instance nothing owned, and adb
// sends no new listing for it. Call before SetAPKSim.
func (h *APKSimHost) OnAdopt(f func()) {
	h.onAdopt = f
	h.rt.OnAdopt(f)
}

// SetAPKSimHost enables apksim rows and the apksim platform. Call SetAPKSim
// after to apply the setting.
// With AndroidTools set, rows follow its APKSimSupport, which knows when an
// answer is still pending; call SetAndroidTools first.
func (s *Server) SetAPKSimHost(h *APKSimHost) {
	s.apksim = h
	if s.android != nil {
		h.support = s.android.APKSimSupport
	}
	s.mgr.SetAPKSimRescan(func(string) bool { return s.syncAPKSim() })
}

// SetAPKSim applies the apksim setting, on every config change; only a
// change from what it last applied does anything. Turning it on lists the
// simulators in the background. Turning it off unlists every apksim row
// before it returns, a claimed or booting one included, releases their
// claims, and stops the simulators in the background.
func (s *Server) SetAPKSim(on bool) {
	if s.android != nil {
		s.android.SetAPKSim(on)
	}
	h := s.apksim
	if h == nil {
		return
	}
	h.mu.Lock()
	was := h.on
	h.on = on
	if on {
		if !was {
			h.run++
			h.filesChecked = false
		}
		h.mu.Unlock()
		if !was {
			h.spawn(func() { s.syncAPKSim() })
		}
		return
	}
	defer h.mu.Unlock()
	if !was {
		return
	}
	s.unlistAPKSim(h, "the setting went off")
}

// unlistAPKSim refuses new boots, unlists every apksim row, a claimed or
// booting one included, releases their claims, and stops the simulators in
// the background. Call with h.mu held.
func (s *Server) unlistAPKSim(h *APKSimHost, why string) {
	// Refuse new boots first, so a request that resolved its target before
	// the unlist cannot start one after the stop.
	h.rt.SetEnabled(false)
	h.adopted, h.live = false, false
	for _, id := range s.mgr.APKSimIDs() {
		s.mgr.UnregisterAs(id, "deleted")
		s.claims.drop(id, "deleted")
		s.txns.drop(id)
	}
	done := make(chan struct{})
	h.stopping = done
	h.spawn(func() {
		defer close(done)
		if err := h.rt.StopAll(h.ctx); err != nil {
			log.Printf("apksim: stop after %s: %v", why, err)
		}
	})
}

// SyncAPKSim lists any apksim simulator not yet a row, for after an install
// or an upgrade of the CLI. A CLI known not to support apksim, after a
// downgrade, unlists them all and stops them, as the setting going off does.
func (s *Server) SyncAPKSim() { s.syncAPKSim() }

// syncAPKSim registers a row per simulator file while the setting is on and
// apksim is offered, then adopts engines a previous loupe started, once per
// run of the setting. A known "not offered" unlists the rows; an unknown one
// leaves them as they are. It reports whether it registered a row.
func (s *Server) syncAPKSim() bool {
	h := s.apksim
	if h == nil {
		return false
	}
	h.checkVideoFiles()
	adopted := false
	// Registered first, so it runs after the unlock below.
	defer func() {
		if adopted && h.onAdopt != nil {
			h.onAdopt()
		}
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.on {
		return false
	}
	// A new boot must not start under the stop of a quick off and on.
	if h.stopping != nil {
		<-h.stopping
		h.stopping = nil
	}
	offered, known := h.support()
	if !offered {
		if known && (h.live || len(s.mgr.APKSimIDs()) > 0) {
			s.unlistAPKSim(h, "the android CLI dropped apksim")
		}
		return false
	}
	h.rt.SetEnabled(true)
	h.live = true
	scannedAt := time.Now()
	sims, err := h.rt.Store().List()
	if err != nil {
		log.Printf("apksim: list simulators: %v", err)
		return false
	}
	added := false
	for _, sim := range sims {
		if s.mgr.RegisterScanned(android.NewAPKSim(h.rt, sim), scannedAt) {
			added = true
		}
	}
	if !h.adopted {
		h.adopted, adopted = true, true
		if names, err := h.adopt(h.ctx); err != nil {
			log.Printf("apksim: adopt running simulators: %v", err)
		} else if len(names) > 0 {
			log.Printf("apksim: adopted %s", strings.Join(names, ", "))
		}
	}
	return added
}

// checkVideoFiles runs the video helper files check once per run of the
// setting, before syncAPKSim lists a row, so a missing or replaced helper
// shows on every row without waiting for a boot. It runs without mu held: the
// check can take 25 s, and turning the setting off must not wait on it.
func (h *APKSimHost) checkVideoFiles() {
	h.mu.Lock()
	run, need := h.run, h.on && !h.filesChecked && h.offered()
	h.mu.Unlock()
	if !need {
		return
	}
	_ = h.rt.Video().CheckFiles(h.ctx)
	if h.ctx.Err() != nil {
		return // cut short: check again next time
	}
	h.mu.Lock()
	if h.run == run {
		h.filesChecked = true
	}
	h.mu.Unlock()
}

// apksimOffered reports whether the apksim platform is offered now.
func (s *Server) apksimOffered() bool {
	h := s.apksim
	if h == nil {
		return false
	}
	h.mu.Lock()
	on := h.on
	h.mu.Unlock()
	return on && h.offered()
}

// apksimPlatformOptions is the apksim platform of GET /api/devices/options:
// the one Android 17 image and the profiles the installed pack carries.
func (h *APKSimHost) platformOptions() DevicePlatform {
	p := DevicePlatform{
		ID:       apksimPlatform,
		Label:    "Android Simulator (apksim)",
		OS:       []DeviceOS{{ID: apksimOSID, Label: "Android " + android.ApksimOSVersion, Detail: "API " + apksimOSID}},
		NameRule: android.ApksimNameRule,
	}
	for _, pr := range android.ApksimOfferedProfiles(h.packDir()) {
		p.Devices = append(p.Devices, DeviceModel{
			ID:    pr.ID,
			Label: pr.Label,
			Group: pr.Group,
			Size:  fmt.Sprintf("%d × %d", pr.Width, pr.Height),
		})
	}
	return p
}

// apksimNames lists the simulator files' names, for existingNames.apksim.
func (h *APKSimHost) names() []string {
	sims, err := h.rt.Store().List()
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(sims))
	for _, sim := range sims {
		out = append(out, sim.Name)
	}
	return out
}

// createAPKSim writes a new simulator's file and lists its row, stopped.
func (s *Server) createAPKSim(name, profile string) (string, error) {
	h := s.apksim
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.on {
		return "", errAPKSimOff
	}
	sim, err := h.rt.Store().Create(name, profile)
	if err != nil {
		return "", err
	}
	a := android.NewAPKSim(h.rt, sim)
	s.mgr.Register(a)
	return a.ID(), nil
}

var errAPKSimOff = errors.New("apksim simulators are turned off")
