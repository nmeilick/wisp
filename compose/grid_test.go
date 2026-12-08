package compose

import (
	"reflect"
	"testing"

	"github.com/nmeilick/wisp/api"
)

func TestGridRoundTrip(t *testing.T) {
	bold := api.Style{Bold: true, Fg: api.PaletteColor(1)}
	g := &api.Grid{
		Styles: []api.Style{{}, bold, {Bg: api.RGB(1, 2, 3)}},
		Lines: []api.GridLine{
			{Row: 0, Runs: []api.GridRun{{Col: 1, Text: "history"}}},
			{Row: 1, Runs: []api.GridRun{{Col: 1, Text: "$ ok", Style: 1}, {Col: 6, Text: "日", Cells: 2},
				{Col: 8, Text: "e\u0301", Cells: 1}, {Col: 9, Text: "  ", Style: 2}}},
			{Row: 3, Runs: []api.GridRun{{Col: 3, Text: "beyond the edge"}}},
		},
	}
	s := &api.Screen{Format: api.FormatGrid, Grid: g, Cols: 10, Rows: 3,
		Cursor: api.Cursor{Row: 3, Col: 2, Visible: true, Style: api.CursorBlock, Blinking: true}}
	c, err := FromScreen(s)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, c, "$ ok 日e\u0301  ", "          ", "  beyond t")
	if cur := c.Cursor(); cur != (Cursor{X: 1, Y: 2, Placed: true, Visible: true, Blinking: true}) {
		t.Fatalf("cursor %+v: a blinking block keeps the terminal's own shape", cur)
	}
	want := []api.GridLine{
		{Row: 1, Runs: []api.GridRun{{Col: 1, Text: "$ ok", Style: 1}, {Col: 6, Text: "日", Cells: 2},
			{Col: 8, Text: "e\u0301", Cells: 1}, {Col: 9, Text: "  ", Style: 2}}},
		{Row: 3, Runs: []api.GridRun{{Col: 3, Text: "beyond"}, {Col: 10, Text: "t"}}},
	}
	out := c.Screen()
	if !reflect.DeepEqual(out.Grid.Lines, want) || !reflect.DeepEqual(out.Grid.Styles, g.Styles) {
		t.Fatalf("grid\n%+v\n%+v, want\n%+v", out.Grid.Lines, out.Grid.Styles, want)
	}
	if out.Cursor != s.Cursor || out.Cols != 10 || out.Rows != 3 {
		t.Fatalf("screen %+v", out)
	}
}

func TestFromGridResolvesColors(t *testing.T) {
	red := api.RGB(255, 0, 0)
	g := &api.Grid{
		Styles: []api.Style{{}, {Fg: api.PaletteColor(1)}, {Fg: api.PaletteColor(1), Bold: true}, {Fg: api.PaletteColor(2)}},
		Lines: []api.GridLine{{Row: 1, Runs: []api.GridRun{{Col: 1, Text: "a", Style: 1}, {Col: 2, Text: "b", Style: 2},
			{Col: 3, Text: "c", Style: 3}, {Col: 4, Text: "d"}}}},
		Colors: api.GridColors{Bg: api.RGB(0, 0, 40), Palette: []api.PaletteEntry{{Index: 1, Color: red},
			{Index: 9, Color: api.RGB(255, 99, 99)}}},
	}
	c := FromGrid(g, 5, 1)
	bg := api.RGB(0, 0, 40)
	for x, want := range []api.Style{{Fg: red, Bg: bg}, {Fg: red, Bg: bg, Bold: true},
		{Fg: api.PaletteColor(2), Bg: bg}, {Bg: bg}, {Bg: bg}} {
		if got := c.At(x, 0).Style; got != want {
			t.Fatalf("cell %d style %+v, want %+v", x, got, want)
		}
	}
	g.Reverse = true
	c = FromGrid(g, 5, 1)
	if got := c.At(3, 0).Style; got != (api.Style{Bg: bg, Inverse: true}) {
		t.Fatalf("reverse video cell %+v", got)
	}
	if got := c.At(0, 0).Style; got != (api.Style{Bg: red, Inverse: true}) {
		t.Fatalf("reverse video colored cell %+v", got)
	}
}
