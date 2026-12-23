package limrun

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

var _ target.ButtonPresser = (*IOSTarget)(nil)

// The web viewer numbers its pointers from 1 and counts up, so the stream
// must follow whatever id goes down rather than only id 0. One finger is
// tracked at a time; a second is ignored until the first lifts.
func TestIOSStreamTouchFollowsFirstPointerWhateverItsID(t *testing.T) {
	for _, id := range []uint64{0, 1, 42} {
		conn := newMockIOSConn()
		conn.replyFn = sdkReplier(nil)
		tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
		tgt.ptProbed = true
		st, err := tgt.Open(context.Background(), target.Options{})
		if err != nil {
			t.Fatal(err)
		}
		other := id + 1
		for _, tc := range []target.Touch{
			{Action: target.TouchDown, PointerID: id, X: 10, Y: 20},
			{Action: target.TouchDown, PointerID: other, X: 30, Y: 40}, // concurrent second finger
			{Action: target.TouchMove, PointerID: other, X: 31, Y: 41},
			{Action: target.TouchUp, PointerID: other, X: 31, Y: 41},
			{Action: target.TouchMove, PointerID: id, X: 11, Y: 21},
			{Action: target.TouchUp, PointerID: id, X: 12, Y: 22},
			{Action: target.TouchDown, PointerID: other, X: 50, Y: 60}, // accepted once the first lifted
			{Action: target.TouchUp, PointerID: other, X: 50, Y: 60},
		} {
			if err := st.Touch(tc); err != nil {
				t.Fatal(err)
			}
		}
		want := [][]string{{"touchDown"}, {"touchMove"}, {"touchUp"}, {"touchDown"}, {"touchUp"}}
		waitFor(t, "five touch frames", func() bool { return len(conn.actionTypes(t)) == len(want) })
		if got := conn.actionTypes(t); !equalBatches(got, want) {
			t.Fatalf("pointer %d: batches = %v, want %v", id, got, want)
		}
		st.Close()
	}
}

// The wire shape is the SDK's PerformAction: type, then x and y in points
// (numbers, not a coordinate pair), as `lim ios perform` documents
// "type=touchDown,x=100,y=200".
func TestIOSStreamTouchWireShape(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(nil)
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	tgt.ptProbed = true
	st, err := tgt.Open(context.Background(), target.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Touch(target.Touch{Action: target.TouchDown, PointerID: 3, X: 100, Y: 200}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "touchDown written", func() bool { return len(actionsOf(t, conn, "touchDown")) == 1 })
	b, err := json.Marshal(actionsOf(t, conn, "touchDown")[0])
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `{"type":"touchDown","x":100,"y":200}`; got != want {
		t.Fatalf("touchDown = %s, want %s", got, want)
	}
}

func TestIOSTargetPressButtonWireShape(t *testing.T) {
	for _, name := range []string{"home", "lock"} {
		conn := newMockIOSConn()
		conn.replyFn = sdkReplier(nil)
		tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
		if err := tgt.PressButton(context.Background(), name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []map[string]any
		for _, typ := range []string{"buttonDown", "buttonUp"} {
			got = append(got, actionsOf(t, conn, typ)...)
		}
		want := []map[string]any{
			{"type": "buttonDown", "button": name},
			{"type": "buttonUp", "button": name},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: actions = %v, want %v", name, got, want)
		}
	}
}

// appSwitcher presses the Home button twice 150ms apart, matching simcap on
// local iOS simulators (and requiring no prior screen-size lookup).
func TestIOSTargetAppSwitcherDoublePressesHome(t *testing.T) {
	conn := newMockIOSConn()
	conn.replyFn = sdkReplier(nil)
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	if err := tgt.PressButton(context.Background(), "appSwitcher"); err != nil {
		t.Fatal(err)
	}
	var acts []map[string]any
	for _, m := range conn.writtenJSON(t) {
		if m["type"] != "performActions" {
			continue
		}
		raw, _ := json.Marshal(m["actions"])
		if err := json.Unmarshal(raw, &acts); err != nil {
			t.Fatal(err)
		}
	}
	want := []map[string]any{
		{"type": "buttonDown", "button": "home"},
		{"type": "buttonUp", "button": "home"},
		{"type": "wait", "durationMs": float64(appSwitcherGapMs)},
		{"type": "buttonDown", "button": "home"},
		{"type": "buttonUp", "button": "home"},
	}
	if !reflect.DeepEqual(acts, want) {
		t.Fatalf("actions = %v, want %v", acts, want)
	}
}

func TestIOSTargetPressButtonRejectsAndroidNames(t *testing.T) {
	conn := newMockIOSConn()
	tgt := newTestIOSTarget(func(context.Context, string, string) (IOSConn, error) { return conn, nil })
	for _, name := range []string{"back", "recents", ""} {
		err := tgt.PressButton(context.Background(), name)
		if !errors.Is(err, target.ErrUnknownButton) {
			t.Fatalf("%q: err = %v, want ErrUnknownButton", name, err)
		}
		if !strings.Contains(err.Error(), "appSwitcher, home, lock") {
			t.Fatalf("%q: err = %q, want the available names", name, err)
		}
	}
	if n := len(conn.writtenJSON(t)); n != 0 {
		t.Fatalf("%d frames written for an unknown button", n)
	}
	if got := tgt.Buttons(); !reflect.DeepEqual(got, []string{"appSwitcher", "home", "lock"}) {
		t.Fatalf("Buttons = %v", got)
	}
}
