package compose

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// Canvas is a grid of cells and a cursor. Painting clips to the canvas and keeps every wide character whole: a half
// whose other half is painted over becomes a blank. A Canvas is a Source.
type Canvas struct {
	cols, rows   int
	cells        []Cell
	cursor       Cursor
	wraps        []bool // the row continues on the next one (a soft wrap)
	topContinues bool   // the top row continues a row above the canvas
}

// NewCanvas returns a blank canvas of cols by rows cells, each cut to 0 to api.MaxCols and api.MaxRows.
func NewCanvas(cols, rows int) *Canvas {
	c := &Canvas{}
	c.Resize(cols, rows)
	return c
}

// Size returns the canvas's size in cells.
func (c *Canvas) Size() (cols, rows int) { return c.cols, c.rows }

// Resize gives the canvas a new size, cut to 0 to api.MaxCols and api.MaxRows, and blanks it; the cursor is reset.
func (c *Canvas) Resize(cols, rows int) {
	cols, rows = min(max(cols, 0), api.MaxCols), min(max(rows, 0), api.MaxRows)
	if cols*rows > cap(c.cells) {
		c.cells = make([]Cell, cols*rows)
	}
	if rows > cap(c.wraps) {
		c.wraps = make([]bool, rows)
	}
	c.cols, c.rows, c.cells, c.wraps = cols, rows, c.cells[:cols*rows], c.wraps[:rows]
	c.Clear()
}

// Clear blanks every cell, resets the cursor, and marks no row as wrapped.
func (c *Canvas) Clear() {
	clear(c.cells)
	clear(c.wraps)
	c.cursor = Cursor{}
	c.topContinues = false
}

// Wrapped reports whether row y continues on the next row, as a session's soft wrap does. On the terminal's normal
// screen, Screen marks such rows as wrapped, so the terminal's scrollback joins them as the session did.
func (c *Canvas) Wrapped(y int) bool { return y >= 0 && y < c.rows && c.wraps[y] }

// SetWrapped sets whether row y continues on the next row.
func (c *Canvas) SetWrapped(y int, on bool) {
	if y >= 0 && y < c.rows {
		c.wraps[y] = on
	}
}

// TopContinues reports whether the top row continues a row above the canvas, such as the last row that left a
// session's screen.
func (c *Canvas) TopContinues() bool { return c.topContinues }

// SetTopContinues sets whether the top row continues a row above the canvas.
func (c *Canvas) SetTopContinues(on bool) { c.topContinues = on }

// At returns the cell at x, y; a blank outside the canvas.
func (c *Canvas) At(x, y int) Cell {
	if x < 0 || y < 0 || x >= c.cols || y >= c.rows {
		return Cell{}
	}
	return c.cells[y*c.cols+x]
}

// Row returns row y, which the caller must not change; nil outside the canvas.
func (c *Canvas) Row(y int) []Cell {
	if y < 0 || y >= c.rows {
		return nil
	}
	return c.row(y)
}

func (c *Canvas) row(y int) []Cell { return c.cells[y*c.cols : (y+1)*c.cols] }

// Cells copies the cells of r into dst row by row (Source).
func (c *Canvas) Cells(r Rect, dst []Cell) error {
	if r.X < 0 || r.Y < 0 || r.Cols < 0 || r.Rows < 0 || r.X+r.Cols > c.cols || r.Y+r.Rows > c.rows {
		return fmt.Errorf("compose: cells %+v outside a canvas of %dx%d", r, c.cols, c.rows)
	}
	if len(dst) < r.Cols*r.Rows {
		return fmt.Errorf("compose: %d cells do not hold %dx%d", len(dst), r.Cols, r.Rows)
	}
	for i := range r.Rows {
		copy(dst[i*r.Cols:(i+1)*r.Cols], c.cells[(r.Y+i)*c.cols+r.X:])
	}
	return nil
}

// Cursor returns the canvas's cursor (Source).
func (c *Canvas) Cursor() Cursor { return c.cursor }

// SetCursor sets the canvas's cursor; a visible cursor is placed.
func (c *Canvas) SetCursor(cur Cursor) {
	cur.Placed = cur.Placed || cur.Visible
	c.cursor = cur
}

// Clone returns a copy of the canvas, such as a frame frozen as the backdrop of a box.
func (c *Canvas) Clone() *Canvas {
	return &Canvas{cols: c.cols, rows: c.rows, cells: append([]Cell(nil), c.cells...), cursor: c.cursor,
		wraps: append([]bool(nil), c.wraps...), topContinues: c.topContinues}
}

// Set puts cell at x, y. A wide cell takes the cell to its right as its tail, and becomes a blank in the last column;
// a tail on its own becomes a blank. The text is cleaned of code points a terminal may not be sent.
func (c *Canvas) Set(x, y int, cell Cell) {
	if x < 0 || y < 0 || x >= c.cols || y >= c.rows {
		return
	}
	cell.Text = cleanGrapheme(cell.Text)
	row := c.row(y)
	switch {
	case cell.Width == Wide && x+1 < c.cols && cell.Text != "":
		row[x], row[x+1] = cell, Cell{Width: Tail, Style: cell.Style, Own: cell.Own}
	case cell.Width != Narrow:
		row[x] = cell.blank()
	default:
		row[x] = cell
	}
	repairRow(row)
}

// Text paints s from x on row y up to the canvas's right edge and returns the column after it; see TextFit.
func (c *Canvas) Text(x, y int, s string, st api.Style) int { return c.TextFit(x, y, c.cols-x, s, st) }

// TextFit paints s in style st from x on row y, at most cols cells wide, and returns the column after it. Text that
// does not fit ends in "…". Each character takes its own cells: combining marks join the character before them,
// format characters and variation selectors are left out, and bytes that are not UTF-8, controls, and characters that
// would join a neighbor on a terminal show as U+FFFD.
func (c *Canvas) TextFit(x, y, cols int, s string, st api.Style) int {
	if y < 0 || y >= c.rows || x < 0 || x >= c.cols || cols <= 0 {
		return x
	}
	limit := x + min(cols, c.cols-x)
	row := c.row(y)
	defer repairRow(row)
	col, last := x, -1
	var prev rune
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		p := paintRune(r, prev)
		if p < 0 {
			if last >= 0 && combining(r) && len(row[last].Text)+n <= maxGraphemeBytes {
				row[last].Text += string(r)
			}
			continue
		}
		w := RuneWidth(p)
		if col+w > limit || col+w == limit && moreText(s[i:], p) {
			if col < limit {
				row[col] = Cell{Text: "…", Style: st}
				col++
			}
			return col
		}
		row[col] = Cell{Text: string(p), Style: st}
		if p == ' ' {
			row[col].Text = ""
		}
		if w == 2 {
			row[col].Width = Wide
			row[col+1] = Cell{Width: Tail, Style: st}
		}
		last, prev = col, p
		col += w
	}
	return col
}

// moreText reports whether s holds a character that takes a cell after prev.
func moreText(s string, prev rune) bool {
	for _, r := range s {
		if paintRune(r, prev) >= 0 {
			return true
		}
	}
	return false
}

// Fill paints every cell of r with the first character of ch (a blank when ch is empty) in style st. A wide character
// fills pairs of cells, and a blank the last one of an odd width.
func (c *Canvas) Fill(r Rect, ch string, st api.Style) {
	r = r.Intersect(Rect{Cols: c.cols, Rows: c.rows})
	text, w := "", 1
	for _, rn := range ch {
		if p := paintRune(rn, 0); p >= 0 {
			if p != ' ' {
				text = string(p)
			}
			w = RuneWidth(p)
			break
		}
	}
	for y := r.Y; y < r.Y+r.Rows; y++ {
		row := c.row(y)
		for x := r.X; x < r.X+r.Cols; x++ {
			switch {
			case w == 1:
				row[x] = Cell{Text: text, Style: st}
			case x+1 < r.X+r.Cols:
				row[x], row[x+1] = Cell{Text: text, Width: Wide, Style: st}, Cell{Width: Tail, Style: st}
				x++
			default:
				row[x] = Cell{Style: st}
			}
		}
		repairRow(row)
	}
}

// Tint gives the cells of r that have the default background the background bg.
func (c *Canvas) Tint(r Rect, bg api.Color) {
	r = r.Intersect(Rect{Cols: c.cols, Rows: c.rows})
	for y := r.Y; y < r.Y+r.Rows; y++ {
		for x, row := r.X, c.row(y); x < r.X+r.Cols; x++ {
			if row[x].Style.Bg.IsZero() {
				row[x].Style.Bg = bg
			}
		}
	}
}

// BorderStyle is the look of a border's lines.
type BorderStyle uint8

// Border styles.
const (
	BorderSingle  BorderStyle = iota // ┌─┐ │ └─┘
	BorderDouble                     // ╔═╗ ║ ╚═╝
	BorderRounded                    // ╭─╮ │ ╰─╯
	BorderHeavy                      // ┏━┓ ┃ ┗━┛
	BorderASCII                      // +-+ | +-+
	BorderDashed                     // ╭┄╮ ┆ ╰┄╯
)

// glyphs returns a border's corners and lines: top left, top right, bottom left, bottom right, across, down.
func (b BorderStyle) glyphs() [6]string {
	switch b {
	case BorderDouble:
		return [6]string{"╔", "╗", "╚", "╝", "═", "║"}
	case BorderRounded:
		return [6]string{"╭", "╮", "╰", "╯", "─", "│"}
	case BorderHeavy:
		return [6]string{"┏", "┓", "┗", "┛", "━", "┃"}
	case BorderASCII:
		return [6]string{"+", "+", "+", "+", "-", "|"}
	case BorderDashed:
		return [6]string{"╭", "╮", "╰", "╯", "┄", "┆"}
	}
	return [6]string{"┌", "┐", "└", "┘", "─", "│"}
}

// Border draws a border along the edges of r in style st, leaving its inside as it is. A rectangle less than two
// cells wide or high gets none.
func (c *Canvas) Border(r Rect, b BorderStyle, st api.Style) {
	if r.Cols < 2 || r.Rows < 2 {
		return
	}
	g := b.glyphs()
	right, bottom := r.X+r.Cols-1, r.Y+r.Rows-1
	for x := max(r.X+1, 0); x < min(right, c.cols); x++ {
		c.Set(x, r.Y, Cell{Text: g[4], Style: st})
		c.Set(x, bottom, Cell{Text: g[4], Style: st})
	}
	for y := max(r.Y+1, 0); y < min(bottom, c.rows); y++ {
		c.Set(r.X, y, Cell{Text: g[5], Style: st})
		c.Set(right, y, Cell{Text: g[5], Style: st})
	}
	c.Set(r.X, r.Y, Cell{Text: g[0], Style: st})
	c.Set(right, r.Y, Cell{Text: g[1], Style: st})
	c.Set(r.X, bottom, Cell{Text: g[2], Style: st})
	c.Set(right, bottom, Cell{Text: g[3], Style: st})
}

// TextBlock paints s wrapped to the width of r (see Wrap), one line per row from the top of r, and returns how many
// lines the wrapped text has; lines below r are left out.
func (c *Canvas) TextBlock(r Rect, s string, st api.Style) int {
	if r.Cols <= 0 {
		return 0
	}
	lines := Wrap(s, r.Cols)
	for i, line := range lines[:min(len(lines), max(r.Rows, 0))] {
		c.TextFit(r.X, r.Y+i, r.Cols, line, st)
	}
	return len(lines)
}

// Wrap breaks s into lines at most cols cells wide, as Canvas.Text measures them: at each line break of s, and between
// words where a line would grow too wide. A word wider than cols is broken where it reaches the edge. Spaces between
// words become one.
func Wrap(s string, cols int) []string {
	cols = max(cols, 1)
	var out []string
	for para := range strings.SplitSeq(s, "\n") {
		var line strings.Builder
		lw := 0
		flush := func() {
			out = append(out, line.String())
			line.Reset()
			lw = 0
		}
		words := strings.Fields(para)
		if len(words) == 0 {
			flush()
			continue
		}
		for _, word := range words {
			ww := TextWidth(word)
			switch {
			case lw > 0 && lw+1+ww <= cols:
				line.WriteByte(' ')
				line.WriteString(word)
				lw += 1 + ww
				continue
			case lw > 0:
				flush()
			}
			for ww > cols {
				head, rest := cutCells(word, cols)
				out = append(out, head)
				word, ww = rest, TextWidth(rest)
			}
			line.WriteString(word)
			lw = ww
		}
		flush()
	}
	return out
}

// cutCells splits s after the longest prefix at most cols cells wide, with at least one character in it so that a
// caller always moves on.
func cutCells(s string, cols int) (head, rest string) {
	n, end := 0, 0
	var prev rune
	for i, r := range s {
		p := paintRune(r, prev)
		if p < 0 {
			continue
		}
		w := RuneWidth(p)
		if n+w > cols && end > 0 {
			return s[:i], s[i:]
		}
		n += w
		end = i + utf8.RuneLen(r)
		prev = p
	}
	return s[:end], s[end:]
}

// Blit copies the cells of src from the rectangle from into the canvas with its top left at at, clipped to both.
// Cells take their text, width, and style; a wide character cut at an edge becomes a blank.
func (c *Canvas) Blit(src Source, from Rect, at Point) error {
	area := Rect{X: at.X, Y: at.Y, Cols: from.Cols, Rows: from.Rows}
	clipped := area.Intersect(Rect{Cols: c.cols, Rows: c.rows})
	if clipped.Empty() {
		return nil
	}
	start := Point{X: from.X + clipped.X - area.X, Y: from.Y + clipped.Y - area.Y}
	var scratch []Cell
	return c.place(src, clipped, start, &scratch, nil, 0)
}

// place copies src's cells into area, which lies within c: the source cell at from lands at the area's top left, and
// cells of the area the source does not cover become blanks. A wide character split by the area's edges, in the source
// or underneath, becomes a blank. adjust, when not nil, returns each cell as it is to be put.
func (c *Canvas) place(src Source, area Rect, from Point, scratch *[]Cell, adjust func(Cell) Cell, transparency uint8) error {
	scols, srows := src.Size()
	have := Rect{X: from.X, Y: from.Y, Cols: area.Cols, Rows: area.Rows}.Intersect(Rect{Cols: scols, Rows: srows})
	var buf []Cell
	if !have.Empty() {
		if n := have.Cols * have.Rows; cap(*scratch) < n {
			*scratch = make([]Cell, n)
		}
		buf = (*scratch)[:have.Cols*have.Rows]
		if err := src.Cells(have, buf); err != nil {
			return err
		}
	}
	end := area.X + area.Cols
	for i := range area.Rows {
		row := c.row(area.Y + i)
		if transparency == 0 && area.X > 0 && row[area.X-1].Width == Wide {
			row[area.X-1] = row[area.X-1].blank()
		}
		if transparency == 0 && end < c.cols && row[end].Width == Tail {
			row[end] = row[end].blank()
		}
		sy := from.Y + i
		for j := range area.Cols {
			var cell Cell
			if sx := from.X + j; sy >= have.Y && sy < have.Y+have.Rows && sx >= have.X && sx < have.X+have.Cols {
				cell = buf[(sy-have.Y)*have.Cols+sx-have.X]
				cell.Text, cell.Own = cleanGrapheme(cell.Text), false
				if j == 0 && cell.Width == Tail || j == area.Cols-1 && cell.Width == Wide {
					cell = cell.blank()
				}
			}
			if transparency != 0 {
				x := area.X + j
				if cell.Width == Tail {
					x--
				} // dissolve both halves of a wide glyph together
				if dissolve(x, area.Y+i) < transparency {
					continue
				}
			}
			if adjust != nil {
				cell = adjust(cell)
			}
			row[area.X+j] = cell
		}
		repairRow(row)
	}
	return nil
}

// dissolve returns an 8x8 Bayer threshold anchored to the screen. Moving a layer
// leaves the pattern still, and successive frames reveal cells without flicker.
func dissolve(x, y int) uint8 {
	var rank uint8
	for range 3 {
		rank = rank*4 + uint8(2*((x^y)&1)+(y&1))
		x, y = x>>1, y>>1
	}
	return rank*4 + 2
}

// ToASCII replaces the characters in r that are not plain ASCII with ASCII look-alikes, for a terminal that cannot
// show UTF-8: box-drawing lines become -, |, and +, arrows and pointers become <, >, ^, and v, and anything else ?.
func (c *Canvas) ToASCII(r Rect) {
	r = r.Intersect(Rect{Cols: c.cols, Rows: c.rows})
	for y := r.Y; y < r.Y+r.Rows; y++ {
		row := c.row(y)
		for x := r.X; x < r.X+r.Cols; x++ {
			cell := &row[x]
			if cell.Width == Narrow && len(cell.Text) <= 1 {
				continue
			}
			text := "?"
			switch {
			case cell.Width == Tail:
				text = ""
			case utf8.RuneCountInString(cell.Text) == 1:
				text = asciiFor(firstRune(cell.Text))
			}
			cell.Text, cell.Width = text, Narrow
		}
	}
}

// asciiFor returns the ASCII look-alike of r.
func asciiFor(r rune) string {
	switch r {
	case 0x00b7:
		return "-"
	case 0x258f:
		return "|"
	case 0x25c6:
		return "*"
	case 0x203a, 0x25b8, 0x2192:
		return ">"
	case 0x25c2, 0x2190:
		return "<"
	case 0x2191:
		return "^"
	case 0x2193:
		return "v"
	case 0x2026:
		return "~"
	}
	if r >= 0x2500 && r <= 0x257f {
		switch r {
		case 0x2500, 0x2501, 0x2504, 0x2505, 0x2508, 0x2509, 0x254c, 0x254d, 0x2550:
			return "-"
		case 0x2502, 0x2503, 0x2506, 0x2507, 0x250a, 0x250b, 0x254e, 0x254f, 0x2551:
			return "|"
		}
		return "+"
	}
	return "?"
}

// repairRow blanks any half of a wide character in row without its other half, so every row stays aligned.
func repairRow(row []Cell) {
	for x := range row {
		switch row[x].Width {
		case Wide:
			if x+1 >= len(row) || row[x+1].Width != Tail || row[x].Text == "" {
				row[x] = row[x].blank()
			}
		case Tail:
			if x == 0 || row[x-1].Width != Wide {
				row[x] = row[x].blank()
			}
		}
	}
}
