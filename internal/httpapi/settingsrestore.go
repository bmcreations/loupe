package httpapi

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// settingsRestoreTimeout bounds putting a claim's settings back. It runs
// detached from any request: a lapse has none, and a release whose caller
// hangs up must still not leave its settings behind.
const settingsRestoreTimeout = 15 * time.Second

// settingsLedger remembers, per target, what each claim-scoped setting was
// before the claim holding the target first changed it, and what the claim
// last set it to. The zero value is ready to use.
type settingsLedger struct {
	mu sync.Mutex
	// locks serialize, per target, one claim's settings change with putting
	// another claim's back, so neither reads the device while the other
	// writes it.
	locks   map[string]*sync.Mutex
	entries map[string]*settingsEntry
}

// settingsEntry is one target's record. holder is the callerKey of the
// claim that changed the rows.
type settingsEntry struct {
	holder string
	rows   map[string]*settingsRow
}

// settingsRow is one setting: before is its value when the claim first
// changed it, last is the value the claim last set.
type settingsRow struct {
	before, last any
}

// lock takes id's lock and returns its unlock.
func (l *settingsLedger) lock(id string) func() {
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
	return m.Unlock
}

func (l *settingsLedger) entry(id string) *settingsEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entries[id]
}

// setEntry records e for id; nil forgets id.
func (l *settingsLedger) setEntry(id string, e *settingsEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e == nil {
		delete(l.entries, id)
		return
	}
	if l.entries == nil {
		l.entries = map[string]*settingsEntry{}
	}
	l.entries[id] = e
}

// settleSettings puts id's claim-scoped settings back when the claim that
// changed them no longer holds id. A release and a new claim call it before
// answering, so the next holder never starts from the last one's settings.
func (s *Server) settleSettings(id string) {
	unlock := s.restores.lock(id)
	defer unlock()
	s.settleSettingsLocked(id)
}

// settleSettingsLater is the claim book's ended hook for a lapse or a
// dropped target. The book calls it with its lock held, so the restore,
// which talks to the device, runs on its own goroutine.
func (s *Server) settleSettingsLater(id string) {
	if s.restores.entry(id) == nil {
		return
	}
	go s.settleSettings(id)
}

// settleSettingsLocked is settleSettings with id's ledger lock held.
func (s *Server) settleSettingsLocked(id string) {
	e := s.restores.entry(id)
	if e == nil {
		return
	}
	if key, ok := s.claimHolderKey(id); ok && key == e.holder {
		return
	}
	s.restores.setEntry(id, nil)
	s.restoreSettings(id, e)
}

// claimHolderKey is the callerKey of id's claim, or ok false when nobody
// holds it.
func (s *Server) claimHolderKey(id string) (string, bool) {
	if s.claims == nil {
		return "", false
	}
	agent, session, ok := s.claims.holderOf(id)
	if !ok {
		return "", false
	}
	return callerKey(agent, session), true
}

// restoreSettings writes back each of e's rows the device still shows at the
// value the claim last set. A row changed since, by a person in the viewer
// or the Simulator's own Settings, is left as it is.
func (s *Server) restoreSettings(id string, e *settingsEntry) []string {
	var missing []string
	for id := range e.rows {
		missing = append(missing, id)
	}
	slices.Sort(missing)
	rec := map[string]any{"action": "settingsRestore", "target": id, "holder": e.holder}
	defer func() { s.trace.Record(rec) }()
	// Not Target: id's ledger lock is held, and a sim: id that is gone would
	// list simctl, up to 5s, before answering.
	t, listed := s.mgr.RegisteredTarget(id)
	ds, ok := t.(target.DeviceSettings)
	if !listed || !ok {
		rec["err"] = "the target is gone"
		return missing
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsRestoreTimeout)
	defer cancel()
	cur, err := ds.Settings(ctx)
	if err != nil {
		rec["err"] = err.Error()
		return missing
	}
	changes := map[string]any{}
	var restored, changedSince []string
	for _, row := range cur {
		r := e.rows[row.ID]
		if r == nil {
			continue
		}
		if row.Supported {
			missing = slices.DeleteFunc(missing, func(id string) bool { return id == row.ID })
		}
		if row.Supported && reflect.DeepEqual(row.Value, r.last) {
			changes[row.ID] = r.before
			restored = append(restored, row.ID)
		} else {
			changedSince = append(changedSince, row.ID)
		}
	}
	if len(changedSince) > 0 {
		rec["changedSince"] = changedSince
	}
	if len(changes) == 0 {
		return missing
	}
	rec["restored"] = restored
	if failed, notRestored, err := ds.ApplySettings(ctx, changes); err != nil {
		rec["err"], rec["failed"], rec["notRestored"] = err.Error(), failed, notRestored
		missing = append(missing, restored...)
	}
	return missing
}

// claimSettings starts a settings change on a target with claim-scoped
// settings. It first puts back any settings a claim that no longer holds the
// target left, then, when the caller holds the target's claim, reads what
// each scoped setting it changes for the first time is now. note records the
// change once it has taken; done ends the change and must always run.
func (s *Server) claimSettings(ctx context.Context, r *http.Request, id string, ds target.DeviceSettings, changes map[string]any) (note, done func()) {
	cs, ok := ds.(target.ClaimScopedSettings)
	if !ok {
		return func() {}, func() {}
	}
	done = s.restores.lock(id)
	s.settleSettingsLocked(id)
	note = func() {}
	key, held := s.claimHolderKey(id)
	caller := callerKey(agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession)))
	if !held || key != caller {
		return note, done
	}
	e := s.restores.entry(id)
	if e == nil {
		e = &settingsEntry{holder: key, rows: map[string]*settingsRow{}}
	}
	scoped := cs.ClaimScopedSettings()
	var fresh []string
	for _, sid := range scoped {
		if _, changing := changes[sid]; changing && e.rows[sid] == nil {
			fresh = append(fresh, sid)
		}
	}
	before := map[string]any{}
	if len(fresh) > 0 {
		// A read that fails leaves these rows out: the change still runs,
		// and the claim's end leaves them as they are.
		if cur, err := ds.Settings(ctx); err == nil {
			for _, row := range cur {
				if row.Supported && slices.Contains(fresh, row.ID) {
					before[row.ID] = row.Value
				}
			}
		}
	}
	note = func() {
		for _, sid := range scoped {
			v, changing := changes[sid]
			if !changing {
				continue
			}
			row := e.rows[sid]
			if row == nil {
				b, ok := before[sid]
				if !ok {
					continue
				}
				row = &settingsRow{before: b}
				e.rows[sid] = row
			}
			row.last = v
		}
		if len(e.rows) > 0 {
			s.restores.setEntry(id, e)
		}
	}
	return note, done
}
