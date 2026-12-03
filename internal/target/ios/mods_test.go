package ios

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// recordDo is an inputDo that records each line sent and fails the line that
// starts with failOn.
func recordDo(failOn string) (inputDo, *[]string) {
	var lines []string
	return func(ctx context.Context, _ time.Duration, format string, a ...any) (string, error) {
		line := fmt.Sprintf(format, a...)
		lines = append(lines, line)
		if failOn != "" && len(line) >= len(failOn) && line[:len(failOn)] == failOn {
			return "", errors.New("simcap refused")
		}
		return "", nil
	}, &lines
}

func TestPressWithMods(t *testing.T) {
	const ret = 40 // HID usage for Return
	for _, tc := range []struct {
		name string
		mods target.Mods
		want []string
	}{
		{"none", 0, []string{"key 40"}},
		{"shift alone is simcap's own flag", target.ModShift, []string{"key 40 shift"}},
		{"cmd is held around the key", target.ModMeta, []string{"keydown 227", "key 40", "keyup 227"}},
		{"shift with cmd holds both, releases in reverse", target.ModShift | target.ModMeta,
			[]string{"keydown 225", "keydown 227", "key 40", "keyup 227", "keyup 225"}},
		{"all four", target.ModShift | target.ModCtrl | target.ModAlt | target.ModMeta,
			[]string{"keydown 224", "keydown 225", "keydown 226", "keydown 227", "key 40",
				"keyup 227", "keyup 226", "keyup 225", "keyup 224"}},
	} {
		do, lines := recordDo("")
		if err := pressWithMods(t.Context(), do, ret, tc.mods); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(*lines, tc.want) {
			t.Errorf("%s: sent %q, want %q", tc.name, *lines, tc.want)
		}
	}
}

// A key that fails, or a caller that gave up, must not leave a modifier held.
func TestPressWithModsReleasesOnFailure(t *testing.T) {
	do, lines := recordDo("key 40")
	err := pressWithMods(t.Context(), do, 40, target.ModCtrl|target.ModMeta)
	if err == nil {
		t.Fatal("want the key's error")
	}
	want := []string{"keydown 224", "keydown 227", "key 40", "keyup 227", "keyup 224"}
	if !reflect.DeepEqual(*lines, want) {
		t.Errorf("sent %q, want %q", *lines, want)
	}

	// A modifier that failed to go down is still released: the process may
	// have applied it before answering badly.
	do, lines = recordDo("keydown 227")
	if err := pressWithMods(t.Context(), do, 40, target.ModCtrl|target.ModMeta); err == nil {
		t.Fatal("want the keydown's error")
	}
	want = []string{"keydown 224", "keydown 227", "keyup 227", "keyup 224"}
	if !reflect.DeepEqual(*lines, want) {
		t.Errorf("sent %q, want %q", *lines, want)
	}

	// A cancelled caller still releases, on a context of its own.
	ctx, cancel := context.WithCancel(t.Context())
	var got []string
	cdo := func(c context.Context, _ time.Duration, format string, a ...any) (string, error) {
		line := fmt.Sprintf(format, a...)
		got = append(got, fmt.Sprintf("%s ctxErr=%v", line, c.Err()))
		if line == "key 40" {
			cancel()
			return "", context.Canceled
		}
		return "", nil
	}
	_ = pressWithMods(ctx, cdo, 40, target.ModMeta)
	if n := len(got); n != 3 || got[2] != "keyup 227 ctxErr=<nil>" {
		t.Errorf("release after cancel = %q; want keyup on a live context", got)
	}
}
