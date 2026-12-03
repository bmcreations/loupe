package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFindSourceFollowsLiteralsResourcesAndIDs(t *testing.T) {
	root := writeTree(t, map[string]string{
		"Chat/ChatView.swift":                 "import SwiftUI\nstruct ChatView: View {\n  var body: some View { Text(\"Porchlight\") }\n}\n",
		"app/src/main/res/values/strings.xml": "<resources>\n  <string name=\"chat_status\">Online now</string>\n  <string name=\"chat_status_long\">Online now and then</string>\n  <string name=\"lost_key\">Can\\'t find it?</string>\n</resources>\n",
		"shared/src/commonMain/kotlin/Key.kt": "val t = stringResource(Res.string.lost_key)\n",
		"app/src/main/java/a/Chat.kt":         "package a\n\nfun status() = stringResource(R.string.chat_status)\nfun other() = stringResource(R.string.chat_status_long)\n",
		"app/src/main/res/layout/chat.xml":    "<LinearLayout>\n  <TextView android:id=\"@+id/send_button\" />\n</LinearLayout>\n",
		"Ios/Localizable.xcstrings":           `{"sourceLanguage":"en","strings":{"inbox.title":{"localizations":{"en":{"stringUnit":{"state":"translated","value":"Your inbox"}}}}}}`,
		"Ios/Inbox.swift":                     "let title = String(localized: \"inbox.title\")\n",
		"Ios/en.lproj/Main.strings":           "\"settings.header\" = \"Account settings\";\n",
		"Ios/Settings.swift":                  "label.text = NSLocalizedString(\"settings.header\", comment: \"\")\n",
		"ChatTests/ChatViewTests.swift":       "XCTAssertEqual(title, \"Porchlight\")\n",        // a test: dropped while app code names it
		"Chat/Header.swift":                   "// shows \"Porchlight\" until the name loads\n", // a comment: same
		"build/Gen.kt":                        "val s = \"Porchlight\"\n",                       // a build dir: never searched
		".git/HEAD.swift":                     "\"Porchlight\"\n",
	})
	cases := []struct {
		name  string
		node  httpapi.FlagNode
		want  []string // path:line, in order of preference
		wantN int
	}{
		{"swift literal", httpapi.FlagNode{Text: "Porchlight"}, []string{"Chat/ChatView.swift:3"}, 1},
		{"android string resource", httpapi.FlagNode{Text: "Online now"}, []string{"app/src/main/java/a/Chat.kt:3", "app/src/main/res/values/strings.xml:2"}, 2},
		{"escaped multiplatform string", httpapi.FlagNode{Text: "Can't find it?"}, []string{"shared/src/commonMain/kotlin/Key.kt:1", "app/src/main/res/values/strings.xml:4"}, 2},
		{"android view id", httpapi.FlagNode{ID: "com.example:id/send_button"}, []string{"app/src/main/res/layout/chat.xml:2"}, 1},
		{"string catalog key", httpapi.FlagNode{Text: "Your inbox"}, []string{"Ios/Inbox.swift:1"}, 1},
		{"strings file key", httpapi.FlagNode{Desc: "Account settings"}, []string{"Ios/Settings.swift:1", "Ios/en.lproj/Main.strings:1"}, 2},
		{"data text", httpapi.FlagNode{Text: "Hey, are you around?"}, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := findSource(root, []httpapi.FlagNode{tc.node})
			if len(hits) != tc.wantN {
				t.Fatalf("got %d hits, want %d: %+v", len(hits), tc.wantN, hits)
			}
			for i, w := range tc.want {
				if got := fmt.Sprintf("%s:%d", hits[i].Path, hits[i].Line); got != w {
					t.Errorf("hit %d = %s, want %s", i, got, w)
				}
			}
		})
	}
}

func TestFindSourceSkipsHomeAndRoot(t *testing.T) {
	nodes := []httpapi.FlagNode{{Text: "Porchlight"}}
	if hits := findSource("/", nodes); hits != nil {
		t.Errorf("searched /: %+v", hits)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	if hits := findSource(home, nodes); hits != nil {
		t.Errorf("searched the home dir: %+v", hits)
	}
}

func TestFlagMessageNamesTheLikelySource(t *testing.T) {
	f := httpapi.Flag{ID: 7, Target: "sim:X", Note: "make it say Online",
		RegionNodes: []httpapi.FlagNode{{Class: "StaticText", Text: "Porchlight", Bounds: [4]int{1, 2, 3, 4}}}}
	msg := flagMessage(f, false, "", []sourceHit{{Path: "Chat/ChatView.swift", Line: 3, Code: `  Text("Porchlight")`, Why: `"Porchlight"`}})
	if !strings.Contains(msg, `Likely source: Chat/ChatView.swift:3 ("Porchlight"): Text("Porchlight").`) {
		t.Errorf("message lacks the source line: %s", msg)
	}
	if msg := flagMessage(f, false, "", nil); strings.Contains(msg, "Likely source") {
		t.Errorf("no hits, still names a source: %s", msg)
	}
}
