package android

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

const amStopCmd = "am start -W -S -n 'com.android.settings/.Settings'"

func TestLaunchAndroidRelaunchStopsThePackageFirst(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pidof      string
		relaunched bool
	}{
		{"running", "4100\n", true},
		{"not running", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeShell{answers: map[string]string{resolveCmd: resolveSettings, amStopCmd: amStartCold, pidofCmd: tc.pidof}}
			_, relaunched, err := launchAndroidOptions(context.Background(), f.run, "com.android.settings", "", target.LaunchOptions{Relaunch: true})
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{pidofCmd, resolveCmd, amStopCmd, pidofCmd}; !reflect.DeepEqual(f.calls, want) {
				t.Errorf("calls = %q, want %q", f.calls, want)
			}
			if relaunched != tc.relaunched {
				t.Errorf("relaunched = %v, want %v", relaunched, tc.relaunched)
			}
		})
	}
}

func TestLaunchAndroidOptionsWithoutRelaunchIsAPlainLaunch(t *testing.T) {
	f := &fakeShell{answers: map[string]string{resolveCmd: resolveSettings, amCmd: amStartCold}}
	if _, _, err := launchAndroidOptions(context.Background(), f.run, "com.android.settings", "", target.LaunchOptions{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{resolveCmd, amCmd, pidofCmd}; !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

func TestLaunchAndroidRefusesArgsAndEnvBeforeTheShell(t *testing.T) {
	for _, o := range []target.LaunchOptions{
		{Args: []string{"-flag"}},
		{Env: map[string]string{"APP_MODE": "bench"}, Relaunch: true},
	} {
		f := &fakeShell{}
		if _, _, err := launchAndroidOptions(context.Background(), f.run, "com.android.settings", "", o); !errors.Is(err, target.ErrBadLaunchOptions) {
			t.Errorf("%+v: err = %v, want ErrBadLaunchOptions", o, err)
		}
		if err := checkAndroidLaunchOptions(o); !errors.Is(err, target.ErrBadLaunchOptions) {
			t.Errorf("%+v: check = %v, want ErrBadLaunchOptions", o, err)
		}
		if len(f.calls) != 0 {
			t.Errorf("%+v: ran %q", o, f.calls)
		}
	}
}
