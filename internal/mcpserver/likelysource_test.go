package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func likelyLines(res LikelyResult) []string {
	var out []string
	for _, h := range res.Hits {
		out = append(out, fmt.Sprintf("%s:%d", h.File, h.Line))
	}
	return out
}

func TestLikelySource(t *testing.T) {
	root := writeTree(t, map[string]string{
		"App/Home.swift": "import SwiftUI\n" + // 1
			"Text(\"Porchlight\")\n" + // 2
			"Text(\"Save\")\n" + // 3
			"    .accessibilityIdentifier(\"porch.button\")\n", // 4
		"App/Profile.swift": "Button(\"Save\") { }\n" + // 1
			"VStack { }.accessibilityIdentifier(\"profile.form\")\n" + // 2
			"Text(\"inbox.title\")\n", // 3
		"App/en.lproj/Localizable.strings": "\"settings.header\" = \"Account settings\";\n",
		"App/Settings.swift":               "Text(\"settings.header\")\n",
		"droid/R.kt":                       "findViewById(R.id.send_button)\nfindViewById(R.id.send)\n",
		"droid/Wire.kt":                    "bind(R.id.close_all, R.id.close)\n",
		"droid/A.kt":                       "findViewById(R.id.row)\n",
		"droid/B.kt":                       "findViewById(R.id.row)\nfindViewById(R.id.sheet_handle, R.id.sheet)\n",
	})
	cases := []struct {
		name string
		q    LikelyQuery
		want []string
	}{
		{"one hit", LikelyQuery{Text: "Porchlight"}, []string{"App/Home.swift:2"}},
		{"ambiguous", LikelyQuery{Text: "Save"}, []string{"App/Home.swift:3", "App/Profile.swift:1"}},
		{"the parent orders a tie", LikelyQuery{Text: "Save", ParentID: "profile.form"}, []string{"App/Profile.swift:1", "App/Home.swift:3"}},
		{"a parent nothing names changes nothing", LikelyQuery{Text: "Save", ParentID: "nowhere"}, []string{"App/Home.swift:3", "App/Profile.swift:1"}},
		{"the identifier comes before the label", LikelyQuery{ID: "porch.button", Text: "Save"}, []string{"App/Home.swift:4", "App/Home.swift:3", "App/Profile.swift:1"}},
		{"the code, not the strings file", LikelyQuery{Text: "Account settings"}, []string{"App/Settings.swift:1"}},
		{"a whole identifier", LikelyQuery{ID: "com.example:id/send"}, []string{"droid/R.kt:2"}},
		{"an identifier after a longer one on its line", LikelyQuery{ID: "com.example:id/close"}, []string{"droid/Wire.kt:1"}},
		{"a parent after a longer one on its line", LikelyQuery{ID: "com.example:id/row", ParentID: "com.example:id/sheet"}, []string{"droid/B.kt:1", "droid/A.kt:1"}},
		{"no hit", LikelyQuery{ID: "gone", Text: "Hey, are you around?"}, nil},
		{"nothing to search for", LikelyQuery{ParentID: "profile.form"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := LikelySource(root, tc.q)
			if got := likelyLines(res); !slices.Equal(got, tc.want) {
				t.Errorf("hits = %v, want %v", got, tc.want)
			}
			if res.Partial || res.Hits == nil {
				t.Errorf("partial %v, hits %#v", res.Partial, res.Hits)
			}
		})
	}
}

func TestLikelySourceSaysWhenTheListIsCut(t *testing.T) {
	files := map[string]string{}
	for i := range sourceMaxHits + 1 {
		files[fmt.Sprintf("V%d.swift", i)] = "Text(\"Save\")\n"
	}
	root := writeTree(t, files)
	res := LikelySource(root, LikelyQuery{Text: "Save"})
	if len(res.Hits) != sourceMaxHits || !res.Partial {
		t.Errorf("%d hits, partial %v", len(res.Hits), res.Partial)
	}

	defer func(n int) { sourceMaxFiles = n }(sourceMaxFiles)
	sourceMaxFiles = 1
	res = LikelySource(root, LikelyQuery{Text: "Save"})
	if len(res.Hits) != 1 || !res.Partial {
		t.Errorf("file limit: %d hits, partial %v", len(res.Hits), res.Partial)
	}
}

func TestLikelySourceKeepsToItsTime(t *testing.T) {
	root := writeTree(t, map[string]string{"App.swift": "Text(\"Save\")\n"})
	past := time.Now().Add(-time.Second)
	later := time.Now().Add(time.Minute)

	// Matching out of time: the files are read, and the list says it is short.
	found, files, partial := searchSource(root, []httpapi.FlagNode{{Text: "Save"}}, later, past)
	if len(found) != 0 || len(files) != 1 || !partial {
		t.Errorf("matching: %d hits, %d files, partial %v", len(found), len(files), partial)
	}

	hits := []sourceHit{{Path: "a.kt", Code: "x"}, {Path: "b.kt", Code: "R.id.send"}}
	src := []srcFile{{"a.kt", []string{"R.id.sheet"}}, {"b.kt", []string{"R.id.sheet"}}}
	if _, cut := filesNaming(src, hits, []string{"R.id.sheet"}, past); !cut {
		t.Error("the parent scan ran past its time")
	}
	// With no parent there is nothing to look for, so no file is read.
	if named, cut := filesNaming(src, hits, nil, past); cut || len(named) != 0 {
		t.Errorf("no parent: %v, cut %v", named, cut)
	}
	if !rankHits(hits, []string{"R.id.send"}, nil, past) || hits[0].Path != "a.kt" {
		t.Errorf("ranking ran past its time: %+v", hits)
	}
	if rankHits(hits, []string{"R.id.send"}, nil, later) || hits[0].Path != "b.kt" {
		t.Errorf("ranking: %+v", hits)
	}

	defer func(d time.Duration) { sourceBudget = d }(sourceBudget)
	sourceBudget = 0
	if res := LikelySource(root, LikelyQuery{Text: "Save"}); !res.Partial {
		t.Errorf("no time at all: %+v", res)
	}
}

func TestLikelySourceStaysInTheRoot(t *testing.T) {
	outside := writeTree(t, map[string]string{"Secret.swift": "Text(\"Porchlight\")\n", "dir/Other.swift": "Text(\"Porchlight\")\n"})
	root := writeTree(t, map[string]string{"Real.swift": "Text(\"Porchlight\")\n"})
	for name, target := range map[string]string{"Link.swift": "Secret.swift", "linked": "dir"} {
		if err := os.Symlink(filepath.Join(outside, target), filepath.Join(root, name)); err != nil {
			t.Skip(err)
		}
	}
	if got := likelyLines(LikelySource(root, LikelyQuery{Text: "Porchlight"})); !slices.Equal(got, []string{"Real.swift:1"}) {
		t.Errorf("hits = %v", got)
	}
	// A root that is itself a link is followed, and a link to home is home.
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if got := likelyLines(LikelySource(link, LikelyQuery{Text: "Porchlight"})); !slices.Equal(got, []string{"Real.swift:1"}) {
		t.Errorf("through a linked root: %v", got)
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	if res := LikelySource(link, LikelyQuery{Text: "Porchlight"}); len(res.Hits) != 0 {
		t.Errorf("searched the home dir through a link: %v", res.Hits)
	}
}

// The repo's SwiftUI test app has no accessibility identifiers, so this covers
// labels only.
func TestLikelySourceOnTheSwiftUIFixture(t *testing.T) {
	root := filepath.Join("..", "..", "action", "setup", "testapp", "ios")
	for label, line := range map[string]int{"Ready": 18, "Tapped": 18, "Tap me": 20} {
		res := LikelySource(root, LikelyQuery{Text: label})
		if got, want := likelyLines(res), []string{fmt.Sprintf("App.swift:%d", line)}; !slices.Equal(got, want) {
			t.Errorf("%q = %v, want %v", label, got, want)
		}
	}
	if hits := findSource(root, []httpapi.FlagNode{{Text: "Ready"}}); len(hits) != 1 {
		t.Errorf("flag search: %+v", hits)
	}
}
