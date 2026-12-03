package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// edit_source changes text in the session's project in one call. Claude
// Code's own Edit refuses a file the session has not Read, so acting on a
// flag took two round trips, Read then Edit, even when the flag message
// already quoted the line. With `loupe mcp -edit`, the message quotes the
// lines around the likely source and the model edits them from that.
//
// It writes only regular text files under the project directory, never in
// a hidden or build directory, and applies a call's edits all or none.

const editMaxBytes = 4 << 20

type editIn struct {
	Edits []editOne `json:"edits" jsonschema:"the changes, applied in order; a later edit to the same file sees the earlier ones"`
}

type editOne struct {
	Path string `json:"path" jsonschema:"file path, relative to the project directory or absolute inside it"`
	Old  string `json:"old" jsonschema:"the exact text to replace, any number of lines, with its indentation; it must occur once unless line or all is set"`
	New  string `json:"new" jsonschema:"the text to put in its place; empty deletes old"`
	Line int    `json:"line,omitempty" jsonschema:"when old occurs more than once, replace the occurrence that starts nearest this 1-based line, numbered as the file was before this call"`
	All  bool   `json:"all,omitempty" jsonschema:"replace every occurrence of old"`
}

// SetEditRoot turns on edit_source for files under dir: `loupe mcp -edit`.
func (c *Client) SetEditRoot(dir string) { c.editRoot = dir }

const editInstructions = `

edit_source changes your project's files in one call, with no Read first: give each change's path, its exact old text and the new text. When a flag message names a likely source and quotes its lines, edit them with edit_source straight away instead of reading the file. Several changes, in one file or many, go in one call; they apply all or none. If old does not match, the answer shows the file's actual lines there, so retry from those without reading.`

// checkMeta keeps ui loaded alongside edit_source: a session acting on a flag
// edits, then reads ui once to check, and a deferred ui costs a tool search
// before the edit.
func checkMeta(c *Client) mcp.Meta {
	if c.editRoot == "" {
		return nil
	}
	return mcp.Meta{"anthropic/alwaysLoad": true}
}

func addEditTool(s *mcp.Server, c *Client) {
	if c.editRoot == "" {
		return
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "edit_source",
		Description: "Change text in your project's source files in one call, without reading them first. Each edit replaces old, which must match the file exactly (any number of lines, indentation included), with new. Pass several edits for changes in many places or files: they apply in order, all or none. When old occurs more than once, pass line (as numbered before the call) to pick the occurrence nearest it, or all to replace each. The answer shows every edited region with line numbers, so there is no need to read the file after. On a miss it shows the file's actual lines where old was expected.",
		// Keep it out of Claude Code's tool search: a search first is the
		// round trip this tool exists to save.
		Meta: mcp.Meta{"anthropic/alwaysLoad": true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in editIn) (*mcp.CallToolResult, any, error) {
		out, err := applyEdits(c.editRoot, in.Edits)
		if err != nil {
			return errResult(err), nil, nil
		}
		return textResult(out), nil, nil
	})
}

type editFile struct {
	abs, rel string
	mode     os.FileMode
	text     string
	regions  [][2]int // byte offsets of each replacement in text
	shifts   [][2]int // per replacement, in order: first line it touched, lines it added
}

// curLine maps a line of the file as it was before this call to the same
// line now, so an edit's line still means the line the flag message or an
// earlier read showed after earlier edits in the call moved it.
func (f *editFile) curLine(line int) int {
	for _, s := range f.shifts {
		if line > s[0] {
			line = max(line+s[1], s[0])
		}
	}
	return line
}

// applyEdits checks every edit against the files as they would be after the
// ones before it, then writes. A failing edit writes nothing.
func applyEdits(root string, edits []editOne) (string, error) {
	if len(edits) == 0 {
		return "", errors.New("no edits")
	}
	rootReal, err := editableRoot(root)
	if err != nil {
		return "", err
	}
	files := map[string]*editFile{}
	var order []*editFile
	for i, e := range edits {
		f, err := loadEditFile(rootReal, e.Path, files)
		if err != nil {
			return "", fmt.Errorf("edit %d (%s): %w", i+1, e.Path, err)
		}
		if files[f.abs] == nil {
			files[f.abs] = f
			order = append(order, f)
		}
		if err := f.apply(e); err != nil {
			return "", fmt.Errorf("edit %d (%s): %w; nothing was written", i+1, f.rel, err)
		}
	}
	var written []string
	for _, f := range order {
		if err := os.WriteFile(f.abs, []byte(f.text), f.mode); err != nil {
			msg := fmt.Sprintf("write %s: %v", f.rel, err)
			if len(written) > 0 {
				msg += "; already written: " + strings.Join(written, ", ")
			}
			return "", errors.New(msg)
		}
		written = append(written, f.rel)
	}
	var b strings.Builder
	n := 0
	for _, f := range order {
		n += len(f.regions)
	}
	fmt.Fprintf(&b, "Made %d change(s) in %d file(s).\n", n, len(order))
	for _, f := range order {
		writeRegions(&b, f)
	}
	return b.String(), nil
}

// editableRoot is root with symlinks resolved, refusing / and the home
// directory, which are not a project.
func editableRoot(root string) (string, error) {
	if root == "" || root == "/" {
		return "", errors.New("edit_source has no project directory")
	}
	if home, _ := os.UserHomeDir(); home != "" && filepath.Clean(root) == filepath.Clean(home) {
		return "", errors.New("edit_source will not edit under the home directory itself; start the session in a project directory")
	}
	return filepath.EvalSymlinks(root)
}

func loadEditFile(rootReal, p string, files map[string]*editFile) (*editFile, error) {
	if p == "" {
		return nil, errors.New("path is empty")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(rootReal, p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("no such file; edit_source changes existing files only")
		}
		return nil, err
	}
	if f := files[real]; f != nil {
		return f, nil
	}
	rel, err := filepath.Rel(rootReal, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("outside the project directory %s", rootReal)
	}
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part != "." && (strings.HasPrefix(part, ".") || skipDirs[part]) {
			return nil, fmt.Errorf("in %s, a hidden or build directory", part)
		}
	}
	if strings.HasPrefix(filepath.Base(rel), ".") {
		return nil, errors.New("a hidden file")
	}
	info, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() > editMaxBytes {
		return nil, fmt.Errorf("larger than %d MiB", editMaxBytes>>20)
	}
	b, err := os.ReadFile(real)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
		return nil, errors.New("not a text file")
	}
	return &editFile{abs: real, rel: filepath.ToSlash(rel), mode: info.Mode().Perm(), text: string(b)}, nil
}

func (f *editFile) apply(e editOne) error {
	old, nw := e.Old, e.New
	if old == "" {
		return errors.New("old is empty: name the text to replace")
	}
	if old == nw {
		return errors.New("old and new are the same")
	}
	// A file with CRLF line ends still matches old written with LF.
	if strings.Contains(f.text, "\r\n") && !strings.Contains(old, "\r") {
		old = strings.ReplaceAll(old, "\n", "\r\n")
		nw = strings.ReplaceAll(nw, "\n", "\r\n")
	}
	var at []int
	for i := 0; ; {
		j := strings.Index(f.text[i:], old)
		if j < 0 {
			break
		}
		at = append(at, i+j)
		i += j + len(old)
	}
	switch {
	case len(at) == 0:
		return f.miss(e)
	case e.All:
	case len(at) == 1:
	case e.Line > 0:
		best, tie := nearest(f.text, at, f.curLine(e.Line))
		if tie {
			return fmt.Errorf("old occurs at lines %s (as edited so far), two of them equally near line %d; add surrounding lines to old", lineList(f.text, at), e.Line)
		}
		at = []int{best}
	default:
		return fmt.Errorf("old occurs %d times, at lines %s; pass line to pick one, all to replace each, or add surrounding lines to old", len(at), lineList(f.text, at))
	}
	// Replace from the end so earlier offsets stay valid.
	for k := len(at) - 1; k >= 0; k-- {
		f.replace(at[k], len(old), nw)
	}
	return nil
}

// replace puts nw at [i, i+n) and keeps earlier regions pointing at the same text.
func (f *editFile) replace(i, n int, nw string) {
	f.shifts = append(f.shifts, [2]int{lineAt(f.text, i), strings.Count(nw, "\n") - strings.Count(f.text[i:i+n], "\n")})
	f.text = f.text[:i] + nw + f.text[i+n:]
	d := len(nw) - n
	for k, r := range f.regions {
		switch {
		case r[0] >= i+n:
			f.regions[k] = [2]int{r[0] + d, r[1] + d}
		case r[1] > i: // overlaps the replaced text: cover both
			f.regions[k] = [2]int{min(r[0], i), max(r[1]+d, i+len(nw))}
		}
	}
	f.regions = append(f.regions, [2]int{i, i + len(nw)})
}

func lineAt(text string, off int) int { return strings.Count(text[:off], "\n") + 1 }

func nearest(text string, at []int, line int) (best int, tie bool) {
	bd := -1
	for _, a := range at {
		d := lineAt(text, a) - line
		if d < 0 {
			d = -d
		}
		switch {
		case bd < 0 || d < bd:
			best, bd, tie = a, d, false
		case d == bd:
			tie = true
		}
	}
	return best, tie
}

func lineList(text string, at []int) string {
	var s []string
	for k, a := range at {
		if k == 10 {
			s = append(s, "…")
			break
		}
		s = append(s, fmt.Sprint(lineAt(text, a)))
	}
	return strings.Join(s, ", ")
}

// miss explains a failed match with the file's actual lines, so the model
// can retry from them without reading the file.
func (f *editFile) miss(e editOne) error {
	lines := strings.Split(f.text, "\n")
	want := trimmedLines(e.Old)
	if len(want) > 0 {
		var hits []int
		for i := 0; i+len(want) <= len(lines) && len(hits) < 3; i++ {
			ok := true
			for k, w := range want {
				if strings.TrimSpace(lines[i+k]) != w {
					ok = false
					break
				}
			}
			if ok {
				hits = append(hits, i)
			}
		}
		if len(hits) > 0 {
			var b strings.Builder
			b.WriteString("old does not match exactly, but matches with whitespace ignored; copy old from the actual lines:")
			for _, h := range hits {
				b.WriteString("\n")
				writeNumbered(&b, f.rel, lines, h, h+len(want)-1, 0)
			}
			return errors.New(b.String())
		}
	}
	if l := f.curLine(e.Line); e.Line > 0 && l <= len(lines) {
		var b strings.Builder
		fmt.Fprintf(&b, "old is not in %s. Lines near %d read:\n", f.rel, e.Line)
		writeNumbered(&b, f.rel, lines, l-1, l-1, 6)
		return errors.New(b.String())
	}
	if len(want) > 0 {
		var b strings.Builder
		n := 0
		for i, l := range lines {
			if strings.Contains(strings.TrimSpace(l), want[0]) {
				if n == 0 {
					fmt.Fprintf(&b, "old is not in %s; its first line is, at:\n", f.rel)
				} else {
					b.WriteString("\n")
				}
				writeNumbered(&b, f.rel, lines, i, i, 4)
				if n++; n == 2 {
					break
				}
			}
		}
		if n > 0 {
			return errors.New(b.String())
		}
	}
	return fmt.Errorf("old is not in %s", f.rel)
}

func trimmedLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		out = append(out, strings.TrimSpace(l))
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// writeNumbered writes lines[from..to] (0-based) with pad lines around them,
// numbered from 1, as path:line| text.
func writeNumbered(b *strings.Builder, rel string, lines []string, from, to, pad int) {
	if n := len(lines); n > 1 && lines[n-1] == "" { // the file's last newline ends a line, not starts one
		lines = lines[:n-1]
	}
	to = min(to, len(lines)-1)
	lo, hi := max(from-pad, 0), min(to+pad, len(lines)-1)
	if hi-lo > 40 {
		hi = lo + 40
	}
	fmt.Fprintf(b, "%s:%d-%d\n", rel, lo+1, hi+1)
	for i := lo; i <= hi; i++ {
		fmt.Fprintf(b, "%5d| %s\n", i+1, strings.TrimRight(lines[i], "\r"))
	}
}

// writeRegions writes each changed region of f with 2 lines around it,
// merging regions whose windows touch so no line is shown twice.
func writeRegions(b *strings.Builder, f *editFile) {
	const pad = 2
	var spans [][2]int // 0-based first and last changed line
	for _, r := range f.regions {
		from := lineAt(f.text, r[0]) - 1
		to := from
		if r[1] > r[0] {
			to = lineAt(f.text, r[1]-1) - 1
		}
		spans = append(spans, [2]int{from, to})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	lines := strings.Split(f.text, "\n")
	for i := 0; i < len(spans); {
		lo, hi := spans[i][0], spans[i][1]
		for i++; i < len(spans) && spans[i][0]-pad <= hi+pad+1; i++ {
			hi = max(hi, spans[i][1])
		}
		b.WriteString("\n")
		writeNumbered(b, f.rel, lines, lo, hi, pad)
	}
}

// sourceAround reads the lines around h for the flag message, so an edit can
// be written from the message alone: pad lines each side, numbered.
func sourceAround(root string, h sourceHit, pad int) string {
	b, err := os.ReadFile(filepath.Join(root, h.Path))
	if err != nil || h.Line < 1 {
		return ""
	}
	lines := strings.Split(string(b), "\n")
	if h.Line > len(lines) {
		return ""
	}
	var sb strings.Builder
	writeNumbered(&sb, filepath.ToSlash(h.Path), lines, h.Line-1, h.Line-1, pad)
	return sb.String()
}
