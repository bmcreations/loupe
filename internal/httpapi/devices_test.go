package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target/android"

	"github.com/bmcreations/loupe/internal/target"
)

func buildADB(d android.DeviceInfo) target.Target {
	return android.NewDevice(android.ADB{}, d, "", "")
}

var (
	acmeReady = android.DeviceInfo{Serial: "ACME00000000001", State: "device", Model: "Acme One"}
	acmeAuth  = android.DeviceInfo{Serial: "ACME00000000001", State: "unauthorized"}
	emulator  = android.DeviceInfo{Serial: "emulator-5554", State: "device", Model: "sdk_gphone16k_arm64", Emulator: true, Class: android.EmulatorOther}
)

func infoFor(t *testing.T, m *Manager, id string) TargetInfo {
	t.Helper()
	for _, ti := range m.Targets(context.Background()) {
		if ti.ID == id {
			return ti
		}
	}
	t.Fatalf("target %q is not listed", id)
	return TargetInfo{}
}

// What happened on 2026-09-23: the Acme One dropped off adb overnight and the
// phone kept reconnecting to it, each attempt failing at the jar push with
// "failed to get feature set: device 'ACME00000000001' not found".
func TestADeviceAdbStopsListingIsKeptAndSaysWhy(t *testing.T) {
	m := NewManager(target.Options{})
	m.SyncDevices([]android.DeviceInfo{acmeReady, emulator}, buildADB)
	if !infoFor(t, m, acmeReady.Serial).Available {
		t.Fatal("a ready device is listed unavailable")
	}

	m.SyncDevices([]android.DeviceInfo{emulator}, buildADB)

	got := infoFor(t, m, acmeReady.Serial)
	if got.Available || got.State != "missing" {
		t.Fatalf("after unplugging: available=%v state=%q, want false/missing", got.Available, got.State)
	}
	if !strings.Contains(got.Reason, "Acme One") || !strings.Contains(got.Reason, "not connected") {
		t.Errorf("reason %q does not name the device and say it is not connected", got.Reason)
	}
	if !infoFor(t, m, emulator.Serial).Available {
		t.Error("the device still attached became unavailable")
	}

	m.SyncDevices([]android.DeviceInfo{acmeReady, emulator}, buildADB)
	if !infoFor(t, m, acmeReady.Serial).Available {
		t.Error("plugging the device back in did not make it available")
	}
}

// What happened on 2026-12-03: two Firebase tunnels, localhost:53900 and
// localhost:54648, dropped or were released by another loupe, and stayed in
// this one's picker as "not connected" until it restarted. A tunnel that
// comes back takes a new port, so a missing loopback serial is dropped after
// lostTunnelFor; a USB or Wi-Fi serial is still kept.
func TestAMissingTunnelSerialIsDroppedAfterAMinute(t *testing.T) {
	tunnel := android.DeviceInfo{Serial: "localhost:53900", State: "device", Model: "Pixel 10"}
	wifi := android.DeviceInfo{Serial: "192.168.1.20:5555", State: "device", Model: "Acme One"}
	m := NewManager(target.Options{})
	m.SyncDevices([]android.DeviceInfo{acmeReady, tunnel, wifi}, buildADB)
	m.SyncDevices(nil, buildADB)
	for _, id := range []string{acmeReady.Serial, tunnel.Serial, wifi.Serial} {
		if got := m.Presence(id); got != "missing" {
			t.Fatalf("%s presence = %q, want missing", id, got)
		}
	}

	m.dropLostTunnels(time.Now().Add(lostTunnelFor - time.Second))
	if _, ok := m.Target(tunnel.Serial); !ok {
		t.Fatal("the tunnel serial was dropped before lostTunnelFor")
	}
	m.dropLostTunnels(time.Now().Add(lostTunnelFor + time.Second))
	if _, ok := m.Target(tunnel.Serial); ok {
		t.Error("the tunnel serial is still a target after lostTunnelFor missing")
	}
	if got := m.Presence(tunnel.Serial); got != "" {
		t.Errorf("dropped serial presence = %q, want none", got)
	}
	for _, id := range []string{acmeReady.Serial, wifi.Serial} {
		if _, ok := m.Target(id); !ok {
			t.Errorf("%s was dropped; only loopback serials should be", id)
		}
	}
}

// A tunnel serial that adb lists again before the minute is up is a device
// again, and is not dropped by the check its going missing armed.
func TestATunnelSerialThatComesBackIsKept(t *testing.T) {
	tunnel := android.DeviceInfo{Serial: "127.0.0.1:54648", State: "device", Model: "Pixel 10"}
	m := NewManager(target.Options{})
	m.SyncDevices([]android.DeviceInfo{tunnel}, buildADB)
	m.SyncDevices(nil, buildADB)
	m.SyncDevices([]android.DeviceInfo{tunnel}, buildADB)
	m.dropLostTunnels(time.Now().Add(2 * lostTunnelFor))
	if !infoFor(t, m, tunnel.Serial).Available {
		t.Error("a tunnel serial adb lists again was dropped or left unavailable")
	}
}

func TestLoopbackSerials(t *testing.T) {
	for id, want := range map[string]bool{
		"localhost:53900":               true,
		"127.0.0.1:5555":                true,
		"[::1]:5555":                    true,
		"192.168.1.20:5555":             false,
		"emulator-5554":                 false,
		"SM02G4061915766":               false,
		"localhost:adb":                 false,
		"adb-ABC._adb-tls-connect._tcp": false,
	} {
		if got := isLoopbackSerial(id); got != want {
			t.Errorf("isLoopbackSerial(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestAcquiringAMissingDeviceFailsWithoutTouchingAdb(t *testing.T) {
	m := NewManager(target.Options{})
	m.SyncDevices([]android.DeviceInfo{acmeReady}, buildADB)
	m.SyncDevices(nil, buildADB)

	// The zero ADB has no jar and no device, so reaching adb would fail with
	// something about a push, not about the device being gone.
	_, err := m.Acquire(context.Background(), acmeReady.Serial)
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("Acquire err = %v, want the device named as not connected", err)
	}
	if got := infoFor(t, m, acmeReady.Serial).LastError; got != err.Error() {
		t.Errorf("lastError = %q, want %q", got, err.Error())
	}
}

// An android.Device keeps the state it was built with and refuses to open when
// that was not "device", so a device that is authorized after startup has to
// be rebuilt or it stays unopenable for the life of the process.
func TestADeviceThatBecomesAuthorizedIsRebuilt(t *testing.T) {
	m := NewManager(target.Options{})
	m.SyncDevices([]android.DeviceInfo{acmeAuth}, buildADB)

	got := infoFor(t, m, acmeAuth.Serial)
	if got.Available || !strings.Contains(got.Reason, "USB debugging") {
		t.Fatalf("unauthorized: available=%v reason=%q", got.Available, got.Reason)
	}

	m.SyncDevices([]android.DeviceInfo{acmeReady}, buildADB)
	tgt, _ := m.Target(acmeReady.Serial)
	if info := tgt.(*android.Device).Info(); info != acmeReady {
		t.Errorf("target still carries %+v, want %+v", info, acmeReady)
	}
	if got := infoFor(t, m, acmeReady.Serial); !got.Available || got.Label != acmeReady.Label() {
		t.Errorf("after authorizing: available=%v label=%q", got.Available, got.Label)
	}
}

func newAVD(name string) *android.Emulator {
	return android.NewEmulator(android.ADB{Path: "/nonexistent/loupe-test-adb"}, android.EmulatorConfig{AVD: name}, "", "")
}

func named(d android.DeviceInfo, avd string) android.DeviceInfo {
	d.AVD = avd
	return d
}

func TestARunningAVDIsNotListedTwice(t *testing.T) {
	m := NewManager(target.Options{})
	e := newAVD("pixel_10")
	m.Register(e)
	m.SyncDevices([]android.DeviceInfo{named(emulator, "pixel_10")}, buildADB)

	if e.Serial() != emulator.Serial {
		t.Fatalf("AVD attached as %q, want %q", e.Serial(), emulator.Serial)
	}
	for _, info := range m.Targets(context.Background()) {
		if info.ID == emulator.Serial {
			t.Error("the AVD's serial was listed as a second target")
		}
	}
}

// An agent or bookmark that named the serial before AVDs had ids of their
// own still reaches the AVD, and its session, rather than a 404.
func TestARunningAVDAnswersToItsSerial(t *testing.T) {
	m := NewManager(target.Options{})
	e := newAVD("pixel_10")
	m.Register(e)
	m.SyncDevices([]android.DeviceInfo{named(emulator, "pixel_10")}, buildADB)

	got, ok := m.Target(emulator.Serial)
	if !ok || got != target.Target(e) {
		t.Fatalf("Target(%q) = %v, %v; want the AVD", emulator.Serial, got, ok)
	}
}

// A serial listed as a device (an emulator that answered as neither an AVD
// nor droidsim) can later turn out to be an AVD on the same port. Once named,
// that entry has to go, not linger as "missing" beside the AVD.
func TestASerialListedBeforeItsNameWasKnownIsRemoved(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(newAVD("pixel_10"))
	m.SyncDevices([]android.DeviceInfo{emulator}, buildADB)
	if _, ok := m.targets[emulator.Serial]; !ok {
		t.Fatal("an unnamed emulator should be listed by serial")
	}
	m.SyncDevices([]android.DeviceInfo{named(emulator, "pixel_10")}, buildADB)
	if _, ok := m.targets[emulator.Serial]; ok {
		t.Error("the serial entry survived its emulator being named")
	}
}

func TestAnAVDThatStopsIsDetached(t *testing.T) {
	m := NewManager(target.Options{})
	e := newAVD("pixel_10")
	m.Register(e)
	m.SyncDevices([]android.DeviceInfo{named(emulator, "pixel_10")}, buildADB)
	m.SyncDevices(nil, buildADB)

	if e.Serial() != "" || !e.BootsOnOpen() {
		t.Errorf("after stopping: serial=%q bootsOnOpen=%v, want detached", e.Serial(), e.BootsOnOpen())
	}
	if _, ok := m.Target(emulator.Serial); ok {
		t.Error("a stopped AVD still answers to the serial it ran as")
	}
	info := infoFor(t, m, e.ID())
	if !info.Available {
		t.Errorf("a stopped AVD is unavailable (%q); opening it boots it", info.Reason)
	}
}

// An emulator running an AVD with no target -- one from another AVD home --
// is still a device that streams.
func TestAnEmulatorOfAnUnknownAVDIsListedBySerial(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(newAVD("pixel_10"))
	m.SyncDevices([]android.DeviceInfo{named(emulator, "someone_elses")}, buildADB)
	if _, ok := m.targets[emulator.Serial]; !ok {
		t.Error("an emulator of an unregistered AVD was not listed")
	}
}

func TestTargetsAdbDoesNotTrackAreAlwaysAvailable(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&stubTarget{})
	m.SyncDevices(nil, buildADB)
	if got := infoFor(t, m, "stub"); !got.Available || got.State != "" {
		t.Errorf("stub: available=%v state=%q", got.Available, got.State)
	}
}

// failOnce fails its first Open and succeeds afterwards, which is a device
// that was mid-boot on the first attempt.
type failOnce struct {
	stubTarget
	failed bool
}

func (f *failOnce) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("connect control socket: dial tcp: refused")
	}
	return f.stubTarget.Open(ctx, opts)
}

func TestTheLastErrorClearsOnceATargetOpens(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&failOnce{})

	if _, err := m.Acquire(context.Background(), "stub"); err == nil {
		t.Fatal("first Acquire succeeded")
	}
	if got := infoFor(t, m, "stub").LastError; !strings.Contains(got, "refused") {
		t.Fatalf("lastError = %q after a failed open", got)
	}

	s, err := m.Acquire(context.Background(), "stub")
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	defer s.Close()
	if got := infoFor(t, m, "stub").LastError; got != "" {
		t.Errorf("lastError = %q after a successful open, want empty", got)
	}
}

// The list came from a map, so two calls a moment apart disagreed on order,
// and a client that polls it rebuilt its picker every time -- closing the
// select under a finger on iOS.
func TestTheTargetListHasAFixedOrder(t *testing.T) {
	m := NewManager(target.Options{})
	m.Register(&target.Synthetic{})
	m.SyncDevices([]android.DeviceInfo{
		emulator,
		acmeReady,
		{Serial: "emulator-5556", State: "device", Emulator: true, Class: android.EmulatorOther},
		{Serial: "AAAA", State: "device"},
	}, buildADB)

	want := []string{"AAAA", acmeReady.Serial, emulator.Serial, "emulator-5556", "synthetic"}
	for i := 0; i < 50; i++ {
		var got []string
		for _, ti := range m.Targets(context.Background()) {
			got = append(got, ti.ID)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("call %d: order %v, want %v", i, got, want)
		}
	}
}

// A released Firebase device stays in adb's list until its tunnel closes, so
// the next track-devices update named it again and the row came back as
// "missing" (10 Nov, localhost:50060).
func TestAnUnregisteredDeviceAdbStillListsDoesNotComeBack(t *testing.T) {
	m := NewManager(target.Options{})
	remote := android.DeviceInfo{Serial: "localhost:50060", State: "device"}
	m.SyncDevices([]android.DeviceInfo{remote}, buildADB)
	m.Unregister(remote.Serial)

	m.SyncDevices([]android.DeviceInfo{remote}, buildADB)
	m.SyncDevices(nil, buildADB)

	for _, ti := range m.Targets(context.Background()) {
		if ti.ID == remote.Serial {
			t.Fatalf("released device is listed again: %+v", ti)
		}
	}
}
