package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// rows returns the text of every row of c, a blank as a space and a wide character once for both of its cells, so
// that each string lines up with the canvas in a monospace font.
func rows(c *Canvas) []string {
	cols, n := c.Size()
	out := make([]string, n)
	for y := range n {
		var b strings.Builder
		for x := range cols {
			cell := c.At(x, y)
			switch {
			case cell.Width == Tail:
			case cell.Text == "":
				b.WriteByte(' ')
			default:
				b.WriteString(cell.Text)
			}
		}
		out[y] = b.String()
	}
	return out
}

// wantRows fails t unless c's rows are want.
func wantRows(t *testing.T, c *Canvas, want ...string) {
	t.Helper()
	got := rows(c)
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d:\n%s", len(got), len(want), strings.Join(got, "|\n"))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("row %d is %q, want %q\ngot:\n%s|", i, got[i], want[i], strings.Join(got, "|\n"))
		}
	}
}

// newTerm returns an engine of cols by rows cells, closed with the test.
func newTerm(t testing.TB, cols, rows int) *vt.Terminal {
	t.Helper()
	term, err := vt.New(vt.Options{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	return term
}

// readTerm returns what an engine shows as a canvas: its cells, links, and cursor.
func readTerm(t testing.TB, term *vt.Terminal) *Canvas {
	t.Helper()
	cols, n := term.Size()
	c := NewCanvas(int(cols), int(n))
	rs, err := term.NewRenderState()
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	if err := rs.Update(); err != nil {
		t.Fatal(err)
	}
	it, err := rs.Rows(false)
	if err != nil {
		t.Fatal(err)
	}
	for it.Next() {
		y := it.Row().Y
		if y < 0 || y >= int(n) {
			continue
		}
		cells, err := it.Cells(nil)
		if err != nil {
			t.Fatal(err)
		}
		row := c.row(y)
		for x := range min(len(cells), len(row)) {
			rc := &cells[x]
			cell := Cell{Text: rc.Text, Style: termStyle(rc)}
			if cell.Text == " " {
				cell.Text = ""
			}
			switch rc.Wide {
			case vt.WideWide:
				cell.Width = Wide
			case vt.WideSpacerTail:
				cell.Width, cell.Text = Tail, ""
			}
			if l, err := term.CellAt(vt.Point{Space: vt.SpaceActive, X: uint16(x), Y: uint32(y)}); err == nil {
				cell.Style.Link = l.Hyperlink
			}
			row[x] = cell
		}
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	cur, rc := term.Cursor(), rs.Cursor()
	shape := api.CursorBlock
	switch rc.Style {
	case vt.CursorStyleBar:
		shape = api.CursorBar
	case vt.CursorStyleUnderline:
		shape = api.CursorUnderline
	}
	c.SetCursor(Cursor{X: int(cur.X), Y: int(cur.Y), Placed: true, Visible: cur.Visible, Shape: shape, Blinking: rc.Blinking})
	return c
}

// termStyle converts an engine cell's style.
func termStyle(c *vt.RenderCell) api.Style {
	color := func(c vt.Color) api.Color {
		switch c.Kind {
		case vt.ColorPalette:
			return api.PaletteColor(c.Index)
		case vt.ColorRGB:
			return api.RGB(c.RGB.R, c.RGB.G, c.RGB.B)
		}
		return api.Color{}
	}
	s := c.Style
	st := api.Style{Fg: color(s.FG), Bg: color(s.BG), UnderlineColor: color(s.UnderlineColor),
		Bold: s.Has(vt.StyleBold), Faint: s.Has(vt.StyleFaint), Italic: s.Has(vt.StyleItalic),
		Blink: s.Has(vt.StyleBlink), Inverse: s.Has(vt.StyleInverse), Invisible: s.Has(vt.StyleInvisible),
		Strikethrough: s.Has(vt.StyleStrikethrough), Overline: s.Has(vt.StyleOverline)}
	if st.Bg.IsZero() && c.HasBG && c.Text == "" {
		st.Bg = api.RGB(c.BG.R, c.BG.G, c.BG.B)
	}
	st.Underline = map[vt.Underline]api.Underline{vt.UnderlineSingle: api.UnderlineSingle,
		vt.UnderlineDouble: api.UnderlineDouble, vt.UnderlineCurly: api.UnderlineCurly,
		vt.UnderlineDotted: api.UnderlineDotted, vt.UnderlineDashed: api.UnderlineDashed}[s.Underline()]
	return st
}
