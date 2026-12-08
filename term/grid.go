package term

import (
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// grid renders spans as a cell grid, keeping the newest lines whose estimated JSON size fits maxBytes.
func (t *Terminal) grid(spans []span, v api.ViewSpec, rect bool, maxBytes int64) (*api.Grid, bool, error) {
	g := &api.Grid{Styles: []api.Style{{}}, Colors: t.gridColors()}
	g.Reverse, _ = t.vt.Mode(vt.ModeReverseColors)
	styles := map[api.Style]int{{}: 0}
	base := t.screenBase()
	cols, _ := t.vt.Size()
	c0, c1 := 0, int(cols)-1
	if rect {
		c0 = v.Region.Col - 1
		c1 = min(int(cols), v.Region.Col+v.Region.Cols-1) - 1
	}
	var ys []int
	for _, sp := range spans {
		for y := sp.y0; y <= sp.y1; y++ {
			ys = append(ys, y)
		}
	}
	rows, err := t.readRows(ys)
	if err != nil {
		return nil, false, err
	}
	for _, y := range ys {
		r := rows[y]
		gl := api.GridLine{Row: int64(y - base + 1), Wrapped: r.wrapped && !rect, Runs: []api.GridRun{}}
		var run *api.GridRun
		for x := c0; x <= c1 && x < len(r.cells); x++ {
			c := &r.cells[x]
			if c.Wide == vt.WideSpacerTail || c.Wide == vt.WideSpacerHead {
				run = nil
				continue
			}
			st := gridStyle(c)
			if link, ok := r.links[x]; ok {
				st.Link = link
			}
			text := c.Text
			if text == "" {
				if st == (api.Style{}) {
					run = nil
					continue
				}
				text = " "
			}
			idx, ok := styles[st]
			if !ok {
				idx = len(g.Styles)
				styles[st] = idx
				g.Styles = append(g.Styles, st)
			}
			col := x - c0 + 1
			single := c.Wide == vt.WideNarrow && utf8.RuneCountInString(text) == 1
			if !single {
				cells := 1
				if c.Wide == vt.WideWide {
					cells = 2
				}
				gl.Runs = append(gl.Runs, api.GridRun{Col: col, Text: text, Cells: cells, Style: idx})
				run = nil
				continue
			}
			if run != nil && run.Style == idx {
				run.Text += text
				continue
			}
			gl.Runs = append(gl.Runs, api.GridRun{Col: col, Text: text, Style: idx})
			run = &gl.Runs[len(gl.Runs)-1]
		}
		if len(gl.Runs) == 0 && !gl.Wrapped && !rect {
			continue
		}
		g.Lines = append(g.Lines, gl)
	}
	// Keep the newest lines that fit.
	size := int64(200 + 100*len(g.Styles))
	first := len(g.Lines)
	for first > 0 {
		n := int64(30)
		for _, run := range g.Lines[first-1].Runs {
			n += int64(len(run.Text)) + 40
		}
		if size+n > maxBytes {
			break
		}
		size += n
		first--
	}
	cut := first > 0
	g.Lines = g.Lines[first:]
	return g, cut, nil
}

// gridRow is one row read for a grid.
type gridRow struct {
	cells   []vt.RenderCell
	wrapped bool
	links   map[int]string
}

// readRows reads the cells of screen rows ys. Visible rows come from the render state; history rows are read by
// scrolling the viewport over them, which leaves the render state dirty so the next settle compares every row.
func (t *Terminal) readRows(ys []int) (map[int]gridRow, error) {
	out := make(map[int]gridRow, len(ys))
	if len(ys) == 0 {
		return out, nil
	}
	base := t.screenBase()
	_, rows := t.vt.Size()
	want := map[int]bool{}
	minY := ys[0]
	for _, y := range ys {
		want[y] = true
		minY = min(minY, y)
	}
	// Updating the render state here consumes the page's dirty bits that the next settle needs.
	t.tr.full = true
	read := func(top int) error {
		if err := t.rs.Update(); err != nil {
			return err
		}
		it, err := t.rs.Rows(false)
		if err != nil {
			return err
		}
		for it.Next() {
			row := it.Row()
			y := top + row.Y
			if row.Y < 0 || !want[y] {
				continue
			}
			cells, err := it.Cells(nil)
			if err != nil {
				return err
			}
			out[y] = gridRow{cells: cells, wrapped: row.Wrapped}
		}
		return it.Err()
	}
	if minY < base {
		for top := minY; top < base; top += int(rows) {
			if err := t.vt.ScrollToRow(uint32(top)); err != nil {
				return nil, err
			}
			if err := read(top); err != nil {
				t.vt.ScrollToBottom()
				return nil, err
			}
		}
		if err := t.vt.ScrollToBottom(); err != nil {
			return nil, err
		}
	}
	if err := read(base); err != nil {
		return nil, err
	}
	for y, r := range out {
		info, err := t.vt.RowAt(vt.Point{Space: vt.SpaceScreen, Y: uint32(y)})
		if err != nil || !info.HasHyperlinks {
			continue
		}
		r.links = map[int]string{}
		for x := range r.cells {
			if c, err := t.vt.CellAt(vt.Point{Space: vt.SpaceScreen, X: uint16(x), Y: uint32(y)}); err == nil && c.Hyperlink != "" {
				r.links[x] = c.Hyperlink
			}
		}
		out[y] = r
	}
	return out, nil
}
