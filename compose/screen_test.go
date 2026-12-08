package compose

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// replay draws f on s, feeds the bytes into term, and fails t unless the engine then shows what s meant to write:
// f's cells, made safe for a terminal, and f's cursor.
func replay(t *testing.T, s *Screen, term *vt.Terminal, f *Canvas) []byte {
	t.Helper()
	out := s.Draw(f)
	if out != nil && (!bytes.HasPrefix(out, []byte("\x1b[?2026h")) || !bytes.HasSuffix(out, []byte("\x1b[?2026l"))) {
		t.Fatalf("frame is not one synchronized update: %q", out)
	}
	if _, err := term.Write(out); err != nil {
		t.Fatal(err)
	}
	got := readTerm(t, term)
	cols, n := s.Size()
	for y := range n {
		for x := range cols {
			want := s.shown[y*cols+x]
			want.Own = false
			if text, _ := termText(want.Text, want.Width == Wide); want.Width != Tail && text != " " {
				want.Text = text
			}
			if g := got.At(x, y); g != want {
				t.Fatalf("cell %d,%d is %+v, want %+v\ngot:\n%s|\nframe:\n%s|", x, y, g, want,
					strings.Join(rows(got), "|\n"), strings.Join(rows(f), "|\n"))
			}
		}
	}
	cur, gc := f.Cursor(), got.Cursor()
	if cur.Visible != gc.Visible {
		t.Fatalf("cursor visible %v, want %v", gc.Visible, cur.Visible)
	}
	if cur.Placed && (gc.X != cur.X || gc.Y != cur.Y) {
		t.Fatalf("cursor at %d,%d, want %d,%d", gc.X, gc.Y, cur.X, cur.Y)
	}
	if cur.Shape != "" && (gc.Shape != cur.Shape || gc.Blinking != cur.Blinking) {
		t.Fatalf("cursor %s blinking %v, want %s blinking %v", gc.Shape, gc.Blinking, cur.Shape, cur.Blinking)
	}
	return out
}

// newScreenTerm returns a screen and an engine of the same size that has been sent Enter.
func newScreenTerm(t *testing.T, cols, rows int) (*Screen, *vt.Terminal) {
	term := newTerm(t, cols, rows)
	if _, err := term.WriteString(Enter); err != nil {
		t.Fatal(err)
	}
	return NewScreen(cols, rows), term
}

var (
	testTexts  = []string{"a", "b", "x", "#", "", "", "\u00e9", "e\u0301", "─", "∑", "█"}
	wideTexts  = []string{"日", "本", "🙂"}
	testStyles = []api.Style{
		{}, {}, {Bold: true, Fg: api.PaletteColor(1)}, {Bg: api.RGB(10, 20, 30)},
		{Underline: api.UnderlineCurly, UnderlineColor: api.RGB(200, 0, 0), Italic: true},
		{Inverse: true, Faint: true, Strikethrough: true, Overline: true},
		{Link: "https://example.test/a"}, {Fg: api.RGB(1, 2, 3), Bg: api.PaletteColor(200), Link: "https://example.test/b"},
	}
)

// randomCell returns a cell with text, width, and style chosen by rng.
func randomCell(rng *rand.Rand) Cell {
	cell := Cell{Text: testTexts[rng.IntN(len(testTexts))], Style: testStyles[rng.IntN(len(testStyles))]}
	if rng.IntN(6) == 0 {
		cell.Text, cell.Width = wideTexts[rng.IntN(len(wideTexts))], Wide
	}
	return cell
}

// mutate changes up to n cells of c, adds or removes own cells, and moves the cursor.
func mutate(rng *rand.Rand, c *Canvas, n int) {
	cols, rows := c.Size()
	for range rng.IntN(n) + 1 {
		c.Set(rng.IntN(cols), rng.IntN(rows), randomCell(rng))
	}
	if rng.IntN(4) == 0 {
		// A run of own cells, as a bar or a box's frame.
		y, x := rng.IntN(rows), rng.IntN(cols)
		own := rng.IntN(2) == 0
		for i := x; i < min(cols, x+rng.IntN(8)+1); i++ {
			c.cells[y*cols+i].Own = own
		}
	}
	if rng.IntN(3) == 0 {
		// A row erased to blanks, so its tail is erased rather than written.
		y := rng.IntN(rows)
		clear(c.cells[y*cols+rng.IntN(cols) : (y+1)*cols])
		repairRow(c.row(y))
	}
	shapes := []api.CursorStyle{"", api.CursorBar, api.CursorBlock, api.CursorUnderline}
	c.SetCursor(Cursor{X: rng.IntN(cols), Y: rng.IntN(rows), Placed: rng.IntN(5) > 0, Visible: rng.IntN(2) == 0,
		Shape: shapes[rng.IntN(len(shapes))], Blinking: rng.IntN(2) == 0})
}

func TestScreenReplayMatchesFrames(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 7))
			s, term := newScreenTerm(t, 24, 7)
			f := NewCanvas(24, 7)
			for range 150 {
				mutate(rng, f, 1+rng.IntN(3)*rng.IntN(40))
				replay(t, s, term, f)
			}
		})
	}
}

func TestScreenWritesOnlyChanges(t *testing.T) {
	s, term := newScreenTerm(t, 20, 4)
	f := NewCanvas(20, 4)
	f.Text(0, 0, "hello world", api.Style{Bold: true})
	f.Text(0, 1, "日本 wide", api.Style{})
	replay(t, s, term, f)
	if out := s.Draw(f); out != nil {
		t.Fatalf("an unchanged frame wrote %q", out)
	}
	f.Set(6, 0, Cell{Text: "W", Style: api.Style{Bold: true}})
	out := replay(t, s, term, f)
	if want := "\x1b[?2026h\x1b[1;7H\x1b[0;1mW\x1b[0m\x1b[?2026l"; string(out) != want {
		t.Fatalf("one changed cell wrote %q, want %q", out, want)
	}
}

func TestScreenCursorFollowsFrame(t *testing.T) {
	s, term := newScreenTerm(t, 10, 3)
	f := NewCanvas(10, 3)
	f.SetCursor(Cursor{X: 4, Y: 1, Visible: true, Shape: api.CursorBar})
	replay(t, s, term, f)
	f.SetCursor(Cursor{X: 2, Y: 2, Placed: true})
	out := replay(t, s, term, f)
	if want := "\x1b[?2026h\x1b[0 q\x1b[3;3H\x1b[?25l\x1b[?2026l"; string(out) != want {
		t.Fatalf("a hidden, parked cursor wrote %q, want %q", out, want)
	}
}

func TestScreenWiderCharacterDoesNotShiftRow(t *testing.T) {
	// A narrow cell holding a character the terminal draws wide: the cells after it stay in place, when written
	// together and when only the wide one changes.
	s, term := newScreenTerm(t, 8, 1)
	f := NewCanvas(8, 1)
	copy(f.cells, []Cell{{Text: "日"}, {Text: "a"}, {Text: "b"}, {Text: "c"}})
	for _, text := range []string{"日", "本"} {
		f.cells[0].Text = text
		if _, err := term.Write(s.Draw(f)); err != nil {
			t.Fatal(err)
		}
		got := readTerm(t, term)
		for x, want := range []string{"a", "b", "c"} {
			if g := got.At(x+1, 0).Text; g != want {
				t.Fatalf("after %s, cell %d is %q, want %q: %q", text, x+1, g, want, rows(got)[0])
			}
		}
	}
}

func TestScreenResizeRepaints(t *testing.T) {
	s, term := newScreenTerm(t, 20, 5)
	c := New(20, 5)
	pane := NewCanvas(40, 10)
	pane.Text(0, 0, "top left of a pane that is wider than the screen", api.Style{})
	pane.Text(0, 9, "bottom", api.Style{})
	c.Add(&Layer{Source: pane, Rect: Rect{Cols: 40, Rows: 10}})
	f, err := c.Compose()
	if err != nil {
		t.Fatal(err)
	}
	replay(t, s, term, f)
	if err := term.Resize(30, 10, 0, 0); err != nil {
		t.Fatal(err)
	}
	s.Resize(30, 10)
	c.Resize(30, 10)
	if f, err = c.Compose(); err != nil {
		t.Fatal(err)
	}
	replay(t, s, term, f)
	want := []string{"top left of a pane that is wid"}
	for range 8 {
		want = append(want, strings.Repeat(" ", 30))
	}
	wantRows(t, readTerm(t, term), append(want, "bottom"+strings.Repeat(" ", 24))...)
}

func TestScreenNeverWritesControls(t *testing.T) {
	s := NewScreen(10, 1)
	f := NewCanvas(10, 1)
	f.cells[0] = Cell{Text: "\x1b[31m"}
	f.cells[1] = Cell{Text: "x\x07y"}
	f.cells[2] = Cell{Text: "\u0301"} // a mark that would join the cell before it
	f.cells[3] = Cell{Text: "a", Style: api.Style{Link: "https://x.test/\x1b]"}}
	out := string(s.Draw(f))
	for _, bad := range []string{"\x1b[31m", "\x07", "\u0301", "x.test"} {
		if strings.Contains(out, bad) {
			t.Fatalf("output %q holds %q", out, bad)
		}
	}
	if strings.Count(out, "\uFFFD") != 2 {
		t.Fatalf("output %q does not show the cells that start unwritable as U+FFFD", out)
	}
}

func TestScreenOwnCellsWriteLastAndFlattenTheirRows(t *testing.T) {
	s, term := newScreenTerm(t, 12, 2)
	f := NewCanvas(12, 2)
	f.Text(0, 0, "שלום e\u0301", api.Style{})
	for x := 8; x < 12; x++ {
		f.cells[x] = Cell{Text: "|", Own: true}
	}
	f.Text(0, 1, "e\u0301", api.Style{})
	out := replay(t, s, term, f)
	if i, j := bytes.Index(out, []byte("|")), bytes.Index(out, []byte("e")); i < j {
		t.Fatalf("own cells written before others: %q", out)
	}
	wantRows(t, readTerm(t, term), "\uFFFD\uFFFD\uFFFD\uFFFD e  ||||", "e\u0301"+strings.Repeat(" ", 11))
}

func TestScreenCellTextNeverSpillsOrScrolls(t *testing.T) {
	// Text of more than one character and a wide base in a narrow cell: the terminal gets only what fits the cell,
	// so the row keeps its other cells and nothing in the last column scrolls.
	s, term := newScreenTerm(t, 6, 2)
	f := NewCanvas(6, 2)
	f.Text(0, 0, "top!xx", api.Style{})
	f.Text(0, 1, "xxxxxx", api.Style{})
	f.Set(1, 1, Cell{Text: "abc"})
	f.Set(2, 1, Cell{Text: "日", Width: Wide})
	f.cells[1*6+5] = Cell{Text: "ab"}
	replay(t, s, term, f)
	f.cells[1*6+5] = Cell{Text: "日\u0301"}
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	wantRows(t, readTerm(t, term), "top!xx", "xa日x\uFFFD")
	f.cells[1*6+5] = Cell{Text: "e\u0301"}
	replay(t, s, term, f)
	wantRows(t, readTerm(t, term), "top!xx", "xa日xe\u0301")
}

func TestScreenSendsWideClustersWhole(t *testing.T) {
	// Wide cells holding a skin tone, a family (a ZWJ sequence), a flag, and a heart with VS16, between narrow cells.
	clusters := []string{"\U0001F44D\U0001F3FD", "\U0001F468\u200d\U0001F469\u200d\U0001F467", "\U0001F1E9\U0001F1EA",
		"\u2764\ufe0f"}
	f := NewCanvas(13, 1)
	f.Text(0, 0, "|", api.Style{})
	for i, c := range clusters {
		f.Set(1+3*i, 0, Cell{Text: c, Width: Wide})
		f.Set(3+3*i, 0, Cell{Text: "|"})
	}
	// A terminal that joins clusters (mode 2027) shows each one whole in its two cells.
	s, term := newScreenTerm(t, 13, 1)
	if _, err := term.WriteString("\x1b[?2027h"); err != nil {
		t.Fatal(err)
	}
	replay(t, s, term, f)
	for i, c := range clusters {
		if g := readTerm(t, term).At(1+3*i, 0).Text; g != c {
			t.Fatalf("cluster %d shows as %q, want %q", i, g, c)
		}
	}
	// One that does not join them draws their parts in cells of their own; those are written over again, so every
	// cell after a cluster still shows what the frame has there.
	s, term = newScreenTerm(t, 13, 1)
	if _, err := term.Write(s.Draw(f)); err != nil {
		t.Fatal(err)
	}
	got := readTerm(t, term)
	for x := 0; x < 13; x += 3 {
		if g := got.At(x, 0).Text; g != "|" {
			t.Fatalf("cell %d is %q, want |: %q", x, g, rows(got)[0])
		}
	}
}

func TestScreenWritesSettledNarrowRunsWithoutMoves(t *testing.T) {
	// A frame of box drawing, with a row of own cells and an ambiguous character inside: the frame's characters and
	// the letters ç and ä (unlike é, which is ambiguous) follow each other without cursor moves, while the cell after
	// … is placed again.
	s, term := newScreenTerm(t, 20, 4)
	f := NewCanvas(20, 4)
	f.Border(Rect{Cols: 20, Rows: 4}, BorderRounded, api.Style{Fg: api.PaletteColor(4)})
	f.Text(1, 1, "\u00e7a\u00e4 \u2026 x", api.Style{})
	for x := range 20 {
		f.cells[2*20+x].Own = true
	}
	out := string(replay(t, s, term, f))
	for _, run := range []string{"╭" + strings.Repeat("─", 18) + "╮", "\u00e7a\u00e4 \u2026", "│\x1b[0m" + strings.Repeat(" ", 18) + "\x1b[0;38;5;4m│",
		"╰" + strings.Repeat("─", 18) + "╯"} {
		if !strings.Contains(out, run) {
			t.Fatalf("%q is not written in one run: %q", run, out)
		}
	}
	if !strings.Contains(out, "\u2026\x1b[2;7H ") {
		t.Fatalf("the cell after an ambiguous character is not placed again: %q", out)
	}
	// For a terminal that draws ambiguous characters wide, the frame goes out as ASCII, and the cell after ä, which is
	// not box drawing, is placed again.
	s, term = newScreenTerm(t, 20, 4)
	s.SetCaps(Caps{AmbiguousWide: true})
	out = string(s.Draw(f))
	if !strings.Contains(out, "+"+strings.Repeat("-", 18)+"+") || !strings.Contains(out, "\u00e4\x1b[2;5H ") {
		t.Fatalf("with AmbiguousWide: %q", out)
	}
	if _, err := term.WriteString(out); err != nil {
		t.Fatal(err)
	}
	wantRows(t, readTerm(t, term), "+"+strings.Repeat("-", 18)+"+", "|\u00e7a\u00e4 \u2026 x           |",
		"|"+strings.Repeat(" ", 18)+"|", "+"+strings.Repeat("-", 18)+"+")
}
