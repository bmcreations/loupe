package android

import (
	"context"
	"sync"
	"time"
)

// AVDResolver classifies each emulator-* serial adb lists, filling in
// DeviceInfo.Class and, for an AVD, DeviceInfo.AVD, which is how an emulator
// serial is mapped to the AVD target it belongs to and how a droidsim
// instance is kept from being listed as a device.
//
// A serial resolves as droidsim on the first of: an apksim adbd process
// serving its port (the process table, which works while adb lists it
// offline); adb's listing showing product:droidsim… or device:droidsim; or
// ro.hardware, ro.product.device or ro.product.manufacturer reading droidsim.
// It resolves as an AVD when an emulator process was started on its console
// port, its console names it, or ro.boot.qemu.avd_name does. It resolves as
// another device only on a positive answer: ready, a getprop that worked, and
// a non-empty ro.hardware that is not droidsim. Anything else is pending:
// a read that failed, timed out or came back empty is not an answer.
// Loupe's own simulators and the AVDs it is booting are claimed by their
// port in Manager.SyncDevices, which knows them.
//
// An answer costs a process-table read and a getprop, and the device list
// arrives on every adb state change, so a resolved serial is not asked again
// on the same connection: the key is the serial and adb's transport_id
// together. A serial whose transport changed is a new emulator on a reused
// port, possibly something else entirely, and is asked again. A listing with
// no transport_id (an adb too old to report it) has nothing to tell one
// emulator on a serial from the next, so its answer is never remembered and
// it is asked on every call. A pending serial is never remembered either, so
// every call tries it again, for as long as it stays unresolved. Entries for
// serials adb no longer lists are dropped on the next call.
//
// A remembered answer is not the last word. adb's listing naming droidsim
// replaces any other remembered answer for the same key, since it costs
// nothing to read and nothing else lists that way. And transport_ids are
// only unique within one adb server: after a restart the same serial and id
// can be another emulator, so the caller calls Reset when its tracking
// session ends.
type AVDResolver struct {
	adb   ADB
	mu    sync.Mutex
	known map[string]resolved

	// Seams for tests: the console and the property read.
	consoleName func(ctx context.Context, adb ADB, serial string) (string, error)
	readProps   func(ctx context.Context, adb ADB, serial string) (emulatorProps, bool)
}

// resolved is a remembered answer for one connection.
type resolved struct {
	class EmulatorClass
	avd   string
}

func NewAVDResolver(adb ADB) *AVDResolver {
	return &AVDResolver{
		adb:         adb,
		known:       map[string]resolved{},
		consoleName: consoleAVDName,
		readProps:   readEmulatorProps,
	}
}

func consoleAVDName(ctx context.Context, adb ADB, serial string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	return adb.ConsoleAVDName(cctx, serial)
}

// resolveTimeout bounds one getprop. An emulator that is still booting can
// hold a shell open; it is asked again on the next listing.
const resolveTimeout = 2 * time.Second

// Reset forgets every remembered answer, so each serial is asked again on
// the next call. Call it when adb's track-devices session ends.
func (r *AVDResolver) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.known)
}

// Resolve returns devices with Class set on every emulator it can classify,
// and AVD on every one it can name. One that cannot be classified yet is
// returned pending. The process table is read at most once per call, and
// only when an emulator is not already known.
func (r *AVDResolver) Resolve(ctx context.Context, devices []DeviceInfo) []DeviceInfo {
	out := make([]DeviceInfo, len(devices))
	copy(out, devices)

	r.mu.Lock()
	defer r.mu.Unlock()
	live := map[string]bool{}
	var procs []process
	procsRead := false
	table := func() []process {
		if !procsRead {
			procsRead = true
			procs, _ = listProcesses(ctx)
		}
		return procs
	}
	for i, d := range out {
		if !d.Emulator {
			continue
		}
		// Without a transport_id the serial alone cannot tell one emulator
		// from the next on a reused port, so nothing is remembered for it.
		keep := d.TransportID != ""
		key := d.Serial + "/" + d.TransportID
		var res resolved
		var ok bool
		if keep {
			live[key] = true
			res, ok = r.known[key]
		}
		switch {
		case !ok:
			res = r.classify(ctx, d, table)
			if keep && res.class != EmulatorPending {
				r.known[key] = res
			}
		case res.class != EmulatorDroidsim && listedAsDroidsim(d):
			res = resolved{class: EmulatorDroidsim}
			r.known[key] = res
		}
		out[i].Class = res.class
		if res.avd != "" {
			out[i].AVD = res.avd
		}
	}
	for key := range r.known {
		if !live[key] {
			delete(r.known, key)
		}
	}
	return out
}

// classify asks one emulator serial what it is, cheapest signal first.
func (r *AVDResolver) classify(ctx context.Context, d DeviceInfo, table func() []process) resolved {
	if port := consolePort(d.Serial); port != 0 {
		ps := table()
		if droidsimAdbdOnPort(ps, port+1) {
			return resolved{class: EmulatorDroidsim}
		}
		if name := avdOnConsolePort(ps, port); name != "" {
			return resolved{class: EmulatorAVD, avd: name}
		}
	}
	if listedAsDroidsim(d) {
		return resolved{class: EmulatorDroidsim}
	}
	if !d.Ready() {
		return resolved{}
	}
	// The console first: an emulator a previous server process paused
	// answers only the console, and unnamed it would never attach and every
	// open would try to boot a second copy. See nameEmulator.
	if name, err := r.consoleName(ctx, r.adb, d.Serial); err == nil && name != "" {
		return resolved{class: EmulatorAVD, avd: name}
	}
	p, ok := r.readProps(ctx, r.adb, d.Serial)
	switch {
	case !ok:
		return resolved{}
	case p.droidsim():
		return resolved{class: EmulatorDroidsim}
	case p.avdName != "":
		return resolved{class: EmulatorAVD, avd: p.avdName}
	case p.hardware != "":
		return resolved{class: EmulatorOther}
	}
	return resolved{}
}
