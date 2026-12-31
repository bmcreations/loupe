package mcpserver

import (
	"path/filepath"
	"slices"
	"time"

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
	// One budget for the whole answer. Matching stops short of it, so that
	// ordering the hits has the last sixth.
	start := time.Now()
	deadline := start.Add(sourceBudget)
	found, files, partial := searchSource(root, []httpapi.FlagNode{{ID: q.ID, Text: q.Text, Desc: q.Desc}},
		start.Add(sourceBudget*2/3), start.Add(sourceBudget*5/6))

	// A string resource is where the words are kept, not where the view is:
	// it is listed only when no code names them.
	if slices.ContainsFunc(found, func(h sourceHit) bool { return !definition(h) && weak(h) == 0 }) {
		found = slices.DeleteFunc(found, definition)
	}

	inParentFile, parentCut := filesNaming(files, found, idNeedles(q.ParentID), deadline)
	rankCut := rankHits(found, idNeedles(q.ID), inParentFile, deadline)
	partial = partial || parentCut || rankCut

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

// filesNaming returns which of the hits' files name one of the needles, and
// whether the deadline stopped it first. With no needles it reads nothing.
func filesNaming(files []srcFile, hits []sourceHit, needles []string, deadline time.Time) (named map[string]bool, cut bool) {
	named = map[string]bool{}
	if len(needles) == 0 {
		return named, false
	}
	hit := map[string]bool{}
	for _, h := range hits {
		hit[h.Path] = true
	}
	for _, f := range files {
		if !hit[f.rel] {
			continue
		}
		for i, line := range f.lines {
			if i%64 == 0 && time.Now().After(deadline) {
				return named, true
			}
			if namesAny(line, needles) {
				named[f.rel] = true
				break
			}
		}
	}
	return named, false
}

// rankHits puts the lines naming one of own first, then those in a file in
// inParentFile. It reports whether the deadline left hits unranked: those keep
// their order, after the ranked ones.
func rankHits(hits []sourceHit, own []string, inParentFile map[string]bool, deadline time.Time) (cut bool) {
	type ranked struct {
		rank int
		hit  sourceHit
	}
	order := make([]ranked, len(hits))
	for i, h := range hits {
		order[i] = ranked{3, h}
		if cut = cut || i%64 == 0 && time.Now().After(deadline); cut {
			continue
		}
		if namesAny(h.Code, own) {
			order[i].rank -= 2
		}
		if inParentFile[h.Path] {
			order[i].rank--
		}
	}
	slices.SortStableFunc(order, func(a, b ranked) int { return a.rank - b.rank })
	for i, r := range order {
		hits[i] = r.hit
	}
	return cut
}
