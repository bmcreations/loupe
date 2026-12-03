package target

import (
	"context"
	"fmt"
	"strings"
)

// Mods is the set of modifier keys held while a key is pressed. The bits are
// loupe's own, the same on the session wire (web/keyboard.js's MOD_BITS),
// in /api/input's "modifiers" names and in Key; each target turns them into
// what its device takes.
type Mods uint8

const (
	ModShift Mods = 1 << iota
	ModCtrl
	ModAlt
	ModMeta // Command on an iOS simulator
)

// modsAll is every bit a Mods may carry.
const modsAll = ModShift | ModCtrl | ModAlt | ModMeta

var modNames = [...]struct {
	name string
	mod  Mods
}{{"shift", ModShift}, {"ctrl", ModCtrl}, {"alt", ModAlt}, {"meta", ModMeta}}

// modAliases are the other names a caller may use: the ones on a Mac's keys.
var modAliases = map[string]Mods{
	"control": ModCtrl, "option": ModAlt, "cmd": ModMeta, "command": ModMeta,
}

// ParseMods turns names into a set. An unknown name is an error rather than
// a modifier quietly left off, which would send a plain key.
func ParseMods(names []string) (Mods, error) {
	var m Mods
	for _, n := range names {
		key := strings.ToLower(strings.TrimSpace(n))
		found := false
		for _, e := range modNames {
			if e.name == key {
				m |= e.mod
				found = true
			}
		}
		if a, ok := modAliases[key]; ok {
			m |= a
			found = true
		}
		if !found {
			return 0, fmt.Errorf("unknown modifier %q; want shift, ctrl, alt or meta (also control, option, cmd)", n)
		}
	}
	return m, nil
}

// Names lists the set in a fixed order, nil for the empty set.
func (m Mods) Names() []string {
	var out []string
	for _, e := range modNames {
		if m&e.mod != 0 {
			out = append(out, e.name)
		}
	}
	return out
}

// Valid is false when m has a bit no modifier owns.
func (m Mods) Valid() bool { return m&^modsAll == 0 }

// AndroidMeta is m as a KeyEvent meta state: the left-hand key's flag and the
// either-side flag, as the key itself would set them. The values are
// android.view.KeyEvent's META_*_ON and META_*_LEFT_ON.
func (m Mods) AndroidMeta() uint32 {
	var s uint32
	if m&ModShift != 0 {
		s |= 0x1 | 0x40
	}
	if m&ModAlt != 0 {
		s |= 0x2 | 0x10
	}
	if m&ModCtrl != 0 {
		s |= 0x1000 | 0x2000
	}
	if m&ModMeta != 0 {
		s |= 0x10000 | 0x20000
	}
	return s
}

// ErrModsUnsupported is what a target answers a modified key with when it
// cannot hold a modifier. The alternative is sending the plain key, which is
// a different key press.
var ErrModsUnsupported = fmt.Errorf("target: this target cannot press a key with modifiers")

// ModKeyPresser is implemented by targets that can press a key with
// modifiers held, outside a live stream. A target without it cannot be asked
// for one: /api/input answers 501 rather than dropping the modifiers.
type ModKeyPresser interface {
	PressKeyMods(ctx context.Context, keycode int, mods Mods) error
}
