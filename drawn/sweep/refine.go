package sweep

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/compose"
)

// measurer measures the sizes in order and, with Refine, between neighbours whose facts differ.
type measurer struct {
	sess       wisp.Session
	att        wisp.Attachment
	o          Options
	cur        Size
	prev       []string
	taken      <-chan struct{}
	steps      []Step
	startLines []string
	startCols  int
	stopped    string
}

// run measures every size; it returns why it stopped early, or "".
func (m *measurer) run(ctx context.Context) string {
	for _, size := range m.o.Sizes {
		if !m.measure(ctx, len(m.steps), size) {
			return m.stopped
		}
		if m.o.Refine && len(m.steps) > 1 {
			if !m.bisect(ctx, len(m.steps)-2) {
				return m.stopped
			}
		}
	}
	return ""
}

// measure measures size and puts the step at index at; false when the sweep must stop.
func (m *measurer) measure(ctx context.Context, at int, size Size) bool {
	select {
	case <-m.taken:
		m.stopped = "another client took the writer role"
		return false
	case <-ctx.Done():
		m.stopped = ctx.Err().Error()
		return false
	default:
	}
	st, rows, err := step(ctx, m.sess, m.att, size, m.cur, m.prev, m.o)
	if err != nil {
		m.stopped = err.Error()
		return false
	}
	m.cur, m.prev = size, rows
	m.steps = slices.Insert(m.steps, at, st)
	if err := save(ctx, m.o, st, m.sess); err != nil {
		m.stopped = err.Error()
		return false
	}
	if st.What == WhatEnded {
		m.stopped = "the program ended"
		return false
	}
	return true
}

// bisect measures between steps lo and lo+1 while their facts differ and a size lies between them, until the edge
// between them is exact.
func (m *measurer) bisect(ctx context.Context, lo int) bool {
	x, y := m.steps[lo], m.steps[lo+1]
	if m.sameFacts(lo, lo+1) {
		return true
	}
	var mid Size
	switch {
	case x.Size.Rows == y.Size.Rows && abs(x.Size.Cols-y.Size.Cols) > 1:
		mid = Size{(x.Size.Cols + y.Size.Cols) / 2, x.Size.Rows}
	case x.Size.Cols == y.Size.Cols && abs(x.Size.Rows-y.Size.Rows) > 1:
		mid = Size{x.Size.Cols, (x.Size.Rows + y.Size.Rows) / 2}
	default:
		return true
	}
	if !m.measure(ctx, lo+1, mid) {
		return false
	}
	// The upper half first: the steps after lo+1 shift as the lower half adds steps.
	if !m.bisect(ctx, lo+1) {
		return false
	}
	return m.bisect(ctx, lo)
}

func abs(n int) int { return max(n, -n) }

// sameFacts compares two steps as Refine does: the kind of screen and, for each find, its state, row, count, and
// staleness, with absent finds resolved against each other.
func (m *measurer) sameFacts(i, j int) bool {
	x, y := m.steps[i], m.steps[j]
	if x.What != y.What || x.Blank != y.Blank {
		return false
	}
	for f := range x.Finds {
		p, q := m.resolved(i, j, f), m.resolved(j, i, f)
		if p.State != q.State || p.Count != q.Count || p.Row != q.Row || !p.Absent() && p.Stale != q.Stale {
			return false
		}
	}
	return true
}

// resolved is step i's find f, a prefix or split where it is absent but other (or the nearest step that has it, or
// the starting screen) had it.
func (m *measurer) resolved(i, other, f int) Place {
	s := m.steps[i]
	p := s.Finds[f]
	if !p.Absent() {
		return p
	}
	var anchors []anchor
	add := func(q Place, cols int) {
		if !q.Absent() {
			anchors = append(anchors, anchor{row: q.Row, col: q.Col, cols: cols})
		}
	}
	add(m.steps[other].Finds[f], m.steps[other].Size.Cols)
	for j := i - 1; j >= 0; j-- {
		if q := m.steps[j].Finds[f]; !q.Absent() {
			add(q, m.steps[j].Size.Cols)
			break
		}
	}
	for j := i + 1; j < len(m.steps); j++ {
		if q := m.steps[j].Finds[f]; j != other && !q.Absent() {
			add(q, m.steps[j].Size.Cols)
			break
		}
	}
	add(find(m.startLines, m.startCols, m.o.Finds[f].Text, m.o.ICase, nil), m.startCols)
	for _, a := range anchors {
		if got := near(s.lines, s.Size.Cols, m.o.Finds[f].Text, m.o.ICase, a); !got.Absent() {
			return got
		}
	}
	return p
}

// resolve turns the absent finds of every step into prefixes and splits where a neighbour had the text.
func (m *measurer) resolve() {
	for i := range m.steps {
		other := max(i-1, 0)
		if i == 0 && len(m.steps) > 1 {
			other = 1
		}
		for f := range m.steps[i].Finds {
			if m.steps[i].Finds[f].Absent() {
				m.steps[i].Finds[f] = m.resolved(i, other, f)
			}
		}
	}
}

// anchor is where a find sat at a neighbouring size.
type anchor struct{ row, col, cols int }

// rightOf counts from 1 at the right edge: a text of width cells starting at col ends there.
func rightOf(cols, col, width int) int { return max(1, cols+1-(col+max(width, 1)-1)) }

// near looks, for an absent text, at its first part where a anchored it: on the same row at the same distance from
// the left or the right edge. It is a split when the rest continues at the first non-blank cell of the next row, a
// prefix when the part holds at least max(3, half) of the text's characters, and absent otherwise.
func near(lines []string, cols int, text string, icase bool, a anchor) Place {
	none := Place{State: StateAbsent}
	if a.row < 1 || a.row > len(lines) {
		return none
	}
	line := lines[a.row-1]
	starts := []int{a.col}
	if fromRight := cols - (a.cols - a.col); fromRight >= 1 && fromRight != a.col {
		starts = append(starts, fromRight)
	}
	eq := func(x, y string) bool {
		if icase {
			return strings.EqualFold(x, y)
		}
		return x == y
	}
	for _, start := range starts {
		off, ok := byteAtCell(line, start-1)
		if !ok {
			continue
		}
		part := line[off:]
		if part == "" || len(part) >= len(text) || !eq(text[:len(part)], part) {
			continue
		}
		rest := strings.TrimLeft(text[len(part):], " ")
		if rest == "" || a.row >= len(lines) {
			continue
		}
		next := strings.TrimLeft(lines[a.row], " ")
		if len(next) >= len(rest) && eq(next[:len(rest)], rest) {
			return Place{State: StateSplit, Row: a.row, Col: start, Right: rightOf(cols, start, compose.TextWidth(part)),
				Prefix: part, Count: 1}
		}
	}
	total := len([]rune(text))
	least := max(3, (total+1)/2)
	best, bestLen := none, 0
	for _, start := range starts {
		off, ok := byteAtCell(line, start-1)
		if !ok {
			continue
		}
		there := line[off:]
		k := 0
		for k < len(text) && k < len(there) && eq(text[k:k+1], there[k:k+1]) {
			k++
		}
		// Whole characters only.
		for k > 0 && k < len(text) && text[k]&0xc0 == 0x80 {
			k--
		}
		if k < len(text) && len([]rune(text[:k])) >= least && k > bestLen {
			bestLen = k
			best = Place{State: StatePrefix, Row: a.row, Col: start, Right: rightOf(cols, start, compose.TextWidth(text[:k])),
				Prefix: text[:k], Count: 1}
		}
	}
	return best
}

// byteAtCell returns the byte where cell (from 0) of line starts.
func byteAtCell(line string, cell int) (int, bool) {
	n := 0
	for i, r := range line {
		if n == cell {
			return i, true
		}
		if n > cell {
			return 0, false
		}
		n += compose.RuneWidth(r)
	}
	return len(line), n == cell
}

// mode says how a range tells a find's column.
type mode uint8

const (
	modeCol   mode = iota // its column stays
	modeRight             // its right edge stays
	modeMoves             // it moves at every size
)

// rng is a run of steps in a row whose facts are equal, with only one side of the size varying.
type rng struct {
	first, last      Step
	axis             byte // 0 none yet, 'c' cols vary, 'r' rows vary
	colStays, rStays []bool
	colLo, colHi     []int
	rowsLo, rowsHi   int
	bytesLo, bytesHi uint64
}

func ranges(steps []Step) []*rng {
	var out []*rng
	var cur *rng
	for _, s := range steps {
		if cur != nil && cur.fits(s) {
			cur.extend(s)
			continue
		}
		cur = &rng{first: s, last: s, rowsLo: s.Changed, rowsHi: s.Changed, bytesLo: s.Bytes, bytesHi: s.Bytes}
		for _, p := range s.Finds {
			cur.colStays, cur.rStays = append(cur.colStays, true), append(cur.rStays, true)
			cur.colLo, cur.colHi = append(cur.colLo, p.Col), append(cur.colHi, p.Col)
		}
		out = append(out, cur)
	}
	return out
}

func (r *rng) fits(s Step) bool {
	p := r.last
	if p.What == WhatEnded || s.What == WhatEnded || s.What != p.What || s.Late != p.Late || s.Blank != p.Blank {
		return false
	}
	switch r.axis {
	case 0:
		if s.Size.Rows != p.Size.Rows && s.Size.Cols != p.Size.Cols {
			return false
		}
	case 'c':
		if s.Size.Rows != p.Size.Rows {
			return false
		}
	case 'r':
		if s.Size.Cols != p.Size.Cols {
			return false
		}
	}
	for i, x := range p.Finds {
		y := s.Finds[i]
		if x.State != y.State || x.Count != y.Count || x.Stale != y.Stale || x.Row != y.Row || x.Prefix != y.Prefix {
			return false
		}
	}
	return true
}

func (r *rng) extend(s Step) {
	if r.axis == 0 {
		r.axis = 'r'
		if s.Size.Rows == r.last.Size.Rows {
			r.axis = 'c'
		}
	}
	for i, x := range r.first.Finds {
		if x.Absent() {
			continue
		}
		y := s.Finds[i]
		r.colStays[i] = r.colStays[i] && x.Col == y.Col
		r.rStays[i] = r.rStays[i] && x.Right == y.Right
		r.colLo[i], r.colHi[i] = min(r.colLo[i], y.Col), max(r.colHi[i], y.Col)
	}
	r.rowsLo, r.rowsHi = min(r.rowsLo, s.Changed), max(r.rowsHi, s.Changed)
	r.bytesLo, r.bytesHi = min(r.bytesLo, s.Bytes), max(r.bytesHi, s.Bytes)
	r.last = s
}

func spanText[T int | uint64](lo, hi T) string {
	if lo == hi {
		return fmt.Sprint(lo)
	}
	return fmt.Sprintf("%v..%v", lo, hi)
}

func (r *rng) text() string {
	var b strings.Builder
	size := spanText(r.first.Size.Cols, r.last.Size.Cols) + "x" + spanText(r.first.Size.Rows, r.last.Size.Rows)
	s := r.first
	var screen string
	switch s.What {
	case WhatChanged:
		screen = fmt.Sprintf("changed %s/%s rows, %s bytes", spanText(r.rowsLo, r.rowsHi),
			spanText(r.first.Size.Rows, r.last.Size.Rows), spanText(r.bytesLo, r.bytesHi))
	case WhatQuiet:
		screen = fmt.Sprintf("unchanged, wrote %s bytes", spanText(r.bytesLo, r.bytesHi))
	default:
		screen = s.Summary()
		if s.Late {
			screen = strings.TrimSuffix(screen, ", late")
		}
		if s.Blank {
			screen = strings.TrimSuffix(screen, ", blank")
		}
	}
	if s.Late {
		screen += ", late"
	}
	if s.Blank {
		screen += ", blank"
	}
	fmt.Fprintf(&b, "%-14s %-40s", size, screen)
	for i, p := range r.first.Finds {
		md := modeCol
		switch {
		case r.colStays[i]:
		case r.rStays[i]:
			md = modeRight
		default:
			md = modeMoves
		}
		fmt.Fprintf(&b, " %-24s", placeText(p, r.last.Finds[i], md, r.colLo[i], r.colHi[i]))
	}
	return strings.TrimRight(b.String(), " ")
}

// placeText tells where a find sat over a range: "R:C", "R:C1..C2 right=N" where its right edge stays,
// "moves R:C1..C2", "prefix "X" at …", "split …", or "absent"; then " xN" and " stale".
func placeText(first, last Place, md mode, lo, hi int) string {
	if first.Absent() {
		return "absent"
	}
	var where string
	switch md {
	case modeCol:
		where = fmt.Sprintf("%d:%d", first.Row, first.Col)
	case modeRight:
		where = fmt.Sprintf("%d:%s right=%d", first.Row, spanText(lo, hi), last.Right)
	default:
		where = fmt.Sprintf("moves %d:%s", first.Row, spanText(lo, hi))
	}
	switch first.State {
	case StatePrefix:
		where = fmt.Sprintf("prefix %q at %s", first.Prefix, where)
	case StateSplit:
		where = "split " + where
	}
	if first.Count > 1 {
		where += fmt.Sprintf(" x%d", first.Count)
	}
	if first.Stale {
		where += " stale"
	}
	return where
}
