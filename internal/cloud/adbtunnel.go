package cloud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// TunnelReservation is the provider-specific handle returned when an ADB-tunnel
// cloud device is reserved.
type TunnelReservation struct {
	SessionID  string            `json:"sessionId"`
	Model      string            `json:"model,omitempty"`
	OSVersion  string            `json:"osVersion,omitempty"`
	Scope      string            `json:"scope,omitempty"`
	DeviceKind string            `json:"deviceKind,omitempty"` // "device" (default) or "emulator"
	ExpiresAt  time.Time         `json:"expiresAt,omitempty"`
	ViewerURL  string            `json:"viewerUrl,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// TunnelHandle is a live local ADB tunnel process or connection for one
// reserved device. Serial is the adb serial (e.g. "localhost:5555").
type TunnelHandle struct {
	Serial string
	Close  func() error
	// SessionID, when set and different from the reservation's, is a
	// replacement remote session the driver started on reconnect. The
	// manager persists it so release targets the live session.
	SessionID string
}

// ADBTunnelDriver is the minimal driver a Camp 1 (ADB-tunnel) provider
// implements. ADBTunnelManager wraps it to handle state persistence, orphan
// cleanup, exit reaping, reconnect backoff, and target decoration.
type ADBTunnelDriver interface {
	Meta() ProviderMeta
	Account(ctx context.Context) AccountStatus
	Catalog(ctx context.Context, scope string) (Catalog, error)
	Reserve(ctx context.Context, req StartRequest) (TunnelReservation, error)
	Connect(ctx context.Context, res TunnelReservation) (TunnelHandle, error)
	Release(ctx context.Context, res TunnelReservation) error
}

// ADBTunnelExtender is optionally implemented by an ADBTunnelDriver that
// supports extending timed leases.
type ADBTunnelExtender interface {
	Extend(ctx context.Context, res TunnelReservation, minutes int) (time.Time, error)
}

// ADBTunnelReverseRelay is optionally implemented by an ADBTunnelDriver whose
// adb proxy blocks apps from connecting to `adb reverse` sockets.
type ADBTunnelReverseRelay interface {
	NeedsReverseRelay() bool
}

type tunnelItem struct {
	Key       string            `json:"key"`
	Res       TunnelReservation `json:"res"`
	Target    string            `json:"target,omitempty"`
	State     string            `json:"state"`
	Reason    string            `json:"reason,omitempty"`
	Error     string            `json:"error,omitempty"`
	StopError string            `json:"stopError,omitempty"`
	StartedAt time.Time         `json:"startedAt"`
	ActiveAt  time.Time         `json:"activeAt,omitempty"`
	EndedAt   time.Time         `json:"endedAt,omitempty"`
	ReqModel  string            `json:"reqModel,omitempty"`
	ReqOS     string            `json:"reqOS,omitempty"`
	ReqScope  string            `json:"reqScope,omitempty"`
}

// ADBTunnelConfig configures an ADBTunnelManager.
type ADBTunnelConfig struct {
	Driver    ADBTunnelDriver
	StatePath string
	// Presence returns adb's state for a serial ("device", "offline", "missing", "").
	// Nil disables automatic reconnect watching.
	Presence func(id string) string
	// EndTarget closes any open loupe session and removes the target row.
	EndTarget func(id, reason string)
	Trace     func(map[string]any)
	Now       func() time.Time
	// MaxSessions caps starting+active+stopping reservations. 0 reads
	// LOUPE_CLOUD_MAX_SESSIONS (default 3).
	MaxSessions int
}

// ADBTunnelManager implements cloud.Provider (and optional capability
// interfaces delegated to Driver) for any ADB-tunnel cloud provider.
type ADBTunnelManager struct {
	drv       ADBTunnelDriver
	statePath string
	present   func(id string) string
	endTarget func(id, reason string)
	trace     func(map[string]any)
	now       func() time.Time

	mu           sync.Mutex
	items        []*tunnelItem
	handles      map[string]TunnelHandle
	starting     sync.WaitGroup
	stopping     map[string]bool
	reconnecting map[string]bool
	retryAt      map[string]time.Time
	retryWait    map[string]time.Duration
	// relAt/relWait back off release retries for Stopping reservations.
	relAt       map[string]time.Time
	relWait     map[string]time.Duration
	releasing   sync.WaitGroup
	closing     bool
	maxSessions int
	// stateErr is set when the state file could not be read. The original
	// is kept aside and no new reservation starts, since loupe cannot know
	// what it already owns.
	stateErr     error
	startCtx     context.Context
	cancelStarts context.CancelFunc
}

const (
	tunnelReserveTimeout = 4 * time.Minute
	tunnelCallTimeout    = 45 * time.Second
	tunnelWatchInterval  = 5 * time.Second
	tunnelMaxBackoff     = 5 * time.Minute
	tunnelMaxExtend      = 60
)

// NextBackoff returns the next retry wait: first when cur is zero, else
// cur doubled, capped at max.
func NextBackoff(cur, first, max time.Duration) time.Duration {
	if cur <= 0 {
		return first
	}
	cur *= 2
	if cur > max {
		cur = max
	}
	return cur
}

// NewADBTunnelManager creates a manager and loads any persisted state file.
// Leftover active/starting/stopping reservations from a previous crashed run
// are scheduled for asynchronous release so billed sessions do not leak.
func NewADBTunnelManager(cfg ADBTunnelConfig) (*ADBTunnelManager, error) {
	if cfg.Driver == nil {
		return nil, errors.New("cloud: ADBTunnelManager requires Driver")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	m := &ADBTunnelManager{
		drv:          cfg.Driver,
		statePath:    cfg.StatePath,
		present:      cfg.Presence,
		endTarget:    cfg.EndTarget,
		trace:        cfg.Trace,
		now:          nowFn,
		handles:      map[string]TunnelHandle{},
		stopping:     map[string]bool{},
		reconnecting: map[string]bool{},
		retryAt:      map[string]time.Time{},
		retryWait:    map[string]time.Duration{},
		relAt:        map[string]time.Time{},
		relWait:      map[string]time.Duration{},
		maxSessions:  cfg.MaxSessions,
	}
	if m.maxSessions <= 0 {
		m.maxSessions = MaxSessions()
	}
	m.startCtx, m.cancelStarts = context.WithCancel(context.Background())
	if err := m.load(); err != nil {
		m.stateErr = err
		return m, err
	}
	return m, nil
}

func (m *ADBTunnelManager) load() error {
	if m.statePath == "" {
		return nil
	}
	var saved []*tunnelItem
	if err := LoadJSON(m.statePath, &saved); err != nil {
		return err
	}
	var orphans []*tunnelItem
	for _, it := range saved {
		if it == nil {
			continue
		}
		switch it.State {
		case StateActive, StateStarting, StateStopping:
			if it.Res.SessionID != "" {
				it.State = StateStopping
				it.Reason = "orphan"
				orphans = append(orphans, it)
				m.items = append(m.items, it)
			}
		}
	}
	_ = m.saveLocked()
	for _, it := range orphans {
		go m.releaseItem(context.Background(), it.Key)
	}
	return nil
}

func (m *ADBTunnelManager) saveLocked() error {
	if m.statePath == "" {
		return nil
	}
	if m.stateErr != nil {
		return m.stateErr
	}
	return SaveJSON(m.statePath, m.items)
}

// ownsReleasableLocked reports whether any reservation still needs a
// provider release under the current account.
func (m *ADBTunnelManager) ownsReleasableLocked() bool {
	for _, it := range m.items {
		switch it.State {
		case StateStarting, StateActive, StateStopping:
			return true
		}
	}
	return false
}

// blocksSignInLocked reports whether credentials cannot be replaced: a
// Starting or Active reservation is still using them. Stopping ones only
// need a release, which a replacement key can complete.
func (m *ADBTunnelManager) blocksSignInLocked() bool {
	for _, it := range m.items {
		if it.State == StateStarting || it.State == StateActive {
			return true
		}
	}
	return false
}

func (m *ADBTunnelManager) record(ev map[string]any) {
	if m.trace == nil {
		return
	}
	ev["kind"] = "cloud"
	ev["provider"] = m.drv.Meta().ID
	m.trace(ev)
}

func (m *ADBTunnelManager) Meta() ProviderMeta { return m.drv.Meta() }

func (m *ADBTunnelManager) Account(ctx context.Context) AccountStatus { return m.drv.Account(ctx) }

func (m *ADBTunnelManager) Catalog(ctx context.Context, scope string) (Catalog, error) {
	return m.drv.Catalog(ctx, scope)
}

func (m *ADBTunnelManager) SignIn(ctx context.Context, req SignInRequest) (int, AccountStatus, error) {
	a, ok := m.drv.(Authenticator)
	if !ok {
		return 0, AccountStatus{}, ErrUnsupported
	}
	m.mu.Lock()
	owns := m.blocksSignInLocked()
	m.mu.Unlock()
	if owns {
		return 0, AccountStatus{}, fmt.Errorf("%w: stop %s devices before changing credentials", ErrConflict, m.drv.Meta().Label)
	}
	return a.SignIn(ctx, req)
}

func (m *ADBTunnelManager) SignOut(ctx context.Context) (AccountStatus, error) {
	a, ok := m.drv.(Authenticator)
	if !ok {
		return AccountStatus{}, ErrUnsupported
	}
	m.mu.Lock()
	owns := m.ownsReleasableLocked()
	m.mu.Unlock()
	if owns {
		return AccountStatus{}, fmt.Errorf("%w: stop %s devices before signing out", ErrConflict, m.drv.Meta().Label)
	}
	return a.SignOut(ctx)
}

func (m *ADBTunnelManager) InstallCLI(ctx context.Context) (AccountStatus, error) {
	inst, ok := m.drv.(CLIInstaller)
	if !ok {
		return AccountStatus{}, ErrUnsupported
	}
	return inst.InstallCLI(ctx)
}

func (m *ADBTunnelManager) Billing(ctx context.Context, fresh bool) (BillingStatus, error) {
	b, ok := m.drv.(Biller)
	if !ok {
		return BillingStatus{}, ErrUnsupported
	}
	return b.Billing(ctx, fresh)
}

func (m *ADBTunnelManager) NeedsReverseRelay(targetID string) bool {
	rr, ok := m.drv.(ADBTunnelReverseRelay)
	if !ok || !rr.NeedsReverseRelay() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, it := range m.items {
		if it.State == StateActive && it.Target == targetID {
			return true
		}
	}
	return false
}

func (m *ADBTunnelManager) Sessions(_ context.Context, _ bool) ([]Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked(), nil
}

func (m *ADBTunnelManager) snapshotLocked() []Session {
	meta := m.drv.Meta()
	_, canExt := m.drv.(ADBTunnelExtender)
	out := make([]Session, 0, len(m.items))
	for _, it := range m.items {
		if it.State == StateEnded {
			continue
		}
		model := it.Res.Model
		if model == "" {
			model = it.ReqModel
		}
		osVer := it.Res.OSVersion
		if osVer == "" {
			osVer = it.ReqOS
		}
		scope := it.Res.Scope
		if scope == "" {
			scope = it.ReqScope
		}
		s := Session{
			Key:       it.Key,
			Provider:  meta.ID,
			SessionID: it.Res.SessionID,
			Target:    it.Target,
			Platform:  "android",
			Model:     model,
			OSVersion: osVer,
			Scope:     scope,
			State:     it.State,
			Reason:    it.Reason,
			Error:     it.Error,
			StopError: it.StopError,
			CanExtend: canExt && it.State == StateActive,
			ViewerURL: it.Res.ViewerURL,
			StartedAt: it.StartedAt,
		}
		if !it.Res.ExpiresAt.IsZero() {
			s.ExpiresAt = it.Res.ExpiresAt.UTC().Format(time.RFC3339)
		}
		out = append(out, s)
	}
	return out
}

func newKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (m *ADBTunnelManager) Start(_ context.Context, req StartRequest) (StartResponse, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return StartResponse{}, fmt.Errorf("%w: loupe is shutting down", ErrConflict)
	}
	if m.stateErr != nil {
		m.mu.Unlock()
		return StartResponse{}, fmt.Errorf("%w: %s state file is unreadable; it was kept aside, check it and restart loupe", ErrConflict, m.drv.Meta().Label)
	}
	live := 0
	for _, it := range m.items {
		if it.State == StateStarting {
			m.mu.Unlock()
			return StartResponse{}, fmt.Errorf("%w: another %s device is already starting", ErrBusy, m.drv.Meta().Label)
		}
		if it.State == StateActive || it.State == StateStopping {
			live++
		}
	}
	if live >= m.maxSessions {
		m.mu.Unlock()
		return StartResponse{}, fmt.Errorf("%w: %d %s sessions already open (limit %d, set %s)", ErrBusy, live, m.drv.Meta().Label, m.maxSessions, EnvMaxSessions)
	}
	key := newKey()
	it := &tunnelItem{
		Key:       key,
		State:     StateStarting,
		StartedAt: m.now().UTC(),
		ReqModel:  req.Model,
		ReqOS:     req.OSVersion,
		ReqScope:  req.Scope,
	}
	m.items = append(m.items, it)
	if err := m.saveLocked(); err != nil {
		m.removeLocked(key)
		m.mu.Unlock()
		return StartResponse{}, fmt.Errorf("save %s state: %w", m.drv.Meta().Label, SanitizeErr(err))
	}
	m.starting.Add(1)
	m.mu.Unlock()

	m.record(map[string]any{"op": "start", "key": key, "model": req.Model})
	go m.runStart(key, req)
	return StartResponse{Key: key}, nil
}

// recordReservation stores res on the item as soon as the driver has a
// remote ID, before readiness polling, so a crash or failure after this
// point still leaves a release record. A save error is returned so the
// driver can fail the start; the in-memory record stays and the manager
// releases it.
func (m *ADBTunnelManager) recordReservation(key string, res TunnelReservation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	it := m.findLocked(key)
	if it == nil || res.SessionID == "" {
		return nil
	}
	it.Res = res
	return m.saveLocked()
}

// failStartLocked marks a start that did not reach active. With a known
// remote ID the item moves to stopping so release is retried until the
// provider confirms it; otherwise it is failed.
func (m *ADBTunnelManager) failStartLocked(it *tunnelItem, err error) (release bool) {
	it.Error = Sanitize(err.Error())
	if it.Res.SessionID != "" {
		it.State = StateStopping
		it.Reason = "start-failed"
		_ = m.saveLocked()
		return true
	}
	it.State = StateFailed
	it.EndedAt = m.now().UTC()
	m.pruneFailedLocked()
	_ = m.saveLocked()
	return false
}

// pruneFailedLocked keeps the newest MaxFailedKept failed rows.
func (m *ADBTunnelManager) pruneFailedLocked() {
	n := 0
	for _, it := range m.items {
		if it.State == StateFailed {
			n++
		}
	}
	for i := 0; n > MaxFailedKept && i < len(m.items); {
		if m.items[i].State == StateFailed {
			m.items = append(m.items[:i], m.items[i+1:]...)
			n--
			continue
		}
		i++
	}
}

func (m *ADBTunnelManager) runStart(key string, req StartRequest) {
	defer m.starting.Done()
	ctx, cancel := context.WithTimeout(m.startCtx, tunnelReserveTimeout)
	defer cancel()
	ctx = WithReservationRecorder(ctx, func(res TunnelReservation) error {
		return m.recordReservation(key, res)
	})

	res, err := m.drv.Reserve(ctx, req)
	if err == nil {
		m.mu.Lock()
		if it := m.findLocked(key); it != nil {
			it.Res = res
			if serr := m.saveLocked(); serr != nil {
				err = fmt.Errorf("save %s state: %w", m.drv.Meta().Label, serr)
			}
		}
		m.mu.Unlock()
	}
	if err != nil {
		m.mu.Lock()
		release := false
		if it := m.findLocked(key); it != nil {
			if it.Res.SessionID == "" && res.SessionID != "" {
				it.Res = res
			}
			release = m.failStartLocked(it, err)
		}
		m.mu.Unlock()
		m.record(map[string]any{"op": "start-failed", "key": key, "err": Sanitize(err.Error())})
		if release {
			_ = m.releaseItem(context.Background(), key)
		}
		return
	}

	// If loupe started shutting down while Reserve was in flight, release immediately.
	m.mu.Lock()
	closing := m.closing
	if it := m.findLocked(key); it != nil && closing {
		it.State = StateStopping
		it.Reason = "shutdown"
		_ = m.saveLocked()
	}
	m.mu.Unlock()
	if closing {
		_ = m.releaseItem(context.Background(), key)
		return
	}

	h, err := m.drv.Connect(ctx, res)
	if err != nil {
		m.mu.Lock()
		if it := m.findLocked(key); it != nil {
			m.failStartLocked(it, err)
		}
		m.mu.Unlock()
		_ = m.releaseItem(context.Background(), key)
		return
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		if h.Close != nil {
			_ = h.Close()
		}
		m.releaseItem(context.Background(), key)
		return
	}
	if it := m.findLocked(key); it != nil {
		it.Target = h.Serial
		it.State = StateActive
		it.ActiveAt = m.now().UTC()
		it.Error = ""
		m.handles[key] = h
		_ = m.saveLocked()
	}
	m.mu.Unlock()
	m.record(map[string]any{"op": "active", "key": key, "target": h.Serial, "sessionId": res.SessionID})
}

func (m *ADBTunnelManager) Stop(ctx context.Context, keyOrTarget string) ([]Session, error) {
	if keyOrTarget == "" {
		return nil, fmt.Errorf("%w: key or target is required", ErrBadRequest)
	}
	m.mu.Lock()
	it := m.findByKeyOrTargetLocked(keyOrTarget)
	if it == nil {
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	if it.State == StateFailed {
		m.removeLocked(it.Key)
		_ = m.saveLocked()
		out := m.snapshotLocked()
		m.mu.Unlock()
		return out, nil
	}
	if it.State == StateStarting {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: device is still starting; stop it once it is active", ErrConflict)
	}
	if m.stopping[it.Key] {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: device is already stopping", ErrConflict)
	}
	it.State = StateStopping
	it.Reason = "released"
	it.StopError = ""
	m.stopping[it.Key] = true
	m.releasing.Add(1)
	defer m.releasing.Done()
	key := it.Key
	_ = m.saveLocked()
	m.mu.Unlock()

	if err := m.releaseClaimed(ctx, key); err != nil {
		m.mu.Lock()
		out := m.snapshotLocked()
		m.mu.Unlock()
		return out, fmt.Errorf("%w: %s", ErrUpstream, Sanitize(err.Error()))
	}
	m.mu.Lock()
	out := m.snapshotLocked()
	m.mu.Unlock()
	return out, nil
}

func (m *ADBTunnelManager) Extend(ctx context.Context, req ExtendRequest) ([]Session, error) {
	ext, ok := m.drv.(ADBTunnelExtender)
	if !ok {
		return nil, ErrUnsupported
	}
	if req.Key == "" || req.Minutes <= 0 || req.Minutes > tunnelMaxExtend {
		return nil, fmt.Errorf("%w: key and minutes (1..%d) are required", ErrBadRequest, tunnelMaxExtend)
	}
	m.mu.Lock()
	it := m.findLocked(req.Key)
	if it == nil {
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	if it.State != StateActive {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: only active sessions can be extended", ErrConflict)
	}
	res := it.Res
	m.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, tunnelCallTimeout)
	defer cancel()
	exp, err := ext.Extend(cctx, res, req.Minutes)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUpstream, Sanitize(err.Error()))
	}
	m.mu.Lock()
	if cur := m.findLocked(req.Key); cur != nil && !exp.IsZero() {
		cur.Res.ExpiresAt = exp
		_ = m.saveLocked()
	}
	out := m.snapshotLocked()
	m.mu.Unlock()
	return out, nil
}

func (m *ADBTunnelManager) releaseItem(ctx context.Context, key string) error {
	m.mu.Lock()
	if m.stopping[key] || m.findLocked(key) == nil {
		m.mu.Unlock()
		return nil
	}
	m.stopping[key] = true
	m.releasing.Add(1)
	m.mu.Unlock()
	defer m.releasing.Done()
	return m.releaseClaimed(ctx, key)
}

var _ Abandoner = (*ADBTunnelManager)(nil)

// Abandon drops a Stopping reservation whose release keeps failing (for
// example after a rotated key). It tries the release once; if that fails
// the record is dropped anyway and the warning says the remote session may
// still be billed.
func (m *ADBTunnelManager) Abandon(ctx context.Context, keyOrTarget string) ([]Session, string, error) {
	if keyOrTarget == "" {
		return nil, "", fmt.Errorf("%w: key or target is required", ErrBadRequest)
	}
	m.mu.Lock()
	it := m.findByKeyOrTargetLocked(keyOrTarget)
	if it == nil {
		m.mu.Unlock()
		return nil, "", ErrNotFound
	}
	if it.State != StateStopping {
		m.mu.Unlock()
		return nil, "", fmt.Errorf("%w: only a stopping session can be abandoned; stop it first", ErrConflict)
	}
	if m.stopping[it.Key] {
		m.mu.Unlock()
		return nil, "", fmt.Errorf("%w: a release is already in flight; retry once it finishes", ErrConflict)
	}
	m.stopping[it.Key] = true
	m.releasing.Add(1)
	key, sessionID := it.Key, it.Res.SessionID
	m.mu.Unlock()
	defer m.releasing.Done()

	warning := ""
	if err := m.releaseClaimed(ctx, key); err != nil {
		warning = abandonWarning(m.drv.Meta().Label, sessionID)
		m.mu.Lock()
		m.removeLocked(key)
		delete(m.relAt, key)
		delete(m.relWait, key)
		_ = m.saveLocked()
		m.mu.Unlock()
		m.record(map[string]any{"op": "abandoned", "key": key})
	}
	m.mu.Lock()
	out := m.snapshotLocked()
	m.mu.Unlock()
	return out, warning, nil
}

// abandonWarning is the caller-facing note for a dropped record whose
// release never succeeded.
func abandonWarning(label, sessionID string) string {
	return fmt.Sprintf("dropped the local record after a failed release; the %s session %s may still be running and billed, so check the provider console", label, Sanitize(sessionID))
}

func (m *ADBTunnelManager) releaseClaimed(ctx context.Context, key string) error {
	defer func() {
		m.mu.Lock()
		delete(m.stopping, key)
		m.mu.Unlock()
	}()

	m.mu.Lock()
	it := m.findLocked(key)
	if it == nil {
		m.mu.Unlock()
		return nil
	}
	res := it.Res
	targetID := it.Target
	h, hasHandle := m.handles[key]
	delete(m.handles, key)
	m.mu.Unlock()

	if hasHandle && h.Close != nil {
		_ = h.Close()
	}
	if targetID != "" && m.endTarget != nil {
		m.endTarget(targetID, "shutDown")
	}

	var relErr error
	if res.SessionID != "" {
		cctx, cancel := context.WithTimeout(ctx, tunnelCallTimeout)
		relErr = m.drv.Release(cctx, res)
		cancel()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.findLocked(key)
	if cur == nil {
		return relErr
	}
	if relErr != nil {
		cur.StopError = Sanitize(relErr.Error())
		m.relWait[key] = NextBackoff(m.relWait[key], tunnelWatchInterval, tunnelMaxBackoff)
		m.relAt[key] = m.now().Add(m.relWait[key])
		_ = m.saveLocked()
		m.record(map[string]any{"op": "release-failed", "key": key, "err": cur.StopError})
		return relErr
	}
	delete(m.relAt, key)
	delete(m.relWait, key)
	cur.EndedAt = m.now().UTC()
	if cur.Reason == "start-failed" {
		// Keep the failure visible; the remote session is gone.
		cur.State = StateFailed
		cur.StopError = ""
		m.pruneFailedLocked()
	} else {
		cur.State = StateEnded
		m.removeLocked(key)
	}
	_ = m.saveLocked()
	m.record(map[string]any{"op": "released", "key": key})
	return nil
}

func (m *ADBTunnelManager) Decorations() []TargetDecoration {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta := m.drv.Meta()
	_, canExt := m.drv.(ADBTunnelExtender)
	var out []TargetDecoration
	for _, it := range m.items {
		info := Info{
			Provider:  meta.ID,
			Key:       it.Key,
			SessionID: it.Res.SessionID,
			CanExtend: canExt && it.State == StateActive,
			ViewerURL: it.Res.ViewerURL,
			Scope:     it.Res.Scope,
		}
		if info.Scope == "" {
			info.Scope = it.ReqScope
		}
		if !it.Res.ExpiresAt.IsZero() {
			info.ExpiresAt = it.Res.ExpiresAt.UTC().Format(time.RFC3339)
		}
		switch it.State {
		case StateActive:
			if it.Target != "" {
				out = append(out, TargetDecoration{
					MatchTargetID: it.Target,
					Info:          info,
				})
			}
		case StateStarting:
			label := it.ReqModel
			if label == "" {
				label = meta.Label + " Android"
			}
			kind := it.Res.DeviceKind
			if kind == "" {
				kind = "device"
			}
			out = append(out, TargetDecoration{
				Placeholder: &PlaceholderRow{
					ID:        meta.ID + "-starting:" + it.Key,
					Kind:      kind,
					Label:     label,
					State:     StateStarting,
					Reason:    "Reserving…",
					OS:        "android",
					OSVersion: it.ReqOS,
				},
				Info: info,
			})
		}
	}
	return out
}

func (m *ADBTunnelManager) Watch(ctx context.Context) {
	t := time.NewTicker(tunnelWatchInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.tick(ctx)
		}
	}
}

func (m *ADBTunnelManager) tick(ctx context.Context) {
	now := m.now()
	var toReconnect []string
	var toRetryRelease []string

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return
	}
	for _, it := range m.items {
		switch it.State {
		case StateStopping:
			if !m.stopping[it.Key] && it.Res.SessionID != "" && !now.Before(m.relAt[it.Key]) {
				toRetryRelease = append(toRetryRelease, it.Key)
			}
		case StateActive:
			if !it.Res.ExpiresAt.IsZero() && now.After(it.Res.ExpiresAt) {
				// Stopping, so a failing release backs off like any other.
				it.State = StateStopping
				it.Reason = "expired"
				_ = m.saveLocked()
				toRetryRelease = append(toRetryRelease, it.Key)
				continue
			}
			if m.present != nil && it.Target != "" && !m.reconnecting[it.Key] {
				st := m.present(it.Target)
				if st == "missing" || st == "offline" || st == "" {
					if now.Sub(it.ActiveAt) >= tunnelWatchInterval && !now.Before(m.retryAt[it.Key]) {
						m.reconnecting[it.Key] = true
						toReconnect = append(toReconnect, it.Key)
					}
				} else if st == "device" {
					delete(m.retryAt, it.Key)
					delete(m.retryWait, it.Key)
				}
			}
		}
	}
	m.mu.Unlock()

	for _, key := range toRetryRelease {
		go m.releaseItem(ctx, key)
	}
	for _, key := range toReconnect {
		go m.reconnect(ctx, key)
	}
}

func (m *ADBTunnelManager) reconnect(ctx context.Context, key string) {
	defer func() {
		m.mu.Lock()
		delete(m.reconnecting, key)
		m.mu.Unlock()
	}()
	m.mu.Lock()
	it := m.findLocked(key)
	if it == nil || it.State != StateActive || m.closing {
		m.mu.Unlock()
		return
	}
	res := it.Res
	oldHandle, hasOld := m.handles[key]
	m.mu.Unlock()

	if hasOld && oldHandle.Close != nil {
		_ = oldHandle.Close()
	}

	cctx, cancel := context.WithTimeout(ctx, tunnelCallTimeout)
	h, err := m.drv.Connect(cctx, res)
	cancel()

	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.findLocked(key)
	if cur == nil || cur.State != StateActive {
		if err == nil && h.Close != nil {
			_ = h.Close()
		}
		return
	}
	if err != nil {
		cur.Error = Sanitize(err.Error())
		wait := m.retryWait[key]
		if wait == 0 {
			wait = tunnelWatchInterval
		} else {
			wait *= 2
			if wait > tunnelMaxBackoff {
				wait = tunnelMaxBackoff
			}
		}
		m.retryWait[key] = wait
		m.retryAt[key] = m.now().Add(wait)
		_ = m.saveLocked()
		return
	}
	if cur.Target != "" && cur.Target != h.Serial && m.endTarget != nil {
		oldTarget := cur.Target
		go m.endTarget(oldTarget, "shutDown")
	}
	cur.Target = h.Serial
	cur.Error = ""
	if h.SessionID != "" && h.SessionID != cur.Res.SessionID {
		cur.Res.SessionID = h.SessionID
	}
	m.handles[key] = h
	delete(m.retryAt, key)
	delete(m.retryWait, key)
	_ = m.saveLocked()
}

// StopAll releases every reservation with a known remote ID at once,
// cancels in-flight starts, and then waits for them, all within ctx. A
// start cancelled mid-create releases its own ID (if the driver recorded
// one) before it returns.
func (m *ADBTunnelManager) StopAll(ctx context.Context) {
	m.mu.Lock()
	m.closing = true
	var keys []string
	for _, it := range m.items {
		if it.Res.SessionID == "" {
			continue
		}
		switch it.State {
		case StateActive, StateStopping, StateStarting:
			if it.State != StateStopping {
				it.State = StateStopping
				it.Reason = "shutdown"
			}
			keys = append(keys, it.Key)
		}
	}
	_ = m.saveLocked()
	m.mu.Unlock()
	m.cancelStarts()

	var wg sync.WaitGroup
	for _, k := range keys {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			_ = m.releaseItem(ctx, key)
		}(k)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.starting.Wait()
	}()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		// Releases already in flight (a tick or Stop) finish before shutdown
		// cancels their context. Waited after the others so Add never races
		// this Wait.
		m.releasing.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (m *ADBTunnelManager) findLocked(key string) *tunnelItem {
	for _, it := range m.items {
		if it.Key == key {
			return it
		}
	}
	return nil
}

func (m *ADBTunnelManager) findByKeyOrTargetLocked(keyOrTarget string) *tunnelItem {
	for _, it := range m.items {
		if it.Key == keyOrTarget || (it.Target != "" && it.Target == keyOrTarget) {
			return it
		}
	}
	return nil
}

func (m *ADBTunnelManager) removeLocked(key string) {
	for i, it := range m.items {
		if it.Key == key {
			m.items = append(m.items[:i], m.items[i+1:]...)
			return
		}
	}
}
