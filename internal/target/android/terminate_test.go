package android

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func TestTerminateAndroidStopsAnInstalledPackage(t *testing.T) {
	f := &fakeShell{answers: map[string]string{
		"pm path 'com.example.app'": "package:/data/app/base.apk\n",
	}}
	if err := terminateAndroid(context.Background(), f.run, "com.example.app"); err != nil {
		t.Fatal(err)
	}
	want := []string{"pm path 'com.example.app'", "am force-stop 'com.example.app'"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("ran %q, want %q", f.calls, want)
	}
}

// am force-stop says nothing for a package that is not there, so the
// missing package is caught before it.
func TestTerminateAndroidNamesAMissingPackage(t *testing.T) {
	f := &fakeShell{}
	err := terminateAndroid(context.Background(), f.run, "com.example.gone")
	if !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("err = %v, want ErrAppNotInstalled", err)
	}
	if want := []string{"pm path 'com.example.gone'"}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("ran %q, want %q", f.calls, want)
	}
}

func TestTerminateAndroidRejectsANameBeforeTheShell(t *testing.T) {
	f := &fakeShell{}
	if err := terminateAndroid(context.Background(), f.run, "com.example; reboot"); err == nil {
		t.Fatal("a bad package name was accepted")
	}
	if len(f.calls) != 0 {
		t.Errorf("ran %q", f.calls)
	}
}
