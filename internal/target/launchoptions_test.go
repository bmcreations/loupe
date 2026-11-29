package target

import (
	"errors"
	"strings"
	"testing"
)

func TestLaunchOptionsCheck(t *testing.T) {
	many := make([]string, maxLaunchArgs+1)
	for _, tc := range []struct {
		name string
		o    LaunchOptions
		ok   bool
	}{
		{"none", LaunchOptions{}, true},
		{"args and env", LaunchOptions{Args: []string{"-flag", "1", "two words"}, Env: map[string]string{"APP_MODE": "bench"}}, true},
		{"relaunch alone", LaunchOptions{Relaunch: true}, true},
		{"too many args", LaunchOptions{Args: many}, false},
		{"long arg", LaunchOptions{Args: []string{strings.Repeat("a", maxLaunchArgLen+1)}}, false},
		{"NUL in an arg", LaunchOptions{Args: []string{"a\x00b"}}, false},
		{"lower-case env key", LaunchOptions{Env: map[string]string{"mode": "x"}}, false},
		{"loupe's own env key", LaunchOptions{Env: map[string]string{ReservedLaunchEnv: "/tmp/x.png"}}, false},
		{"newline in an env value", LaunchOptions{Env: map[string]string{"APP_MODE": "a\nb"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.o.Check()
			if tc.ok && err != nil {
				t.Fatalf("Check = %v, want nil", err)
			}
			if !tc.ok && !errors.Is(err, ErrBadLaunchOptions) {
				t.Fatalf("Check = %v, want ErrBadLaunchOptions", err)
			}
			if err != nil && strings.Contains(err.Error(), ErrBadLaunchSpec.Error()) {
				t.Errorf("error names an extension's spec, not the request: %v", err)
			}
		})
	}
}

func TestLaunchOptionsEmpty(t *testing.T) {
	if !(LaunchOptions{Args: []string{}, Env: map[string]string{}}).Empty() {
		t.Error("empty args and env are not empty")
	}
	for _, o := range []LaunchOptions{{Args: []string{"x"}}, {Env: map[string]string{"A": "1"}}, {Relaunch: true}} {
		if o.Empty() {
			t.Errorf("%+v is empty", o)
		}
	}
}
