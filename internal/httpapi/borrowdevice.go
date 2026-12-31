package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func (s *Server) resolveCreate(ctx context.Context, q *BorrowSpec) error {
	var p DevicePlatform
	c := s.devs
	switch {
	case c != nil && q.Platform == "ios" && c.iosOffered():
		p = c.iosPlatform(ctx)
	case c != nil && q.Platform == "android" && c.androidOffered():
		p = c.androidPlatform()
	default:
		return errors.New("creating devices on this platform is unavailable")
	}
	for _, v := range p.OS {
		if v.Label == q.OS || q.Platform == "ios" && v.Label == "iOS "+q.OS {
			q.OS = v.ID
			break
		}
	}
	for _, v := range p.Devices {
		if v.Label == q.Device {
			q.Device = v.ID
			break
		}
	}
	if q.Device == "" || !slices.Contains(p.Pairs[q.OS], q.Device) {
		return errors.New("choose a compatible os and device from GET /api/devices/options")
	}
	return nil
}

// Look only at local virtual devices. Don't wake devices or describe physical
// phones while deciding who gets the next place in the queue.
func (s *Server) borrowCandidates(q BorrowRequest) []string {
	if q.Target != "" {
		return []string{q.Target}
	}
	spec := q.Match
	if spec == nil {
		return nil
	}
	avds := map[string]android.AVD{}
	if spec.Platform == "android" && s.devs != nil {
		list, _ := android.ScanAVDs(s.devs.cfg.AVDHome)
		for _, a := range list {
			avds[a.Name] = a
		}
	}
	m := s.mgr
	m.mu.Lock()
	defer m.mu.Unlock()
	var up, down []string
	for id, t := range m.targets {
		if !localBorrowID(id) || m.unavailable(id, t) != nil {
			continue
		}
		switch v := t.(type) {
		case *ios.Simulator:
			info := v.Info()
			model := strings.TrimPrefix(info.DeviceType, "com.apple.CoreSimulator.SimDeviceType.")
			if spec.Platform != "ios" || spec.OS != "" && spec.OS != info.OSVersion && spec.OS != info.Runtime || spec.Device != "" && spec.Device != info.DeviceType && strings.ReplaceAll(spec.Device, " ", "-") != model {
				continue
			}
		case *android.Emulator:
			// A different server can delete an AVD after discovery. The
			// picker retains that id until restart. Don't try to boot it.
			a, installed := avds[v.AVD()]
			if !installed && v.BootsOnOpen() {
				continue
			}
			if spec.Platform != "android" || spec.OS != "" && spec.OS != strconv.Itoa(a.APILevel) || spec.Device != "" && spec.Device != a.Device {
				continue
			}
		default:
			continue
		}
		if t.(target.Booter).BootsOnOpen() {
			down = append(down, id)
		} else {
			up = append(up, id)
		}
	}
	slices.Sort(up)
	slices.Sort(down)
	return append(up, down...)
}

func (b borrowRow) request() *http.Request {
	r, _ := http.NewRequest("POST", "/api/devices/boot?target="+url.QueryEscape(b.Target)+"&wait="+bootWaitMax.String(), nil)
	r.Header.Set(HeaderAgent, b.Agent)
	r.Header.Set(HeaderSession, b.Session)
	return r
}

func (s *Server) assignBorrow(b *borrowRow, reserved map[string]bool) bool {
	sc, ok := s.borrowScope(b)
	if !ok {
		return false
	}
	ids := []string{b.Target}
	if b.Target == "" {
		ids = s.borrowCandidates(b.Request)
	}
	for _, id := range ids {
		if sc != nil && !sc.Matches(id) {
			continue
		}
		if reserved[id] || !localBorrowID(id) || s.claims.isHandsOff(id) || s.lifeInFlight(id) {
			continue
		}
		t, ok := s.mgr.RegisteredTarget(id)
		if !ok || t.ID() != id {
			continue
		}
		if _, ok := t.(target.Starter); !ok {
			continue
		}
		if sess, ok := s.mgr.Session(id); ok {
			if allowed, _, _ := sess.AgentInput(b.Agent, b.Session); !allowed {
				continue
			}
		}
		got, _, err := s.claims.takeAvailable(id, b.Agent, b.Session, b.Request.Link, true)
		if err != nil || got == nil {
			continue
		}
		b.Target, b.Since, b.State = id, got.Since, "booting"
		if e, ok := t.(*android.Emulator); ok {
			b.Slim = e.SlimEnabled()
		} else {
			b.Slim = s.mgr.simSlim.Load()
		}
		return true
	}
	return false
}

const borrowMarker = "loupe-borrow.id"

func (s *Server) createBorrow(b *borrowRow) error {
	c := s.devs
	if c == nil {
		return errors.New("device creation unavailable")
	}
	q := b.Request.Create
	if c.nameTaken(q.Platform, b.Name) {
		return errors.New("device name already in use")
	}
	dir := filepath.Join(c.cfg.AVDHome, b.Name+".avd")
	if q.Platform == "android" {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			return errors.New("AVD directory already exists")
		}
	}
	b.Creating = true
	if err := s.saveBorrow(*b); err != nil {
		return err
	}
	done := make(chan string, 1)
	_, err := c.startJob(CreateDeviceRequest{Platform: q.Platform, OS: q.OS, Device: q.Device, Name: b.Name}, func(id string) error {
		if q.Platform == "ios" {
			b.Created = strings.TrimPrefix(id, "sim:")
		} else {
			if err := os.WriteFile(filepath.Join(dir, borrowMarker), []byte(b.ID), 0600); err != nil {
				return err
			}
			b.Created = dir
		}
		b.Target = id
		return s.saveBorrow(*b)
	}, done)
	if errors.Is(err, errCreating) {
		b.Creating = false
		return err
	}
	if err != nil {
		return err
	}
	if failure := <-done; failure != "" {
		return errors.New(failure)
	}
	if !s.assignBorrow(b, nil) {
		return errors.New("new device could not be claimed")
	}
	return s.saveBorrow(*b)
}

func (s *Server) runBorrow(b *borrowRow, fresh bool) error {
	// Holding the job lock in an in-flight state means the previous worker
	// exited. Never repeat a create or a snapshot load with an unknown result.
	if !fresh && (b.State != "creating" || b.Creating || b.Created != "") {
		if b.State == "ready" && b.live(s) {
			return nil
		}
		if b.Outcome == "" {
			b.Outcome = "expired"
		}
		return s.cleanupBorrow(b)
	}
	if _, ok := s.borrowScope(b); !ok {
		return s.failBorrow(b, "scopeEnded", "borrow scope ended")
	}
	if b.State == "creating" {
		if s.devs != nil {
			if j, ok := s.devs.slot.last(); ok && !j.done {
				return nil
			}
		}
		err := s.createBorrow(b)
		if errors.Is(err, errCreating) {
			return s.saveBorrow(*b)
		}
		if err != nil {
			return s.failBorrow(b, "createFailed", err.Error())
		}
	}
	if !b.live(s) {
		return s.failBorrow(b, "claimLost", "borrow claim ended")
	}
	r := b.request()
	w := &stepRecorder{header: http.Header{}, code: 200}
	s.claimTaken(w, r, b.Target, &ClaimInfo{Agent: b.Agent, Session: b.Session})
	if w.code >= 300 {
		return s.failBorrow(b, "claimFailed", w.body.String())
	}
	w = &stepRecorder{header: http.Header{}, code: 200}
	s.bootDevice(w, r, func(running bool) error {
		// Discovery can lag a boot started outside this server. Record
		// shutdown responsibility only when the live probe agrees.
		b.Booted = !running
		if b.Booted && !b.Disposable {
			t, _ := s.mgr.RegisteredTarget(b.Target)
			if reporter, ok := t.(target.BootReporter); ok {
				status := reporter.BootStatus(r.Context())
				b.Booted = !status.ProcessAlive && (strings.HasPrefix(b.Target, "avd:") || status.SimState == "Shutdown")
			}
		}
		return s.saveBorrow(*b)
	})
	if w.code >= 300 {
		return s.failBorrow(b, "bootFailed", w.body.String())
	}
	if name := b.Request.Snapshot; name != "" {
		if !b.live(s) {
			return s.failBorrow(b, "claimLost", "borrow claim ended")
		}
		b.State = "restoring"
		if err := s.saveBorrow(*b); err != nil {
			return err
		}
		w = &stepRecorder{header: http.Header{}, code: 200}
		s.handleSnapshotLoad(w, r, name)
		if w.code >= 300 {
			return s.failBorrow(b, "snapshotFailed", w.body.String())
		}
	}
	if !b.live(s) {
		return s.failBorrow(b, "claimLost", "borrow claim ended")
	}
	if err := s.claims.markBorrowed(b); err != nil {
		return s.failBorrow(b, "claimLost", err.Error())
	}
	b.State = "ready"
	return s.saveBorrow(*b)
}

func (s *Server) failBorrow(b *borrowRow, code, msg string) error {
	b.Outcome, b.FailureCode, b.FailureMessage = "failed", code, msg
	return s.cleanupBorrow(b)
}

// Re-read the platform inventory. A cached picker label can outlive a rename.
func (s *Server) ownedBorrow(ctx context.Context, b *borrowRow) (bool, error) {
	if !b.Disposable || b.Request.Create == nil || b.Created == "" || !strings.HasPrefix(b.Name, "loupe-borrow-") {
		return false, nil
	}
	c := s.devs
	if c == nil {
		return false, errors.New("device inventory unavailable")
	}
	switch b.Request.Create.Platform {
	case "ios":
		if b.Target != ios.SimulatorID(b.Created) {
			return false, nil
		}
		sims, err := c.listSims(ctx)
		if err != nil {
			return false, err
		}
		for _, sim := range sims {
			if sim.UDID == b.Created {
				return sim.Name == b.Name, nil
			}
		}
	case "android":
		if b.Target != "avd:"+b.Name || b.Created != filepath.Join(c.cfg.AVDHome, b.Name+".avd") {
			return false, nil
		}
		return android.BorrowAVDMatches(c.cfg.AVDHome, b.Name, b.Created, b.ID)
	}
	return false, nil
}
