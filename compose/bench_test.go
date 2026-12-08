package compose

import (
	"fmt"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// benchView returns a 200x60 view as a drawn attach has it: a session pane, a bar on the bottom row, and a box.
func benchView() (*Compositor, *Canvas) {
	const cols, rows = 200, 60
	pane := NewCanvas(cols, rows-1)
	styles := []api.Style{{}, {Bold: true, Fg: api.PaletteColor(2)}, {Fg: api.RGB(200, 100, 0)}}
	for y := range rows - 1 {
		x := 0
		for i := 0; x < cols; i++ {
			x = pane.Text(x, y, fmt.Sprintf("word%d 日本 ", y*31+i), styles[i%len(styles)])
		}
	}
	pane.SetCursor(Cursor{X: 10, Y: 20, Visible: true})
	bar := NewCanvas(cols, 1)
	bar.Fill(Rect{Cols: cols, Rows: 1}, "", api.Style{Inverse: true})
	bar.Text(1, 0, "main  build  logs", api.Style{Inverse: true, Bold: true})
	box := NewCanvas(80, 20)
	box.Border(Rect{Cols: 80, Rows: 20}, BorderHeavy, api.Style{Fg: api.PaletteColor(3)})
	box.TextBlock(Rect{X: 2, Y: 1, Cols: 76, Rows: 18}, "a box over the session with some text in it", api.Style{})

	c := New(cols, rows)
	c.Focus = c.Add(&Layer{Source: pane, Rect: Rect{Cols: cols, Rows: rows - 1}})
	c.Add(&Layer{Source: bar, Rect: Rect{Y: rows - 1, Cols: cols, Rows: 1}, Own: true})
	c.Add(&Layer{Source: box, Rect: Rect{X: 60, Y: 20, Cols: 80, Rows: 20}, Own: true, Tint: api.RGB(30, 30, 40)})
	return c, pane
}

func BenchmarkCompose200x60(b *testing.B) {
	c, _ := benchView()
	for b.Loop() {
		if _, err := c.Compose(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDrawOneCellChange200x60(b *testing.B) {
	c, pane := benchView()
	s := NewScreen(c.Size())
	f, err := c.Compose()
	if err != nil {
		b.Fatal(err)
	}
	s.Draw(f)
	texts := [2]string{"x", "y"}
	i := 0
	for b.Loop() {
		i++
		pane.Set(5, 5, Cell{Text: texts[i%2]})
		f, err := c.Compose()
		if err != nil {
			b.Fatal(err)
		}
		if out := s.Draw(f); len(out) == 0 {
			b.Fatal("a changed cell wrote nothing")
		}
	}
}

func BenchmarkDrawOnly200x60(b *testing.B) {
	c, pane := benchView()
	s := NewScreen(c.Size())
	frames := [2]*Canvas{}
	for i, text := range []string{"x", "y"} {
		pane.Set(5, 5, Cell{Text: text})
		f, err := c.Compose()
		if err != nil {
			b.Fatal(err)
		}
		frames[i] = f.Clone()
	}
	i := 0
	for b.Loop() {
		i++
		if out := s.Draw(frames[i%2]); len(out) == 0 {
			b.Fatal("a changed cell wrote nothing")
		}
	}
}
