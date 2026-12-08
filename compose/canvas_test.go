package compose

import (
	"reflect"
	"testing"

	"github.com/nmeilick/wisp/api"
)

func TestTextCutsWithEllipsis(t *testing.T) {
	c := NewCanvas(8, 4)
	if end := c.Text(0, 0, "fits", api.Style{}); end != 4 {
		t.Fatalf("end %d, want 4", end)
	}
	if end := c.Text(0, 1, "too long here", api.Style{}); end != 8 {
		t.Fatalf("end %d, want 8", end)
	}
	c.TextFit(0, 2, 5, "1234日", api.Style{}) // the wide character does not fit in the last cell
	c.Text(2, 3, "a\x1b\u0301b\u200dc", api.Style{})
	wantRows(t, c, "fits    ", "too lon…", "1234…   ", "  a\uFFFD\u0301bc  ")
	if got := c.At(3, 3).Text; got != "\uFFFD\u0301" {
		t.Fatalf("mark after the replacement character: %q", got)
	}
	if w := TextWidth("a\x1b\u0301b\u200dc日"); w != 6 {
		t.Fatalf("TextWidth %d, want 6", w)
	}
}

func TestSetAndFillKeepWideCharactersWhole(t *testing.T) {
	c := NewCanvas(6, 3)
	c.Text(0, 0, "日本語", api.Style{})
	c.Set(3, 0, Cell{Text: "x"}) // over the right half of 本
	c.Set(5, 1, Cell{Text: "日", Width: Wide})
	c.Fill(Rect{X: 0, Y: 2, Cols: 5, Rows: 1}, "本", api.Style{Bold: true})
	wantRows(t, c, "日 x語", "      ", "本本  ")
	if got := c.At(4, 2); got != (Cell{Style: api.Style{Bold: true}}) {
		t.Fatalf("odd cell after wide fill %+v", got)
	}
}

func TestBorderTintAndASCII(t *testing.T) {
	c := NewCanvas(6, 4)
	c.Fill(Rect{X: 1, Y: 1, Cols: 4, Rows: 2}, "", api.Style{Bg: api.PaletteColor(1)})
	c.Border(Rect{Cols: 6, Rows: 4}, BorderRounded, api.Style{})
	c.Text(1, 1, "→ok", api.Style{})
	c.Tint(Rect{Cols: 6, Rows: 4}, api.PaletteColor(4))
	wantRows(t, c, "╭────╮", "│→ok │", "│    │", "╰────╯")
	if bg := c.At(0, 0).Style.Bg; bg != api.PaletteColor(4) {
		t.Fatalf("border tinted %v", bg)
	}
	if bg := c.At(2, 2).Style.Bg; bg != api.PaletteColor(1) {
		t.Fatalf("tint changed a set background to %v", bg)
	}
	c.ToASCII(Rect{Cols: 6, Rows: 4})
	wantRows(t, c, "+----+", "|>ok |", "|    |", "+----+")
}

func TestWrap(t *testing.T) {
	got := Wrap("the quick  brown fox\n\nabcdefghij 日本語", 6)
	want := []string{"the", "quick", "brown", "fox", "", "abcdef", "ghij", "日本語"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Wrap gave %q, want %q", got, want)
	}
	c := NewCanvas(6, 2)
	if n := c.TextBlock(Rect{Cols: 6, Rows: 2}, "one two three", api.Style{}); n != 3 {
		t.Fatalf("TextBlock gave %d lines, want 3", n)
	}
	wantRows(t, c, "one   ", "two   ")
}

func TestBorderClipsHugeRectangles(t *testing.T) {
	c := NewCanvas(4, 2)
	c.Border(Rect{X: -1, Y: 0, Cols: 1 << 40, Rows: 1 << 40}, BorderASCII, api.Style{})
	c.TextFit(0, 1, 1<<62, "ok", api.Style{})
	wantRows(t, c, "----", "ok  ")
}
