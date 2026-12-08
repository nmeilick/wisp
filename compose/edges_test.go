package compose

import (
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// rawSource hands out cells no canvas cleaned: invalid UTF-8 in a wide cell.
type rawSource struct{}

func (rawSource) Size() (int, int) { return 4, 1 }
func (rawSource) Cells(r Rect, dst []Cell) error {
	row := []Cell{{Text: "\U0001F600\xff", Width: Wide}, {Width: Tail}, {Text: "a"}, {Text: "b"}}
	copy(dst, row[r.X:r.X+r.Cols])
	return nil
}
func (rawSource) Cursor() Cursor { return Cursor{} }

func TestScreenCleansTextFromSourcesAndLines(t *testing.T) {
	c := New(4, 1)
	c.Add(&Layer{Rect: Rect{Cols: 4, Rows: 1}, Source: rawSource{}})
	f, err := c.Compose()
	if err != nil {
		t.Fatal(err)
	}
	if got := f.At(0, 0).Text; got != "\U0001F600\uFFFD" {
		t.Fatalf("composed text %q, want the bad byte as U+FFFD", got)
	}
	s, term := newScreenTerm(t, 4, 1)
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	if got := rows(readTerm(t, term))[0]; got != "\U0001F600ab" {
		t.Fatalf("terminal shows %q", got)
	}

	var lines Lines
	lines.Push([]Cell{{Text: "\U0001F600\xff", Width: Wide}, {Width: Tail}, {Text: "\xfe"}}, false, false)
	if got := lines.rows[0].Cells[2].Text; got != "\uFFFD" {
		t.Fatalf("held text %q, want U+FFFD", got)
	}
	s, term = newScreenTerm(t, 4, 2)
	s.SetNormal(true, true)
	if _, err := term.Write(s.DrawLines(NewCanvas(4, 2), &lines, 10)); err != nil {
		t.Fatal(err)
	}
}

func TestScreenKeepsAClusterAtTheRightEdge(t *testing.T) {
	// On a terminal that does not join clusters, the parts after the first would land in the last column, over it.
	s, term := newScreenTerm(t, 6, 1)
	f := NewCanvas(6, 1)
	f.Text(0, 0, "abcd", api.Style{})
	f.Set(4, 0, Cell{Text: "\U0001F468\u200d\U0001F469\u200d\U0001F467", Width: Wide})
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	if got := readTerm(t, term).At(4, 0); got.Text != "\U0001F468" || got.Width != Wide {
		t.Fatalf("cell 4 is %+v, want the cluster's first character", got)
	}
}

// normalTerm returns a screen on the normal screen of an engine of cols by rows cells.
func normalTerm(t *testing.T, cols, rows int) (*Screen, *vt.Terminal) {
	term := newTerm(t, cols, rows)
	s := NewScreen(cols, rows)
	s.SetNormal(true, true)
	return s, term
}

func unwrapped(t *testing.T, term *vt.Terminal) string {
	t.Helper()
	got, err := term.Format(vt.FormatOptions{Unwrap: true})
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func TestScrollbackSplitLineGetsNoBlanks(t *testing.T) {
	// A wrapped session row wider than the window: its last part is shorter than the window and must not be joined
	// to the next row across blanks.
	s, term := normalTerm(t, 10, 3)
	row := NewCanvas(14, 2)
	row.Text(0, 0, "0123456789abcd", api.Style{})
	row.Text(0, 1, "XYZ", api.Style{})
	var lines Lines
	lines.Push(row.Row(0), true, false)
	lines.Push(row.Row(1), false, true)
	if _, err := term.Write(s.DrawLines(NewCanvas(10, 3), &lines, 100)); err != nil {
		t.Fatal(err)
	}
	if got := unwrapped(t, term); got != "0123456789abcd\nXYZ" {
		t.Fatalf("scrollback %q", got)
	}
}

func TestScrollbackCutBatchDoesNotJoinTheFrame(t *testing.T) {
	s, term := normalTerm(t, 10, 3)
	text := NewCanvas(10, 2)
	text.Text(0, 0, "0123456789", api.Style{})
	text.Text(0, 1, "abc", api.Style{})
	var lines Lines
	lines.Push(text.Row(0), true, false)
	lines.Push(text.Row(1), false, true)
	f := NewCanvas(10, 3)
	f.Text(0, 0, "FRAME", api.Style{})
	if _, err := term.Write(s.DrawLines(f, &lines, 1)); err != nil {
		t.Fatal(err)
	}
	if got := unwrapped(t, term); strings.Contains(got, "0123456789FRAME") {
		t.Fatalf("a batch cut on a wrapped line joined the frame: %q", got)
	}
}

func TestScreenNoWrapMarkIntoARowWithOwnCells(t *testing.T) {
	s, term := normalTerm(t, 6, 3)
	f := NewCanvas(6, 3)
	f.Text(0, 0, "abcdef", api.Style{})
	f.SetWrapped(0, true)
	f.Text(0, 1, "gh", api.Style{})
	f.cells[6+3] = Cell{Text: "|", Own: true}
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	if n := s.MarkedRows(); n != 0 {
		t.Fatalf("%d rows marked wrapped above a row with an own cell", n)
	}
}

func TestLinesBoundsItsCells(t *testing.T) {
	var lines Lines
	row := NewCanvas(100, 1)
	row.Fill(Rect{Cols: 100, Rows: 1}, "x", api.Style{})
	for range 2 * DefaultMaxLineCells / 100 {
		lines.Push(row.Row(0), false, false)
	}
	if lines.held > DefaultMaxLineCells || lines.rows[0].gap == 0 {
		t.Fatalf("held %d cells, first line %+v", lines.held, lines.rows[0].gap)
	}
	lines = Lines{Max: 1000}
	for range 30 {
		lines.Push(row.Row(0), false, false)
	}
	if lines.held > 1000 {
		t.Fatalf("held %d cells over a Max of 1000", lines.held)
	}
}

func TestScrollbackCutBatchDropsAnOldWrapMark(t *testing.T) {
	// The row the cut batch ends on was marked as wrapped by an earlier frame.
	s, term := normalTerm(t, 10, 3)
	f := NewCanvas(10, 3)
	f.Text(0, 0, "klmnopqrst", api.Style{})
	f.SetWrapped(0, true)
	f.Text(0, 1, "uv", api.Style{})
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	text := NewCanvas(10, 2)
	text.Text(0, 0, "0123456789", api.Style{})
	text.Text(0, 1, "abc", api.Style{})
	var lines Lines
	lines.Push(text.Row(0), true, false)
	lines.Push(text.Row(1), false, true)
	f.Clear()
	f.Text(0, 0, "FRAME", api.Style{})
	if _, err := term.Write(s.DrawLines(f, &lines, 1)); err != nil {
		t.Fatal(err)
	}
	if got := unwrapped(t, term); strings.Contains(got, "0123456789FRAME") {
		t.Fatalf("an old wrap mark joined the frame: %q", got)
	}
}

func TestScrollbackBudgetCutDoesNotJoinTheFrame(t *testing.T) {
	s, term := normalTerm(t, 4, 3)
	s.budget = 1
	row := NewCanvas(4, 1)
	row.Text(0, 0, "xxxx", api.Style{})
	var lines Lines
	for i := range 6 {
		lines.Push(row.Row(0), true, i > 0)
	}
	f := NewCanvas(4, 3)
	f.Text(0, 0, "FRA", api.Style{})
	if _, err := term.Write(s.DrawLines(f, &lines, 100)); err != nil {
		t.Fatal(err)
	}
	if lines.Len() == 0 {
		t.Fatal("a budget of one byte wrote every line")
	}
	if got := unwrapped(t, term); strings.Contains(got, "xFRA") {
		t.Fatalf("a batch cut by the budget joined the frame: %q", got)
	}
}

func TestScrollbackSplitLineKeepsItsTrailingBlanksApart(t *testing.T) {
	// A 25-column row whose soft wrap landed after blanks Push trimmed, shown in 10 columns.
	s, term := normalTerm(t, 10, 4)
	row := NewCanvas(25, 2)
	row.Text(0, 0, "0123456789abcdefghij", api.Style{})
	row.Text(0, 1, "XYZ", api.Style{})
	var lines Lines
	lines.Push(row.Row(0), true, false)
	lines.Push(row.Row(1), false, true)
	if _, err := term.Write(s.DrawLines(NewCanvas(10, 4), &lines, 100)); err != nil {
		t.Fatal(err)
	}
	if got := unwrapped(t, term); strings.Contains(got, "jXYZ") {
		t.Fatalf("the split row joined the next across its blanks: %q", got)
	}
}
