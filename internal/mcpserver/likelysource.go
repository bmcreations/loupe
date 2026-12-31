package mcpserver

import (
	"iter"
	"path/filepath"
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
	code, defs, files, partial := searchSource(root, []httpapi.FlagNode{{ID: q.ID, Text: q.Text, Desc: q.Desc}},
		start.Add(sourceBudget*2/3), start.Add(sourceBudget*5/6))

	// Iterate both lists without copying all definitions after matching expires.
	hits := func(yield func(sourceHit) bool) {
		for _, group := range [][]sourceHit{code, defs} {
			for _, hit := range group {
				if !yield(hit) {
					return
				}
			}
		}
	}
	late := func() bool { return time.Now().After(deadline) }
	inParentFile, parentCut := filesNaming(files, hits, idNeedles(q.ParentID), late)
	found, short := bestHits(hits, idNeedles(q.ID), inParentFile, sourceMaxHits, late)
	res := LikelyResult{Hits: []LikelyHit{}, Partial: partial || parentCut || short}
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
// whether late stopped it first. With no needles it reads nothing.
func filesNaming(files []srcFile, hits iter.Seq[sourceHit], needles []string, late func() bool) (named map[string]bool, cut bool) {
	named = map[string]bool{}
	if len(needles) == 0 {
		return named, false
	}
	hit, i := map[string]bool{}, 0
	for h := range hits {
		if i%64 == 0 && late() {
			return named, true
		}
		i++
		hit[h.Path] = true
	}
	if len(hit) == 0 {
		return named, false
	}
	for j, f := range files {
		if j%64 == 0 && late() {
			return named, true
		}
		if !hit[f.rel] {
			continue
		}
		for i, line := range f.lines {
			if i%64 == 0 && late() {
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

// shortlist keeps the first n hits of each rank, which is all that a list of n
// can show, and counts what it was given.
type shortlist struct {
	byRank [4][]sourceHit
	seen   int
}

func (s *shortlist) add(h sourceHit, rank, n int) {
	s.seen++
	if len(s.byRank[rank]) < n {
		s.byRank[rank] = append(s.byRank[rank], h)
	}
}

// bestHits returns up to n of hits: the lines naming one of own first, then
// those in a file in inParentFile, otherwise in the order given. A string
// resource is where the words are kept, not where the view is: it is listed
// only when no code names them. partial says hits were left out, or that late
// stopped the ranking. At most n more are then read, and listed unranked.
func bestHits(hits iter.Seq[sourceHit], own []string, inParentFile map[string]bool, n int, late func() bool) (best []sourceHit, partial bool) {
	var all, views shortlist // views leaves out the string resources
	coded, cut := false, false
	read, unranked := 0, 0
	for h := range hits {
		cut = cut || read%64 == 0 && late()
		read++
		rank := 3
		if cut {
			if unranked == n {
				break
			}
			unranked++
		} else {
			if namesAny(h.Code, own) {
				rank -= 2
			}
			if inParentFile[h.Path] {
				rank--
			}
		}
		all.add(h, rank, n)
		if !definition(h) {
			views.add(h, rank, n)
			coded = coded || weak(h) == 0
		}
	}
	list := &all
	if coded {
		list = &views
	}
	for _, ranked := range list.byRank {
		best = append(best, ranked[:min(len(ranked), n-len(best))]...)
	}
	return best, cut || list.seen > n
}
