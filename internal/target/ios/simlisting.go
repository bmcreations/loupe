package ios

import (
	"context"
	"errors"
	"sync"
	"time"
)

// A freeze or idle shutdown waits while a simctl device listing or state
// probe that covers the simulator is in flight, rather than skipping it to
// the next pass: listings run every few seconds, and the skip froze one of
// several idle simulators per pass. Device type and runtime listings read no
// device state and do not count.

// listingWait bounds an idle action's wait for listings, counted from its
// first wait: the 5 s poll's own bound, so it outlasts any one listing.
var listingWait = 5 * time.Second

// errListing is a freeze or shutdown check refused because a listing that
// covers the simulator began after the wait; the action waits again.
var errListing = errors.New("listing in flight")

var listings = listingSet{per: map[string]int{}, changed: make(chan struct{})}

type listingSet struct {
	mu sync.Mutex
	// all counts listings of every simulator, per those of one by UDID.
	all int
	per map[string]int
	// changed is closed and replaced each time a listing ends.
	changed chan struct{}
}

// listingScope is what `simctl list args...` reads: the one simulator named
// after devices, no device state (ok false) for device types or runtimes,
// and otherwise every simulator.
func listingScope(args []string) (udid string, ok bool) {
	for i, a := range args {
		switch a {
		case "devicetypes", "runtimes":
			return "", false
		case "devices":
			for _, b := range args[i+1:] {
				if isUDID(b) {
					return b, true
				}
			}
		}
	}
	return "", true
}

// isUDID matches the 8-4-4-4-12 hex form simctl prints.
func isUDID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f' || 'A' <= r && r <= 'F') {
				return false
			}
		}
	}
	return true
}

// beginListing counts a `simctl list args...` in flight until the returned
// func runs.
func beginListing(args []string) func() {
	udid, ok := listingScope(args)
	if !ok {
		return func() {}
	}
	l := &listings
	l.mu.Lock()
	if udid == "" {
		l.all++
	} else {
		l.per[udid]++
	}
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if udid == "" {
				l.all--
			} else if l.per[udid]--; l.per[udid] <= 0 {
				delete(l.per, udid)
			}
			close(l.changed)
			l.changed = make(chan struct{})
		})
	}
}

// covering reports how many listings in flight cover udid: those of every
// simulator and those of udid alone, and a channel closed when one ends.
func (l *listingSet) covering(udid string) (all, one int, changed <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all, l.per[udid], l.changed
}

func listingBusy(udid string) bool {
	all, one, _ := listings.covering(udid)
	return all+one > 0
}

// awaitListings waits until no listing covers udid, and reports false if one
// still does at deadline or when ctx ends. blocked is the time it waited.
func awaitListings(ctx context.Context, udid string, deadline time.Time) (ok bool, blocked time.Duration) {
	for {
		all, one, changed := listings.covering(udid)
		if all+one == 0 {
			return true, blocked
		}
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			return false, blocked
		}
		began := time.Now()
		t := time.NewTimer(left)
		select {
		case <-changed:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
		blocked += time.Since(began)
	}
}

// afterListings runs try, an idle action's checks and action, once no
// listing covers udid. A listing that begins between the wait and try's
// check under the lock makes try return errListing, and the wait starts
// again within the same bound. still rechecks, outside udid's lock, what
// may have changed during the wait; false drops the action. A wait that runs
// out leaves one trace record and the simulator for the next pass.
func afterListings(ctx context.Context, udid, action string, still func() bool, try func(waited time.Duration) (bool, error)) (bool, error) {
	deadline := time.Now().Add(listingWait)
	var waited time.Duration
	for {
		ok, blocked := awaitListings(ctx, udid, deadline)
		waited += blocked
		if !ok {
			all, one, _ := listings.covering(udid)
			rec := map[string]any{"action": "deferred", "for": action, "target": "sim:" + udid,
				"waitedMs": waited.Milliseconds(), "listings": all, "listingsOfThis": one}
			if ctx.Err() != nil {
				rec["error"] = ctx.Err().Error()
			}
			traceFreeze(rec)
			return false, nil
		}
		if still != nil && !still() {
			return false, nil
		}
		done, err := try(waited)
		if !errors.Is(err, errListing) {
			return done, err
		}
	}
}

// withWait adds to an idle action's trace record how long it waited for
// listings, when it did.
func withWait(rec map[string]any, waited time.Duration) map[string]any {
	if ms := waited.Milliseconds(); ms > 0 {
		rec["listingWaitMs"] = ms
	}
	return rec
}
