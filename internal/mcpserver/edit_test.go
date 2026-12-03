package mcpserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const chatView = `import SwiftUI

struct ChatView: View {
    var body: some View {
        VStack {
            Text("Porchlight")
                .font(.caption)
            Text("Porchlight")
        }
    }
}
`

func readFile(t *testing.T, root, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyEditsMultiLineManyPlacesManyFiles(t *testing.T) {
	root := writeTree(t, map[string]string{
		"Chat/ChatView.swift":                 chatView,
		"app/src/main/res/values/strings.xml": "<resources>\n  <string name=\"title\">Porchlight</string>\n</resources>\n",
	})
	out, err := applyEdits(root, []editOne{
		// Multi-line, picked by line: the first Text("Porchlight") is at 6.
		{Path: "Chat/ChatView.swift", Old: "            Text(\"Porchlight\")\n                .font(.caption)", New: "            Text(\"Online\")\n                .font(.caption)\n                .foregroundStyle(.green)"},
		// The second one, now the only Text("Porchlight") left.
		{Path: "Chat/ChatView.swift", Old: `Text("Porchlight")`, New: `Text("Away")`},
		{Path: filepath.Join(root, "app/src/main/res/values/strings.xml"), Old: ">Porchlight<", New: ">Online<"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, root, "Chat/ChatView.swift")
	want := strings.Replace(chatView, "            Text(\"Porchlight\")\n                .font(.caption)\n            Text(\"Porchlight\")",
		"            Text(\"Online\")\n                .font(.caption)\n                .foregroundStyle(.green)\n            Text(\"Away\")", 1)
	if got != want {
		t.Errorf("ChatView.swift =\n%s\nwant\n%s", got, want)
	}
	if got := readFile(t, root, "app/src/main/res/values/strings.xml"); !strings.Contains(got, ">Online<") {
		t.Errorf("strings.xml = %s", got)
	}
	// The answer shows each region at its final line numbers.
	for _, w := range []string{"Made 3 change(s) in 2 file(s).", "Chat/ChatView.swift:4-11", "    6|             Text(\"Online\")", "    9|             Text(\"Away\")", "app/src/main/res/values/strings.xml:1-3"} {
		if !strings.Contains(out, w) {
			t.Errorf("answer lacks %q:\n%s", w, out)
		}
	}
}

func TestApplyEditsPicksOccurrences(t *testing.T) {
	root := writeTree(t, map[string]string{"V.swift": chatView})
	if _, err := applyEdits(root, []editOne{{Path: "V.swift", Old: `Text("Porchlight")`, New: `Text("x")`}}); err == nil || !strings.Contains(err.Error(), "occurs 2 times, at lines 6, 8") {
		t.Fatalf("ambiguous old: err = %v", err)
	}
	if _, err := applyEdits(root, []editOne{{Path: "V.swift", Old: `Text("Porchlight")`, New: `Text("x")`, Line: 9}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "V.swift"); !strings.Contains(got, "            Text(\"Porchlight\")\n                .font") || !strings.Contains(got, `Text("x")`) {
		t.Errorf("line 9 should pick the second:\n%s", got)
	}
	if _, err := applyEdits(root, []editOne{{Path: "V.swift", Old: "Text(", New: "Label(", All: true}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "V.swift"); strings.Contains(got, "Text(") {
		t.Errorf("all left a Text(:\n%s", got)
	}
}

// line names the file as it was before the call, so an earlier edit that adds
// lines above does not move which occurrence it picks.
func TestApplyEditsLineIsBeforeTheCall(t *testing.T) {
	root := writeTree(t, map[string]string{"V.swift": "head\nText(\"a\")\nmid\nText(\"a\")\nmid\nText(\"a\")\n"})
	_, err := applyEdits(root, []editOne{
		{Path: "V.swift", Old: "head", New: "head\n1\n2\n3\n4"},
		{Path: "V.swift", Old: `Text("a")`, New: `Text("b")`, Line: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "head\n1\n2\n3\n4\nText(\"a\")\nmid\nText(\"b\")\nmid\nText(\"a\")\n"
	if got := readFile(t, root, "V.swift"); got != want {
		t.Errorf("got %q, want the middle one changed", got)
	}
}

func TestApplyEditsCRLF(t *testing.T) {
	root := writeTree(t, map[string]string{"a.kt": "fun a() {\r\n    val s = \"x\"\r\n}\r\n"})
	if _, err := applyEdits(root, []editOne{{Path: "a.kt", Old: "fun a() {\n    val s = \"x\"", New: "fun a() {\n    val s = \"y\""}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "a.kt"); got != "fun a() {\r\n    val s = \"y\"\r\n}\r\n" {
		t.Errorf("got %q", got)
	}
}

// A failing edit anywhere in the call writes nothing, in any file.
func TestApplyEditsAllOrNothing(t *testing.T) {
	root := writeTree(t, map[string]string{"a.swift": "let a = 1\n", "b.swift": "let b = 2\n"})
	_, err := applyEdits(root, []editOne{
		{Path: "a.swift", Old: "let a = 1", New: "let a = 10"},
		{Path: "b.swift", Old: "let b = 3", New: "let b = 30"},
	})
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, root, "a.swift"); got != "let a = 1\n" {
		t.Errorf("a.swift written: %q", got)
	}
}

// A miss shows the file's actual lines, so the retry needs no Read.
func TestApplyEditsMissShowsActualLines(t *testing.T) {
	root := writeTree(t, map[string]string{"V.swift": chatView})
	_, err := applyEdits(root, []editOne{{Path: "V.swift", Old: "Text(\"Porchlight\")\n.font(.caption)", New: "Text(\"Online\")"}})
	if err == nil || !strings.Contains(err.Error(), "whitespace ignored") || !strings.Contains(err.Error(), "    7|                 .font(.caption)") {
		t.Fatalf("indent miss: %v", err)
	}
	_, err = applyEdits(root, []editOne{{Path: "V.swift", Old: `Text("Gone")`, New: `Text("x")`, Line: 6}})
	if err == nil || !strings.Contains(err.Error(), "Lines near 6") || !strings.Contains(err.Error(), "    6|             Text(\"Porchlight\")") {
		t.Fatalf("miss near line: %v", err)
	}
	_, err = applyEdits(root, []editOne{{Path: "V.swift", Old: "VStack {\n  Spacer()", New: "x"}})
	if err == nil || !strings.Contains(err.Error(), "its first line is") || !strings.Contains(err.Error(), "    5|         VStack {") {
		t.Fatalf("first-line miss: %v", err)
	}
}

func TestApplyEditsRefusesOutsideTheProject(t *testing.T) {
	outside := writeTree(t, map[string]string{"secret.swift": "let k = 1\n"})
	root := writeTree(t, map[string]string{
		"ok.swift":          "let k = 1\n",
		".git/config.swift": "let k = 1\n",
		"build/Gen.swift":   "let k = 1\n",
		".env":              "let k = 1\n",
		"bin.swift":         "let k = 1\x00\n",
	})
	if err := os.Symlink(filepath.Join(outside, "secret.swift"), filepath.Join(root, "link.swift")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{"../" + filepath.Base(outside) + "/secret.swift", "outside the project"},
		{filepath.Join(outside, "secret.swift"), "outside the project"},
		{"link.swift", "outside the project"},
		{"linkdir/secret.swift", "outside the project"},
		{".git/config.swift", "hidden or build"},
		{"build/Gen.swift", "hidden or build"},
		{".env", "hidden file"},
		{"bin.swift", "not a text file"},
		{"new.swift", "existing files only"},
		{"", "path is empty"},
	} {
		_, err := applyEdits(root, []editOne{{Path: tc.path, Old: "let k = 1", New: "let k = 2"}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want %q", tc.path, err, tc.want)
		}
	}
	if got := readFile(t, outside, "secret.swift"); got != "let k = 1\n" {
		t.Errorf("wrote outside the project: %q", got)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := applyEdits(home, []editOne{{Path: "x", Old: "a", New: "b"}}); err == nil {
			t.Error("edited with the home directory as the project")
		}
	}
}

// edit_source is listed only with an edit root, and kept out of Claude Code's
// tool search so using it costs no search first.
func TestEditToolIsOptInAndAlwaysLoaded(t *testing.T) {
	for _, on := range []bool{false, true} {
		ts := httptest.NewServer(&fakeLoupe{})
		c, err := NewClient(ts.URL, "tok", "claude")
		if err != nil {
			t.Fatal(err)
		}
		c.noPush = true
		root := writeTree(t, map[string]string{"a.swift": "let a = 1\n"})
		if on {
			c.SetEditRoot(root)
		}
		ctx, cancel := context.WithCancel(context.Background())
		st, ct := mcp.NewInMemoryTransports()
		done := make(chan error, 1)
		go func() { done <- Run(ctx, c, st) }()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var tool, ui *mcp.Tool
		for _, tl := range res.Tools {
			switch tl.Name {
			case "edit_source":
				tool = tl
			case "ui":
				ui = tl
			}
		}
		if b, _ := json.Marshal(ui.Meta); strings.Contains(string(b), "alwaysLoad") != on {
			t.Errorf("edit root %v: ui meta = %s", on, b)
		}
		ins := cs.InitializeResult().Instructions
		switch {
		case !on && (tool != nil || strings.Contains(ins, "edit_source")):
			t.Error("edit_source offered without -edit")
		case on && tool == nil:
			t.Fatal("edit_source missing with an edit root")
		case on:
			if b, _ := json.Marshal(tool.Meta); !strings.Contains(string(b), `"anthropic/alwaysLoad":true`) {
				t.Errorf("meta = %s", b)
			}
			if !strings.Contains(ins, "edit_source") {
				t.Error("instructions do not mention edit_source")
			}
			r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "edit_source", Arguments: map[string]any{
				"edits": []map[string]any{{"path": "a.swift", "old": "let a = 1", "new": "let a = 2"}}}})
			if err != nil || r.IsError {
				t.Fatalf("call: %v %+v", err, r)
			}
			if got := readFile(t, root, "a.swift"); got != "let a = 2\n" {
				t.Errorf("a.swift = %q", got)
			}
		}
		cs.Close()
		cancel()
		<-done
		ts.Close()
	}
}

func TestFlagMessageQuotesLinesForEditing(t *testing.T) {
	root := writeTree(t, map[string]string{"Chat/ChatView.swift": chatView})
	h := sourceHit{Path: "Chat/ChatView.swift", Line: 6, Code: `            Text("Porchlight")`, Why: `"Porchlight"`}
	h.Around = sourceAround(root, h, 3)
	var b strings.Builder
	writeSource(&b, []sourceHit{h})
	msg := b.String()
	for _, w := range []string{"Chat/ChatView.swift:3-9", "    6|             Text(\"Porchlight\")", "    9|         }", "edit_source"} {
		if !strings.Contains(msg, w) {
			t.Errorf("message lacks %q:\n%s", w, msg)
		}
	}
}
