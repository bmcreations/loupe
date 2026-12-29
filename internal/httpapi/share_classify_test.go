package httpapi

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/bmcreations/loupe/internal/session"
)

// TestEveryServerMessageTypeIsClassifiedForAShare reads every Msg* constant
// below 0x10 (the server-to-client range) out of internal/session and fails
// on one that is neither admitted to a scoped viewer nor kept from it on
// purpose: a new type has to be decided, not passed through by default.
func TestEveryServerMessageTypeIsClassifiedForAShare(t *testing.T) {
	admitted := map[string]bool{
		"MsgInit": true, "MsgFrame": true, "MsgStats": true, "MsgPong": true, "MsgError": true,
		"MsgControl": true, "MsgRotate": true, "MsgEnded": true, "MsgCursor": true,
	}
	withheld := map[string]bool{"MsgEvent": true, "MsgClipboard": true, "MsgOverlay": true}

	consts := sessionMsgConsts(t)
	vs := &viewerScope{control: true}
	seen := 0
	for name, v := range consts {
		if v >= 0x10 {
			continue
		}
		seen++
		got := vs.admitsOut([]byte{v})
		switch {
		case admitted[name]:
			if !got {
				t.Errorf("%s (0x%02x) is meant to reach a share and does not", name, v)
			}
		case withheld[name]:
			if got {
				t.Errorf("%s (0x%02x) reaches a share; it stays with the owner", name, v)
			}
		default:
			t.Errorf("%s (0x%02x) is not classified for shares: add it to admitsOut or to this test's withheld list", name, v)
		}
	}
	if seen != len(admitted)+len(withheld) {
		t.Errorf("found %d server-to-client types, classified %d", seen, len(admitted)+len(withheld))
	}
	// A type nobody has named yet, and an empty message, stay out.
	for _, b := range []byte{0x0D, 0x0E, 0x0F, 0xFF} {
		if vs.admitsOut([]byte{b}) {
			t.Errorf("unknown type 0x%02x reaches a share", b)
		}
	}
	if vs.admitsOut(nil) {
		t.Error("an empty control message reaches a share")
	}
}

// TestEveryClientMessageTypeIsClassifiedForAShare does the same for the
// client-to-server range: each is bookkeeping (always), input (control only),
// or refused.
func TestEveryClientMessageTypeIsClassifiedForAShare(t *testing.T) {
	always := map[string]bool{"MsgPing": true, "MsgClientStats": true, "MsgHello": true, "MsgReplay": true, "MsgFrameAck": true, "MsgPauseVideo": true}
	input := map[string]bool{"MsgTouch": true, "MsgKey": true, "MsgScroll": true, "MsgText": true, "MsgTakeOver": true}

	view, ctl := &viewerScope{}, &viewerScope{control: true}
	for name, v := range sessionMsgConsts(t) {
		if v < 0x10 || v > 0x1F {
			continue
		}
		switch {
		case always[name]:
			if !view.admitsIn(v) || !ctl.admitsIn(v) {
				t.Errorf("%s (0x%02x) is bookkeeping and should pass for every share", name, v)
			}
		case input[name]:
			if view.admitsIn(v) || !ctl.admitsIn(v) {
				t.Errorf("%s (0x%02x) is input: control shares only", name, v)
			}
		default:
			t.Errorf("%s (0x%02x) is not classified for shares: add it to admitsIn or to this test", name, v)
		}
	}
	if view.admitsIn(0x1F) || ctl.admitsIn(0x1F) {
		t.Error("an unknown client type passes a share")
	}
}

// TestEveryInputActionIsClassifiedForAShare reads every action handleInput
// switches on and fails on one that is neither in scopedInputActions nor
// refused here on purpose, so a new /api/input action cannot reach a share
// unreviewed. button and key stay in: they are the same presses (home, back,
// recents, lock, any keycode) a control viewer already sends on the stream.
func TestEveryInputActionIsClassifiedForAShare(t *testing.T) {
	refused := map[string]bool{"launch": true, "terminate": true, "openURL": true, "reclaim": true, "answer": true}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "agent.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "handleInput" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			sel, ok := sw.Tag.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Action" {
				return true
			}
			for _, st := range sw.Body.List {
				for _, e := range st.(*ast.CaseClause).List {
					if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						s, _ := strconv.Unquote(lit.Value)
						actions[s] = true
					}
				}
			}
			return true
		})
	}
	if len(actions) < 10 {
		t.Fatalf("found only %d actions in handleInput; the parse is wrong: %v", len(actions), actions)
	}
	for a := range actions {
		if scopedInputActions[a] && refused[a] {
			t.Errorf("%q is both allowed and refused", a)
		}
		if !scopedInputActions[a] && !refused[a] {
			t.Errorf("/api/input action %q is not classified for shares", a)
		}
	}
	for a := range scopedInputActions {
		if !actions[a] {
			t.Errorf("scopedInputActions names %q, which handleInput does not handle", a)
		}
	}
}

// sessionMsgConsts parses internal/session/protocol.go for its byte Msg*
// constants, so a type added there shows up here without editing this test.
func sessionMsgConsts(t *testing.T) map[string]byte {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../session/protocol.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]byte{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, sp := range g.Specs {
			vsp := sp.(*ast.ValueSpec)
			for i, n := range vsp.Names {
				if len(n.Name) < 4 || n.Name[:3] != "Msg" || i >= len(vsp.Values) {
					continue
				}
				lit, ok := vsp.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.INT {
					continue
				}
				v, ok := constant.Uint64Val(constant.MakeFromLiteral(lit.Value, token.INT, 0))
				if !ok || v > 0xFF {
					continue
				}
				out[n.Name] = byte(v)
			}
		}
	}
	// Guard the parse against drifting from the real values.
	if out["MsgEnded"] != session.MsgEnded || out["MsgFrameAck"] != session.MsgFrameAck {
		t.Fatalf("parsed Msg constants disagree with the session package: %v", out)
	}
	return out
}
