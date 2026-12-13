package android

import (
	"errors"
	"sort"
	"sync"
)

// ErrExternalADBBridge is what RestartServer returns, without touching the
// adb server, while a registered external bridge says it is active.
var ErrExternalADBBridge = errors.New("an external bridge owns the adb server port")

var (
	bridgeMu sync.Mutex
	bridges  = map[string]*bridgeReg{}
)

// bridgeReg is one registration; its pointer tells registrations of the
// same name apart.
type bridgeReg struct{ active func() bool }

// RegisterExternalADBBridge declares that a process outside loupe may own the
// adb server port: AWS Device Farm's devicefarm-connect, for one, stops the
// local adb server and listens on 127.0.0.1:5037 itself. While active
// returns true, loupe's adb recovery leaves the port alone: RestartServer
// runs neither `adb kill-server` nor `start-server`, and signals nothing.
// A kill-server sent through such a bridge would reach whatever adb server
// it forwards to.
//
// name identifies the bridge in logs and traces, and registering a name
// again replaces its earlier check. active is called without loupe's locks
// held and must not block. The returned func removes this registration; it
// is safe to call more than once, and leaves alone a later registration
// under the same name.
func RegisterExternalADBBridge(name string, active func() bool) (unregister func()) {
	reg := &bridgeReg{active: active}
	bridgeMu.Lock()
	bridges[name] = reg
	bridgeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			bridgeMu.Lock()
			defer bridgeMu.Unlock()
			// An old unregister must not drop a newer registration of the
			// same name.
			if bridges[name] == reg {
				delete(bridges, name)
			}
		})
	}
}

// ActiveExternalADBBridge returns the name of a registered bridge that says
// it is active, or "" if none does. With several active, it returns the
// first by name.
func ActiveExternalADBBridge() string {
	type entry struct {
		name   string
		active func() bool
	}
	bridgeMu.Lock()
	list := make([]entry, 0, len(bridges))
	for n, f := range bridges {
		list = append(list, entry{n, f.active})
	}
	bridgeMu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })
	for _, e := range list {
		if e.active != nil && e.active() {
			return e.name
		}
	}
	return ""
}
