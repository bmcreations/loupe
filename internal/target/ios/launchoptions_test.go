package ios

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func TestSimLaunchWithOptionsStartsANewProcess(t *testing.T) {
	lib := dylibs(t, 1)[0]
	running := "4100\t0\tUIKitApplication:com.example.app[a1b2][rb-legacy]\n"
	for _, tc := range []struct {
		name       string
		list       string
		o          target.LaunchOptions
		want       []string
		relaunched bool
	}{
		{"args after the bundle, running", running,
			target.LaunchOptions{Args: []string{"-flag", "1", "two words"}},
			[]string{"-flag", "1", "two words"}, true},
		{"env as SIMCTL_CHILD_, sorted, not running", "",
			target.LaunchOptions{Env: map[string]string{"B_KEY": "2", "A_KEY": "1"}},
			[]string{"SIMCTL_CHILD_A_KEY=1", "SIMCTL_CHILD_B_KEY=2"}, false},
		{"relaunch alone", running,
			target.LaunchOptions{Relaunch: true}, nil, true},
		{"dyld inserts pass through", "",
			target.LaunchOptions{Env: map[string]string{"DYLD_INSERT_LIBRARIES": lib}},
			[]string{"SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=" + lib}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := stubSimLaunch(t, tc.list)
			s := &Simulator{info: SimInfo{UDID: "OPTIONS-TEST-UDID", OSVersion: "27.0"}}
			res, relaunched, err := s.LaunchWithOptions(context.Background(), "com.example.app", "", tc.o)
			if err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 {
				t.Fatalf("simctl calls = %q", *calls)
			}
			want := append([]string{"launch", "--terminate-running-process", "OPTIONS-TEST-UDID", "com.example.app"}, tc.want...)
			if got := (*calls)[0]; !reflect.DeepEqual(got, want) {
				t.Errorf("simctl = %q, want %q", got, want)
			}
			if relaunched != tc.relaunched {
				t.Errorf("relaunched = %v, want %v", relaunched, tc.relaunched)
			}
			if res.PID != 4242 {
				t.Errorf("pid = %d, want 4242", res.PID)
			}
		})
	}
}

func TestSimLaunchWithOptionsChecksBeforeSimctl(t *testing.T) {
	for _, o := range []target.LaunchOptions{
		{Env: map[string]string{target.ReservedLaunchEnv: "/tmp/x.png"}},
		{Env: map[string]string{"lower": "x"}},
		{Args: []string{"a\x00b"}},
	} {
		calls := stubSimLaunch(t, "")
		s := &Simulator{info: SimInfo{UDID: "OPTIONS-TEST-UDID", OSVersion: "27.0"}}
		if _, _, err := s.LaunchWithOptions(context.Background(), "com.example.app", "", o); !errors.Is(err, target.ErrBadLaunchOptions) {
			t.Errorf("%+v: err = %v, want ErrBadLaunchOptions", o, err)
		}
		if err := s.CheckLaunchOptions(o); !errors.Is(err, target.ErrBadLaunchOptions) {
			t.Errorf("%+v: CheckLaunchOptions = %v, want ErrBadLaunchOptions", o, err)
		}
		if len(*calls) != 0 {
			t.Errorf("%+v: ran simctl %q", o, *calls)
		}
	}
}
