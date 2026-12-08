package term

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/nmeilick/wisp/vt"
)

// Change tracking. After the engine parsed a write, settle compares every row the render state reports as dirty
// with what the tracker last saw of it, and stamps rows whose text or look changed with the seq that settle takes.
// Rows keep their identity (the render state's row IDs) while they scroll, so a row that moves is not a change. Rows
// that scroll into the primary screen's history keep their seqs in a bounded ring, numbered by absolute row: the
// top visible row of the primary screen has number top, history rows count down from top-1.

// rowState is what the tracker knows about one visible row.
type rowState struct {
	id        vt.RowID
	text      string // plain text: wide spacers skipped, empty cells as spaces, trailing spaces trimmed
	tail      int    // spaces after text up to the last space the program wrote, such as a prompt's ("$ ")
	look      uint64 // hash of everything visible: text, styles, widths, resolved colors
	wrapped   bool
	textSeq   uint64 // the settle that last changed the text
	changeSeq uint64 // the settle that last changed anything visible
	fresh     bool   // the row appeared at the latest settle without a predecessor
	from      int    // index of the row in the previous settle's rows, -1 for none (set by each settle)
	blank     bool   // with fresh: the row is blank in the default style
}

// histRow is what the tracker keeps of a primary history row.
type histRow struct {
	textSeq, changeSeq uint64
	enterSeq           uint64 // the settle that moved the row into the history
	wrap               wrapState
}

// wrapState is what the tracker knows of a history row's soft wrap. A row's wrap no longer changes once the row is
// in the history, so the engine is asked once; a resize, which reflows rows, forgets the history rows. What a settle
// saw on the screen is no answer: the program may rewrap or rewrite a row before it scrolls away.
type wrapState uint8

const (
	wrapUnknown wrapState = iota // not known yet: Terminal.historyWrapped asks the engine once
	wrapNo
	wrapYes
)

func wrapOf(wrapped bool) wrapState {
	if wrapped {
		return wrapYes
	}
	return wrapNo
}

type tracker struct {
	screen vt.Screen
	rows   []rowState
	// saved holds the primary screen's rows while the alternate screen shows.
	saved []rowState
	// top is the absolute number of the primary screen's top visible row.
	top int64
	// hist holds the newest history rows: hist[i] is row histFirst+i, and the ring ends at top-1.
	hist      []histRow
	histFirst int64
	histCap   int
	// sb is the number of primary history rows at the last settle, and tail follows the newest of them.
	sb   int
	tail *vt.Ref
	// truncated reports that the primary history dropped rows at its limit since it was last empty, so it lacks
	// output older than its oldest row. lostSeq bounds the change seqs of every row the history lost, to its limit
	// or to an erase: a view of the rows changed after a seq at or above it misses nothing.
	truncated bool
	lostSeq   uint64
	// lost counts history rows that went by without the tracker learning their content, since the start.
	lost uint64
	// enteredFrom and entered are the absolute rows that scrolled into the history at the latest settle, and
	// prevTop is the absolute number of the screen's top row before it.
	enteredFrom, entered int64
	prevTop              int64
	prevLen              int

	ids map[vt.RowID]int // scratch: row ID to index in the previous rows
	// dirty is scratch for the page's dirty bits of the visible rows. full makes the next settle read every row,
	// after something consumed those bits outside a settle. palette is a hash of the colors at the last settle.
	dirty   []bool
	full    bool
	palette uint64
	// blank caches the look hash of a blank row blankN cells wide.
	blankN int
	blank  uint64
}

func newTracker(histCap int) tracker {
	return tracker{histCap: histCap, ids: map[vt.RowID]int{}}
}

// histRowAt returns the ring entry for absolute row abs.
func (tr *tracker) histRowAt(abs int64) (histRow, bool) {
	i := abs - tr.histFirst
	if i < 0 || i >= int64(len(tr.hist)) {
		return histRow{}, false
	}
	return tr.hist[i], true
}

func (tr *tracker) pushHist(r histRow) {
	tr.hist = append(tr.hist, r)
	if len(tr.hist) > 2*tr.histCap {
		drop := len(tr.hist) - tr.histCap
		tr.hist = append(tr.hist[:0:0], tr.hist[drop:]...)
		tr.histFirst += int64(drop)
	}
}

// resetHist forgets the history seqs, for when history rows no longer have the numbers they had.
func (tr *tracker) resetHist() {
	tr.hist = tr.hist[:0]
	tr.histFirst = tr.top
}

// settleResult says what a settle saw.
type settleResult struct {
	text, look bool // some row's text, or anything visible, changed
	screen     bool // the active screen switched
}

// settle records what the terminal shows now; seq is the seq the changes take if there are any.
func (t *Terminal) settle(seq uint64) (settleResult, error) {
	var res settleResult
	tr := &t.tr
	// The page's own dirty bits say which rows were written; the render state marks every row dirty after a
	// scroll. They must be read before Update, which clears them.
	var err error
	if tr.dirty, err = t.vt.DirtyRows(tr.dirty); err != nil {
		return res, err
	}
	if err := t.rs.Update(); err != nil {
		return res, err
	}
	full := tr.full
	tr.full = false
	if pal := paletteHash(t.rs.Colors()); pal != tr.palette {
		// Cells drawn with palette colors look different now, though no row was written.
		tr.palette, full = pal, true
	}
	screen := t.vt.ActiveScreen()
	if screen != tr.screen {
		res.screen = true
		if screen == vt.ScreenAlternate {
			tr.saved, tr.rows = tr.rows, nil
		} else {
			tr.rows, tr.saved = tr.saved, nil
		}
		tr.screen = screen
	}
	old := tr.rows
	tr.prevLen = len(old)
	clear(tr.ids)
	var byText map[string]int // rows without identity (restored or retracked primary rows), by text
	for i, r := range old {
		if r.id == (vt.RowID{}) {
			if byText == nil {
				byText = map[string]int{}
			}
			byText[r.text] = i
			continue
		}
		tr.ids[r.id] = i
	}
	tr.enteredFrom, tr.entered = tr.top, 0
	tr.prevTop = t.screenTop()
	if screen == vt.ScreenPrimary {
		if err := t.settleHistory(seq, old, &res); err != nil {
			return res, err
		}
	}
	it, err := t.rs.Rows(false)
	if err != nil {
		return res, err
	}
	rows := make([]rowState, 0, len(old))
	written := func(y int) bool { return full || y >= len(tr.dirty) || tr.dirty[y] }
	for it.Next() {
		row := it.Row()
		if row.Y < 0 {
			continue
		}
		var prev *rowState
		from := -1
		if i, ok := tr.ids[row.ID]; ok {
			prev, from = &old[i], i
		}
		if prev != nil && (!row.Dirty || !written(row.Y)) && prev.wrapped == row.Wrapped {
			kept := *prev
			kept.fresh, kept.from = false, from
			rows = append(rows, kept)
			continue
		}
		t.cells, err = it.Cells(t.cells)
		if err != nil {
			return res, err
		}
		cur := rowState{id: row.ID, wrapped: row.Wrapped, fresh: prev == nil, from: from}
		cur.look = rowLook(t.cells)
		if prev != nil && cur.look == prev.look && cur.wrapped == prev.wrapped {
			// Moved or redrawn without change (a scroll marks every row dirty): nothing to compare.
			kept := *prev
			kept.fresh, kept.from = false, from
			rows = append(rows, kept)
			continue
		}
		cur.text, cur.tail = rowPlain(t.cells, row.Wrapped)
		if i, ok := byText[cur.text]; ok && prev == nil {
			// A row without identity matches by its text: a reflow may have moved it.
			prev, cur.fresh, cur.from = &old[i], false, i
		}
		switch {
		case prev != nil:
			cur.textSeq, cur.changeSeq = prev.textSeq, prev.changeSeq
			if cur.text != prev.text || cur.tail != prev.tail {
				cur.textSeq = seq
				res.text = true
			}
			// A row matched by text (no identity) may have a new width; only its text counts.
			lookChanged := prev.id != (vt.RowID{}) && (cur.look != prev.look || cur.wrapped != prev.wrapped)
			if lookChanged || cur.textSeq == seq {
				cur.changeSeq = seq
				res.look = true
			}
		default:
			cur.blank = cur.look == tr.blankLook(len(t.cells))
		}
		rows = append(rows, cur)
	}
	if err := it.Err(); err != nil {
		return res, err
	}
	if len(rows) != len(old) {
		res.look = true
	}
	t.resolveFresh(rows, old, seq, &res)
	if !res.look && !res.screen && positionsChanged(rows, old) {
		// Rows moved without any row changing (a scroll across blank or identical rows): the screen still looks
		// different, so the call takes a seq, though no row is stamped.
		res.look = true
	}
	tr.rows = rows
	if err := t.rs.Clean(); err != nil {
		return res, err
	}
	return res, nil
}

// positionsChanged reports whether some position of the screen shows a different row look than before.
func positionsChanged(rows, old []rowState) bool {
	if len(rows) != len(old) {
		return true
	}
	for i := range rows {
		if rows[i].look != old[i].look || rows[i].wrapped != old[i].wrapped {
			return true
		}
	}
	return false
}

// resolveFresh decides about rows that appeared without a predecessor. Ghostty gives rows new identities when it
// rotates them in place (scroll regions, the alternate screen) or recreates them (a full reset, a clear), so a new
// identity alone says nothing. A fresh row that looks exactly like a row that left the screen without scrolling into
// the history is that row, moved: it keeps its seqs. Other fresh rows with text or style are new content. A blank
// fresh row is a change only where it replaced text that went away. Old rows with text that went away and were not
// taken by a moved row are a change of the screen's text.
func (t *Terminal) resolveFresh(rows, old []rowState, seq uint64, res *settleResult) {
	tr := &t.tr
	anyFresh := false
	for i := range rows {
		anyFresh = anyFresh || rows[i].fresh
	}
	if !anyFresh {
		return
	}
	present := make(map[vt.RowID]bool, len(rows))
	for _, r := range rows {
		present[r.id] = true
	}
	// Old rows with text that left the screen in place, by look.
	gone := map[uint64][]int{}
	for j := int(tr.entered); j < len(old); j++ {
		if o := old[j]; o.id != (vt.RowID{}) && !present[o.id] && o.text != "" {
			gone[o.look] = append(gone[o.look], j)
		}
	}
	claimed := map[int]bool{}
	for i := range rows {
		r := &rows[i]
		if !r.fresh || r.blank {
			continue // a blank row says nothing about where it came from
		}
		for k, j := range gone[r.look] {
			if old[j].text == r.text && old[j].wrapped == r.wrapped {
				r.textSeq, r.changeSeq = old[j].textSeq, old[j].changeSeq
				r.from = j
				claimed[j] = true
				gone[r.look] = append(gone[r.look][:k:k], gone[r.look][k+1:]...)
				r.fresh = false
				break
			}
		}
	}
	for i := range rows {
		r := &rows[i]
		if !r.fresh {
			continue
		}
		switch {
		case r.text != "":
			r.textSeq, r.changeSeq = seq, seq
			res.text, res.look = true, true
		case !r.blank:
			r.changeSeq = seq
			res.look = true
		default:
			if j := i + int(tr.entered); j < len(old) && old[j].text != "" && !present[old[j].id] && !claimed[j] {
				r.textSeq, r.changeSeq = seq, seq
				res.text, res.look = true, true
			}
		}
	}
	for _, list := range gone {
		if len(list) > 0 {
			res.text, res.look = true, true
		}
	}
}

// settleHistory moves the rows that scrolled into the primary history since the last settle into the ring.
func (t *Terminal) settleHistory(seq uint64, old []rowState, res *settleResult) error {
	tr := &t.tr
	sb := t.vt.ScrollbackRows()
	entered := int64(0)
	switch {
	case tr.tail == nil:
		entered = int64(sb)
	case tr.tail.Valid():
		if p, ok := tr.tail.Point(vt.SpaceHistory); ok {
			entered = int64(sb) - 1 - int64(p.Y)
			if n := tr.sb - 1 - int(p.Y); n > 0 {
				tr.loseFront(n, seq)
				tr.truncated = true
			}
		}
	default:
		// The newest row of the last settle left the history: an erase, or more output than the limit holds.
		entered = int64(sb)
		tr.loseFront(tr.sb, seq)
		tr.truncated = sb > 0
		tr.lost += uint64(tr.sb)
	}
	if sb == 0 {
		tr.truncated = false
	}
	if entered < 0 {
		entered = 0
	}
	if entered > 0 {
		oldTop := tr.top
		first := int64(0)
		if entered > int64(tr.histCap) {
			first = entered - int64(tr.histCap)
		}
		// Rows that were visible at the last settle may have changed before they scrolled; read them to compare.
		known := min(entered, int64(len(old)))
		var texts []string
		if known > first {
			y := int64(sb) - entered
			var err error
			texts, err = t.historyText(int(y+first), int(known-first))
			if err != nil {
				return err
			}
		}
		if len(tr.hist) == 0 || tr.histFirst+int64(len(tr.hist)) != oldTop+first {
			tr.hist = tr.hist[:0]
			tr.histFirst = oldTop + first
		}
		for i := first; i < entered; i++ {
			var h histRow
			if i < known {
				prev := old[i]
				h = histRow{textSeq: prev.textSeq, changeSeq: prev.changeSeq}
				if texts[i-first] != prev.text {
					h.textSeq, h.changeSeq = seq, seq
					res.text, res.look = true, true
				}
			} else {
				h = histRow{textSeq: seq, changeSeq: seq}
				res.text, res.look = true, true
			}
			h.enterSeq = seq
			tr.pushHist(h)
		}
		tr.top = oldTop + entered
		tr.entered = entered
	}
	tr.sb = sb
	return t.placeTail()
}

// loseFront records that the oldest n rows of the primary history at the last settle are gone.
func (tr *tracker) loseFront(n int, seq uint64) {
	oldest := tr.top - int64(tr.sb)
	for abs := oldest; abs < oldest+int64(n); abs++ {
		h, ok := tr.histRowAt(abs)
		if !ok {
			// Older than the ring: such a row changed last before it entered the history, which was before the
			// oldest ring row entered.
			bound := seq
			if len(tr.hist) > 0 {
				bound = tr.hist[0].enterSeq
			}
			tr.lostSeq = max(tr.lostSeq, bound)
			abs = max(abs, tr.histFirst-1)
			continue
		}
		tr.lostSeq = max(tr.lostSeq, h.changeSeq)
	}
}

// placeTail follows the newest primary history row.
func (t *Terminal) placeTail() error {
	tr := &t.tr
	if tr.tail != nil {
		tr.tail.Close()
		tr.tail = nil
	}
	if tr.sb == 0 {
		return nil
	}
	ref, err := t.vt.Track(vt.Point{Space: vt.SpaceHistory, Y: uint32(tr.sb - 1)})
	if err != nil {
		return err
	}
	tr.tail = ref
	return nil
}

// historyText returns the plain text of n primary history rows from history row y, one string per row.
func (t *Terminal) historyText(y, n int) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}
	return t.rangeText(vt.SpaceHistory, y, n)
}

// rangeText returns the plain text of n rows from row y of space, one string per row.
func (t *Terminal) rangeText(space vt.Space, y, n int) ([]string, error) {
	cols, _ := t.vt.Size()
	sel := vt.Selection{Start: vt.Point{Space: space, Y: uint32(y)}, End: vt.Point{Space: space, X: cols - 1, Y: uint32(y + n - 1)}}
	out, err := t.vt.Format(vt.FormatOptions{Format: vt.FormatPlain, Selection: &sel})
	if err != nil {
		return nil, err
	}
	lines := make([]string, n)
	for i := 0; i < n && len(out) > 0; i++ {
		j := bytes.IndexByte(out, '\n')
		if j < 0 {
			lines[i] = string(out)
			break
		}
		lines[i] = string(out[:j])
		out = out[j+1:]
	}
	return lines, nil
}

// rowLook returns a hash of everything visible in a row: text, styles, widths, resolved colors.
func rowLook(cells []vt.RenderCell) uint64 {
	h := fnvOffset
	for i := range cells {
		h = hashCell(h, &cells[i])
	}
	return h
}

// rowPlain returns a row's plain text: wide spacers skipped, empty cells as spaces, trailing spaces trimmed. A
// soft-wrapped row keeps its trailing spaces, which belong to the middle of its logical line. tail counts the trimmed
// spaces up to the last one the program wrote (an empty cell is no written space), so a prompt's "$ " can be matched.
func rowPlain(cells []vt.RenderCell, wrapped bool) (text string, tail int) {
	var b strings.Builder
	spaces := 0
	for i := range cells {
		c := &cells[i]
		if c.Wide == vt.WideSpacerTail || c.Wide == vt.WideSpacerHead {
			continue
		}
		if c.Text == "" || c.Text == " " {
			spaces++
			if c.Text == " " {
				tail = spaces
			}
			continue
		}
		for ; spaces > 0; spaces-- {
			b.WriteByte(' ')
		}
		tail = 0
		b.WriteString(c.Text)
	}
	if wrapped {
		for ; spaces > 0; spaces-- {
			b.WriteByte(' ')
		}
		tail = 0
	}
	return b.String(), tail
}

// rowText returns a row's plain text, its written trailing spaces (see rowPlain), and look hash.
func rowText(cells []vt.RenderCell, wrapped bool) (string, int, uint64) {
	text, tail := rowPlain(cells, wrapped)
	return text, tail, rowLook(cells)
}

// blankLook is the look hash of a blank row of n default cells.
func (tr *tracker) blankLook(n int) uint64 {
	if tr.blankN == n {
		return tr.blank
	}
	h := fnvOffset
	var c vt.RenderCell
	for range n {
		h = hashCell(h, &c)
	}
	tr.blankN, tr.blank = n, h
	return h
}

const (
	fnvOffset uint64 = 14695981039346656037
	fnvPrime  uint64 = 1099511628211
)

func mix(h, w uint64) uint64 {
	h = (h ^ w) * fnvPrime
	return h ^ h>>29
}

func packColor(c vt.Color) uint64 {
	return uint64(c.Kind)<<32 | uint64(c.Index)<<24 | uint64(c.RGB.R)<<16 | uint64(c.RGB.G)<<8 | uint64(c.RGB.B)
}

func hashCell(h uint64, c *vt.RenderCell) uint64 {
	if len(c.Text) > utf8.RuneLen(c.Rune) {
		for i := 0; i < len(c.Text); i++ {
			h = mix(h, uint64(c.Text[i]))
		}
	}
	h = mix(h, uint64(c.Rune)<<8|uint64(c.Wide))
	h = mix(h, packColor(c.Style.FG)<<24^packColor(c.Style.BG))
	h = mix(h, packColor(c.Style.UnderlineColor)<<16|uint64(c.Style.Flags))
	if c.HasBG {
		h = mix(h, 1<<24|uint64(c.BG.R)<<16|uint64(c.BG.G)<<8|uint64(c.BG.B))
	}
	return h
}

// paletteHash hashes the colors cells are resolved against.
func paletteHash(c vt.RenderColors) uint64 {
	h := fnvOffset
	for _, rgb := range c.Palette {
		h = mix(h, uint64(rgb.R)<<16|uint64(rgb.G)<<8|uint64(rgb.B))
	}
	h = mix(h, uint64(c.Foreground.R)<<16|uint64(c.Foreground.G)<<8|uint64(c.Foreground.B))
	return mix(h, uint64(c.Background.R)<<16|uint64(c.Background.G)<<8|uint64(c.Background.B))
}

// rowMoves returns, for the latest settle, where each previously visible row went: old absolute row to new absolute
// row, for rows whose number changed (rows rotated in place, as scroll regions and the alternate screen do), and the
// old absolute rows of rows that left the screen in place. Rows that scrolled into the history keep their numbers.
func (t *Terminal) rowMoves(oldLen int) (moved map[int64]int64, vanished []int64) {
	tr := &t.tr
	top := t.screenTop()
	seen := make([]bool, oldLen)
	for i, r := range tr.rows {
		if r.from < 0 || r.from >= oldLen {
			continue
		}
		seen[r.from] = true
		if o, n := tr.prevTop+int64(r.from), top+int64(i); o != n {
			if moved == nil {
				moved = map[int64]int64{}
			}
			moved[o] = n
		}
	}
	for j := int(tr.entered); j < oldLen; j++ {
		if !seen[j] {
			vanished = append(vanished, tr.prevTop+int64(j))
		}
	}
	return moved, vanished
}
