package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// filled returns a canvas of cols by rows cells, each row the text of its own line of rows (repeated as needed).
func filled(cols, rows int, lines ...string) *Canvas {
	c := NewCanvas(cols, rows)
	for y := range rows {
		c.Text(0, y, lines[y%len(lines)], api.Style{})
	}
	return c
}

func compose(t *testing.T, c *Compositor) *Canvas {
	t.Helper()
	f, err := c.Compose()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestComposeStacksLayersByZ(t *testing.T) {
	c := New(10, 4)
	c.Add(&Layer{Source: filled(10, 4, "aaaaaaaaaa"), Rect: Rect{Cols: 10, Rows: 4}})
	top := c.Add(&Layer{Source: filled(3, 3, "CCC"), Rect: Rect{X: 4, Y: 1, Cols: 3, Rows: 3}, Z: 1})
	c.Add(&Layer{Source: filled(4, 2, "BBBB"), Rect: Rect{X: 2, Y: 1, Cols: 4, Rows: 2}})
	wantRows(t, compose(t, c), "aaaaaaaaaa", "aaBBCCCaaa", "aaBBCCCaaa", "aaaaCCCaaa")
	top.Z = 0 // equal Z: the layer added later is on top
	wantRows(t, compose(t, c), "aaaaaaaaaa", "aaBBBBCaaa", "aaBBBBCaaa", "aaaaCCCaaa")
	c.Add(top) // adding again raises it
	wantRows(t, compose(t, c), "aaaaaaaaaa", "aaBBCCCaaa", "aaBBCCCaaa", "aaaaCCCaaa")
	top.Hidden = true
	wantRows(t, compose(t, c), "aaaaaaaaaa", "aaBBBBaaaa", "aaBBBBaaaa", "aaaaaaaaaa")
}

func TestComposeClipsScrollsAndBlanks(t *testing.T) {
	c := New(8, 3)
	// Hanging off the left and bottom edges.
	c.Add(&Layer{Source: filled(10, 2, "0123456789"), Rect: Rect{X: -2, Y: 2, Cols: 10, Rows: 2}})
	// A tall source scrolled to its row 5 and column 1, in a layer larger than what is left of the source.
	tall := NewCanvas(4, 6)
	for y := range 6 {
		tall.Text(0, y, strings.Repeat(string(rune('A'+y)), 4), api.Style{})
	}
	c.Add(&Layer{Source: tall, Rect: Rect{X: 3, Y: 0, Cols: 4, Rows: 2}, Offset: Point{X: 1, Y: 5}})
	wantRows(t, compose(t, c), "   FFF  ", "        ", "23456789")
}

func TestComposeBlanksWideCharactersCutAtEdges(t *testing.T) {
	c := New(10, 2)
	c.Add(&Layer{Source: filled(10, 2, "日本語日本"), Rect: Rect{Cols: 10, Rows: 2}})
	// Covers the right half of 本 at columns 2-3 and the left half of 日 at columns 6-7.
	c.Add(&Layer{Source: filled(4, 1, "xxxx"), Rect: Rect{X: 3, Y: 0, Cols: 4, Rows: 1}})
	// A source of wide characters cut on both sides: by the offset on the left, by the layer's width on the right.
	c.Add(&Layer{Source: filled(8, 1, "語日本語"), Rect: Rect{X: 2, Y: 1, Cols: 6, Rows: 1}, Offset: Point{X: 1}})
	f := compose(t, c)
	wantRows(t, f, "日 xxxx 本", "日 日本 本")
	for y := range 2 {
		for x := range 10 {
			if cell := f.At(x, y); cell.Width == Tail && f.At(x-1, y).Width != Wide {
				t.Fatalf("a lone wide tail at %d,%d", x, y)
			}
		}
	}
}

func TestComposeCursorBelongsToFocusedLayer(t *testing.T) {
	c := New(10, 5)
	pane := NewCanvas(20, 20)
	pane.SetCursor(Cursor{X: 6, Y: 7, Visible: true, Shape: api.CursorBar})
	l := c.Add(&Layer{Source: pane, Rect: Rect{X: 1, Y: 1, Cols: 8, Rows: 3}, Offset: Point{X: 2, Y: 6}})
	if cur := compose(t, c).Cursor(); cur.Placed {
		t.Fatalf("cursor %+v without a focused layer", cur)
	}
	c.Focus = l
	if cur := compose(t, c).Cursor(); cur != (Cursor{X: 5, Y: 2, Placed: true, Visible: true, Shape: api.CursorBar}) {
		t.Fatalf("cursor %+v, want at 5,2 visible", cur)
	}
	box := c.Add(&Layer{Source: NewCanvas(2, 2), Rect: Rect{X: 4, Y: 2, Cols: 2, Rows: 2}, Own: true})
	if cur := compose(t, c).Cursor(); !cur.Placed || cur.Visible {
		t.Fatalf("cursor %+v under a box, want parked and hidden", cur)
	}
	c.Remove(box)
	l.Offset.Y = 0 // the cursor row scrolled out of the layer
	if cur := compose(t, c).Cursor(); cur.Placed {
		t.Fatalf("cursor %+v outside the layer", cur)
	}
}

func TestComposeFadesTintsAndMarksOwnLayers(t *testing.T) {
	c := New(4, 1)
	src := NewCanvas(4, 1)
	src.Text(0, 0, "ab", api.Style{Fg: api.PaletteColor(2), Link: "https://x.test"})
	backdrop := c.Add(&Layer{Source: src, Rect: Rect{Cols: 4, Rows: 1}, Faded: true})
	c.Add(&Layer{Source: filled(1, 1, "o"), Rect: Rect{X: 3, Cols: 1, Rows: 1}, Own: true, Tint: api.PaletteColor(4)})
	f := compose(t, c)
	if got := f.At(0, 0); got != (Cell{Text: "a", Style: api.Style{Faint: true}}) {
		t.Fatalf("faded cell %+v", got)
	}
	if got := f.At(3, 0); got != (Cell{Text: "o", Style: api.Style{Bg: api.PaletteColor(4)}, Own: true}) {
		t.Fatalf("tinted own cell %+v", got)
	}
	c.Dim = api.RGB(9, 9, 9)
	if got := compose(t, c).At(1, 0).Style; got != (api.Style{Fg: c.Dim}) {
		t.Fatalf("faded style with a dim color %+v", got)
	}
	frozen := compose(t, c).Clone()
	src.Text(0, 0, "zz", api.Style{})
	backdrop.Source = frozen
	if got := compose(t, c).At(0, 0).Text; got != "a" {
		t.Fatalf("frozen backdrop shows %q after its source changed", got)
	}
}

func TestHitTestAndPointerRouting(t *testing.T) {
	c := New(20, 10)
	pane := c.Add(&Layer{Source: NewCanvas(40, 40), Rect: Rect{Cols: 20, Rows: 10}, Offset: Point{Y: 30}})
	menu := c.Add(&Layer{Source: NewCanvas(5, 3), Rect: Rect{X: 10, Y: 2, Cols: 5, Rows: 3}, Own: true})
	if h, ok := c.HitTest(11, 3); !ok || h != (Hit{Layer: menu, X: 1, Y: 1}) {
		t.Fatalf("hit %+v %v, want the menu at 1,1", h, ok)
	}
	if h, ok := c.HitTest(2, 3); !ok || h != (Hit{Layer: pane, X: 2, Y: 33}) {
		t.Fatalf("hit %+v %v, want the pane at 2,33", h, ok)
	}
	if _, ok := c.HitTest(20, 3); ok {
		t.Fatal("hit outside the screen")
	}

	var p Pointer
	onlyMenu := func(l *Layer) bool { return l == menu }
	if h, ok := p.Route(c, PointerEvent{Action: Press, X: 12, Y: 3}, onlyMenu); !ok || h.Layer != menu {
		t.Fatalf("press %+v %v, want the menu", h, ok)
	}
	// The drag leaves the menu and is clamped to its edge; the release goes to it too.
	if h, ok := p.Route(c, PointerEvent{Action: Drag, X: 1, Y: 9}, onlyMenu); !ok || h != (Hit{Layer: menu, X: 0, Y: 2}) {
		t.Fatalf("drag %+v %v, want the menu at 0,2", h, ok)
	}
	if h, ok := p.Route(c, PointerEvent{Action: Release, X: 1, Y: 9}, onlyMenu); !ok || h.Layer != menu {
		t.Fatalf("release %+v %v, want the menu", h, ok)
	}
	// A press over a layer that takes no reports goes nowhere, and so does its drag over one that does.
	if _, ok := p.Route(c, PointerEvent{Action: Press, X: 1, Y: 1}, onlyMenu); ok {
		t.Fatal("press over the pane went somewhere")
	}
	if _, ok := p.Route(c, PointerEvent{Action: Drag, X: 11, Y: 3}, onlyMenu); ok {
		t.Fatal("drag of a press that went nowhere went somewhere")
	}
	p.Route(c, PointerEvent{Action: Release, Button: -1}, onlyMenu)
	if h, ok := p.Route(c, PointerEvent{Action: Wheel, X: 11, Y: 3}, onlyMenu); !ok || h.Layer != menu {
		t.Fatalf("wheel %+v %v, want the menu", h, ok)
	}
}

func TestComposeDissolve(t *testing.T) {
	c := New(8, 8)
	base := filled(8, 8, "abcdefgh")
	base.SetCursor(Cursor{X: 1, Y: 1, Visible: true})
	c.Focus = c.Add(&Layer{Source: base, Rect: Rect{Cols: 8, Rows: 8}})
	top := c.Add(&Layer{Source: filled(8, 8, "XXXXXXXX"), Rect: Rect{Cols: 8, Rows: 8}, Own: true})
	for _, tt := range []struct {
		transparency uint8
		want         int
	}{{0, 64}, {128, 32}, {255, 0}} {
		top.Transparency = tt.transparency
		f := compose(t, c)
		painted := 0
		for y := range 8 {
			for x, cell := range f.Row(y) {
				if cell.Own && cell.Text == "X" {
					painted++
				} else if cell != base.Row(y)[x] {
					t.Fatalf("bad cell %+v", cell)
				}
			}
		}
		hit, ok := c.HitTest(1, 1)
		if painted != tt.want || !ok || (hit.Layer == top) != (tt.want > 0) || f.Cursor().Visible != (tt.want == 0) {
			t.Fatalf("transparency %d: painted %d, hit top %t, cursor %+v", tt.transparency, painted, hit.Layer == top, f.Cursor())
		}
	}
	top.Source = filled(8, 8, "界界界界")
	top.Transparency = 128
	for y := range 8 {
		row := compose(t, c).Row(y)
		for x := 0; x < 8; x += 2 {
			if row[x].Own != row[x+1].Own || row[x].Own && (row[x].Text != "界" || row[x+1].Width != Tail) {
				t.Fatal("split a glyph")
			}
		}
	}
}
