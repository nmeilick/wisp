// Package fuzzy ranks short texts against what a person types, as a command palette does: every character typed
// must appear in the text in the same order, and matches at word starts and in runs rank higher.
package fuzzy

import (
	"slices"
	"unicode"
	"unicode/utf8"
)

// Bounds that keep a match cheap: longer queries and texts are cut.
const (
	MaxQuery = 64
	MaxText  = 256
)

// Scores of one matched character.
const (
	scoreChar   = 16
	bonusStart  = 24 // at the start of the text
	bonusWord   = 16 // at the start of a word
	bonusRun    = 12 // right after the previous match
	penaltyGap  = 1  // per character skipped between two matches
	penaltyLead = 1  // per character before the first match, up to maxLead
	maxLead     = 8
)

// Match reports whether every rune of query appears in text in order, ignoring case. It returns a score, higher for a
// better match, and the byte offsets in text of the runes it matched. An empty query matches everything with score 0.
func Match(query, text string) (score int, pos []int, ok bool) {
	q := fold(query, MaxQuery)
	if len(q) == 0 {
		return 0, nil, true
	}
	t := []rune(text)
	if len(t) > MaxText {
		t = t[:MaxText]
	}
	n, m := len(t), len(q)
	if m > n || !inOrder(q, t) {
		return 0, nil, false
	}
	offs := make([]int, n)
	for i, b := 0, 0; i < n; i++ {
		offs[i] = b
		b += utf8.RuneLen(t[i])
	}
	lower := make([]rune, n)
	bonus := make([]int, n)
	for i, r := range t {
		lower[i] = unicode.ToLower(r)
		switch {
		case i == 0:
			bonus[i] = bonusStart
		case wordStart(t[i-1], r):
			bonus[i] = bonusWord
		}
	}
	// best[i][j]: the best score of matching q[:i+1] with q[i] at t[j]; from[i][j] the j of q[i-1] behind it.
	const none = -1 << 30
	best := make([][]int, m)
	from := make([][]int, m)
	for i := range m {
		best[i] = make([]int, n)
		from[i] = make([]int, n)
		run, runAt := none, -1 // the best of best[i-1][k] - penaltyGap*(j-k-1) over k < j-1
		for j := range n {
			best[i][j] = none
			if i > 0 && j >= 2 {
				if run != none {
					run -= penaltyGap
				}
				if c := best[i-1][j-2]; c != none && c-penaltyGap > run {
					run, runAt = c-penaltyGap, j-2
				}
			}
			if lower[j] != q[i] {
				continue
			}
			s := scoreChar + bonus[j]
			if i == 0 {
				best[i][j] = s - penaltyLead*min(j, maxLead)
				from[i][j] = -1
				continue
			}
			if j == 0 {
				continue
			}
			if c := best[i-1][j-1]; c != none {
				best[i][j], from[i][j] = c+s+bonusRun, j-1
			}
			if run != none && run+s > best[i][j] {
				best[i][j], from[i][j] = run+s, runAt
			}
		}
	}
	end, top := -1, none
	for j := range n {
		if best[m-1][j] > top {
			end, top = j, best[m-1][j]
		}
	}
	if end < 0 {
		return 0, nil, false
	}
	pos = make([]int, m)
	for i, j := m-1, end; i >= 0; i-- {
		pos[i] = offs[j]
		j = from[i][j]
	}
	return top, pos, true
}

// inOrder reports whether every rune of q appears in t in order, ignoring case: the cheap test before scoring.
func inOrder(q, t []rune) bool {
	i := 0
	for _, r := range t {
		if i < len(q) && unicode.ToLower(r) == q[i] {
			i++
		}
	}
	return i == len(q)
}

func fold(s string, limit int) []rune {
	out := make([]rune, 0, min(len(s), limit))
	for _, r := range s {
		if len(out) == limit {
			break
		}
		out = append(out, unicode.ToLower(r))
	}
	return out
}

// wordStart reports whether r starts a word after prev: after a space or punctuation, or an upper-case letter after
// a lower-case one.
func wordStart(prev, r rune) bool {
	switch {
	case unicode.IsSpace(prev) || unicode.IsPunct(prev) || unicode.IsSymbol(prev):
		return !unicode.IsSpace(r)
	case unicode.IsLower(prev) && unicode.IsUpper(r):
		return true
	case !unicode.IsDigit(prev) && unicode.IsDigit(r):
		return true
	}
	return false
}

// Hit is one ranked match: the index of the text in the list Rank got, its score, and the matched byte offsets.
type Hit struct {
	Index int
	Score int
	Pos   []int
}

// Rank returns the texts that match query, best first; equal scores keep the shorter text first, then the list's
// order. An empty query returns every text in order.
func Rank(query string, texts []string) []Hit {
	var hits []Hit
	for i, t := range texts {
		if s, pos, ok := Match(query, t); ok {
			hits = append(hits, Hit{Index: i, Score: s, Pos: pos})
		}
	}
	if len(fold(query, MaxQuery)) == 0 {
		return hits
	}
	slices.SortStableFunc(hits, func(a, b Hit) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return len(texts[a.Index]) - len(texts[b.Index])
	})
	return hits
}
