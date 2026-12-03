package target

import (
	"reflect"
	"testing"
)

func TestParseMods(t *testing.T) {
	m, err := ParseMods([]string{"Shift", "cmd", "option", "control"})
	if err != nil {
		t.Fatal(err)
	}
	if m != ModShift|ModMeta|ModAlt|ModCtrl {
		t.Errorf("mods = %b", m)
	}
	if got := m.Names(); !reflect.DeepEqual(got, []string{"shift", "ctrl", "alt", "meta"}) {
		t.Errorf("Names = %v", got)
	}
	if _, err := ParseMods([]string{"shfit"}); err == nil {
		t.Error("a misspelt modifier must fail, not send a plain key")
	}
	if m, err := ParseMods(nil); err != nil || m != 0 {
		t.Errorf("empty = %v, %v", m, err)
	}
}

func TestAndroidMeta(t *testing.T) {
	// android.view.KeyEvent: META_SHIFT_ON 0x1, META_SHIFT_LEFT_ON 0x40.
	if got := ModShift.AndroidMeta(); got != 0x41 {
		t.Errorf("shift = %#x, want 0x41", got)
	}
	if got := (ModCtrl | ModAlt | ModMeta).AndroidMeta(); got != 0x1000|0x2000|0x2|0x10|0x10000|0x20000 {
		t.Errorf("ctrl+alt+meta = %#x", got)
	}
	if Mods(0).AndroidMeta() != 0 {
		t.Error("no modifiers is no meta state")
	}
	if Mods(0x80).Valid() {
		t.Error("an unowned bit must not be valid")
	}
}
