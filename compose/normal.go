package compose

import (
	"slices"
	"strconv"
)

// EnterModes is Enter without the erase, for a view on the terminal's normal screen, whose rows the caller pushes
// into the scrollback (PushUp) or erases one by one rather than wiping. Its scroll region reset moves the cursor to
// the top left corner, so it comes after PushUp, and after a 1049 that is to save the cursor.
const EnterModes = "\x1b[8l\x1b[?7l\x1b[4l\x1b[?6l\x1b[?69l\x1b[r\x1b(B\x0f\x1b[0m"

// scrollBudget is about how many bytes of lines for the scrollback one frame writes.
const scrollBudget = 1 << 20

// bottomRow moves to the first cell of the terminal's bottom row, whatever its size.
const bottomRow = "\x1b[9999;1H"

// SetNormal says whether the view draws on the terminal's normal screen from now on: on, Screen marks the rows the
// frame wraps as wrapped, so that what the terminal copies into its scrollback joins the rows the session joined and
// no others, and DrawLines writes held lines into the scrollback. known says the terminal marks no row now, as on a
// screen just erased; otherwise every row's mark is unknown and is set again where it matters.
func (s *Screen) SetNormal(on, known bool) {
	s.normal = on
	if known {
		s.setMarks(markOff)
	} else {
		s.setMarks(markUnknown)
	}
}

func (s *Screen) setMarks(m mark) {
	for i := range s.marks {
		s.marks[i] = m
	}
}

// MarkedRows returns how many rows the terminal may mark as wrapped. A terminal whose window grows wider joins each
// such row with the next, taking that many rows back from its scrollback at most.
func (s *Screen) MarkedRows() int {
	n := 0
	for _, m := range s.marks {
		if m != markOff {
			n++
		}
	}
	return n
}

// PushUp returns n line feeds, a window's worth at most, written where the terminal's cursor is: with n the window's
// rows, they push the rows down to the cursor's into the scrollback as they are, and none of the blank rows below it
// that nothing wrote yet, as when a view takes over from a shell. The next Draw writes everything.
func (s *Screen) PushUp(n int) []byte {
	if n <= 0 {
		return nil
	}
	s.out = append(s.out[:0], "\x1b[0m"...)
	for range min(n, s.rows) {
		s.out = append(s.out, '\n')
	}
	s.Invalidate()
	s.setMarks(markUnknown)
	return s.out
}

// EraseOwn returns the bytes that erase every row where the terminal shows Own cells, so that no line feed pushes
// them into its scrollback later, as before leaving the normal screen or pushing rows up; the cursor stays where it
// was. It returns nil when what the terminal shows is not known.
func (s *Screen) EraseOwn() []byte {
	if s.full {
		return nil
	}
	s.out = s.out[:0]
	for y := range s.rows {
		row := s.shown[y*s.cols : (y+1)*s.cols]
		if !slices.ContainsFunc(row, func(c Cell) bool { return c.Own }) {
			continue
		}
		if len(s.out) == 0 {
			s.out = append(s.out, "\x1b[0m"...)
		}
		s.moveTo(y, 0)
		s.out = append(s.out, "\x1b[2K"...)
		clear(row)
	}
	if len(s.out) == 0 {
		return nil
	}
	if s.termKnown {
		s.moveTo(s.term.Y, s.term.X)
	}
	return s.out
}

// WriteAgain puts the last n lines written into the scrollback, of the Keep remembered, before lines, to be written
// again: lines a terminal may have moved onto the alternate screen while its window grew there.
func (s *Screen) WriteAgain(n int, lines *Lines) {
	k := min(n, s.written.Len())
	if k <= 0 {
		return
	}
	var again Lines
	again.Max = lines.Max
	for _, line := range s.written.rows[s.written.Len()-k:] {
		again.append(line)
	}
	for _, line := range lines.rows {
		if line.gap > 0 {
			again.LeftOut(line.gap)
			continue
		}
		again.append(line)
	}
	*lines = again
}

// seamWanted reports whether row y of rows is to be marked as wrapped into the next: the frame wraps it, it holds no
// Own cell, and the two cells at the seam are plain ASCII without links, which every terminal writes in one cell.
func (s *Screen) seamWanted(rows []Cell, y int) bool {
	if !s.wraps[y] || y+1 >= s.rows || s.cols == 0 {
		return false
	}
	row := rows[y*s.cols : (y+1)*s.cols]
	if slices.ContainsFunc(row, func(c Cell) bool { return c.Own }) {
		return false
	}
	next := rows[(y+1)*s.cols : (y+2)*s.cols]
	// An own cell anywhere in the next row may be erased by EraseOwn, which would leave a joined blank row.
	return !slices.ContainsFunc(next, func(c Cell) bool { return c.Own }) && seamCells(row[s.cols-1], next[0])
}

func seamCells(last, next Cell) bool { return plainASCII(last) && plainASCII(next) }

// plainASCII reports whether a cell holds one plain ASCII character, or a blank, and no link.
func plainASCII(c Cell) bool {
	_, ascii := termText(c.Text, false)
	return ascii && c.Width == Narrow && c.Style.Link == ""
}

// seam marks row y as wrapped: its last cell is written with autowrap on, so the terminal wraps to the next row
// itself, where next goes in the first cell.
func (s *Screen) seam(p *pen, y int, last, next Cell) {
	s.moveTo(y, s.cols-1)
	if p.link != "" {
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
		p.link = ""
	}
	if !p.styleKnown || p.style != last.Style {
		s.out = appendSGR(s.out, last.Style, s.caps)
	}
	s.out = append(s.out, "\x1b[?7h"...)
	text, _ := termText(last.Text, false)
	s.out = append(s.out, text...)
	if next.Style != last.Style {
		s.out = appendSGR(s.out, next.Style, s.caps)
	}
	text, _ = termText(next.Text, false)
	s.out = append(append(s.out, text...), "\x1b[?7l"...)
	p.style, p.styleKnown = next.Style, true
	p.at, p.atKnown = Point{X: 1, Y: y + 1}, s.cols > 1
	s.shown[(y+1)*s.cols-1] = last
	s.shown[(y+1)*s.cols] = next
	s.marks[y] = markOn
}

// unmark erases row y, which the terminal may mark as wrapped, so that it is written anew without the mark.
func (s *Screen) unmark(p *pen, y int) {
	if p.link != "" {
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
		p.link = ""
	}
	s.moveTo(y, 0)
	s.out = append(s.out, "\x1b[0m\x1b[2K"...)
	p.style, p.styleKnown = Cell{}.Style, true
	p.at, p.atKnown = Point{Y: y}, true
	clear(s.shown[y*s.cols : (y+1)*s.cols])
	s.marks[y] = markOff
}

// scrollOut writes up to most of lines into the terminal's scrollback: each over one of the window's top rows, then
// as many line feeds on the bottom row push them up and out, and the rows below move up with them. It returns how
// many lines it wrote and dropped, fitting a line wider than the window makes several of it, and whether this batch
// is the frame's last: it takes the last of most, or the frame's bytes had reached the budget before it. start is
// where this frame's bytes begin.
func (s *Screen) scrollOut(p *pen, lines *Lines, most, start int) (int, bool) {
	if s.rows == 0 || s.cols == 0 {
		return 0, true
	}
	budget := s.budget
	if budget <= 0 {
		budget = scrollBudget
	}
	// Never the bottom row, where a seam would scroll; a window of one row writes its lines there, without seams.
	one := s.rows == 1
	room := max(s.rows-1, 1)
	for i := 0; i < min(lines.Len(), most, room); i++ {
		lines.fit(i, s.cols)
	}
	n := min(lines.Len(), most, room)
	if n == 0 {
		return 0, true
	}
	last := n == most || len(s.out)-start >= budget
	// When this batch is the frame's last and lines remain, its last line is not marked as wrapped: the row after
	// it would be the frame's top row until the next frame, and the scrollback would join the two.
	cut := last && n < lines.Len()
	seamed := func(y int) bool { return !one && !(cut && y == n-1) && s.lineSeam(lines, y) != nil }
	// Marks go first, then the rows, then the seams.
	for y := range n {
		if s.marks[y] != markOff && !seamed(y) {
			s.unmark(p, y)
		}
	}
	for y := range n {
		line := s.lineCells(&lines.rows[y])
		was := s.shown[y*s.cols : (y+1)*s.cols]
		// A row that shows its line already is left alone: after a resize the terminal tells of late, it may show
		// a row it took back from its scrollback there, which the line feeds then put back.
		if !s.full && slices.Equal(was, line) {
			continue
		}
		tail := len(line)
		for tail > 0 && line[tail-1] == (Cell{}) {
			tail--
		}
		for x, cell := range line[:tail] {
			if cell.Width != Tail {
				s.writeCell(p, y, x, cell)
			}
		}
		if tail < s.cols {
			s.eraseFrom(p, y, tail)
		}
		copy(was, line)
	}
	for y := range n {
		if s.marks[y] != markOn && seamed(y) {
			s.seam(p, y, s.shown[(y+1)*s.cols-1], *s.lineSeam(lines, y))
		}
	}
	if p.link != "" {
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
		p.link = ""
	}
	// On the terminal's own bottom row, which may be below the window's when it grew; the rows that scroll in take
	// the pen's background.
	s.out = append(append(s.out, "\x1b[0m"...), bottomRow...)
	for range n {
		s.out = append(s.out, '\n')
	}
	p.style, p.styleKnown, p.atKnown = Cell{}.Style, true, false
	keep := s.rows - n
	copy(s.shown, s.shown[n*s.cols:])
	clear(s.shown[keep*s.cols:])
	copy(s.marks, s.marks[n:])
	for i := keep; i < s.rows; i++ {
		s.marks[i] = markOff
	}
	if s.Keep > 0 {
		for _, line := range lines.rows[:n] {
			if line.gap == 0 {
				s.written.append(line)
			}
		}
		if extra := s.written.Len() - s.Keep; extra > 0 {
			s.written.drop(extra)
		}
	}
	lines.drop(n)
	return n, last
}

// lineCells returns the cells a line shows in a row of the window: cut at its width, or a note of rows left out.
func (s *Screen) lineCells(line *Line) []Cell {
	out := s.scratch
	clear(out)
	if line.gap > 0 {
		copy(out, gapCells(line.gap, s.cols))
		return out
	}
	copy(out, line.Cells)
	if s.noLinks() {
		for i := range out {
			out[i].Style.Link = ""
		}
	}
	repairRow(out)
	return out
}

// lineSeam returns the first cell of the row after line i when line i is to be marked as wrapped into it; nil when
// not.
func (s *Screen) lineSeam(lines *Lines, i int) *Cell {
	line := &lines.rows[i]
	if line.gap > 0 || !line.Wrapped || line.Cols != s.cols || s.cols == 0 {
		return nil
	}
	next := s.nextFirst(lines, i)
	if next == nil || !seamCells(line.last(), *next) {
		return nil
	}
	return next
}

// nextFirst returns the first cell of the row after line i: the next line, or the frame's top row once the lines run
// out; nil when unknown.
func (s *Screen) nextFirst(lines *Lines, i int) *Cell {
	if i+1 < lines.Len() {
		next := &lines.rows[i+1]
		if next.gap > 0 {
			return nil
		}
		c := next.first()
		return &c
	}
	if first := s.want[0]; !first.Own && s.topContinues {
		return &first
	}
	return nil
}

// gapNote is the text of a note that n rows were left out.
func gapNote(n uint64) string {
	if n == 1 {
		return "(1 line left out here)"
	}
	return "(" + strconv.FormatUint(n, 10) + " lines left out here)"
}
