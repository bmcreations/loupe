package android

import (
	"slices"
	"testing"
)

func TestEmulatorAudioRequiresMatchingAuthenticatedEndpoint(t *testing.T) {
	const props = "port.serial=5554\navd.name=Pixel\ngrpc.port=8554\n"
	for _, tc := range []struct {
		data, serial, avd string
		want              bool
	}{
		{props, "emulator-5554", "Pixel", false},
		{props + "grpc.token=test", "emulator-5556", "Pixel", false},
		{props + "grpc.token=test", "emulator-5554", "Other", false},
		{props + "grpc.token=test", "emulator-5554", "Pixel", true},
	} {
		_, ok := parseAudioAddress(tc.data, tc.serial, tc.avd)
		if ok != tc.want {
			t.Fatalf("unexpected availability %t", ok)
		}
	}
	old := emulatorArgs("Pixel", 5554, "auto", "", false, true)
	args := audioBootArgs(old, 5554)
	if !slices.Contains(old, "-no-audio") || slices.Contains(args, "-no-audio") || !slices.Contains(args, "-grpc-use-token") || !slices.Contains(args, "-no-skin") {
		t.Fatal("unexpected SDK arguments")
	}
}
