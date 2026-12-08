package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// FuzzFromScreen builds canvases from screens a server sent and draws them.
func FuzzFromScreen(f *testing.F) {
	f.Add([]byte(`{"cols":4,"rows":2,"cursor":{"row":1,"col":2,"visible":true},"grid":{"styles":[{},{"fg":"#ff0000","bold":true}],` +
		`"lines":[{"row":0,"wrapped":true,"runs":[{"col":1,"text":"h"}]},{"row":1,"runs":[{"col":1,"text":"ab"},{"col":3,"text":"世","cells":2,"style":1}]},` +
		`{"row":2,"runs":[{"col":-3,"text":"éx","style":9}]}],"colors":{"fg":"#ffffff","bg":"1","palette":[{"index":1,"color":"#000000"}]},"reverse":true}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var s api.Screen
		if api.DecodeLenient(data, &s) != nil {
			return
		}
		s.Cols, s.Rows = min(max(s.Cols, 0), 300), min(max(s.Rows, 0), 100)
		c, err := FromScreen(&s)
		if err != nil {
			return
		}
		cols, rows := c.Size()
		NewScreen(cols, rows).Draw(c)
		back := FromGrid(c.Grid(), cols, rows)
		if bc, br := back.Size(); bc != cols || br != rows {
			t.Fatalf("grid round trip is %dx%d, want %dx%d", bc, br, cols, rows)
		}
	})
}

// FuzzCanvasText writes text into a canvas in every way a view does and draws it.
func FuzzCanvasText(f *testing.F) {
	f.Add(uint8(10), uint8(3), int8(2), int8(1), "héllo 世界 é \x1b[31m\t\r\n👍🏽 \u200d")
	f.Fuzz(func(t *testing.T, cols, rows uint8, x, y int8, s string) {
		c := NewCanvas(int(cols), int(rows))
		st := api.Style{Bold: true}
		c.Text(int(x), int(y), s, st)
		c.TextFit(int(x), int(y)+1, int(cols)/2, s, st)
		c.TextBlock(Rect{X: int(x), Y: int(y), Cols: int(cols), Rows: int(rows)}, s, st)
		for _, line := range Wrap(s, int(cols)) {
			if w := TextWidth(line); cols > 1 && w > int(cols) {
				t.Fatalf("wrapped line %q is %d cells wide, more than %d", line, w, cols)
			}
		}
		c.Fill(Rect{X: int(x), Y: int(y), Cols: 3, Rows: 2}, s, st)
		c.Border(Rect{X: 0, Y: 0, Cols: int(cols), Rows: int(rows)}, BorderSingle, st)
		c.ToASCII(Rect{X: 0, Y: 0, Cols: int(cols), Rows: int(rows)})
		NewScreen(int(cols), int(rows)).Draw(c)
	})
}

// FuzzLines holds rows of arbitrary cells and writes them above a drawn view.
func FuzzLines(f *testing.F) {
	f.Add("ab\x00世\x00\x00é\x00\x1b]8;;x\x07", uint8(6), uint8(4), uint16(40))
	f.Fuzz(func(t *testing.T, text string, cols, rows uint8, max uint16) {
		l := &Lines{Max: int(max)}
		for i, row := range strings.Split(text, "\n") {
			var cells []Cell
			for j, part := range strings.Split(row, "\x00") {
				cells = append(cells, Cell{Text: part, Width: Width(j % 3)})
			}
			l.Push(cells, i%2 == 0, i%3 == 0)
			if i%4 == 0 {
				l.Note(row, api.Style{})
			}
			if i%5 == 0 {
				l.LeftOut(uint64(i))
			}
		}
		NewScreen(int(cols), int(rows)).DrawLines(NewCanvas(int(cols), int(rows)), l, int(rows))
	})
}
