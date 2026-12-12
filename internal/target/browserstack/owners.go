package browserstack

import (
	"fmt"
	"sync"

	"github.com/bmcreations/loupe/internal/cloud"
)

// A stop is keyed by device (`device-tunnel stop --device-id <UDID>`), so the
// driver has to know which remote session each device holds right now:
//
//   - Reserve and Reconnect must not take a session another live reservation
//     already owns, or the manager would release it as a partial reservation
//     and the device stop would end the first reservation's session.
//   - Release of a session a reconnect replaced on the same device must not
//     stop the device, or it would end the replacement.
//
// That knowledge is kept in memory only, and only about sessions this process
// started. Nothing about it is written beside the manager's state file: the
// manager reaps every persisted row (and every pending replacement) as an
// orphan after a restart, so after one no session from the earlier run is live
// and every orphan is released with its own stop. An earlier version persisted
// a device-to-session marker in a second file. The two files could disagree
// after a crash, and a stale marker made recovery skip the release of a billed
// session, so the file is gone and a leftover one is never read.
//
// A reservation records what the manager needs to act on it by itself: the
// session, its hardware ID once the CLI printed one, and for a replacement the
// session it replaced (metaKeyReplaces). Those are written by the manager with
// the row, in one atomic save.

// errDuplicateOwner means the CLI handed back a session, or a device, that
// another live reservation already owns. It wraps cloud.ErrConflict. The
// session belongs to that other reservation, so a start that fails with it
// returns no reservation: the manager would release it and end the other one.
var errDuplicateOwner = fmt.Errorf("%w: the BrowserStack CLI returned a session that is already reserved", cloud.ErrConflict)

// liveRec is what the driver knows about one live session it started.
type liveRec struct {
	// deviceID is the hardware ID, empty until the CLI has printed one.
	deviceID string
	// name is the requested device name, used only to tell that two sessions
	// without a hardware ID cannot be told apart by a name-keyed stop.
	name string
}

// ownership tracks the live sessions of one driver. The zero value is ready.
type ownership struct {
	mu   sync.Mutex
	live map[string]liveRec
	// replaced maps a session a reconnect replaced to its replacement. The old
	// session's remote end is gone (the device holds one session), and a stop
	// by device would now end the replacement.
	replaced map[string]string
}

// claim records sessionID as live. It refuses a session that is already live
// and a hardware ID another live session holds, except for replacing, the
// session sessionID takes over from: that one is marked replaced and no longer
// live. The returned undo reverses a claim whose record could not be written.
func (o *ownership) claim(sessionID string, rec liveRec, replacing string) (undo func(), err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, dup := o.live[sessionID]; dup && sessionID != replacing {
		return nil, errDuplicateOwner
	}
	if rec.deviceID != "" {
		for other, r := range o.live {
			if other != sessionID && other != replacing && r.deviceID == rec.deviceID {
				return nil, errDuplicateOwner
			}
		}
	}
	if o.live == nil {
		o.live = map[string]liveRec{}
	}
	oldRec, hadOld := o.live[replacing]
	prevRepl, hadRepl := o.replaced[replacing]
	o.live[sessionID] = rec
	if replacing != "" && replacing != sessionID {
		if o.replaced == nil {
			o.replaced = map[string]string{}
		}
		delete(o.live, replacing)
		o.replaced[replacing] = sessionID
	}
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.live, sessionID)
		if replacing != "" && replacing != sessionID {
			if hadOld {
				o.live[replacing] = oldRec
			}
			if hadRepl {
				o.replaced[replacing] = prevRepl
			} else {
				delete(o.replaced, replacing)
			}
		}
	}, nil
}

// setDevice fills in the hardware ID of a live session the CLI named after
// the session itself.
func (o *ownership) setDevice(sessionID, deviceID string) {
	if deviceID == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if rec, ok := o.live[sessionID]; ok && rec.deviceID == "" {
		rec.deviceID = deviceID
		o.live[sessionID] = rec
	}
}

// deviceLive reports whether a live session holds deviceID.
func (o *ownership) deviceLive(deviceID string) bool {
	if deviceID == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range o.live {
		if r.deviceID == deviceID {
			return true
		}
	}
	return false
}

// isReplaced reports whether a reconnect replaced sessionID in this process.
func (o *ownership) isReplaced(sessionID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.replaced[sessionID]
	return ok
}

// shareName reports whether another live session without a hardware ID was
// requested under the same device name as a stop by that name would name.
func (o *ownership) shareName(sessionID, name string) bool {
	if name == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for other, r := range o.live {
		if other != sessionID && r.deviceID == "" && r.name == name {
			return true
		}
	}
	return false
}

// done removes sessionID once its release has finished for good, so a
// completed session is never mistaken for a live owner.
func (o *ownership) done(sessionID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.live, sessionID)
}

// claimState remembers the claim a start's session callback made, so the code
// after startTunnel knows whether it still has to claim and can undo it.
type claimState struct {
	mu        sync.Mutex
	sessionID string
	undo      func()
}

func (c *claimState) set(sessionID string, undo func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionID, c.undo = sessionID, undo
}

func (c *claimState) has(sessionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.undo != nil && c.sessionID == sessionID
}

func (c *claimState) rollback() {
	c.mu.Lock()
	undo := c.undo
	c.undo = nil
	c.mu.Unlock()
	if undo != nil {
		undo()
	}
}
