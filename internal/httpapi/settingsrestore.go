package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

const settingsRestoreTimeout = 15 * time.Second
const settingsGoneTTL = 7 * 24 * time.Hour

// The ledger lives beside the shared claims file. Like claims it uses the
// lock beside the file and a synced, 0600 replacement. Without a path (an
// embedded server) it keeps the same records in memory.
type settingsLedger struct {
	path    string
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	entries map[string]settingsEntry
}

type settingsEntry struct {
	Holder  string                 `json:"holder"`
	Since   time.Time              `json:"since"`
	Updated time.Time              `json:"updated"`
	Rows    map[string]settingsRow `json:"rows"`
}

type settingsRow struct {
	ID      string   `json:"id"`
	Package string   `json:"package,omitempty"`
	Before  any      `json:"before"`
	Raw     []string `json:"raw,omitempty"`
	Last    any      `json:"last"`
}

// lock serializes the device read, ledger update and device write across
// servers. The file-wide lock is held only for the short read/modify/write
// in store. A slow device must not hold up releases on other targets.
func (l *settingsLedger) lock(id string) (func(), error) {
	if l.path != "" {
		file := claimFile{path: fmt.Sprintf("%s.%x", l.path, sha256.Sum256([]byte(id)))}
		return file.lock(settingsRestoreTimeout)
	}
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*sync.Mutex{}
	}
	m := l.locks[id]
	if m == nil {
		m = &sync.Mutex{}
		l.locks[id] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock, nil
}

// Atomic replacement makes a read without the file-wide lock safe. Callers
// change only their own target, under its lock.
func (l *settingsLedger) read() (map[string]settingsEntry, error) {
	if l.path == "" {
		l.mu.Lock()
		defer l.mu.Unlock()
		return maps.Clone(l.entries), nil
	}
	all := map[string]settingsEntry{}
	if err := readJSONFile(l.path, &all); err != nil {
		return nil, err
	}
	if all == nil {
		return nil, errors.New("invalid settings restore ledger")
	}
	return all, nil
}

func (l *settingsLedger) store(id string, e settingsEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	all := l.entries
	if l.path != "" {
		f := claimFile{path: l.path}
		unlock, err := f.lock(claimLockWait)
		if err != nil {
			return err
		}
		defer unlock()
		all, err = l.read()
		if err != nil {
			return err
		}
	}
	if all == nil {
		all = map[string]settingsEntry{}
	}
	if len(e.Rows) == 0 {
		delete(all, id)
	} else {
		all[id] = e
	}
	if l.path != "" {
		return writeJSONFile(l.path, all)
	}
	l.entries = all
	return nil
}

func (s *Server) startSettingsRestore() error {
	all, err := s.restores.read()
	if err != nil {
		return err
	}
	for id, entry := range all {
		t, listed := s.mgr.RegisteredTarget(id)
		if !listed && time.Since(entry.Updated) < settingsGoneTTL {
			continue
		}
		if b, ok := t.(target.Booter); ok && b.BootsOnOpen() {
			continue
		}
		// The idle tick just paused idle guests. A background retry must
		// not immediately resume them. Boot, open and shutdown retry too.
		if p, ok := t.(interface{ Paused() bool }); ok && p.Paused() {
			continue
		}
		if !s.claims.held(id) {
			s.settleSettingsLater(id)
		}
	}
	return nil
}

// A viewer can boot a target that was offline when the server started.
func (s *Server) settingsReady(id string) {
	all, err := s.restores.read()
	if err == nil && len(all[id].Rows) > 0 {
		s.settleSettings(id)
	}
}

// A lapse or a drop calls this under the claims lock. Never take a ledger
// lock there, since a settings write checks its claim under the ledger lock.
func (s *Server) settleSettingsLater(id string) { go s.settleSettings(id) }

func (s *Server) settleSettings(id string) {
	_, err := s.settleSettingsFor(id, false)
	if err != nil {
		s.trace.Record(map[string]any{"action": "settingsRestoreFailed", "target": id, "err": err.Error()})
	}
}

// Before a save the current claim's settings must come back too. Keep the
// target locked through the save so a concurrent PUT cannot enter the image.
func (s *Server) settleSettingsFor(id string, shutdown bool) (func(), error) {
	unlock, err := s.restores.lock(id)
	if err != nil {
		return nil, err
	}
	_, err = s.settleSettingsLocked(id, shutdown)
	if err != nil || !shutdown {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s *Server) settleSettingsLocked(id string, force bool) (settingsEntry, error) {
	all, err := s.restores.read()
	if err != nil {
		return settingsEntry{}, err
	}
	e, ok := all[id]
	if !ok {
		return settingsEntry{}, nil
	}
	if since, live := s.claims.heldSince(id, e.Holder); !force && live && since.Equal(e.Since) {
		return e, nil
	}
	t, listed := s.mgr.RegisteredTarget(id)
	if !listed {
		if time.Since(e.Updated) < settingsGoneTTL {
			return e, fmt.Errorf("%s is gone", id)
		}
		return settingsEntry{}, s.restores.store(id, settingsEntry{})
	}
	ds, ok := t.(target.DeviceSettings)
	if !ok {
		return e, fmt.Errorf("%s has no device settings", id)
	}
	if b, ok := t.(target.Booter); ok && b.BootsOnOpen() {
		return e, fmt.Errorf("%s is stopped", id)
	}
	e.Rows = maps.Clone(e.Rows)
	err = s.restoreSettings(id, ds, e)
	return e, err
}

func rowKey(id, pkg string) string { return id + "@" + pkg }

// A failed row is already on disk. A subsequent PUT may carry it
// forward, unlike an unreadable device or a failed ledger write.
type pendingSettings struct{ error }

// A lapse has no request, and a disconnected release must still restore.
// Keep failed rows for a later attempt. A different value belongs to the
// person who changed it, even when another row still needs restoring.
func (s *Server) restoreSettings(id string, ds target.DeviceSettings, e settingsEntry) (err error) {
	started := time.Now()
	rec := map[string]any{"action": "settingsRestore", "target": id, "holder": e.Holder}
	defer func() {
		if err != nil {
			rec["err"] = err.Error()
		}
		rec["tookMs"] = time.Since(started).Milliseconds()
		s.trace.Record(rec)
	}()
	ctx, cancel := context.WithTimeout(target.WithSettingsRestore(context.Background()), settingsRestoreTimeout)
	defer cancel()
	if emu, ok := ds.(*android.Emulator); ok {
		device, done, err := emu.SettingsForRestore(ctx)
		if err != nil {
			return err
		}
		defer done()
		ds = device
	}
	cur, err := ds.Settings(ctx)
	if err != nil {
		return err
	}
	var restored, changed, dropped, unchanged []string
	var errs []error
	// Restore airplane mode before Wi-Fi. Android may toggle Wi-Fi as a side effect.
	for _, key := range slices.Sorted(maps.Keys(e.Rows)) {
		r := e.Rows[key]
		// An unsuccessful airplane restore can leave Wi-Fi suspended.
		// Keep its original until we know which radio state to restore.
		if _, pending := e.Rows[rowKey("airplaneMode", "")]; r.ID == "wifi" && pending {
			continue
		}
		applied, writeErr := restoreSetting(ctx, ds, cur, r)
		switch {
		case errors.Is(writeErr, target.ErrInvalidSetting):
			dropped = append(dropped, key)
		case writeErr != nil:
			errs = append(errs, writeErr)
			continue
		case applied:
			restored = append(restored, r.ID)
		case r.Package == "" && len(r.Raw) == 0 && slices.ContainsFunc(cur, func(row target.Setting) bool {
			return row.ID == r.ID && reflect.DeepEqual(claimSettingValue(row), r.Before)
		}):
			// A failed write and rollback can both report failure even
			// though the guest never left the original value.
			unchanged = append(unchanged, r.ID)
		default:
			changed = append(changed, r.ID)
		}
		delete(e.Rows, key)
	}
	rec["restored"], rec["changedSince"], rec["dropped"] = restored, changed, dropped
	if len(unchanged) > 0 {
		rec["alreadyOriginal"] = unchanged
	}
	if err := s.restores.store(id, e); err != nil {
		return err
	}
	if len(errs) > 0 {
		return pendingSettings{errors.Join(errs...)}
	}
	return nil
}

// Android's Wi-Fi state 3 reports an off radio, but the saved preference
// is enabled. Use that preference for both the original and the comparison
// with the last write. A manual off (state 0) still compares as false.
func claimSettingValue(row target.Setting) any {
	if row.WiFiDisabledByAirplaneMode {
		return true
	}
	return row.Value
}

func restoreSetting(ctx context.Context, ds target.DeviceSettings, cur []target.Setting, r settingsRow) (bool, error) {
	if r.Package != "" {
		if app, ok := ds.(target.AppLanguageRestorer); ok && r.ID == "appLanguage" {
			return app.RestoreAppLanguage(ctx, r.Package, r.Raw, r.Last)
		}
		return false, target.ErrInvalidSetting
	}
	for _, row := range cur {
		if row.ID != r.ID || row.Package != r.Package {
			continue
		}
		if row.Unread {
			// The read failed, which is neither a device without the
			// setting nor a person's change. Dropping the row here lost the
			// original for good after one refused simctl read.
			return false, fmt.Errorf("cannot read %s: %s", r.ID, row.Reason)
		}
		if !row.Supported {
			return false, target.ErrInvalidSetting
		}
		if !reflect.DeepEqual(claimSettingValue(row), r.Last) {
			return false, nil
		}
		if raw, ok := ds.(target.RawSettingRestorer); ok && len(r.Raw) > 0 {
			return true, raw.RestoreRawSetting(ctx, row, r.Raw, r.Last)
		}
		_, _, err := ds.ApplySettings(ctx, map[string]any{r.ID: r.Before})
		return true, err
	}
	// No rows can mean that a simulator shut down during the read.
	return false, fmt.Errorf("cannot read %s", r.ID)
}

func scopedSettings(ds target.DeviceSettings) []string {
	if cs, ok := ds.(target.ClaimScopedSettings); ok {
		return cs.ClaimScopedSettings()
	}
	return nil
}

func markRestores(ds target.DeviceSettings, rows []target.Setting) {
	ids := scopedSettings(ds)
	for i := range rows {
		rows[i].Restores = rows[i].Supported && slices.Contains(ids, rows[i].ID)
	}
}

type settingsChange struct {
	unlock   func()
	rollback func([]string) error
	pkg      string
}

// Stage originals before the first device write. On failure ApplySettings
// rolls changes back, except for the ids it explicitly names in notRestored.
func (s *Server) claimSettings(ctx context.Context, r *http.Request, id string, ds target.DeviceSettings, changes map[string]any, keep []string) (change settingsChange, err error) {
	scoped := scopedSettings(ds)
	change.unlock = func() {}
	if !slices.ContainsFunc(scoped, func(sid string) bool { _, ok := changes[sid]; return ok }) {
		return
	}
	unlock, err := s.restores.lock(id)
	if err != nil {
		return change, err
	}
	change.unlock = unlock
	prev, err := s.settleSettingsLocked(id, false)
	var pending pendingSettings
	if err != nil && !errors.As(err, &pending) {
		return change, err
	}
	c := s.inputCaller(r, id)
	key := callerKey(c.agent, c.session)
	since, held := s.claims.heldSince(id, key)
	agent := held && !c.person && c.viewer == 0
	if !agent && len(prev.Rows) == 0 {
		return
	}
	cur, err := ds.Settings(ctx)
	if err != nil {
		return change, err
	}
	e := settingsEntry{Holder: prev.Holder, Since: prev.Since, Updated: time.Now(), Rows: maps.Clone(prev.Rows)}
	if e.Rows == nil {
		e.Rows = map[string]settingsRow{}
	}
	// Retry any outstanding rows when the new holder releases. Preserve
	// their originals, even if that holder also changes the same setting.
	if agent {
		e.Holder, e.Since = key, since
	}
	touched := map[string]string{}
	for _, v := range cur {
		value, ok := changes[v.ID]
		if !ok || !slices.Contains(scoped, v.ID) {
			continue
		}
		if !v.Supported {
			return change, fmt.Errorf("%w: %s: %s", target.ErrInvalidSetting, v.ID, v.Reason)
		}
		if v.ID == "appLanguage" {
			if v.Package == "" || len(v.RestoreRaw) != 1 {
				return change, errors.New("cannot read the original app language")
			}
			change.pkg = v.Package
		}
		k := rowKey(v.ID, v.Package)
		touched[k] = v.ID
		if !agent || slices.Contains(keep, v.ID) {
			delete(e.Rows, k)
			continue
		}
		row, exists := e.Rows[k]
		before := claimSettingValue(v)
		if !exists || !reflect.DeepEqual(row.Last, before) {
			row = settingsRow{ID: v.ID, Package: v.Package, Before: before, Raw: v.RestoreRaw}
		}
		row.Last = value
		e.Rows[k] = row
	}
	for _, sid := range scoped {
		if _, changing := changes[sid]; changing && !slices.ContainsFunc(cur, func(v target.Setting) bool { return v.ID == sid }) {
			return change, fmt.Errorf("%w: no %s setting on this target", target.ErrInvalidSetting, sid)
		}
	}
	if err = s.restores.store(id, e); err != nil {
		return
	}
	change.rollback = func(notRestored []string) error {
		rollback := prev
		rollback.Rows = maps.Clone(prev.Rows)
		if len(rollback.Rows) == 0 {
			rollback = e
			rollback.Rows = map[string]settingsRow{}
		}
		for k, sid := range touched {
			if slices.Contains(notRestored, sid) {
				if row, ok := e.Rows[k]; ok {
					rollback.Rows[k] = row
				} else {
					delete(rollback.Rows, k)
				}
			}
		}
		return s.restores.store(id, rollback)
	}
	return
}
