package fonts

import (
	"encoding/binary"
	"slices"
)

// maxRest is how many code points after a cell's base are looked at; the engine keeps no more per cell.
const maxRest = 64

// markTables reads the combining-mark tables of marks.bin (format in render/internal/fontgen/marks.go) in place.
type markTables struct {
	runs  []byte // 8 bytes each
	pairs []byte // 9 bytes each
}

func newMarkTables(blob []byte) markTables {
	if len(blob) < 8 {
		return markTables{}
	}
	nruns := int(binary.LittleEndian.Uint32(blob))
	if 4+nruns*8+4 > len(blob) {
		return markTables{}
	}
	runs := blob[4 : 4+nruns*8]
	rest := blob[4+nruns*8:]
	npairs := int(binary.LittleEndian.Uint32(rest))
	if 4+npairs*9 > len(rest) {
		return markTables{}
	}
	return markTables{runs: runs, pairs: rest[4 : 4+npairs*9]}
}

func u24(b []byte) rune { return rune(b[0]) | rune(b[1])<<8 | rune(b[2])<<16 }

// find returns the canonical combining class of cp and whether it is a mark drawn over its base.
func (t markTables) find(cp rune) (ccc uint8, mark bool) {
	lo, hi := 0, len(t.runs)/8
	for lo < hi {
		m := (lo + hi) / 2
		r := t.runs[m*8:]
		switch {
		case cp < u24(r):
			hi = m
		case cp > u24(r[3:]):
			lo = m + 1
		default:
			return r[6], r[7] != 0
		}
	}
	return 0, false
}

func (t markTables) class(cp rune) uint8 {
	c, _ := t.find(cp)
	return c
}

const (
	hangulSBase  = 0xAC00
	hangulLBase  = 0x1100
	hangulVBase  = 0x1161
	hangulTBase  = 0x11A7
	hangulLCount = 19
	hangulVCount = 21
	hangulTCount = 28
	hangulSCount = hangulLCount * hangulVCount * hangulTCount
)

// composite returns the primary composite of a then b, Hangul syllables included.
func (t markTables) composite(a, b rune) (rune, bool) {
	if a >= hangulLBase && a < hangulLBase+hangulLCount && b >= hangulVBase && b < hangulVBase+hangulVCount {
		return hangulSBase + ((a-hangulLBase)*hangulVCount+(b-hangulVBase))*hangulTCount, true
	}
	if a >= hangulSBase && a < hangulSBase+hangulSCount && (a-hangulSBase)%hangulTCount == 0 && b > hangulTBase &&
		b < hangulTBase+hangulTCount {
		return a + (b - hangulTBase), true
	}
	lo, hi := 0, len(t.pairs)/9
	for lo < hi {
		m := (lo + hi) / 2
		p := t.pairs[m*9:]
		f, s := u24(p), u24(p[3:])
		switch {
		case a < f || (a == f && b < s):
			hi = m
		case a > f || b > s:
			lo = m + 1
		default:
			return u24(p[6:]), true
		}
	}
	return 0, false
}

// cluster returns the base of cps (a base and the rest of its grapheme) composed with the code points that have a
// precomposed form with it, unless not composes, and the marks that remain to draw over it, in canonical order, in buf.
// Code points that are neither, such as variation selectors and joiners, are left out. Unlike NFC, a precomposed base
// is not decomposed first, which can leave a mark to draw rather than pick another precomposed form; the drawing is the
// same.
func (t markTables) cluster(cps []rune, buf *[maxRest]rune, composes bool) (base rune, marks []rune) {
	rest := buf[:min(len(cps)-1, maxRest)]
	copy(rest, cps[1:])
	// Canonical order: each run of non-starters sorted by class, stably.
	for i := 0; i < len(rest); {
		if t.class(rest[i]) == 0 {
			i++
			continue
		}
		end := i
		for end < len(rest) && t.class(rest[end]) != 0 {
			end++
		}
		slices.SortStableFunc(rest[i:end], func(x, y rune) int { return int(t.class(x)) - int(t.class(y)) })
		i = end
	}
	base = cps[0]
	n := 0
	// The class of the latest code point not composed, which blocks those of the same or a lower class; -1 before any.
	last := -1
	for _, cp := range rest {
		ccc, mark := t.find(cp)
		blocked := last >= 0 && (last == 0 || last >= int(ccc))
		if composes && !blocked {
			if c, ok := t.composite(base, cp); ok {
				base = c
				continue
			}
		}
		// A starter left uncomposed blocks every later mark.
		if last != 0 {
			last = int(ccc)
		}
		if mark {
			rest[n] = cp
			n++
		}
	}
	return base, rest[:n]
}
