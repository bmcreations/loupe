package ios

import (
	"errors"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func TestCheckContainerPull(t *testing.T) {
	for _, tc := range []struct {
		bundle, rel string
		ok          bool
	}{
		{"com.example.app", "", true},
		{"com.example.app", "Documents/run.json", true},
		{"", "Documents", false},
		{"com.example.app;reboot", "Documents", false},
		{"com.example.app", "../x", false},
		{"com.example.app", "/etc/passwd", false},
		{"com.example.app", "Documents/../../x", false},
	} {
		err := checkContainerPull(tc.bundle, tc.rel)
		if tc.ok && err != nil {
			t.Errorf("checkContainerPull(%q, %q) = %v; want nil", tc.bundle, tc.rel, err)
		}
		if !tc.ok && !errors.Is(err, target.ErrPathOutOfScope) {
			t.Errorf("checkContainerPull(%q, %q) = %v; want ErrPathOutOfScope", tc.bundle, tc.rel, err)
		}
	}
}
