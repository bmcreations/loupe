package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/android/apksim"

	"github.com/bmcreations/loupe/internal/target"
)

// deviceLifeTimeout bounds one shutdown or delete. An emulator's console
// kill and a simctl shutdown both finish in seconds; a wedged one should
// answer 502 rather than hold the request.
const deviceLifeTimeout = 45 * time.Second

// lifeManaged reports whether a target id (local or owner id) is a managed
// virtual device that supports boot and shutdown.
func lifeManaged(id string) bool {
	return strings.HasPrefix(id, "avd:") || strings.HasPrefix(id, "sim:") || strings.HasPrefix(id, apksim.Prefix) || strings.HasPrefix(id, apksim.GlosPrefix)
}

// deviceActions is which picker actions a target offers. The client's
// rowActions in web/drawer.js is the same rule; keep them together.
func deviceActions(ti TargetInfo) []string {
	if ti.State == "creating" || !ti.Available {
		return nil
	}
	if ti.Server != "" {
		ownerID := strings.TrimPrefix(ti.ID, ti.Server+"/")
		if !lifeManaged(ownerID) || ti.BootsOnOpen {
			return nil
		}
		if strings.HasPrefix(ownerID, "avd:") {
			return []string{"save", "shutdown"}
		}
		return []string{"shutdown"}
	}
	if !lifeManaged(ti.ID) {
		return nil
	}
	if strings.HasPrefix(ti.ID, apksim.GlosPrefix) {
		// A row is an APK file loupe does not own, so there is no delete.
		if ti.BootsOnOpen {
			return nil
		}
		return []string{"shutdown"}
	}
	avd := strings.HasPrefix(ti.ID, "avd:")
	if ti.BootsOnOpen {
		if avd {
			return []string{"reset", "delete"}
		}
		return []string{"delete"}
	}
	if avd {
		return []string{"save", "shutdown", "delete"}
	}
	return []string{"shutdown", "delete"}
}

// peerHumanPicker reports whether a boot or shutdown request arrived from a
// peer hub on behalf of a human picker without an active stream (no agent,
// session, or viewer headers). On the owner, this matches local human picker
// behavior so a person at the hub can boot or shut down a peer device claimed
// by an agent.
func (s *Server) peerHumanPicker(r *http.Request, c inputCaller) bool {
	if c.viewer != 0 || c.person || c.agent != "" || c.session != "" {
		return false
	}
	if strings.TrimSpace(r.Header.Get(HeaderViewer)) != "" {
		return false
	}
	if r.Header.Get(HeaderPeerHop) != "" {
		return true
	}
	cred := credOf(r)
	return cred.session != nil && cred.session.Kind == pairing.KindPeer
}

// handleDevices serves /api/devices: POST creates, DELETE deletes.
func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.handleDeleteDevice(w, r)
		return
	}
	s.handleCreateDevice(w, r)
}

// handleDeviceShutdown is POST /api/devices/shutdown?target=[&save=1]. With
// save=1 it saves the AVD's state as the one every later boot starts from
// before it stops it.
func (s *Server) handleDeviceShutdown(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("save") == "1" {
		s.deviceLife(w, r, "save")
		return
	}
	s.deviceLife(w, r, "shutdown")
}

// handleDeviceReset is POST /api/devices/reset?target=avd:<name>.
func (s *Server) handleDeviceReset(w http.ResponseWriter, r *http.Request) {
	s.deviceLife(w, r, "reset")
}

// handleDeleteDevice is DELETE /api/devices?target=.
func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	s.deviceLife(w, r, "delete")
}

// deviceLife shuts down or deletes the target, arbitrated and traced like
// /api/input. Viewers are told first, so a person watching sees "is shut
// down" rather than a dropped stream, and a reconnect is refused while the
// device is going away. A failure lifts that refusal again, since the device
// is still there.
func (s *Server) deviceLife(w http.ResponseWriter, r *http.Request, action string) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	c := s.inputCaller(r, id)
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerDeviceLife(w, r, pt, action, c)
		return
	}
	if s.peerHumanPicker(r, c) {
		c.person = true
	}
	refuse := func(status int, resp ErrorResponse) {
		s.traceInputWith(r, id, action, c, nil, map[string]any{"outcome": "refused", "code": resp.Code})
		writeJSON(w, status, resp)
	}
	ti, listed := s.mgr.Info(r.Context(), id)
	booting := action == "shutdown" && !lifeAllowed(ti, action) && bootInProgress(r.Context(), t, ti)
	if !lifeAllowed(ti, action) && !booting {
		reason := notSupportedReason(ti, id, action)
		if !listed {
			reason = fmt.Sprintf("%s is not in the target list", id)
		}
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: reason, Code: ErrCodeNotSupported})
		return
	}
	// A second request would lift or replace the first one's reopen guard
	// while its Stop or Delete is still running.
	if !s.lifeBegin(id) {
		refuse(http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is already being shut down or deleted", id),
			Code:  ErrCodeBusy,
		})
		return
	}
	// lifeBusy ends before the stop reservation, so a waiter granted the
	// claim as the reservation ends is not refused by lifeInFlight.
	unreserve := func() {}
	defer func() {
		s.lifeEnd(id)
		unreserve()
	}()
	if s.recordings != nil {
		if m, busy := s.recordings.ActiveFor(id); busy {
			refuse(http.StatusConflict, ErrorResponse{
				Error: fmt.Sprintf("target %q is already recording as %s", id, m.ID),
				Code:  ErrCodeRecording,
				ID:    m.ID,
			})
			return
		}
	}

	if !s.arbitrate(w, r, id, action, c) {
		return
	}
	// Reserved before anything is ended, so a refusal here leaves the
	// device and its viewers as they were. The reservation is in the
	// claims file every server reads: from here until it is released, a
	// claim through any of them is refused 409 busy.
	hold, ok := s.reserveLife(w, r, id, action, c, refuse)
	if !ok {
		return
	}
	unreserve = hold.release
	if c.viewer != 0 || c.person {
		s.lifeViewers.note(id, r.Header.Get(HeaderViewer))
	}

	reason := "shutDown"
	if action == "delete" {
		reason = "deleted"
	}
	platform := "android"
	if strings.HasPrefix(id, "sim:") {
		platform = "ios"
	}

	began := time.Now()
	armed := s.mgr.EndSession(id, reason)
	lifeSessionsEnded(id)
	// Ending the sessions has no bound, so the reservation may have run out
	// during it, and another server may have claimed the target since. The
	// stop goes on only if the reservation still holds, renewed to cover the
	// work from here.
	if err := hold.renew(); err != nil {
		s.mgr.ClearEnded(id, armed)
		if errors.Is(err, errClaimLockBusy) {
			s.traceInputWith(r, id, action, c, nil, map[string]any{"outcome": "refused", "code": ErrCodeClaimLockBusy})
			lockBusy(w, err)
			return
		}
		refuse(http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s: ending its sessions outlasted the %s's reservation, so the device was left running; try again", id, action),
			Code:  ErrCodeBusy,
		})
		return
	}
	// Not the request's context: a phone that drops the connection must not
	// leave a device half shut down.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deviceLifeTimeout)
	defer cancel()
	var err error
	saved := false
	var saveSkipped string
	if action == "delete" {
		// Serialize removal with restores and PUTs so neither can put
		// the old rows back after a new AVD takes this name.
		var unlock func()
		unlock, err = s.restores.lock(id)
		if err == nil {
			defer unlock()
		}
	} else if !booting && (action == "save" || action == "shutdown") {
		var unlock func()
		unlock, err = s.settleSettingsFor(id, true)
		if err == nil {
			defer unlock()
		} else if action == "shutdown" {
			saveSkipped = "settings restore failed, state not saved: " + err.Error()
			err = nil
		} else {
			err = fmt.Errorf("settings restore failed, device left running without saving: %w", err)
		}
	}
	switch {
	case err != nil:
	// Report the failure below and lift the reopen guard.
	case action == "save":
		// Unlike a keep-state save, this one was asked for: if it fails,
		// the device stays up rather than shutting down without it.
		if ws, ok := t.(target.WarmSaver); !ok {
			err = fmt.Errorf("%s has no state to save", id)
		} else if err = ws.SaveWarm(ctx); err == nil {
			saved = true
			if st, ok := t.(target.Stopper); !ok {
				err = fmt.Errorf("%s cannot be shut down", id)
			} else {
				if err = st.Stop(ctx); err == nil {
					s.desk.drop(id)
				}
			}
		}
	case action == "reset":
		if rs, ok := t.(target.Resetter); !ok {
			err = fmt.Errorf("%s has no saved state to reset", id)
		} else {
			err = rs.ResetState(ctx)
		}
	case action == "delete":
		// Delete stops the device first, on both platforms.
		if d, ok := t.(target.Deleter); !ok {
			err = fmt.Errorf("%s cannot be deleted", id)
		} else if err = d.Delete(ctx); err == nil {
			if clearErr := s.restores.store(id, settingsEntry{}); clearErr != nil {
				s.trace.Record(map[string]any{"action": "settingsRestoreFailed", "target": id, "err": clearErr.Error()})
			}
			s.mgr.Unregister(id)
			s.claims.drop(id, "deleted")
			s.txns.drop(id)
			s.desk.drop(id)
		}
	default:
		st, ok := t.(target.Stopper)
		if !ok {
			err = fmt.Errorf("%s cannot be shut down", id)
			break
		}
		// Only a shutdown keeps state: a delete has nothing to resume. A
		// failed save is traced by the target and does not stop the
		// shutdown, which is what was asked for.
		// A boot that never came up has nothing worth resuming, and
		// saving it would make the next quickboot resume a half-booted VM.
		if ss, ok := t.(target.StateSaver); ok && !booting && saveSkipped == "" {
			saved, _ = ss.SaveState(ctx)
		}
		if err = st.Stop(ctx); err == nil {
			s.desk.drop(id)
		}
	}
	// The guard has refused every open since EndSession. A failure lifts it,
	// since the device is still there; a shutdown that worked starts its grace
	// now, when the device is down. A delete's went with Unregister.
	outcome := "ok"
	if err != nil {
		outcome = "error"
		s.mgr.ClearEnded(id, armed)
	} else if action != "delete" {
		s.mgr.FinishEnded(id, armed)
	}
	s.traceInputWith(r, id, action, c, err, map[string]any{
		"platform": platform, "tookMs": time.Since(began).Milliseconds(), "outcome": outcome, "saved": saved,
		"save": action == "save", "saveSkipped": saveSkipped,
	})
	if errors.Is(err, android.ErrStreamLingering) {
		writeJSON(w, http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is still streaming, so its state was not saved; try again", id),
			Code:  ErrCodeBusy,
		})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	if action == "delete" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The action worked, so an earlier open's error is no longer news: it
	// would otherwise outlive a shutdown and name a pid that is gone.
	s.mgr.clearLastErr(id)
	fresh, _ := s.mgr.Info(r.Context(), id)
	fresh.SaveSkipped = saveSkipped
	writeJSON(w, http.StatusOK, fresh)
}

// bootInProgress reports whether an AVD's emulator process is alive though
// the target has not attached, as when a boot outran ?wait= and adb still
// calls it offline, or whether an apksim simulator is still booting. The
// picker offers shutdown only once a device attaches, so without this a
// stuck boot could only be stopped by its pid.
func bootInProgress(ctx context.Context, t target.Target, ti TargetInfo) bool {
	if ti.State == "creating" || !ti.Available {
		return false
	}
	br, ok := t.(target.BootReporter)
	switch {
	case !ok:
		return false
	case strings.HasPrefix(ti.ID, "avd:"):
		return br.BootStatus(ctx).ProcessAlive
	case strings.HasPrefix(ti.ID, apksim.Prefix), strings.HasPrefix(ti.ID, apksim.GlosPrefix):
		return br.BootStatus(ctx).State == "booting"
	}
	return false
}

// bootUnfinisher is a simulator whose boot, started by this server, has not
// finished though simctl may list it Booted: a caller's wait ran out on it.
type bootUnfinisher interface{ BootUnfinished() bool }

// lifeAllowed reports whether the target takes the action. Reset is not a
// picker action: it works on an AVD whether it is running or not, and only
// on a local AVD, since a simulator keeps its state on its own and peer reset
// is off on purpose.
func lifeAllowed(ti TargetInfo, action string) bool {
	if action != "reset" {
		return slices.Contains(deviceActions(ti), action)
	}
	if ti.Server != "" {
		return false
	}
	return strings.HasPrefix(ti.ID, "avd:") && ti.State != "creating" && ti.Available
}

// notSupportedReason says why a target does not offer the action.
func notSupportedReason(ti TargetInfo, id, action string) string {
	checkID := id
	if ti.Server != "" {
		if action == "reset" || action == "delete" {
			return fmt.Sprintf("%s belongs to server %s; %s it there", id, ti.Server, action)
		}
		checkID = strings.TrimPrefix(id, ti.Server+"/")
	}
	switch {
	case action == "save" && !strings.HasPrefix(checkID, "avd:"):
		return fmt.Sprintf("%s is not a loupe AVD; only an AVD keeps a saved start state", id)
	case action == "reset" && !strings.HasPrefix(checkID, "avd:"):
		return fmt.Sprintf("%s is not a loupe AVD; only an AVD keeps a saved state to reset", id)
	case !lifeManaged(checkID):
		return fmt.Sprintf("%s is not a loupe AVD or simulator", id)
	case ti.State == "creating":
		return fmt.Sprintf("%s is still being created", id)
	case !ti.Available:
		return fmt.Sprintf("%s is not available: %s", id, ti.Reason)
	default:
		return fmt.Sprintf("%s is not running, so there is nothing to %s", id, action)
	}
}

// lifeSessionsEnded runs once deviceLife has ended the target's sessions,
// before it renews its reservation. Tests use it to stand in for a slow end.
var lifeSessionsEnded = func(id string) {}

// reserveLife takes deviceLife's stop reservation on id (holdStop), or
// answers the refusal and reports false. A person at a viewer or the picker
// may stop a target an agent holds; an agent only one it holds itself or
// nobody holds, as arbitrate already checked. A claim that landed since then
// is answered as arbitrate answers it.
func (s *Server) reserveLife(w http.ResponseWriter, r *http.Request, id, action string, c inputCaller, refuse func(int, ErrorResponse)) (*stopHold, bool) {
	opts := stopReserveOpts{wait: claimLockWait}
	if c.viewer != 0 || c.person {
		opts.allowClaimed = true
	} else {
		opts.callerKey = callerKey(c.agent, c.session)
	}
	hold, err := s.claims.holdStop(id, opts)
	switch {
	case err == nil:
		return hold, true
	case errors.Is(err, errClaimLockBusy):
		s.traceInputWith(r, id, action, c, nil, map[string]any{"outcome": "refused", "code": ErrCodeClaimLockBusy})
		lockBusy(w, err)
	case errors.Is(err, errTargetClaimed):
		if s.arbitrate(w, r, id, action, c) {
			// The claim ended again since the reservation read it.
			refuse(http.StatusConflict, ErrorResponse{
				Error: fmt.Sprintf("%s was claimed while the %s began; try again", id, action),
				Code:  ErrCodeBusy,
			})
		}
	default:
		refuse(http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is already being shut down or deleted", id),
			Code:  ErrCodeBusy,
		})
	}
	return nil, false
}

// lifeBegin claims the target for one shutdown or delete.
func (s *Server) lifeBegin(id string) bool { return s.mgr.lifeBegin(id) }

// lifeInFlight reports whether a shutdown or delete of the target is running,
// through this server or, as its stop reservation says, through another on
// the machine.
//
// A preview that is preparing a new build counts too, so start=1 and a boot
// leave the reopen guard it armed. A person's shutdown or delete does not
// read this: it reserves the target through lifeBegin.
func (s *Server) lifeInFlight(id string) bool {
	return s.stopInFlight(id) || s.previews.preparing(id)
}

// stopInFlight is lifeInFlight without the preview: a shutdown or delete
// through this server or another.
func (s *Server) stopInFlight(id string) bool {
	return s.mgr.lifeInFlight(id) || (s.claims != nil && s.claims.isStopping(id))
}

// explicitStart reports whether the request carries start=1, and if so lifts
// the target's shut-down reopen guard. It does not lift it while a shutdown or
// delete of the target is still running: EndSession arms the guard before Stop
// finishes, and ClearShutDown also leaves a guard whose shutdown has not
// returned. Both /ws and /wt call it before Acquire.
func (s *Server) explicitStart(r *http.Request, id string) bool {
	return s.startTarget(r.URL.Query().Get("start") == "1", id)
}

// startTarget is explicitStart for a transport with no URL: start is what
// start=1 would have said.
func (s *Server) startTarget(start bool, id string) bool {
	if !start {
		return false
	}
	if !s.lifeInFlight(id) {
		s.mgr.ClearShutDown(id)
	}
	return true
}

// withExplicitStartCtx returns ctx marked with target.WithExplicitStart when
// start was requested by an unscoped caller and no shutdown or delete of id is
// currently running. It lets a peer relay forward QUICOpen.Start once on that
// open without affecting ordinary reconnects.
func (s *Server) withExplicitStartCtx(ctx context.Context, start bool, cred credential, id string) context.Context {
	if start && cred.scope() == nil && !s.lifeInFlight(id) {
		return target.WithExplicitStart(ctx)
	}
	return ctx
}

func (s *Server) lifeEnd(id string) { s.mgr.lifeEnd(id) }

// bootTimeout bounds POST /api/devices/boot. An emulator's own BootBudget is
// three minutes, and a first boot with no snapshot took 20s here; this only
// has to outlast that.
const bootTimeout = 4 * time.Minute

// bootWaitMax caps ?wait= on a boot, and bounds the background boot that
// wait=0 starts.
const bootWaitMax = 15 * time.Minute

// parseBootWait reads a boot's ?wait=. Absent is bootTimeout. Zero means do
// not wait.
func parseBootWait(v string) (time.Duration, error) {
	return parseWait(v, bootTimeout, bootWaitMax)
}

// parseWait reads ?wait= as a Go duration ("90s", "10m") or a bare number of
// seconds, from 0 to max. Absent is def.
func parseWait(v string, def, max time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		secs, serr := strconv.ParseFloat(v, 64)
		if serr != nil {
			return 0, fmt.Errorf("?wait= must be a duration (90s, 10m) or seconds, not %q", v)
		}
		d = time.Duration(secs * float64(time.Second))
	}
	if d < 0 || d > max {
		return 0, fmt.Errorf("?wait= must be between 0 and %s", max)
	}
	return d, nil
}

// handleDeviceBootStatus is GET /api/devices/boot?target=avd:<name> or
// sim:<udid>: how a boot is going (for an AVD: process alive, adb state,
// sys.boot_completed, log path; for a simulator: simctl's state and whether
// `simctl bootstatus` has returned), for polling a boot started with wait=0
// or one that timed out. It reads only; it neither wakes a paused emulator
// nor takes a claim into account.
func (s *Server) handleDeviceBootStatus(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		ctx, cancel := context.WithTimeout(s.peerReadCtx(r.Context(), r, pt), peerCallTimeout)
		defer cancel()
		status, body, retry, err := pt.Forward(ctx, http.MethodGet, "/api/devices/boot", nil, nil)
		if err != nil {
			if !writeOwnerError(w, err) {
				writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
			}
			return
		}
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(rewritePeerObjectID(pt, body))
		return
	}
	br, ok := t.(target.BootReporter)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: fmt.Sprintf("%s has no boot status; only an AVD or a simulator has one", t.ID()), Code: ErrCodeNotSupported,
		})
		return
	}
	writeJSON(w, http.StatusOK, br.BootStatus(r.Context()))
}

// handleDeviceBoot is POST /api/devices/boot?target=: boot an AVD or a
// simulator without opening a stream, and answer once it is up. One already
// running answers the same 200. It is arbitrated like /api/input, and it is
// an explicit start, so it lifts a shut-down reopen guard as start=1 does.
// An AVD booted this way has no session, so the idle pause and shutdown
// count from the boot.
func (s *Server) handleDeviceBoot(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.handleDeviceBootStatus(w, r)
		return
	}
	wait, werr := parseBootWait(r.URL.Query().Get("wait"))
	if werr != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: werr.Error()})
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	id := t.ID()
	c := s.inputCaller(r, id)
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerDeviceBoot(w, r, pt, wait, c)
		return
	}
	if s.peerHumanPicker(r, c) {
		c.person = true
	}
	refuse := func(status int, resp ErrorResponse) {
		s.traceInputWith(r, id, "boot", c, nil, map[string]any{"outcome": "refused", "code": resp.Code})
		writeJSON(w, status, resp)
	}
	ti, listed := s.mgr.Info(r.Context(), id)
	st, starts := t.(target.Starter)
	switch {
	case !listed:
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: fmt.Sprintf("%s is not in the target list", id), Code: ErrCodeNotSupported})
		return
	case !starts || !lifeManaged(id):
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: fmt.Sprintf("%s is not a loupe AVD or simulator", id), Code: ErrCodeNotSupported})
		return
	case ti.State == "creating" || !ti.Available:
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: notSupportedReason(ti, id, "boot"), Code: ErrCodeNotSupported})
		return
	case s.lifeInFlight(id):
		refuse(http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("%s is being shut down, deleted or updated to a new build", id), Code: ErrCodeBusy})
		return
	}
	if !s.arbitrate(w, r, id, "boot", c) {
		return
	}
	// A wait can outlast the claim's lease, and the caller makes no other
	// call while it waits, so the boot holds the caller's claim until it ends.
	// The hold comes first, so a boot refused because another server keeps
	// the claims lock has started nothing.
	unhold, herr := s.claims.hold(id, c.agent, c.session)
	if herr != nil {
		s.traceInputWith(r, id, "boot", c, herr, map[string]any{"outcome": "refused", "code": ErrCodeClaimLockBusy})
		if !lockBusy(w, herr) {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: herr.Error()})
		}
		return
	}
	s.startTarget(true, id)

	platform := "android"
	if strings.HasPrefix(id, "sim:") {
		platform = "ios"
	}
	// The listing behind ti is up to 5s old; a target that can re-read its
	// state does so after arbitration, so a refused boot costs no probe.
	if rf, ok := t.(target.StateRefresher); ok {
		rf.RefreshState(r.Context())
	}
	wasRunning := !ti.BootsOnOpen
	if b, ok := t.(target.Booter); ok {
		wasRunning = !b.BootsOnOpen()
	}
	// A simulator listed Booted whose boot a wait ran out on is not running
	// yet: the boot waits for it to finish.
	if bu, ok := t.(bootUnfinisher); ok && bu.BootUnfinished() {
		wasRunning = false
	}
	began := time.Now()
	if wait == 0 && !wasRunning {
		s.bootInBackground(w, r, id, platform, st, c, began, unhold)
		return
	}
	// Not the request's context, as for a shutdown: a caller that gives up
	// must not leave a boot half done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), max(wait, time.Second))
	defer cancel()
	var finishBoot func()
	if !wasRunning {
		finishBoot = s.mgr.follow.boot(id, c, began)
	}
	err := st.Boot(ctx)
	if err == nil {
		s.settingsReady(id)
	}
	if finishBoot != nil {
		finishBoot()
	}
	unhold()
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	s.traceInputWith(r, id, "boot", c, err, map[string]any{
		"platform": platform, "tookMs": time.Since(began).Milliseconds(), "outcome": outcome, "wasRunning": wasRunning,
	})
	if err != nil {
		// A boot that ran out of ?wait= is not a failed boot: the emulator
		// is still tracked and the error says how to poll it.
		status := http.StatusBadGateway
		if ctx.Err() != nil {
			status = http.StatusGatewayTimeout
		}
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
		return
	}
	s.mgr.clearLastErr(id)
	fresh, _ := s.mgr.Info(r.Context(), id)
	writeJSON(w, http.StatusOK, fresh)
}

// bootInBackground answers 202 with the boot status and finishes the boot on
// its own goroutine, bounded by bootWaitMax. A second wait=0 for a boot
// already running starts nothing more. unhold ends the caller's claim hold
// when the boot does.
func (s *Server) bootInBackground(w http.ResponseWriter, r *http.Request, id, platform string, st target.Starter, c inputCaller, began time.Time, unhold func()) {
	s.bootDetached(r, id, platform, st, c, began, unhold)
	s.writeBootStarted(w, r, id, platform, st)
}

// bootDetached starts st's boot on its own goroutine, bounded by
// bootWaitMax, unless one for id is already running. unhold ends the
// caller's claim hold when the boot does. /api/preview/start's prewarm uses
// it too.
func (s *Server) bootDetached(r *http.Request, id, platform string, st target.Starter, c inputCaller, began time.Time, unhold func()) {
	if finishBoot := s.mgr.follow.startBoot(id, c, began, true); finishBoot == nil {
		unhold()
	} else {
		go func() {
			defer finishBoot()
			defer unhold()
			ctx, cancel := context.WithTimeout(context.Background(), bootWaitMax)
			defer cancel()
			err := st.Boot(ctx)
			outcome := "ok"
			if err != nil {
				outcome = "error"
			} else {
				s.settingsReady(id)
				s.mgr.clearLastErr(id)
			}
			platform := "android"
			if strings.HasPrefix(id, "sim:") {
				platform = "ios"
			}
			s.traceInputWith(r, id, "boot", c, err, map[string]any{
				"platform": platform, "tookMs": time.Since(began).Milliseconds(), "outcome": outcome, "background": true,
			})
		}()
	}
}

// writeBootStarted answers a boot left running in the background: 202 with
// its status.
func (s *Server) writeBootStarted(w http.ResponseWriter, r *http.Request, id, platform string, st target.Starter) {
	if br, ok := st.(target.BootReporter); ok {
		bs := br.BootStatus(r.Context())
		// The goroutine may not have reached simctl yet, but the boot has
		// started: a simulator's status says so.
		if platform == "ios" && bs.State == "stopped" {
			bs.State = "booting"
		}
		writeJSON(w, http.StatusAccepted, bs)
		return
	}
	fresh, _ := s.mgr.Info(r.Context(), id)
	writeJSON(w, http.StatusAccepted, fresh)
}

// refreshPeerRow asks the owner's GET /api/targets?local=1 for pt's current
// TargetInfo and updates the hub's cached row when found. Used before refusing
// a non-destructive peer shutdown/save on a cached stopped row so a delayed
// poll or out-of-band boot cannot trigger a false 422.
func (s *Server) refreshPeerRow(ctx context.Context, pt *target.PeerTarget) (TargetInfo, bool, error) {
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := s.peerStream(rctx, pt, http.MethodGet, "/api/targets?local=1", nil, nil, 0)
	if err != nil {
		return TargetInfo{}, false, err
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			return TargetInfo{}, false, fmt.Errorf("%w: peer %s rejected credentials (session may have been revoked)", target.ErrPeerAuthFailed, pt.Server())
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return TargetInfo{}, false, &target.PeerError{
			Status:      resp.StatusCode,
			Body:        body,
			RetryAfter:  resp.Header.Get("Retry-After"),
			ContentType: resp.Header.Get("Content-Type"),
		}
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		return TargetInfo{}, false, fmt.Errorf("%w: %v", target.ErrPeerDown, rerr)
	}
	var rows []TargetInfo
	if err := json.Unmarshal(body, &rows); err != nil {
		return TargetInfo{}, false, err
	}
	for _, row := range rows {
		if row.ID == pt.OwnerID() && row.Server == "" {
			row.ID = pt.ID()
			row.Server = pt.Server()
			s.mgr.UpdatePeerRow(row)
			return row, true, nil
		}
	}
	return TargetInfo{}, false, nil
}

// peerDeviceLife forwards POST /api/devices/shutdown[&save=1] for a peer
// target. Reset and delete are refused before this runs via lifeAllowed.
// The hub closes its own session (EndSession) before calling the owner so
// the relay stream disconnects and owner SaveWarm does not hit 409 busy.
func (s *Server) peerDeviceLife(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, action string, c inputCaller) {
	id := pt.ID()
	refuse := func(status int, resp ErrorResponse) {
		s.traceInputWith(r, id, action, c, nil, map[string]any{"outcome": "refused", "code": resp.Code})
		writeJSON(w, status, resp)
	}
	ti, listed := s.mgr.Info(r.Context(), id)
	// Destructive peer actions (reset, delete) are always refused locally
	// without contacting the owner.
	if action == "reset" || action == "delete" {
		reason := notSupportedReason(ti, id, action)
		if !listed {
			reason = fmt.Sprintf("%s is not in the target list", id)
		}
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: reason, Code: ErrCodeNotSupported})
		return
	}
	// Revalidate with the owner when the cached row rejects a supported
	// shutdown/save (for example BootsOnOpen=true while an async peer poll
	// lags behind a sync or out-of-band boot).
	canTry := listed && ti.Available && ti.State != "creating" &&
		((action == "shutdown" && lifeManaged(pt.OwnerID())) ||
			(action == "save" && strings.HasPrefix(pt.OwnerID(), "avd:")))
	if !lifeAllowed(ti, action) && canTry {
		fresh, ok, err := s.refreshPeerRow(r.Context(), pt)
		if err != nil {
			if writeOwnerError(w, err) {
				return
			}
		} else if ok {
			ti = fresh
		}
	}
	booting := false
	if action == "shutdown" && !lifeAllowed(ti, action) && listed && ti.Available && ti.State != "creating" && strings.HasPrefix(pt.OwnerID(), "avd:") {
		bctx, bcancel := context.WithTimeout(r.Context(), 5*time.Second)
		if status, body, _, err := pt.Forward(bctx, http.MethodGet, "/api/devices/boot", nil, nil); err == nil && status == http.StatusOK {
			var bs target.BootStatus
			if json.Unmarshal(body, &bs) == nil && bs.ProcessAlive {
				booting = true
			}
		}
		bcancel()
	}
	if !lifeAllowed(ti, action) && !booting {
		reason := notSupportedReason(ti, id, action)
		if !listed {
			reason = fmt.Sprintf("%s is not in the target list", id)
		}
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: reason, Code: ErrCodeNotSupported})
		return
	}
	if !s.lifeBegin(id) {
		refuse(http.StatusConflict, ErrorResponse{
			Error: fmt.Sprintf("%s is already being shut down or deleted", id),
			Code:  ErrCodeBusy,
		})
		return
	}
	defer s.lifeEnd(id)
	if s.recordings != nil {
		if m, busy := s.recordings.ActiveFor(id); busy {
			refuse(http.StatusConflict, ErrorResponse{
				Error: fmt.Sprintf("target %q is already recording as %s", id, m.ID),
				Code:  ErrCodeRecording,
				ID:    m.ID,
			})
			return
		}
	}
	if !s.arbitrate(w, r, id, action, c) {
		return
	}
	if c.viewer != 0 || c.person {
		s.lifeViewers.note(id, r.Header.Get(HeaderViewer))
	}

	// EndSession closes the hub's relay stream to the owner before forwarding,
	// so any OwnerViewer id is about to detach on the owner too. For a human
	// viewer/picker (c.viewer != 0 || c.person, or no agent headers), send
	// neither X-Loupe-Viewer nor X-Loupe-Agent so the owner's peerHumanPicker
	// classifies it as c.person = true. For an agent, forward agent/session.
	var as target.PeerAs
	if c.viewer == 0 && !c.person {
		as = target.PeerAs{Agent: c.agent, Session: c.session}
	}

	began := time.Now()
	armed := s.mgr.EndSession(id, "shutDown")
	lifeSessionsEnded(id)

	q := url.Values{"target": {pt.OwnerID()}}
	if action == "save" {
		q.Set("save", "1")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deviceLifeTimeout+15*time.Second)
	defer cancel()
	resp, err := s.peerStream(ctx, pt, http.MethodPost, "/api/devices/shutdown?"+q.Encode(), peerForwardHeaders(as), nil, 0)
	if err != nil {
		s.mgr.ClearEnded(id, armed)
		s.traceInputWith(r, id, action, c, err, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error", "save": action == "save"})
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if resp.StatusCode != http.StatusOK {
		s.mgr.ClearEnded(id, armed)
		s.traceInputWith(r, id, action, c, fmt.Errorf("owner answered %d", resp.StatusCode), map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error", "save": action == "save"})
		writePeerStreamError(w, pt, resp)
		return
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		s.mgr.ClearEnded(id, armed)
		s.traceInputWith(r, id, action, c, rerr, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error", "save": action == "save"})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: rerr.Error(), Code: ErrCodeServerDown})
		return
	}
	s.mgr.FinishEnded(id, armed)
	s.mgr.clearLastErr(id)
	s.traceInputWith(r, id, action, c, nil, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "ok", "save": action == "save"})
	var fresh TargetInfo
	if json.Unmarshal(body, &fresh) == nil && fresh.ID != "" {
		fresh.ID = id
		fresh.Server = pt.Server()
		s.mgr.UpdatePeerRow(fresh)
		if s.peers != nil {
			s.peers.PollNow(pt.Server())
		}
		writeJSON(w, http.StatusOK, fresh)
		return
	}
	if s.peers != nil {
		s.peers.PollNow(pt.Server())
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(rewritePeerObjectID(pt, body))
}

// peerDeviceBoot forwards POST /api/devices/boot for a peer target.
func (s *Server) peerDeviceBoot(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, wait time.Duration, c inputCaller) {
	id := pt.ID()
	refuse := func(status int, resp ErrorResponse) {
		s.traceInputWith(r, id, "boot", c, nil, map[string]any{"outcome": "refused", "code": resp.Code})
		writeJSON(w, status, resp)
	}
	ti, listed := s.mgr.Info(r.Context(), id)
	switch {
	case !listed:
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: fmt.Sprintf("%s is not in the target list", id), Code: ErrCodeNotSupported})
		return
	case !lifeManaged(pt.OwnerID()):
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: fmt.Sprintf("%s is not a loupe AVD or simulator", id), Code: ErrCodeNotSupported})
		return
	case ti.State == "creating" || !ti.Available:
		refuse(http.StatusUnprocessableEntity, ErrorResponse{Error: notSupportedReason(ti, id, "boot"), Code: ErrCodeNotSupported})
		return
	case s.lifeInFlight(id):
		refuse(http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("%s is being shut down or deleted", id), Code: ErrCodeBusy})
		return
	}
	if !s.arbitrate(w, r, id, "boot", c) {
		return
	}
	s.startTarget(true, id)

	q := url.Values{"target": {pt.OwnerID()}}
	if rawWait := r.URL.Query().Get("wait"); rawWait != "" {
		q.Set("wait", rawWait)
	}
	timeout := max(wait, time.Second) + 15*time.Second
	if wait == 0 {
		timeout = 30 * time.Second
	}
	as := s.peerInputAs(pt, c)
	began := time.Now()
	if ti.BootsOnOpen {
		defer s.mgr.follow.boot(id, c, began)()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	defer cancel()
	resp, err := s.peerStream(ctx, pt, http.MethodPost, "/api/devices/boot?"+q.Encode(), peerForwardHeaders(as), nil, 0)
	if err != nil {
		s.traceInputWith(r, id, "boot", c, err, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error"})
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		s.traceInputWith(r, id, "boot", c, fmt.Errorf("owner answered %d", resp.StatusCode), map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error"})
		writePeerStreamError(w, pt, resp)
		return
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		s.traceInputWith(r, id, "boot", c, rerr, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "error"})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: rerr.Error(), Code: ErrCodeServerDown})
		return
	}
	s.traceInputWith(r, id, "boot", c, nil, map[string]any{"tookMs": time.Since(began).Milliseconds(), "outcome": "ok"})
	if resp.StatusCode == http.StatusOK {
		s.mgr.clearLastErr(id)
		var fresh TargetInfo
		if json.Unmarshal(body, &fresh) == nil && fresh.ID != "" {
			fresh.ID = id
			fresh.Server = pt.Server()
			s.mgr.UpdatePeerRow(fresh)
			if s.peers != nil {
				s.peers.PollNow(pt.Server())
			}
			writeJSON(w, http.StatusOK, fresh)
			return
		}
		if s.peers != nil {
			s.peers.PollNow(pt.Server())
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rewritePeerObjectID(pt, body))
}
