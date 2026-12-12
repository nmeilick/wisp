package compose

import (
	"errors"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// FromScreen returns a canvas that holds a screen taken with format grid: its visible rows and its cursor. The canvas
// takes the screen's size, up to api.MaxCols by api.MaxRows; a caller with smaller limits checks the size first. A cursor
// in the terminal's default look (a blinking block) keeps the shape of the terminal the view is drawn on.
//
// The canvas no longer depends on the screen's own colors, so that screens of sessions with different colors can share
// one frame: palette entries the program changed, and the default colors it set, become RGB, and reverse video
// (DECSCNM) becomes inverse cells.
func FromScreen(s *api.Screen) (*Canvas, error) {
	if s.Grid == nil {
		return nil, errors.New("compose: the screen has no grid (take it with format grid)")
	}
	c := FromGrid(s.Grid, s.Cols, s.Rows)
	c.SetScreenCursor(s.Cursor)
	return c, nil
}

// SetScreenCursor applies a session cursor as FromScreen does, without replacing the canvas's cells.
// A cursor outside the canvas clears the previous one.
func (c *Canvas) SetScreenCursor(cur api.Cursor) {
	if cur.Row < 1 || cur.Col < 1 || cur.Row > c.rows || cur.Col > c.cols {
		c.SetCursor(Cursor{})
		return
	}
	shape := cur.Style
	if shape == api.CursorBlock && cur.Blinking {
		shape = ""
	}
	c.SetCursor(Cursor{X: cur.Col - 1, Y: cur.Row - 1, Placed: true, Visible: cur.Visible, Shape: shape,
		Blinking: cur.Blinking})
}

// FromGrid returns a canvas of cols by rows cells that holds the visible rows of g (rows 1 to rows) and their soft
// wraps; history rows and content beyond the size are left out, except that a wrapped row 0 makes the top row
// continue it. Colors are resolved as FromScreen describes.
func FromGrid(g *api.Grid, cols, rows int) *Canvas {
	c := NewCanvas(cols, rows)
	if g == nil {
		return c
	}
	b := newBaker(g)
	styles := make([]api.Style, len(g.Styles))
	for i, st := range g.Styles {
		styles[i] = b.style(st)
	}
	def := b.style(api.Style{})
	styleOf := func(i int) api.Style {
		if i < 0 || i >= len(styles) {
			return def
		}
		return styles[i]
	}
	if def != (api.Style{}) {
		for i := range c.cells {
			c.cells[i].Style = def
		}
	}
	for _, l := range g.Lines {
		if l.Row == 0 {
			c.topContinues = l.Wrapped
		}
		if l.Row < 1 || l.Row > int64(c.rows) {
			continue
		}
		c.wraps[l.Row-1] = l.Wrapped
		row := c.row(int(l.Row - 1))
		for _, run := range l.Runs {
			st, x := styleOf(run.Style), run.Col-1
			if x < 0 || x >= c.cols {
				continue
			}
			if run.Cells > 0 {
				text := cleanGrapheme(run.Text)
				switch {
				case run.Cells == 1:
					row[x] = Cell{Text: text, Style: st}
				case run.Cells == 2 && x+1 < c.cols && text != "":
					row[x], row[x+1] = Cell{Text: text, Width: Wide, Style: st}, Cell{Width: Tail, Style: st}
				default:
					// A wide character cut at the right edge, or a run of a width no grapheme has.
					row[x] = Cell{Style: st}
				}
				continue
			}
			for _, r := range run.Text {
				if x >= c.cols {
					break
				}
				text := ""
				if r != ' ' && r != utf8.RuneError && printable(r) {
					text = string(r)
				}
				row[x] = Cell{Text: text, Style: st}
				x++
			}
		}
		repairRow(row)
	}
	return c
}

// baker resolves a screen's colors into colors that mean the same on any terminal.
type baker struct {
	palette [256]api.Color
	changed [256]bool
	fg, bg  api.Color // the default colors the program set, or zero
	reverse bool
}

func newBaker(g *api.Grid) *baker {
	b := &baker{fg: g.Colors.Fg, bg: g.Colors.Bg, reverse: g.Reverse}
	for _, p := range g.Colors.Palette {
		if p.Index >= 0 && p.Index < 256 && !p.Color.IsZero() {
			b.palette[p.Index], b.changed[p.Index] = p.Color, true
		}
	}
	return b
}

// color returns c with a changed palette entry as its value. Bold text keeps its own entry: whether bold brightens it
// is the terminal's or the renderer's choice.
func (b *baker) color(c api.Color) api.Color {
	i, ok := c.Palette()
	if !ok {
		return c
	}
	if b.changed[i] {
		return b.palette[i]
	}
	return c
}

func (b *baker) style(st api.Style) api.Style {
	out := st
	out.Fg = b.color(st.Fg)
	out.Bg = b.color(st.Bg)
	out.UnderlineColor = b.color(st.UnderlineColor)
	if out.Fg.IsZero() {
		out.Fg = b.fg
	}
	if out.Bg.IsZero() {
		out.Bg = b.bg
	}
	if b.reverse {
		// Reverse video swaps the default colors only. The terminal's own defaults have no SGR, so the cell is written
		// inverted with its colors swapped: a default foreground then shows the default background, and the other way.
		fg, back := out.Fg, out.Bg
		if st.Fg.IsZero() {
			fg = b.bg
		}
		if st.Bg.IsZero() {
			back = b.fg
		}
		out.Fg, out.Bg, out.Inverse = back, fg, !st.Inverse
	}
	return out
}

// Grid returns the canvas as an api.Grid for package render: every row, with runs of narrow single code points that
// share a style joined, and wide characters and graphemes as runs of their own. The grid carries no colors of its
// own; a render's theme supplies the defaults and the palette.
func (c *Canvas) Grid() *api.Grid {
	g := &api.Grid{Styles: []api.Style{{}}, Lines: []api.GridLine{}}
	index := map[api.Style]int{{}: 0}
	for y := range c.rows {
		gl := api.GridLine{Row: int64(y + 1), Runs: []api.GridRun{}}
		var run *api.GridRun
		for x, cell := range c.row(y) {
			if cell.Width == Tail {
				run = nil
				continue
			}
			text := cell.Text
			if text == "" {
				if cell.Style == (api.Style{}) {
					run = nil
					continue
				}
				text = " "
			}
			idx, ok := index[cell.Style]
			if !ok {
				idx = len(g.Styles)
				index[cell.Style] = idx
				g.Styles = append(g.Styles, cell.Style)
			}
			if cell.Width == Wide || utf8.RuneCountInString(text) > 1 {
				cells := 1
				if cell.Width == Wide {
					cells = 2
				}
				gl.Runs = append(gl.Runs, api.GridRun{Col: x + 1, Text: text, Cells: cells, Style: idx})
				run = nil
				continue
			}
			if run != nil && run.Style == idx {
				run.Text += text
				continue
			}
			gl.Runs = append(gl.Runs, api.GridRun{Col: x + 1, Text: text, Style: idx})
			run = &gl.Runs[len(gl.Runs)-1]
		}
		if len(gl.Runs) > 0 {
			g.Lines = append(g.Lines, gl)
		}
	}
	return g
}

// Screen returns the canvas as a screen of format grid with its size and cursor, ready for render.Screen.
func (c *Canvas) Screen() *api.Screen {
	cur := api.Cursor{Style: c.cursor.Shape, Blinking: c.cursor.Blinking}
	if cur.Style == "" {
		cur.Style, cur.Blinking = api.CursorBlock, true
	}
	if c.cursor.Placed {
		cur.Row, cur.Col, cur.Visible = c.cursor.Y+1, c.cursor.X+1, c.cursor.Visible
	}
	return &api.Screen{Format: api.FormatGrid, Grid: c.Grid(), Cols: c.cols, Rows: c.rows, Cursor: cur}
}
