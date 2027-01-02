//go:build darwin && arm64

package iosapp

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Run before launching even a positive control. UIKit's copy, cut and paste
// actions use the host clipboard even when the service lookup is denied.
func TestClipboardFixtureUsesNamedBoardsOnly(t *testing.T) {
	checkClipboardFixture(t)
}

func checkClipboardFixture(t *testing.T) {
	t.Helper()
	files, err := filepath.Glob("../../../tools/iosapp/fixture/Sources/*.swift")
	if err != nil || len(files) == 0 {
		t.Fatal("cannot check fixture sources", err)
	}
	unsafe := regexp.MustCompile(`\b(?:UI|NS)Pasteboard\s*\.\s*general|\.\s*(?:copy|cut|paste)\s*\(`)
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if unsafe.Match(src) {
			t.Fatalf("%s: the fixture must use disposable named pasteboards only", path)
		}
	}
}

// All probes use disposable named boards, even when the rule is enabled.
func pasteboard(t *testing.T, script string, args ...string) string {
	t.Helper()
	out, err := exec.Command("osascript", append([]string{"-l", "JavaScript", "-e", `ObjC.import("AppKit"); function run(a) { ` + script + ` }`}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("osascript: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// ownPasteboard makes a pasteboard of this test's own, with a marker on it.
func ownPasteboard(t *testing.T) (name, marker, token string) {
	t.Helper()
	b := make([]byte, 8)
	rand.Read(b)
	token = hex.EncodeToString(b)
	name, marker = fixtureID+".gate-"+token, "marker-"+token
	t.Cleanup(func() { pasteboard(t, `$.NSPasteboard.pasteboardWithName(a[0]).releaseGlobally`, name) })
	pasteboard(t, `const p = $.NSPasteboard.pasteboardWithName(a[0]); p.clearContents; p.setStringForType(a[1], "public.utf8-plain-text")`, name, marker)
	if got := onPasteboard(t, name); got != marker {
		t.Fatalf("the test's own pasteboard holds %q", got)
	}
	return name, marker, token
}

func onPasteboard(t *testing.T, name string) string {
	t.Helper()
	return pasteboard(t, `return ObjC.unwrap($.NSPasteboard.pasteboardWithName(a[0]).stringForType("public.utf8-plain-text")) || ""`, name)
}

// withHelperFlags builds a helper of its own for the rest of the test.
func withHelperFlags(t *testing.T, flags ...string) {
	t.Helper()
	helperFlags = flags
	t.Cleanup(func() { helperFlags = nil })
	helper, err := Helper(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(helper)) })
}

func TestGateClipboard(t *testing.T) {
	checkClipboardFixture(t)
	g := newGate(t)
	on := func(t *testing.T) *gate { return &gate{T: t, app: g.app, dir: g.dir} }

	// Without the rule the same probes reach the test's pasteboard, so a pass
	// below is the rule's doing.
	t.Run("probes work", func(t *testing.T) {
		withHelperFlags(t, "-DLOUPE_TEST_NO_CLIPBOARD_RULE", "-DLOUPE_TEST_NO_CLIPBOARD_CHECK")
		name, marker, token := ownPasteboard(t)
		got := on(t).launch("open", "named-board", "FIXTURE_BOARD_TOKEN="+token).lines()
		if got["service"] != "0" || got["read"] != marker {
			t.Errorf("without the rule: %v, want the marker %s", got, marker)
		}
		if now := onPasteboard(t, name); now != "from the fixture" {
			t.Errorf("without the rule the fixture's write left %q", now)
		}
	})
	t.Run("self-test", func(t *testing.T) {
		withHelperFlags(t, "-DLOUPE_TEST_NO_CLIPBOARD_RULE")
		run, err := Launch(t.Context(), Options{App: g.app, Data: filepath.Join(g.dir, "self-test"), Args: []string{"-screen", "named-board"}})
		if err == nil {
			run.Close()
			t.Fatal("the app ran without the clipboard rule")
		}
		if !strings.Contains(err.Error(), "isolation check failed (clipboard)") {
			t.Error(err)
		}
	})
	t.Run("blocked", func(t *testing.T) {
		name, marker, token := ownPasteboard(t)
		got := on(t).launch("blocked", "named-board", "FIXTURE_BOARD_TOKEN="+token).lines()
		if got["service"] != "1100" || got["read"] != "nothing" {
			t.Errorf("with the rule: %v", got)
		}
		if now := onPasteboard(t, name); now != marker {
			t.Errorf("the fixture changed the test's pasteboard to %q", now)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("typing", func(t *testing.T) { typing(on(t)) })
	// The Mac's own keyboard must not turn a Left into a Command-Left.
	t.Run("typing with Command held", func(t *testing.T) {
		withHelperFlags(t, "-DLOUPE_TEST_COMMAND_HELD")
		typing(on(t))
	})
}

// typing checks that text input works without a clipboard: UIKit asks for it in
// more places than copy and paste.
func typing(g *gate) {
	e := g.launch("edit", "edit")
	// With a menu hook missing, UIKit could show a Mac popup instead.
	if info, err := e.run.Info(g.Context()); err != nil || len(info.SkippedHooks) > 0 {
		g.Fatalf("no menu is opened with hooks skipped: %v, %v", info.SkippedHooks, err)
	}
	press := func(name string) {
		g.Helper()
		x, y := e.find(name).point()
		e.do("tap %d %d", x, y)
		time.Sleep(300 * time.Millisecond)
	}
	e.expect("state", "text=alpha beta selected= focus=false")
	press("edit")
	e.expect("state", "text=alpha beta selected= focus=true")
	for range len("alpha beta") {
		e.do("key right")
	}
	e.do(`text "é!"`)
	e.expect("state", "text=alpha betaé! selected= focus=true")
	e.do("key left")
	e.do("key delete")
	e.expect("state", "text=alpha beta! selected= focus=true")

	press("Select")
	e.expect("state", "text=alpha beta! selected=alpha beta! focus=true")
	press("Edit menu")
	for _, item := range e.tree() {
		g.Logf("with the menu open: %q", item.Text)
	}
	press("Fixture item")
	e.expect("state", "text=from the menu selected= focus=true")

	e.do(`text "."`)
	e.expect("state", "text=from the menu. selected= focus=true")
}
