package mcpserver

import (
	"fmt"
	"iter"
	"math/rand/v2"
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
	found, defs, files, partial := searchSource(root, []httpapi.FlagNode{{Text: "Save"}}, later, past)
	if len(found)+len(defs) != 0 || len(files) != 1 || !partial {
		t.Errorf("matching: %d hits, %d files, partial %v", len(found)+len(defs), len(files), partial)
	}

	hits := []sourceHit{{Path: "a.kt", Code: "x"}, {Path: "b.kt", Code: "R.id.send"}}
	src := []srcFile{{"a.kt", []string{"R.id.sheet"}}, {"b.kt", []string{"R.id.sheet"}}}
	expired := func() bool { return true }
	inTime := func() bool { return false }
	if _, cut := filesNaming(src, slices.Values(hits), []string{"R.id.sheet"}, expired); !cut {
		t.Error("the parent scan ran past its time")
	}
	// With no parent there is nothing to look for, so no file is read.
	if named, cut := filesNaming(src, slices.Values(hits), nil, expired); cut || len(named) != 0 {
		t.Errorf("no parent: %v, cut %v", named, cut)
	}
	if best, partial := bestHits(slices.Values(hits), []string{"R.id.send"}, nil, 4, expired); !partial || best[0].Path != "a.kt" {
		t.Errorf("ranking ran past its time: %+v", best)
	}
	if best, partial := bestHits(slices.Values(hits), []string{"R.id.send"}, nil, 4, inTime); partial || best[0].Path != "b.kt" {
		t.Errorf("ranking: %+v", best)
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

// counted yields hits, and counts how many were asked for.
func counted(hits []sourceHit, yielded *int) iter.Seq[sourceHit] {
	return func(yield func(sourceHit) bool) {
		for _, h := range hits {
			if *yielded++; !yield(h) {
				return
			}
		}
	}
}

// lateFrom says the time is up from the nth time it is asked.
func lateFrom(n int) func() bool {
	return func() bool {
		n--
		return n <= 0
	}
}

func TestLikelyRankingStopsWhenOutOfTime(t *testing.T) {
	own := []string{"R.id.send"}
	hits := make([]sourceHit, 10000)
	for i := range hits {
		hits[i] = sourceHit{Path: "a.kt", Line: i + 1, Code: "x"}
	}
	hits[10].Code, hits[100].Code = own[0], own[0]

	for _, c := range []struct {
		name         string
		from, ranked int // late from the from-th ask, after ranked hits
		first        int
	}{
		{"before it starts", 1, 0, 1},
		{"part way", 2, 64, 11},
	} {
		yielded := 0
		best, partial := bestHits(counted(hits, &yielded), own, nil, sourceMaxHits, lateFrom(c.from))
		if !partial || len(best) != sourceMaxHits || best[0].Line != c.first {
			t.Errorf("%s: partial %v, %+v", c.name, partial, best)
		}
		// Only what it takes to fill the list is read after the time is up.
		if most := c.ranked + sourceMaxHits + 1; yielded > most {
			t.Errorf("%s: read %d hits, want %d at most", c.name, yielded, most)
		}
	}

	yielded := 0
	if _, cut := filesNaming(nil, counted(hits, &yielded), own, lateFrom(1)); !cut || yielded > 1 {
		t.Errorf("parent files: cut %v after reading %d hits", cut, yielded)
	}
}

// bestHits keeps a few hits of each rank. The list is the one that dropping the
// string resources and sorting every hit would give.
func TestBestHitsListsWhatAFullSortWould(t *testing.T) {
	own := []string{"R.id.send"}
	parent := map[string]bool{"b.kt": true, "res/values/strings.xml": true}
	paths := []string{"a.kt", "b.kt", "SendTest.kt", "res/values/strings.xml"}
	codes := []string{"R.id.send", "x", "// R.id.send", `<string name="send">Send</string>`}
	rank := func(h sourceHit) int {
		r := 3
		if namesAny(h.Code, own) {
			r -= 2
		}
		if parent[h.Path] {
			r--
		}
		return r
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for trial := range 2000 {
		hits := make([]sourceHit, rng.IntN(24))
		for i := range hits {
			hits[i] = sourceHit{Path: paths[rng.IntN(len(paths))], Line: i + 1, Code: codes[rng.IntN(len(codes))]}
		}
		want := slices.Clone(hits)
		if slices.ContainsFunc(want, func(h sourceHit) bool { return !definition(h) && weak(h) == 0 }) {
			want = slices.DeleteFunc(want, definition)
		}
		slices.SortStableFunc(want, func(a, b sourceHit) int { return rank(a) - rank(b) })

		best, partial := bestHits(slices.Values(hits), own, parent, 4, lateFrom(1<<30))
		if !slices.Equal(best, want[:min(4, len(want))]) || partial != (len(want) > 4) {
			t.Fatalf("trial %d: %+v: got %+v partial %v, want %+v", trial, hits, best, partial, want)
		}
	}
}

func TestSearchSourceListsALineOnce(t *testing.T) {
	root := writeTree(t, map[string]string{
		"App.swift":                    "Button(\"Save\").accessibilityIdentifier(\"save_button\")\n// \"Save\"\n",
		"en.lproj/Localizable.strings": "\"save\" = \"Save\";\n",
	})
	later := time.Now().Add(time.Minute)
	found, defs, _, _ := searchSource(root, []httpapi.FlagNode{{ID: "save_button", Text: "Save", Desc: "Save"}}, later, later)
	var got []string
	for _, h := range append(found, defs...) {
		got = append(got, fmt.Sprintf("%s:%d %s", filepath.ToSlash(h.Path), h.Line, h.Why))
	}
	want := []string{`App.swift:1 "Save"`, `en.lproj/Localizable.strings:1 "Save"`}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func BenchmarkLikelyRanking(b *testing.B) {
	own := []string{"R.id.send"}
	hits := make([]sourceHit, 100_000)
	for i := range hits {
		hits[i] = sourceHit{Path: fmt.Sprintf("app/Screen%d.kt", i%500), Line: i + 1, Code: `Text("Save")`}
		if i%1000 == 999 {
			hits[i].Code = `Button(R.id.send) { Text("Save") }`
		}
	}
	for _, c := range []struct {
		name     string
		deadline time.Time
	}{
		{"in time", time.Now().Add(time.Hour)},
		{"expired", time.Now().Add(-time.Second)},
	} {
		b.Run(c.name, func(b *testing.B) {
			late := func() bool { return time.Now().After(c.deadline) }
			b.ReportAllocs()
			for b.Loop() {
				bestHits(slices.Values(hits), own, nil, sourceMaxHits, late)
			}
		})
	}
}
