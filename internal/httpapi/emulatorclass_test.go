package httpapi

import (
	"context"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// unknown is an emulator serial AVDResolver has not classified yet.
var unknown = android.DeviceInfo{Serial: "emulator-5560", State: "device", Emulator: true, TransportID: "7"}

func listed(m *Manager, id string) bool {
	for _, ti := range m.Targets(context.Background()) {
		if ti.ID == id {
			return true
		}
	}
	return false
}

// captureStdout returns what f printed. SyncDevices logs with fmt.Printf.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = old }()
	f()
	w.Close()
	os.Stdout = old
	return <-done
}

// Until an emulator serial is known not to be droidsim, it gets no row at all,
// whatever adb says its state is: a droidsim adbd is listed as emulator-N
// offline or unauthorized before getprop answers, and a row for it would be a
// second, broken copy of loupe's own simulator.
func TestAnUnidentifiedEmulatorIsHeldInEveryState(t *testing.T) {
	for _, state := range []string{"device", "offline", "unauthorized", "authorizing", "connecting"} {
		t.Run(state, func(t *testing.T) {
			m := NewManager(target.Options{})
			d := unknown
			d.State = state
			if got := m.SyncDevices([]android.DeviceInfo{d}, buildADB); got != 1 {
				t.Errorf("SyncDevices pending = %d, want 1", got)
			}
			if listed(m, d.Serial) {
				t.Errorf("%s (%s) is listed while still pending", d.Serial, state)
			}
		})
	}
}

// A serial stays held across any number of syncs and state changes, and is
// listed on the first sync that says it is another device.
func TestAPendingSerialIsListedOnlyOnceItResolves(t *testing.T) {
	m := NewManager(target.Options{})
	var out string
	out += captureStdout(t, func() {
		for _, state := range []string{"offline", "offline", "device", "device"} {
			d := unknown
			d.State = state
			if got := m.SyncDevices([]android.DeviceInfo{d}, buildADB); got != 1 {
				t.Fatalf("SyncDevices pending = %d in state %s, want 1", got, state)
			}
			if listed(m, d.Serial) {
				t.Fatalf("listed in state %s while pending", state)
			}
		}
		d := unknown
		d.Class = android.EmulatorOther
		if got := m.SyncDevices([]android.DeviceInfo{d}, buildADB); got != 0 {
			t.Errorf("SyncDevices pending = %d once resolved, want 0", got)
		}
	})
	if !listed(m, unknown.Serial) {
		t.Error("a serial resolved as another device is not listed")
	}
	if n := strings.Count(out, unknown.Serial+" pending"); n != 1 {
		t.Errorf("logged pending %d times, want once:\n%s", n, out)
	}
	if n := strings.Count(out, unknown.Serial+" resolved as another device"); n != 1 {
		t.Errorf("logged the resolution %d times, want once:\n%s", n, out)
	}
}

// A serial that leaves adb while pending is forgotten, so coming back is
// logged again rather than silently held.
func TestAPendingSerialThatLeavesIsForgotten(t *testing.T) {
	m := NewManager(target.Options{})
	out := captureStdout(t, func() {
		m.SyncDevices([]android.DeviceInfo{unknown}, buildADB)
		m.SyncDevices(nil, buildADB)
		m.SyncDevices([]android.DeviceInfo{unknown}, buildADB)
	})
	if n := strings.Count(out, unknown.Serial+" pending"); n != 2 {
		t.Errorf("logged pending %d times, want 2 (once per arrival):\n%s", n, out)
	}
	if !strings.Contains(out, unknown.Serial+" left adb while pending") {
		t.Errorf("leaving while pending was not logged:\n%s", out)
	}
}

// An emulator port is reused: the device row a previous emulator left on the
// serial goes as soon as a new, unidentified emulator takes the port, rather
// than staying listed (even as missing) over what may be droidsim.
func TestAPendingSerialRemovesTheRowOfThePreviousEmulatorOnItsPort(t *testing.T) {
	m := NewManager(target.Options{})
	other := unknown
	other.Class = android.EmulatorOther
	m.SyncDevices([]android.DeviceInfo{other}, buildADB)
	if !listed(m, other.Serial) {
		t.Fatal("setup: the other emulator is not listed")
	}
	next := unknown
	next.TransportID = "8"
	next.State = "offline"
	if got := m.SyncDevices([]android.DeviceInfo{next}, buildADB); got != 1 {
		t.Errorf("SyncDevices pending = %d, want 1", got)
	}
	if listed(m, next.Serial) {
		t.Error("the previous emulator's row is still listed over a pending serial")
	}
}

// A droidsim adbd that loupe did not start is not loupe's to show, so it is
// never listed, ready or not.
func TestADroidsimInstanceLoupeDidNotStartIsNotListed(t *testing.T) {
	m := NewManager(target.Options{})
	other := unknown
	other.Class = android.EmulatorOther
	m.SyncDevices([]android.DeviceInfo{other}, buildADB)

	d := unknown
	d.TransportID = "9"
	d.Class = android.EmulatorDroidsim
	if got := m.SyncDevices([]android.DeviceInfo{d}, buildADB); got != 0 {
		t.Errorf("SyncDevices pending = %d, want 0", got)
	}
	if listed(m, d.Serial) {
		t.Error("an external droidsim instance is listed")
	}
}

type ownerTarget struct {
	serial string

	mu    sync.Mutex
	syncs []ownerSync
}

type ownerSync struct {
	d      android.DeviceInfo
	listed bool
}

func (o *ownerTarget) ID() string        { return "apksim:test" }
func (o *ownerTarget) Kind() target.Kind { return target.KindSimulator }
func (o *ownerTarget) Label() string     { return "test simulator" }
func (o *ownerTarget) Open(context.Context, target.Options) (target.Stream, error) {
	return nil, nil
}
func (o *ownerTarget) OwnedSerial() string { return o.serial }
func (o *ownerTarget) SyncSerial(d android.DeviceInfo, listed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.syncs = append(o.syncs, ownerSync{d, listed})
}

// loupe's own simulator gets its serial in every state, whatever the resolver
// made of it, and the serial is never listed on its own.
func TestTheSimulatorThatOwnsASerialGetsItInEveryState(t *testing.T) {
	m := NewManager(target.Options{})
	o := &ownerTarget{serial: unknown.Serial}
	m.Register(o)

	steps := []android.DeviceInfo{
		{Serial: unknown.Serial, State: "offline", Emulator: true},
		{Serial: unknown.Serial, State: "unauthorized", Emulator: true},
		{Serial: unknown.Serial, State: "device", Emulator: true, Class: android.EmulatorDroidsim},
		// Even a class this sync got wrong does not take the serial away.
		{Serial: unknown.Serial, State: "device", Emulator: true, Class: android.EmulatorOther},
	}
	for _, d := range steps {
		if got := m.SyncDevices([]android.DeviceInfo{d}, buildADB); got != 0 {
			t.Errorf("SyncDevices pending = %d for an owned serial, want 0", got)
		}
		if listed(m, d.Serial) {
			t.Errorf("owned serial listed on its own in state %s", d.State)
		}
	}
	m.SyncDevices(nil, buildADB)

	if len(o.syncs) != len(steps)+1 {
		t.Fatalf("owner got %d syncs, want %d: %+v", len(o.syncs), len(steps)+1, o.syncs)
	}
	for i, d := range steps {
		if !o.syncs[i].listed || o.syncs[i].d != d {
			t.Errorf("sync %d = %+v, want %+v listed", i, o.syncs[i], d)
		}
	}
	if last := o.syncs[len(steps)]; last.listed || last.d.Serial != unknown.Serial {
		t.Errorf("after adb stopped listing it, owner got %+v; want the serial unlisted", last)
	}
}

// adb's state for every serial in a listing is kept for checkUnready and
// pauseIdle, including a serial handed to its owner and one held pending, which
// both leave the loop early. A listing replaces the last one rather than
// adding to it, so a serial adb dropped keeps no state.
func TestSyncDevicesRecordsTheStateOfEveryListedSerial(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&ownerTarget{serial: "emulator-5562"})
	owned := android.DeviceInfo{Serial: "emulator-5562", State: "offline", Emulator: true}
	held := unknown
	held.State = "offline"
	phone := android.DeviceInfo{Serial: "R5CT", State: "unauthorized"}

	if got := m.SyncDevices([]android.DeviceInfo{owned, held, phone}, buildADB); got != 1 {
		t.Fatalf("SyncDevices pending = %d, want 1 (the unclassified emulator)", got)
	}
	m.mu.Lock()
	states, synced, pending := maps.Clone(m.adbStates), m.adbSynced, m.pendingSerials[held.Serial]
	m.mu.Unlock()
	want := map[string]string{owned.Serial: "offline", held.Serial: "offline", phone.Serial: "unauthorized"}
	if !maps.Equal(states, want) {
		t.Errorf("adbStates = %v, want %v", states, want)
	}
	if synced.IsZero() {
		t.Error("adbSynced is zero after a listing")
	}
	if !pending {
		t.Errorf("%s is not held pending", held.Serial)
	}

	m.SyncDevices([]android.DeviceInfo{phone}, buildADB)
	m.mu.Lock()
	states = maps.Clone(m.adbStates)
	m.mu.Unlock()
	if want := map[string]string{phone.Serial: "unauthorized"}; !maps.Equal(states, want) {
		t.Errorf("after a listing without the emulators, adbStates = %v, want %v", states, want)
	}
}

// An owner with no serial yet owns nothing: the serial is held pending like any
// other until the simulator learns it.
func TestAnOwnerWithoutASerialOwnsNothing(t *testing.T) {
	m := NewManager(target.Options{})
	o := &ownerTarget{}
	m.Register(o)
	if got := m.SyncDevices([]android.DeviceInfo{unknown}, buildADB); got != 1 {
		t.Errorf("SyncDevices pending = %d, want 1", got)
	}
	if len(o.syncs) != 0 {
		t.Errorf("owner with no serial got syncs: %+v", o.syncs)
	}
}

// Holding applies only to emulator serials. A phone over USB or a loopback
// tunnel is listed in every state, so the user still sees the reason.
func TestDevicesThatAreNotEmulatorsStillListInEveryState(t *testing.T) {
	m := NewManager(target.Options{})
	devices := []android.DeviceInfo{
		acmeAuth,
		{Serial: "ACME00000000002", State: "offline", USB: true},
		{Serial: "127.0.0.1:5555", State: "offline"},
	}
	if got := m.SyncDevices(devices, buildADB); got != 0 {
		t.Errorf("SyncDevices pending = %d, want 0", got)
	}
	for _, d := range devices {
		if !listed(m, d.Serial) {
			t.Errorf("%s (%s) is not listed", d.Serial, d.State)
		}
	}
}

// A named AVD is still handled as before, whatever Class says: its own target
// attaches it, and one with no target is listed as a device.
func TestANamedAVDIsNotHeld(t *testing.T) {
	m := NewManager(target.Options{})
	e := newAVD("pixel_10")
	m.Register(e)
	mine := named(unknown, "pixel_10")
	theirs := named(android.DeviceInfo{Serial: "emulator-5562", State: "device", Emulator: true}, "someone_elses")
	if got := m.SyncDevices([]android.DeviceInfo{mine, theirs}, buildADB); got != 0 {
		t.Errorf("SyncDevices pending = %d, want 0", got)
	}
	if e.Serial() != mine.Serial {
		t.Errorf("AVD attached as %q, want %q", e.Serial(), mine.Serial)
	}
	if !listed(m, theirs.Serial) {
		t.Error("an emulator of an unregistered AVD is not listed")
	}
}
