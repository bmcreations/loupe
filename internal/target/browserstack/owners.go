package browserstack

import (
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// A stop is keyed by device (`device-tunnel stop --device-id <UDID>`), so
// releasing a session that has been replaced on the same device would end the
// replacement. The driver therefore records which session owns each device:
// Reconnect moves the entry to the replacement, and Release of a session that
// no longer owns its device only cleans up local state.
//
// The record is persisted beside the manager's state file (StatePath +
// ".owners", 0600, atomic) rather than kept in memory or in the reservation:
// the manager reaps every persisted session as an orphan after a restart, and
// without the file a restart in the middle of a reconnect would release the
// old session by device and kill the replacement. The marker cannot live in
// the old reservation's Metadata: while a reconnect runs, the manager records
// the replacement as Pending and ignores updates to the live row.

// Entries are never removed when a session is released, only when they age
// out: the manager releases the old and the replacement row in no fixed order
// after a restart, and if the replacement's release erased the entry first,
// the old row would no longer look superseded and would stop the device a
// second time.

const ownerRetention = 30 * 24 * time.Hour

// ownerRec names the session that owns a device.
type ownerRec struct {
	SessionID string `json:"sessionId"`
	At        int64  `json:"at"`
}

// deviceKeys are the keys a session's device is known by: its UDID once the
// CLI has named it. The requested device name is used only when no UDID is
// known, because a lab can hold several units of one model and a name key
// would then be shared by sessions on different devices.
func deviceKeys(deviceID, model, osVersion string) []string {
	if deviceID != "" {
		return []string{"id:" + deviceID}
	}
	if model != "" {
		return []string{"name:" + deviceNameFor(model, osVersion)}
	}
	return nil
}

func reservationKeys(res cloud.TunnelReservation) []string {
	return deviceKeys(res.Metadata[metaKeyDeviceID], res.Model, res.OSVersion)
}

func (d *Driver) loadOwners() {
	if d.ownersPath == "" {
		return
	}
	var m map[string]ownerRec
	if err := cloud.LoadJSON(d.ownersPath, &m); err != nil {
		// An unreadable file was moved aside; start empty rather than fail.
		return
	}
	cutoff := d.now().Add(-ownerRetention).Unix()
	for k, rec := range m {
		if rec.SessionID != "" && rec.At >= cutoff {
			d.owners[k] = rec
		}
	}
}

// saveOwnersLocked persists the owner map. d.ownMu must be held.
func (d *Driver) saveOwnersLocked() error {
	if d.ownersPath == "" {
		return nil
	}
	return cloud.SaveJSON(d.ownersPath, d.owners)
}

// claimDevice makes sessionID the owner of every key, in memory and on disk.
// The memory map is updated even when the write fails.
func (d *Driver) claimDevice(sessionID string, keys ...string) error {
	if sessionID == "" || len(keys) == 0 {
		return nil
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	now := d.now().Unix()
	for _, k := range keys {
		d.owners[k] = ownerRec{SessionID: sessionID, At: now}
	}
	return d.saveOwnersLocked()
}

// supersededBy reports whether another session owns the device res runs on.
func (d *Driver) supersededBy(res cloud.TunnelReservation) bool {
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	for _, k := range reservationKeys(res) {
		if rec, ok := d.owners[k]; ok && rec.SessionID != res.SessionID {
			return true
		}
	}
	return false
}
