package vt

import (
	"errors"
	"slices"
	"testing"
)

func newRender(t *testing.T, term *Terminal) *RenderState {
	t.Helper()
	rs, err := term.NewRenderState()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.Close() })
	return rs
}

func countRows(t *testing.T, rs *RenderState, dirtyOnly bool) []RenderRow {
	t.Helper()
	it, err := rs.Rows(dirtyOnly)
	if err != nil {
		t.Fatal(err)
	}
	var rows []RenderRow
	for it.Next() {
		rows = append(rows, it.Row())
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRenderDirtyTracking(t *testing.T) {
	term := newTerm(t, Options{Cols: 20, Rows: 5})
	term.WriteString("\x1b[3;1H")
	rs := newRender(t, term)
	if err := rs.Update(); err != nil {
		t.Fatal(err)
	}
	if d := rs.Dirty(); d != DirtyFull {
		t.Fatalf("first update dirty %v", d)
	}
	if rows := countRows(t, rs, false); len(rows) != 5 {
		t.Fatalf("%d rows", len(rows))
	}
	rs.Clean()
	if rs.Dirty() != DirtyNone || len(countRows(t, rs, true)) != 0 {
		t.Fatal("not clean after Clean")
	}
	term.WriteString("x")
	rs.Update()
	if d := rs.Dirty(); d != DirtyPartial {
		t.Fatalf("after small write dirty %v", d)
	}
	rows := countRows(t, rs, true)
	if len(rows) != 1 || rows[0].Y != 2 || !rows[0].Dirty {
		t.Fatalf("dirty rows %+v", rows)
	}
}

func TestRenderCells(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 2})
	term.WriteString("a\x1b[1;38;2;10;20;30;44mb\x1b[0m界é")
	term.SetSelection(&Selection{Start: Point{Space: SpaceActive, X: 1}, End: Point{Space: SpaceActive, X: 2}})
	rs := newRender(t, term)
	rs.Update()
	it, err := rs.Rows(false)
	if err != nil || !it.Next() {
		t.Fatalf("rows %v %v", err, it.Err())
	}
	if r := it.Row(); !r.Selected || r.SelStart != 1 || r.SelEnd != 2 || r.ID == (RowID{}) {
		t.Fatalf("row %+v", r)
	}
	cells, err := it.Cells(nil)
	if err != nil || len(cells) != 10 {
		t.Fatalf("cells %d %v", len(cells), err)
	}
	if c := cells[0]; c.Text != "a" || c.HasFG || c.HasBG || c.Selected {
		t.Fatalf("cell a %+v", c)
	}
	b := cells[1]
	pal := rs.Colors().Palette
	if b.Text != "b" || !b.Style.Has(StyleBold) || b.FG != (RGB{10, 20, 30}) || !b.HasBG || b.BG != pal[4] || !b.Selected {
		t.Fatalf("cell b %+v", b)
	}
	if c := cells[2]; c.Text != "界" || c.Wide != WideWide || cells[3].Wide != WideSpacerTail {
		t.Fatalf("wide %+v %+v", c, cells[3])
	}
	if c := cells[4]; c.Text != "é" || c.Rune != 'e' {
		t.Fatalf("grapheme %+v", c)
	}
	rs.Update()
	if _, err := it.Cells(nil); err != ErrStale {
		t.Fatalf("stale iterator: %v", err)
	}
}

func TestRenderCursorAndColors(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 3})
	term.WriteString("\x1b]10;rgb:04/05/06\x07\x1b]11;rgb:01/02/03\x07ab\x1b[5 q")
	rs := newRender(t, term)
	rs.Update()
	c := rs.Cursor()
	if !c.InViewport || c.X != 2 || c.Y != 0 || !c.Visible || c.Style != CursorStyleBar || !c.Blinking {
		t.Fatalf("cursor %+v", c)
	}
	if col := rs.Colors(); col.Background != (RGB{1, 2, 3}) || col.Foreground != (RGB{4, 5, 6}) {
		t.Fatalf("colors %+v %+v", col.Background, col.Foreground)
	}
	if cols, rows := rs.Size(); cols != 10 || rows != 3 {
		t.Fatalf("size %dx%d", cols, rows)
	}
}

func TestRenderNewIteratorStalesOld(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 3})
	rs, err := term.NewRenderState()
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	if err := rs.Update(); err != nil {
		t.Fatal(err)
	}
	a, _ := rs.Rows(false)
	a.Next()
	b, _ := rs.Rows(false)
	if a.Next() || !errors.Is(a.Err(), ErrStale) || !b.Next() {
		t.Fatalf("old iterator: err %v", a.Err())
	}
}

func TestDirtyRowsSkipsMovedRows(t *testing.T) {
	term := newTerm(t, Options{Cols: 10, Rows: 4})
	rs, err := term.NewRenderState()
	if err != nil {
		t.Fatal(err)
	}
	term.WriteString("a\r\nb\r\nc\r\nd")
	if err := rs.Update(); err != nil {
		t.Fatal(err)
	}
	if got, _ := term.DirtyRows(nil); !slices.Equal(got, []bool{false, false, false, false}) {
		t.Fatalf("after update %v", got)
	}
	term.WriteString("\r\ne") // scroll by one; only the new bottom row and the cursor's old row are written
	got, err := term.DirtyRows(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] || got[1] || !got[3] {
		t.Fatalf("after scroll %v", got)
	}
}
