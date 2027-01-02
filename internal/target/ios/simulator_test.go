package ios

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// The shape `xcrun simctl list -j devices available` printed on this machine,
// trimmed to the fields read and one device per case.
const simctlListing = `{"devices":{
  "com.apple.CoreSimulator.SimRuntime.iOS-27-0":[
    {"udid":"1651B3AF-0FCC-4297-A849-F78349FC26F3","name":"iPhone 18 Pro","state":"Shutdown","isAvailable":true,
     "deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-18-Pro"},
    {"udid":"AAAAAAAA-0000-0000-0000-000000000001","name":"iPad Pro 13-inch (M5)","state":"Booted","isAvailable":true,
     "deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13-inch-M5-12GB"},
    {"udid":"AAAAAAAA-0000-0000-0000-000000000002","name":"Broken","state":"Shutdown","isAvailable":false,
     "deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17"}
  ],
  "com.apple.CoreSimulator.SimRuntime.watchOS-27-0":[
    {"udid":"AAAAAAAA-0000-0000-0000-000000000003","name":"Apple Watch Ultra 3","state":"Shutdown","isAvailable":true,
     "deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.Apple-Watch-Ultra-3-49mm"}
  ],
  "com.apple.CoreSimulator.SimRuntime.iOS-27-2-iPhone19-4":[
    {"udid":"AAAAAAAA-0000-0000-0000-000000000004","name":"iPhone Duo","state":"Shutdown","isAvailable":true,
     "deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-Duo"}
  ],
  "com.apple.CoreSimulator.SimRuntime.tvOS-27-3":[{"udid":"TV","name":"Apple TV","isAvailable":true,"state":"Booted"}],
  "com.apple.CoreSimulator.SimRuntime.xrOS-27-3":[{"udid":"V","isAvailable":true}],
  "com.apple.CoreSimulator.SimRuntime.iOS-26-5":[]
}}`

func TestParseSimctlListKeepsSupportedSimulators(t *testing.T) {
	sims, err := parseSimctlList([]byte(simctlListing))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]SimInfo{}
	for _, s := range sims {
		byName[s.Name] = s
	}
	if len(sims) != 5 {
		t.Fatalf("got %d simulators %v, want the iPhone, iPad, Duo, Watch and TV", len(sims), sims)
	}
	for _, tc := range []struct{ name, form, os, version string }{
		{"Apple TV", "tv", "tvos", "27.3"}, {"Apple Watch Ultra 3", "wear", "watchos", "27.0"},
	} {
		sim := NewSimulator(byName[tc.name], "")
		desc, err := sim.Describe(t.Context())
		if err != nil || desc.Form != tc.form || desc.OS != tc.os || desc.OSVersion != tc.version {
			t.Errorf("%s: %+v, %v", tc.name, desc, err)
		}
		sim.SetBootHooks(func() bool { t.Fatal("unexpected iOS slim settings"); return true }, nil)
		sim.prepareSlim()
	}
	phone := byName["iPhone 18 Pro"]
	if phone.OSVersion != "27.0" || phone.Form != "phone" || phone.Booted() ||
		phone.DeviceType != "com.apple.CoreSimulator.SimDeviceType.iPhone-18-Pro" {
		t.Errorf("iPhone parsed as %+v", phone)
	}
	pad := byName["iPad Pro 13-inch (M5)"]
	if pad.Form != "tablet" || !pad.Booted() {
		t.Errorf("iPad parsed as %+v", pad)
	}
	// The Duo runtime's identifier carries its device family after the
	// version: iOS-27-2-iPhone19-4 is iOS 27.2.
	if duo := byName["iPhone Duo"]; duo.OSVersion != "27.2" {
		t.Errorf("Duo OSVersion = %q, want 27.2", duo.OSVersion)
	}
}

func TestRuntimeVersion(t *testing.T) {
	for _, tc := range []struct{ suffix, want string }{
		{"27-0", "27.0"},
		{"26-5", "26.5"},
		{"27-2", "27.2"},
		{"27-2-iPhone19-4", "27.2"},
		{"26-0-1", "26.0.1"},
		{"18-5", "18.5"},
		{"beta-1", "beta.1"},
	} {
		if got := runtimeVersion(tc.suffix); got != tc.want {
			t.Errorf("runtimeVersion(%q) = %q, want %q", tc.suffix, got, tc.want)
		}
	}
}

func TestASimulatorBootsOnOpenOnlyWhileShutDown(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "u", Name: "iPhone", State: "Shutdown"}, "")
	if !s.BootsOnOpen() {
		t.Error("a shut-down simulator does not say it boots on open")
	}
	s.Update(SimInfo{UDID: "u", Name: "iPhone", State: "Booted"})
	if s.BootsOnOpen() {
		t.Error("a simulator booted from Xcode still says it boots on open")
	}
	if s.ID() != "sim:u" {
		t.Errorf("id %q", s.ID())
	}
}

func TestOnlySyntheticRefusesInput(t *testing.T) {
	if target.KindSynthetic.AcceptsInput() {
		t.Error("synthetic reports it accepts input")
	}
	for _, k := range []target.Kind{target.KindDevice, target.KindEmulator, target.KindSimulator} {
		if !k.AcceptsInput() {
			t.Errorf("%s reports it does not accept input", k)
		}
	}
}

func TestExitStderrKeepsTheFirstLineOfStderr(t *testing.T) {
	// Output fills ExitError.Stderr, as it does for simctl list.
	_, err := exec.Command("sh", "-c", "echo 'CoreSimulatorService connection became invalid' >&2; echo second >&2; exit 1").Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want an ExitError", err)
	}
	if got, want := exitStderr(err), ": CoreSimulatorService connection became invalid"; got != want {
		t.Errorf("exitStderr = %q, want %q", got, want)
	}
	ee.Stderr = []byte(strings.Repeat("x", 300))
	if got := exitStderr(ee); len(got) != len(": ")+200 {
		t.Errorf("exitStderr kept %d bytes, want 200 after the colon", len(got)-2)
	}
	ee.Stderr = nil
	if got := exitStderr(ee); got != "" {
		t.Errorf("exitStderr with no stderr = %q, want empty", got)
	}
	if got := exitStderr(errors.New("not an exit")); got != "" {
		t.Errorf("exitStderr of another error = %q, want empty", got)
	}
}

func TestTVAndWatchCreation(t *testing.T) {
	rts, err := ParseSimRuntimes([]byte(`{"runtimes":[
 {"identifier":"com.apple.CoreSimulator.SimRuntime.tvOS-27-3","platform":"tvOS","isAvailable":true,
 "supportedDeviceTypes":[{"identifier":"tv","productFamily":"Apple TV"},{"identifier":"watch","productFamily":"Apple Watch"}]},
 {"identifier":"com.apple.CoreSimulator.SimRuntime.watchOS-27-3","platform":"watchOS","isAvailable":true,
 "supportedDeviceTypes":[{"identifier":"watch","productFamily":"Apple Watch"},{"identifier":"phone","productFamily":"iPhone"}]},
 {"identifier":"com.apple.CoreSimulator.SimRuntime.tvOS-27-3","platform":"watchOS","isAvailable":true,
 "supportedDeviceTypes":[{"identifier":"watch","productFamily":"Apple Watch"}]}]}`))
	if err != nil || len(rts) != 2 {
		t.Fatalf("runtimes: %+v, %v", rts, err)
	}
	for i, tc := range []struct{ id, group string }{{"tv", target.GroupTV}, {"watch", target.GroupWear}} {
		types := rts[i].Types
		if len(types) != 1 || types[0].ID != tc.id || simGroup(types[0].Family) != tc.group {
			t.Fatalf("types: %+v", types)
		}
	}
}
