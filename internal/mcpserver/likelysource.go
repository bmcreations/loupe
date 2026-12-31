package mcpserver

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// The inspector's "likely source" runs the flag message's search for one node
// on demand. It is a guess from the node's identifier and label: nothing maps a
// view to a line, and several views can name the same text.

// LikelyQuery is what the inspector knows of one node.
type LikelyQuery struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Desc string `json:"desc"`
	// ParentID is the nearest ancestor's identifier. It only orders the hits.
	ParentID string `json:"parentId"`
}

// LikelyHit is one line that names the node.
type LikelyHit struct {
	File string `json:"file"` // relative to the searched root, with /
	Line int    `json:"line"`
	Why  string `json:"why"` // what matched
}

// LikelyResult is the answer to a LikelyQuery.
type LikelyResult struct {
	Hits []LikelyHit `json:"hits"`
	// Partial says the list may be incomplete: the search ran out of time or
	// files, or there were more hits than it lists.
	Partial bool `json:"partial"`
}

// LikelySource searches root for the lines that likely draw the node. Lines
// naming the identifier come first, then those in a file that also names the
// parent's.
func LikelySource(root string, q LikelyQuery) LikelyResult {
	found, files, partial := searchSource(root, []httpapi.FlagNode{{ID: q.ID, Text: q.Text, Desc: q.Desc}})

	// A string resource is where the words are kept, not where the view is:
	// it is listed only when no code names them.
	if slices.ContainsFunc(found, func(h sourceHit) bool { return !definition(h) && weak(h) == 0 }) {
		found = slices.DeleteFunc(found, definition)
	}

	own, parent := idNeedles(q.ID), idNeedles(q.ParentID)
	inParentFile := map[string]bool{}
	for _, f := range files {
		if slices.ContainsFunc(f.lines, func(line string) bool { return namesAny(line, parent) }) {
			inParentFile[f.rel] = true
		}
	}
	rank := func(h sourceHit) int {
		r := 0
		if !namesAny(h.Code, own) {
			r += 2
		}
		if !inParentFile[h.Path] {
			r++
		}
		return r
	}
	slices.SortStableFunc(found, func(a, b sourceHit) int { return rank(a) - rank(b) })

	if len(found) > sourceMaxHits {
		found, partial = found[:sourceMaxHits], true
	}
	res := LikelyResult{Hits: []LikelyHit{}, Partial: partial}
	for _, h := range found {
		res.Hits = append(res.Hits, LikelyHit{File: filepath.ToSlash(h.Path), Line: h.Line, Why: h.Why})
	}
	return res
}

// definition reports a hit on a string resource's own line.
func definition(h sourceHit) bool {
	switch filepath.Ext(h.Path) {
	case ".strings":
		return true
	case ".xml":
		return androidString.MatchString(h.Code)
	}
	return false
}

// namesAny reports whether line holds one of the needles as a whole word.
func namesAny(line string, needles []string) bool {
	return slices.ContainsFunc(needles, func(n string) bool {
		j := strings.Index(line, n)
		return j >= 0 && !wordAfter(line, j+len(n))
	})
}
