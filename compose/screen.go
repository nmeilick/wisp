package compose

import (
	"slices"
	"strconv"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"

	"github.com/nmeilick/wisp/api"
)

// Enter is written once when a view takes over a terminal: right-to-left reordering and autowrap off, so every cell
// lands where it is placed and the bottom-right cell does not scroll the screen; insert mode, origin mode, margins, the
// scroll region, and the character set reset from whatever ran before; then the screen is erased. The erase comes
// after reordering is off, since some terminals apply that only to the cursor's row and to rows erased later.
// Switching to the alternate screen and turning on mouse reports are the caller's choice.
const Enter = EnterModes + "\x1b[2J"

// Leave is written once when a view gives a terminal back: plain SGR, no link, the terminal's own cursor shape, a
// visible cursor, and autowrap and right-to-left reordering on again.
const Leave = "\x1b[0m\x1b]8;;\x1b\\\x1b[0 q\x1b[?25h\x1b[?7h\x1b[8h"

// MaxLinkBytes is the longest hyperlink target Screen writes; longer ones, and ones with bytes other than printable
// ASCII, are left out.
const MaxLinkBytes = 2000

// Screen remembers what a real terminal shows and turns each new frame into the bytes that bring the terminal there.
//
// It writes only cursor moves, SGR, printable text, OSC 8 links to printable ASCII targets, erase to the end of a row,
// cursor visibility and shape, and the synchronized update (mode 2026) around each frame. The cursor is placed again
// after every cell whose width terminals might measure differently, and the cell after a narrow one of those is
// written again, so such a character cannot shift what follows it; only plain ASCII and single code points that
// Screen takes as one cell wide (see settledNarrow) are followed by the next cell without a cursor move. That takes
// box drawing and block elements as narrow, as nearly all terminals draw them; one set to draw ambiguous characters
// wide draws them two cells wide, so the rest of such a row shifts right until the next full redraw, unless
// Caps.AmbiguousWide is set (see there). A wide cell sends its whole grapheme cluster, and the columns its parts
// would take on a terminal that does not join them are written again after it; a narrow cell sends its first
// character with the zero-width code points after it. Text that a terminal would join with a neighbor, or that may
// not be written, shows as U+FFFD. Cells marked Own are written after all others, and on their rows other cells show
// one code point each, with right-to-left characters as U+FFFD, so that no reordering or clustering by the terminal
// moves anything over them.
//
// Screen assumes the view owns the whole window of the terminal after Enter. On the alternate screen that is all;
// on the normal screen (SetNormal), whose rows the terminal copies into its scrollback, Screen also writes the rows
// that left a session's screen into that scrollback (DrawLines) and marks rows as wrapped where the session wrapped
// them, so the scrollback reads as the session's own output.
type Screen struct {
	// NoLinks leaves hyperlinks out of what is written.
	NoLinks bool
	// Keep is how many of the lines last written into the scrollback Screen remembers, to write them again with
	// WriteAgain where the terminal may have lost them.
	Keep int

	caps         Caps // what the terminal shows; every style written is brought down to it
	cols, rows   int
	want, shown  []Cell
	redo         []bool
	cursor       Cursor // what the terminal shows
	full         bool   // the next Draw writes every cell and the cursor's state
	term         Point  // where the terminal's cursor is after the last Draw
	termKnown    bool
	out          []byte
	budget       int    // bytes of held lines one frame writes; zero means scrollBudget
	normal       bool   // drawing on the normal screen, marking wrapped rows
	wraps        []bool // the frame's rows that are to wrap into the next
	marks        []mark // what the terminal marks of each row's wrap
	topContinues bool   // the frame's top row continues the last line written
	written      Lines  // the last lines written into the scrollback, up to Keep
	scratch      []Cell
}

// mark is what a terminal has marked of a row's wrap into the next.
type mark uint8

const (
	markOff mark = iota
	markOn
	markUnknown
)

// NewScreen returns a screen for a terminal of cols by rows cells; the first Draw writes everything.
func NewScreen(cols, rows int) *Screen {
	s := &Screen{}
	s.Resize(cols, rows)
	return s
}

// Size returns the terminal size the screen draws for.
func (s *Screen) Size() (cols, rows int) { return s.cols, s.rows }

// Resize sets the terminal's new size; the next Draw writes everything.
func (s *Screen) Resize(cols, rows int) {
	cols, rows = min(max(cols, 0), api.MaxCols), min(max(rows, 0), api.MaxRows)
	n := cols * rows
	s.cols, s.rows = cols, rows
	s.want, s.shown, s.redo = make([]Cell, n), make([]Cell, n), make([]bool, n)
	s.wraps, s.scratch = make([]bool, rows), make([]Cell, cols)
	// The terminal rewrapped its rows as it saw fit.
	s.marks = make([]mark, rows)
	s.setMarks(markUnknown)
	s.Invalidate()
}

// SetCaps sets what the terminal can show; every style written from then on is brought down to it (see Caps). A
// change makes the next Draw write everything, so cells written for the old caps go too.
func (s *Screen) SetCaps(c Caps) {
	if c.writing() != s.caps.writing() {
		s.Invalidate()
	}
	s.caps = c
}

// Caps returns what Screen takes the terminal to show.
func (s *Screen) Caps() Caps { return s.caps }

// noLinks reports whether hyperlinks are left out.
func (s *Screen) noLinks() bool { return s.NoLinks || s.caps.NoLinks }

// Invalidate makes the next Draw write everything, as after something else wrote to the terminal.
func (s *Screen) Invalidate() {
	s.full, s.termKnown = true, false
}

// pen is what the terminal's pen holds while a frame is written.
type pen struct {
	style      api.Style // without its link
	styleKnown bool
	link       string
	at         Point // where the next character lands
	atKnown    bool
}

// Draw returns the bytes that bring the terminal from what it shows to frame f, inside a synchronized update; nil
// when nothing changed. A frame of another size is cut or padded with blanks to the screen's. The bytes stay valid
// until the next call that returns bytes.
func (s *Screen) Draw(f *Canvas) []byte { return s.DrawLines(f, nil, 0) }

// DrawLines is Draw that first writes up to most of lines into the terminal's scrollback and drops them from lines,
// on the normal screen only: each line over one of the window's top rows, then line feeds on the bottom row that push
// them out. A frame writes about a megabyte of them at most, so what follows is not held up; the rest wait for the
// next frame.
func (s *Screen) DrawLines(f *Canvas, lines *Lines, most int) []byte {
	if f == nil {
		f = &Canvas{}
	}
	s.take(f)
	s.out = append(s.out[:0], "\x1b[?2026h"...)
	if s.full {
		// Foreign output may have left a link open.
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
	}
	start := len(s.out)
	var p pen
	if s.normal && lines != nil {
		for left := most; left > 0 && lines.Len() > 0; {
			done, last := s.scrollOut(&p, lines, left, start)
			if done == 0 || last {
				break
			}
			left -= done
		}
	}
	if s.normal {
		for y := range s.rows {
			if s.marks[y] != markOff && !s.seamWanted(s.want, y) {
				s.unmark(&p, y)
			}
		}
	}
	clear(s.redo)
	for _, own := range [2]bool{false, true} {
		for y := range s.rows {
			s.drawRow(&p, y, own)
		}
	}
	s.shown, s.want = s.want, s.shown
	if s.normal {
		for y := range s.rows {
			if s.marks[y] != markOn && s.seamWanted(s.shown, y) {
				s.seam(&p, y, s.shown[(y+1)*s.cols-1], s.shown[(y+1)*s.cols])
			}
		}
	}
	if p.link != "" {
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
	}
	if p.styleKnown && p.style != (api.Style{}) {
		s.out = append(s.out, "\x1b[0m"...)
	}
	s.drawCursor(f.Cursor(), len(s.out) > start)
	s.full = false
	if len(s.out) == start {
		return nil
	}
	return append(s.out, "\x1b[?2026l"...)
}

// take copies f into want at the screen's size and makes it safe to write.
func (s *Screen) take(f *Canvas) {
	same := f.cols == s.cols
	s.topContinues = same && f.TopContinues()
	for y := range s.rows {
		s.wraps[y] = same && f.Wrapped(y)
		row := s.want[y*s.cols : (y+1)*s.cols]
		clear(row)
		copy(row, f.Row(y))
		repairRow(row)
		if !slices.ContainsFunc(row, func(c Cell) bool { return c.Own }) {
			continue
		}
		for x := range row {
			c := &row[x]
			if c.Own || c.Width == Tail || c.Text == "" {
				continue
			}
			r := firstRune(c.Text)
			if rightToLeft(r) || joinsPrevious(r) || joinsNext(r) {
				c.Text = "\uFFFD"
			} else if len(c.Text) > utf8.RuneLen(r) {
				c.Text = string(r)
			}
		}
	}
}

// drawRow writes the cells of row y that changed, of the Own cells or of the others.
func (s *Screen) drawRow(p *pen, y int, own bool) {
	now, was := s.want[y*s.cols:(y+1)*s.cols], s.shown[y*s.cols:(y+1)*s.cols]
	// Blanks at the end of a row are erased rather than written as spaces.
	tail := s.cols
	if !own {
		for tail > 0 && now[tail-1] == (Cell{}) {
			tail--
		}
	}
	// cover counts the columns after the last cell written that the terminal may have drawn over: by a narrow
	// character it measures wide, or by the parts of a cluster it does not join.
	cover := 0
	for x := range now {
		if x == tail {
			if s.full || cover > 0 || !slices.Equal(now[tail:], was[tail:]) {
				s.eraseFrom(p, y, tail)
			}
			return
		}
		cell := now[x]
		if cell.Width == Tail {
			continue
		}
		w, next := 1, 0
		if cell.Width == Wide {
			w = 2
		}
		switch {
		case cell.Own != own && cover > 0 && own:
			// A session's cell the own cell before it may have covered is written again right after it.
			next = s.writeCell(p, y, x, cell)
		case cell.Own != own && cover > 0:
			// An own cell a session's cell may have covered is written in the own pass, which comes later.
			s.redo[y*s.cols+x] = true
		case cell.Own != own:
		case s.full || cover > 0 || own && s.redo[y*s.cols+x] || cell != was[x] || w == 2 && now[x+1] != was[x+1]:
			next = s.writeCell(p, y, x, cell)
		}
		cover = max(cover-w, next)
	}
}

// writeCell writes cell at x, y. It returns how many columns after the cell the terminal may have drawn over: one
// after a narrow character that is neither plain ASCII nor settledNarrow, which it may measure wide, and the columns
// that the parts of a cluster take on a terminal that does not join them.
func (s *Screen) writeCell(p *pen, y, x int, cell Cell) int {
	wide := cell.Width == Wide
	if wide {
		// A wide character goes over a blank in its right half, for a terminal that draws it narrow.
		s.moveTo(y, x+1)
	} else if !p.atKnown || p.at != (Point{X: x, Y: y}) {
		s.moveTo(y, x)
	}
	st := cell.Style
	link := st.Link
	st.Link = ""
	if s.noLinks() || !linkAllowed(link) {
		link = ""
	}
	if !p.styleKnown || p.style != st {
		s.out = appendSGR(s.out, st, s.caps)
		p.style, p.styleKnown = st, true
	}
	if p.link != link {
		s.out = append(append(append(s.out, "\x1b]8;;"...), link...), "\x1b\\"...)
		p.link = link
	}
	if wide {
		s.out = append(s.out, ' ')
		s.moveTo(y, x)
	}
	text, ascii := termText(cell.Text, wide)
	if s.caps.AmbiguousWide && !wide && !ascii {
		if r, n := utf8.DecodeRuneInString(text); n == len(text) && r >= 0x2500 && r <= 0x259f {
			// Drawn two cells wide, a frame's characters would blank each other; their look-alikes keep the lines.
			text, ascii = boxASCII(r), true
		}
	}
	settled := ascii || !wide && !s.caps.AmbiguousWide && settledNarrow(text)
	if wide && x+2 >= s.cols && spread(text) > 2 {
		// Parts of a cluster the terminal does not join would land in the last column, over the cluster itself,
		// where no later write repairs them.
		text = firstCharacter(text)
	}
	switch first, n := utf8.DecodeRuneInString(text); {
	case x < s.cols-1 || n == len(text):
		s.out = append(s.out, text...)
	case RuneWidth(first) == 1:
		// With autowrap off, a terminal attaches a mark printed in the last column to the cell before it; with
		// autowrap on, the cursor stays on the cell and the mark joins it. The text is one narrow character and
		// zero-width code points, so nothing wraps, and the next write always places the cursor first, so the wrap
		// the terminal then waits for never happens.
		s.out = append(append(append(s.out, "\x1b[?7h"...), text...), "\x1b[?7l"...)
	default:
		// A wide character in a narrow cell does not fit in the last column.
		s.out = append(s.out, "\uFFFD"...)
	}
	p.atKnown = settled && x+1 < s.cols
	p.at = Point{X: x + 1, Y: y}
	over := spread(text) - 1
	if wide {
		over--
	} else if !settled {
		over = max(over, 1)
	}
	return max(over, 0)
}

// settledNarrow reports whether text, as termText sends a narrow cell, is a single code point that Screen takes as
// one cell wide, so the next cell follows it without a cursor move. Box drawing, block elements, and Braille patterns
// count, as nearly all terminals draw them narrow, though the width tables call some of them ambiguous and a
// terminal set to draw ambiguous characters wide does not; frames would cost a cursor move per cell otherwise. So do
// the assigned letters, digits, punctuation, symbols, and spaces below U+0590 and in U+1D00 to U+1FFF (Latin, IPA,
// Greek, Cyrillic, Armenian, and phonetic extensions) that are neither ambiguous nor marks. Left out are other
// ambiguous characters, the copyright and registered signs (emoji that some terminals draw wide), everything from
// U+0590 to U+1CFF (right-to-left scripts, and scripts whose letters a terminal may cluster with the cell before,
// such as Indic conjuncts, along with a few that are neither), and the blocks from U+2000 up, where arrows, signs,
// and emoji mix.
func settledNarrow(text string) bool {
	r, n := utf8.DecodeRuneInString(text)
	switch {
	case n != len(text) || r < 0xa0:
		return false
	case r >= 0x2500 && r <= 0x259f, r >= 0x2800 && r <= 0x28ff:
		return true
	case r >= 0x0590 && r < 0x1d00, r >= 0x2000, r == 0xa9, r == 0xae, joinsPrevious(r), !printable(r):
		return false
	case !unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S, unicode.Zs):
		return false
	}
	k := width.LookupRune(r).Kind()
	return k == width.EastAsianNarrow || k == width.Neutral
}

// boxASCII returns the ASCII look-alike of a box-drawing character or a block element.
func boxASCII(r rune) string {
	if a := asciiFor(r); a != "?" {
		return a
	}
	return "#"
}

// spread returns the columns text takes on a terminal that gives each code point its own width: zero-width code
// points none, regional indicators two (some terminals draw one alone that wide), and the others their width.
func spread(text string) int {
	n := 0
	for _, r := range text {
		switch {
		case zeroWidth(r):
		case r >= 0x1f1e6 && r <= 0x1f1ff:
			n += 2
		default:
			n += RuneWidth(r)
		}
	}
	return n
}

// eraseFrom erases row y from column x to its end in the default style.
func (s *Screen) eraseFrom(p *pen, y, x int) {
	// A terminal may forget that the row wraps, so it is marked again.
	if s.normal && s.marks[y] == markOn {
		s.marks[y] = markUnknown
	}
	if p.link != "" {
		s.out = append(s.out, "\x1b]8;;\x1b\\"...)
		p.link = ""
	}
	if !p.atKnown || p.at != (Point{X: x, Y: y}) {
		s.moveTo(y, x)
	}
	if !p.styleKnown || p.style != (api.Style{}) {
		s.out = append(s.out, "\x1b[0m"...)
		p.style, p.styleKnown = api.Style{}, true
	}
	s.out = append(s.out, "\x1b[K"...)
	p.at, p.atKnown = Point{X: x, Y: y}, true
}

// drawCursor brings the terminal's cursor to cur: its shape, where it is or waits while hidden, and its visibility.
// wrote reports that cells were written, which moved the terminal's cursor.
func (s *Screen) drawCursor(cur Cursor, wrote bool) {
	if cur.Placed && (cur.X < 0 || cur.Y < 0 || cur.X >= s.cols || cur.Y >= s.rows) {
		cur.Placed, cur.Visible = false, false
	}
	cur.Visible = cur.Visible && cur.Placed
	was := s.cursor
	if s.full || decscusr(cur) != decscusr(was) {
		s.out = append(strconv.AppendInt(append(s.out, "\x1b["...), int64(decscusr(cur)), 10), " q"...)
	}
	if cur.Placed {
		p := Point{X: cur.X, Y: cur.Y}
		if s.full || wrote || !s.termKnown || s.term != p {
			s.moveTo(p.Y, p.X)
		}
		s.term, s.termKnown = p, true
	} else if wrote {
		s.termKnown = false
	}
	switch {
	case cur.Visible && (s.full || !was.Visible):
		s.out = append(s.out, "\x1b[?25h"...)
	case !cur.Visible && (s.full || was.Visible):
		s.out = append(s.out, "\x1b[?25l"...)
	}
	s.cursor = cur
}

// decscusr returns the DECSCUSR parameter of a cursor's shape: 0 for the terminal's own.
func decscusr(c Cursor) int {
	n := 0
	switch c.Shape {
	case api.CursorBlock:
		n = 1
	case api.CursorUnderline:
		n = 3
	case api.CursorBar:
		n = 5
	default:
		return 0
	}
	if !c.Blinking {
		n++
	}
	return n
}

// moveTo moves the terminal's cursor to row y, column x, counted from 0.
func (s *Screen) moveTo(y, x int) {
	s.out = append(s.out, "\x1b["...)
	s.out = strconv.AppendInt(s.out, int64(y+1), 10)
	s.out = append(s.out, ';')
	s.out = strconv.AppendInt(s.out, int64(x+1), 10)
	s.out = append(s.out, 'H')
}

// linkAllowed reports whether a hyperlink target may be written: printable ASCII of at most MaxLinkBytes.
func linkAllowed(uri string) bool {
	if uri == "" || len(uri) > MaxLinkBytes {
		return false
	}
	for i := range len(uri) {
		if uri[i] < 0x20 || uri[i] > 0x7e {
			return false
		}
	}
	return true
}

// termText returns the text a terminal is sent for a cell's text, and whether it is one plain ASCII character, after
// which the terminal's cursor is where Screen expects it. Code points that may not be written are left out, as are
// trailing joiners, which would join the next cell. A wide cell sends its whole cluster (a ZWJ sequence, a skin tone, a
// flag, or a character with VS16), since the session's engine measured it two cells wide; Screen writes again the
// columns its parts cover on a terminal that does not join them. A narrow cell sends its first character with the
// zero-width code points after it, without variation selectors, which make some terminals draw the character wide:
// anything more cannot show in one cell. Text that starts with a code point that may not be written, or that a
// terminal would join with the cell before it, becomes U+FFFD.
func termText(t string, wide bool) (string, bool) {
	switch {
	case t == "":
		return " ", true
	case len(t) == 1 && t[0] >= 0x20 && t[0] < 0x7f:
		return t, true
	}
	first, n := utf8.DecodeRuneInString(t)
	if first == utf8.RuneError || !printable(first) || joinsPrevious(first) || joinsNext(first) {
		return "\uFFFD", false
	}
	keep := func(r rune) bool { return printable(r) && r != utf8.RuneError && (wide || r != 0xfe0f) }
	end, clean := n, true
	for end < len(t) {
		r, size := utf8.DecodeRuneInString(t[end:])
		if !wide && !zeroWidth(r) || end+size > maxGraphemeBytes {
			break
		}
		clean = clean && keep(r)
		end += size
	}
	if t = t[:end]; !clean {
		b := utf8.AppendRune(nil, first)
		for _, r := range t[n:] {
			if keep(r) {
				b = utf8.AppendRune(b, r)
			}
		}
		t = string(b)
	}
	for {
		last, size := utf8.DecodeLastRuneInString(t)
		if len(t) == n || !joinsNext(last) {
			break
		}
		t = t[:len(t)-size]
	}
	return t, false
}

// firstCharacter returns the first character of text with the zero-width code points right after it, without a
// trailing joiner.
func firstCharacter(text string) string {
	_, end := utf8.DecodeRuneInString(text)
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if !zeroWidth(r) {
			break
		}
		end += size
	}
	text = text[:end]
	for {
		last, size := utf8.DecodeLastRuneInString(text)
		if size == len(text) || !joinsNext(last) {
			return text
		}
		text = text[:len(text)-size]
	}
}

// appendSGR appends the SGR sequence that sets exactly style st as a terminal with caps shows it, starting from a
// reset. This is the one place where styles meet the terminal's abilities: colors come down to its tier, and styled
// underlines and underline colors go when it lacks them.
func appendSGR(b []byte, st api.Style, caps Caps) []byte {
	st = caps.style(st)
	b = append(b, "\x1b[0"...)
	for _, a := range [...]struct {
		on  bool
		sgr string
	}{
		{st.Bold, ";1"}, {st.Faint, ";2"}, {st.Italic, ";3"},
		{st.Underline == api.UnderlineSingle, ";4"}, {st.Underline == api.UnderlineDouble, ";4:2"},
		{st.Underline == api.UnderlineCurly, ";4:3"}, {st.Underline == api.UnderlineDotted, ";4:4"},
		{st.Underline == api.UnderlineDashed, ";4:5"},
		{st.Blink, ";5"}, {st.Inverse, ";7"}, {st.Invisible, ";8"}, {st.Strikethrough, ";9"}, {st.Overline, ";53"},
	} {
		if a.on {
			b = append(b, a.sgr...)
		}
	}
	if caps.Colors == Colors16 {
		b = append16(b, st.Fg, 30, 90)
		b = append16(b, st.Bg, 40, 100)
	} else {
		b = appendColor(b, st.Fg, ";38;5;", ";38;2;", ';')
		b = appendColor(b, st.Bg, ";48;5;", ";48;2;", ';')
	}
	// Colons, so a terminal that does not know SGR 58 skips it whole.
	b = appendColor(b, st.UnderlineColor, ";58:5:", ";58:2::", ':')
	return append(b, 'm')
}

// AppendSGR appends the SGR sequence that sets exactly style st, without its link, as a terminal with caps shows
// it, for text a view writes outside a Screen, such as the line after it ends.
func AppendSGR(b []byte, st api.Style, caps Caps) []byte {
	st.Link = ""
	return appendSGR(b, st, caps)
}

// append16 appends one of the 16 ANSI colors in its own SGR form: base+i for the first eight, bright+i-8 for the
// others. Terminals with only 16 colors may not know the palette form.
func append16(b []byte, c api.Color, base, bright int) []byte {
	i, ok := c.Palette()
	if !ok {
		return b
	}
	n := base + int(i)
	if i >= 8 {
		n = bright + int(i) - 8
	}
	return strconv.AppendInt(append(b, ';'), int64(n), 10)
}

func appendColor(b []byte, c api.Color, palette, rgb string, sep byte) []byte {
	if i, ok := c.Palette(); ok {
		return strconv.AppendInt(append(b, palette...), int64(i), 10)
	}
	if r, g, bl, ok := c.RGB(); ok {
		b = strconv.AppendInt(append(b, rgb...), int64(r), 10)
		b = strconv.AppendInt(append(b, sep), int64(g), 10)
		return strconv.AppendInt(append(b, sep), int64(bl), 10)
	}
	return b
}
