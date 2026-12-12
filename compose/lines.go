package compose

import "github.com/nmeilick/wisp/api"

// DefaultMaxLineCells bounds the cells Lines holds when its Max is zero: about 12 MB at roughly 100 bytes a cell.
const DefaultMaxLineCells = 1 << 17

// Line is a row that left a session's screen, held until Screen writes it into the terminal's scrollback.
type Line struct {
	// Cells are the row's cells without the blanks at its end.
	Cells []Cell
	// Cols is the session's width when the row left.
	Cols int
	// Wrapped reports that the session wrapped the row into the next one.
	Wrapped bool
	// Continues reports that the row continues the one before it.
	Continues bool

	gap uint64 // not a row: this many rows were left out here
}

func (l *Line) first() Cell {
	if len(l.Cells) > 0 {
		return l.Cells[0]
	}
	return Cell{}
}

func (l *Line) last() Cell {
	if l.Cols > 0 && len(l.Cells) == l.Cols {
		return l.Cells[l.Cols-1]
	}
	return Cell{}
}

// Lines holds rows that left a session's screen, oldest first, until Screen.DrawLines writes them into the
// scrollback of a terminal whose normal screen shows a drawn view. The zero value is ready to use.
type Lines struct {
	// Max bounds the cells held; past it the oldest rows go, and a note in their place says how many. Zero means
	// DefaultMaxLineCells. A cell takes roughly 100 bytes, more with long text or links.
	Max int

	rows []Line
	held int
}

// Len returns how many lines are held, notes of rows left out included.
func (l *Lines) Len() int { return len(l.rows) }

// Push holds a row of cells: a session's row that scrolled off its screen, as wide as the session. wrapped says the
// session wrapped it into the next row, continues that it continues the row pushed before it.
func (l *Lines) Push(cells []Cell, wrapped, continues bool) {
	cols := min(len(cells), api.MaxCols)
	// Keep the width for reflow, but don't retain a full-width allocation for a short line.
	end := cols
	for end > 0 && cells[end-1] == (Cell{}) {
		end--
	}
	row := append([]Cell(nil), cells[:end]...)
	for i := range row {
		row[i].Text, row[i].Own = cleanGrapheme(row[i].Text), false
	}
	repairRow(row)
	for end > 0 && row[end-1] == (Cell{}) {
		end--
	}
	l.append(Line{Cells: row[:end:end], Cols: cols, Wrapped: wrapped, Continues: continues})
}

// Note holds a line of the view's own text in style st, such as a mark between the rows of two sessions.
func (l *Lines) Note(text string, st api.Style) {
	c := NewCanvas(min(TextWidth(text), api.MaxCols), 1)
	c.Text(0, 0, text, st)
	l.Push(c.Row(0), false, false)
}

// LeftOut says that n rows were left out here, such as rows that scrolled past before the view saw them.
func (l *Lines) LeftOut(n uint64) {
	if n == 0 {
		return
	}
	if k := len(l.rows); k > 0 && l.rows[k-1].gap > 0 {
		l.rows[k-1].gap += n
		return
	}
	l.append(Line{gap: n})
}

func (l *Lines) append(line Line) {
	// Only a row that continues the line held last joins it.
	if !line.Continues && len(l.rows) > 0 {
		l.rows[len(l.rows)-1].Wrapped = false
	}
	l.rows = append(l.rows, line)
	l.held += len(line.Cells) + 1
	if limit := l.max(); l.held > limit {
		l.trim(limit / 2)
	}
}

func (l *Lines) max() int {
	if l.Max > 0 {
		return l.Max
	}
	return DefaultMaxLineCells
}

// trim drops the oldest rows until at most keep cells are held, leaving a note in their place.
func (l *Lines) trim(keep int) {
	var gone uint64
	n := 0
	for l.held > keep && n+1 < len(l.rows) {
		r := &l.rows[n]
		gone += max(r.gap, 1)
		l.held -= len(r.Cells) + 1
		n++
	}
	if n == 0 {
		return
	}
	clear(l.rows[:n])
	l.rows = l.rows[n-1:]
	l.rows[0] = Line{gap: gone}
	l.held++
}

// fit makes line i no wider than cols: a wider one, held at an older width, becomes several lines, each wrapped into
// the next.
func (l *Lines) fit(i, cols int) {
	line := l.rows[i]
	if line.gap > 0 || cols <= 0 || len(line.Cells) <= cols {
		return
	}
	var parts []Line
	for from := 0; from < len(line.Cells); {
		to := min(from+cols, len(line.Cells))
		// A wide character whose second half would start the next part.
		if to < len(line.Cells) && to > from+1 && line.Cells[to-1].Width == Wide {
			to--
		}
		cells := append([]Cell(nil), line.Cells[from:to]...)
		repairRow(cells)
		last := to == len(line.Cells)
		width, wrapped := cols, true
		if last {
			// The last part is as wide as what is left of the row, blanks Push trimmed included, so its wrap into
			// the next row is marked only where it fills the window. What is left wider than the window would need
			// rows of blanks of its own; that part ends the line rather than join the next row across lost blanks.
			rest := max(line.Cols-from, len(cells))
			width, wrapped = min(cols, rest), line.Wrapped && rest <= cols
		}
		parts = append(parts, Line{Cells: cells, Cols: width, Wrapped: wrapped, Continues: from > 0 || line.Continues})
		from = to
	}
	l.rows = append(l.rows[:i], append(parts, l.rows[i+1:]...)...)
	l.held += len(parts) - 1
}

// drop takes away the oldest n lines.
func (l *Lines) drop(n int) {
	for _, r := range l.rows[:n] {
		l.held -= len(r.Cells) + 1
	}
	clear(l.rows[:n])
	l.rows = l.rows[n:]
	if len(l.rows) == 0 {
		l.rows = nil
	}
}

// gapCells returns the cells of a note that n rows were left out, at most cols wide.
func gapCells(n uint64, cols int) []Cell {
	c := NewCanvas(cols, 1)
	c.Text(0, 0, gapNote(n), api.Style{})
	return c.Row(0)
}
