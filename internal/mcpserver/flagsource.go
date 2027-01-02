package mcpserver

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/lazyregexp"
)

// The flag's channel message names the source lines a boxed node most likely
// comes from, so the model can open the file without searching for it. loupe
// mcp runs in the session's project directory, which is searched.
//
// Screen text is often not a literal in code: Android keeps it in
// res/values/strings.xml and code reads R.string.<name>; iOS apps may use
// .strings or .xcstrings keys. A match in one of those files is followed to
// the code that uses its key. Node ids are followed too: Android view ids
// (R.id.<name>, @+id/<name>) and iOS accessibility identifiers. Text that
// comes from data matches nothing, and the message then says nothing.

var (
	// sourceBudget bounds the whole search; it runs before the flag is sent.
	sourceBudget         = 300 * time.Millisecond
	sourceMaxFiles       = 20000
	sourceMaxBytes int64 = 1 << 20
	sourceMaxHits        = 4
)

var sourceExts = map[string]bool{
	".swift": true, ".m": true, ".mm": true, ".h": true,
	".kt": true, ".kts": true, ".java": true, ".xml": true,
	".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".dart": true,
	".vue": true, ".svelte": true, ".html": true,
	".strings": true, ".xcstrings": true,
}

var skipDirs = map[string]bool{
	"node_modules": true, "build": true, "Build": true, "DerivedData": true,
	"Pods": true, "Carthage": true, "vendor": true, "dist": true, "out": true,
	"target": true, "generated": true, "intermediates": true,
}

// sourceHit is one line in the source.
type sourceHit struct {
	Path string // relative to the searched root
	Line int
	Code string
	Why  string // what matched, e.g. `"Porchlight"` or `R.string.chat_status`
	// Around is the numbered lines around it, set with edit_source on so the
	// model can edit from the message without reading the file.
	Around string
}

var (
	androidString = lazyregexp.New(`<string\s+name="([A-Za-z0-9_.]+)"`)
	appleStrings  = lazyregexp.New(`^\s*"((?:[^"\\]|\\.)+)"\s*=\s*"`)
)

// xmlText undoes the escapes Android resource text uses, so Can\'t in
// strings.xml matches Can't on screen.
var xmlText = strings.NewReplacer(`\'`, "'", `\"`, `"`, "&amp;", "&", "&apos;", "'", "&quot;", `"`)

type srcFile struct {
	rel   string
	lines []string
}

// findSource searches root for where nodes come from. Code lines come first,
// resource definitions after; at most sourceMaxHits lines.
func findSource(root string, nodes []httpapi.FlagNode) []sourceHit {
	start := time.Now()
	// Two thirds of the budget for reading, the rest for matching.
	out, defs, _, _ := searchSource(root, nodes, start.Add(sourceBudget*2/3), start.Add(sourceBudget))
	if len(out) >= sourceMaxHits {
		return out[:sourceMaxHits]
	}
	return append(out, defs[:min(len(defs), sourceMaxHits-len(out))]...)
}

// searchRoot is root with its links resolved. The whole disk and the home
// directory are too much to search.
func searchRoot(root string) (string, bool) {
	if root == "" {
		return "", false
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil || filepath.Dir(real) == real {
		return "", false
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", false
	}
	if home, _ := os.UserHomeDir(); home != "" {
		if h, err := os.Stat(home); err == nil && os.SameFile(h, info) {
			return "", false
		}
	}
	return real, true
}

// idNeedles is how code names a node's identifier.
func idNeedles(id string) []string {
	if i := strings.Index(id, ":id/"); i >= 0 {
		name := id[i+4:]
		return []string{"R.id." + name, "@+id/" + name, "@id/" + name}
	}
	if id == "" || strings.ContainsAny(id, "\"\n") {
		return nil
	}
	return []string{`"` + id + `"`}
}

// searchSource is findSource before the cut to sourceMaxHits. It stops reading
// at readBy and matching at matchBy, naming what it found so far. It also
// returns the files it read, and whether the time or file limit cut the search
// short.
func searchSource(root string, nodes []httpapi.FlagNode, readBy, matchBy time.Time) (out, defs []sourceHit, files []srcFile, partial bool) {
	root, ok := searchRoot(root)
	if !ok {
		return nil, nil, nil, false
	}
	var texts, needles []string // texts: as shown; needles: code tokens
	for _, n := range nodes {
		for _, t := range []string{n.Text, n.Desc} {
			if t = strings.TrimSpace(t); len(t) >= 2 && !strings.ContainsAny(t, "\n\"<>") {
				texts = append(texts, t)
			}
		}
		needles = append(needles, idNeedles(n.ID)...)
	}
	if len(texts) == 0 && len(needles) == 0 {
		return nil, nil, nil, false
	}
	files, partial = readSources(root, readBy)
	// late says matching is out of time. It is asked every 64 lines, so one
	// large file cannot hold the search.
	late := func(line int) bool {
		if line%64 != 0 || !time.Now().After(matchBy) {
			return false
		}
		partial = true
		return true
	}

	// Each line is listed once, and sorted into its list as it is found, so
	// that nothing walks every hit again after the time is up.
	var strong, rest []sourceHit
	type at struct {
		path string
		line int
	}
	inCode, inDefs := map[at]bool{}, map[at]bool{}
	addCode := func(h sourceHit) {
		if k := (at{h.Path, h.Line}); !inCode[k] {
			inCode[k] = true
			if weak(h) == 0 {
				strong = append(strong, h)
			} else {
				rest = append(rest, h)
			}
		}
	}
	addDef := func(h sourceHit) {
		if k := (at{h.Path, h.Line}); !inDefs[k] {
			inDefs[k] = true
			defs = append(defs, h)
		}
	}
	keyNeedles := map[string]string{} // code token -> why
	for _, f := range files {
		if late(0) {
			break
		}
		ext := filepath.Ext(f.rel)
		if ext == ".xcstrings" {
			for _, t := range texts {
				if late(0) { // each text parses the whole catalog
					break
				}
				for _, k := range xcstringsKeys(strings.Join(f.lines, "\n"), t) {
					if k != t {
						keyNeedles[`"`+k+`"`] = fmt.Sprintf("key %q for %q", k, t)
					}
				}
			}
			continue
		}
		for i, line := range f.lines {
			if late(i) {
				break
			}
			for _, t := range texts {
				switch {
				case ext == ".strings":
					if m := appleStrings.FindStringSubmatch(line); m != nil && strings.Contains(line, `= "`+t+`"`) {
						addDef(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: fmt.Sprintf("%q", t)})
						if m[1] != t {
							keyNeedles[`"`+m[1]+`"`] = fmt.Sprintf("key %q for %q", m[1], t)
						}
					}
				case ext == ".xml" && strings.Contains(xmlText.Replace(line), ">"+t+"<"):
					if m := androidString.FindStringSubmatch(line); m != nil {
						addDef(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: fmt.Sprintf("%q", t)})
						why := fmt.Sprintf("string %s for %q", m[1], t)
						keyNeedles["R.string."+m[1]] = why
						keyNeedles["Res.string."+m[1]] = why // Compose Multiplatform
						keyNeedles["@string/"+m[1]] = why
					} else {
						addCode(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: fmt.Sprintf("%q", t)})
					}
				case strings.Contains(line, `"`+t+`"`):
					addCode(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: fmt.Sprintf("%q", t)})
				}
			}
			for _, n := range needles {
				if ext != ".strings" && names(line, n) {
					addCode(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: n})
				}
			}
		}
	}
	if len(keyNeedles) > 0 {
		for _, f := range files {
			if late(0) {
				break
			}
			ext := filepath.Ext(f.rel)
			if ext == ".strings" || ext == ".xcstrings" {
				continue
			}
			for i, line := range f.lines {
				if late(i) {
					break
				}
				for n, why := range keyNeedles {
					if names(line, n) && !(ext == ".xml" && androidString.MatchString(line)) {
						addCode(sourceHit{Path: f.rel, Line: i + 1, Code: line, Why: why})
					}
				}
			}
		}
	}
	// App code before tests and comments, which name the same text but are
	// not where the screen gets it: those only when nothing better names it.
	if len(strong) == 0 {
		strong = rest
	}
	return strong, defs, files, partial
}

// weak is 1 for a hit in a test file or on a comment line.
func weak(h sourceHit) int {
	// Any path part naming tests: Tests/, androidTest/, FooTests.swift,
	// foo_test.go, foo.spec.ts.
	if strings.Contains(strings.ToLower(filepath.ToSlash(h.Path)), "test") || strings.Contains(h.Path, ".spec.") {
		return 1
	}
	c := strings.TrimSpace(h.Code)
	if strings.HasPrefix(c, "//") || strings.HasPrefix(c, "/*") || strings.HasPrefix(c, "*") || strings.HasPrefix(c, "#") || strings.HasPrefix(c, "<!--") {
		return 1
	}
	return 0
}

// namesAny reports whether line holds one of the needles as a whole word.
func namesAny(line string, needles []string) bool {
	return slices.ContainsFunc(needles, func(n string) bool { return names(line, n) })
}

// names reports whether any occurrence of needle in line ends its word:
// "R.id.send_button, R.id.send" names R.id.send, "R.id.send_button" does not.
func names(line, needle string) bool {
	for {
		j := strings.Index(line, needle)
		if j < 0 {
			return false
		}
		if !wordAfter(line, j+len(needle)) {
			return true
		}
		line = line[j+1:]
	}
}

func wordAfter(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	c := s[i]
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// readSources reads the source files under root until the deadline. cut says
// it stopped before the end. A link is not followed: it can lead out of root.
func readSources(root string, deadline time.Time) (files []srcFile, cut bool) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if time.Now().After(deadline) || len(files) >= sourceMaxFiles {
			cut = true
			return fs.SkipAll
		}
		if err != nil {
			// An unreadable entry: leave it out and go on.
			if d != nil && d.IsDir() && p != root {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || skipDirs[name]) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !sourceExts[filepath.Ext(name)] {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > sourceMaxBytes {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		files = append(files, srcFile{rel, strings.Split(string(b), "\n")})
		return nil
	})
	return files, cut
}

// xcstringsKeys returns the keys of a String Catalog whose value in any
// language is text.
func xcstringsKeys(doc, text string) []string {
	if !strings.Contains(doc, text) {
		return nil
	}
	var cat struct {
		Strings map[string]struct {
			Localizations map[string]struct {
				StringUnit struct {
					Value string `json:"value"`
				} `json:"stringUnit"`
			} `json:"localizations"`
		} `json:"strings"`
	}
	if json.Unmarshal([]byte(doc), &cat) != nil {
		return nil
	}
	var keys []string
	for k, s := range cat.Strings {
		for _, l := range s.Localizations {
			if l.StringUnit.Value == text {
				keys = append(keys, k)
				break
			}
		}
	}
	return keys
}

// writeSource adds the source lines to a flag message.
func writeSource(b *strings.Builder, hits []sourceHit) {
	if len(hits) == 0 {
		return
	}
	b.WriteString(" Likely source:")
	for i, h := range hits {
		if i > 0 {
			b.WriteString(";")
		}
		code := strings.TrimSpace(h.Code)
		if len(code) > 160 {
			code = code[:160] + "…"
		}
		fmt.Fprintf(b, " %s:%d (%s): %s", h.Path, h.Line, h.Why, code)
	}
	b.WriteString(".")
	if a := hits[0].Around; a != "" {
		b.WriteString(" The lines around the first, numbered:\n")
		b.WriteString(a)
		b.WriteString("Change them with edit_source, copying old from these lines; there is no need to read the file.")
	}
}
