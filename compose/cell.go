package compose

import (
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"

	"github.com/nmeilick/wisp/api"
)

// Width says how much of a wide character a cell holds.
type Width uint8

// Cell widths.
const (
	// Narrow is a cell that holds a whole character, or nothing.
	Narrow Width = iota
	// Wide is the left half of a character two cells wide; it holds the character's text.
	Wide
	// Tail is the right half of a wide character; it holds no text and is never written on its own.
	Tail
)

// Cell is one cell of a canvas. Cells compare with ==.
type Cell struct {
	// Text is one grapheme: a character with any combining marks. Empty is a blank, which shows as a space.
	Text  string
	Width Width
	// Style is the cell's colors and attributes; Style.Link is its hyperlink.
	Style api.Style
	// Own marks a cell the view draws itself, such as a bar's or a box's, rather than a session's. The compositor
	// sets it for cells of layers with Layer.Own; Screen writes these cells after all others so that nothing a session
	// shows can be drawn over them.
	Own bool
}

// blank returns an empty cell in the style of c, keeping its Own mark.
func (c Cell) blank() Cell { return Cell{Style: c.Style, Own: c.Own} }

// Point is a cell position, counted from 0 at the top left.
type Point struct{ X, Y int }

// Rect is a rectangle of cells; X and Y count from 0 at the top left.
type Rect struct{ X, Y, Cols, Rows int }

// Empty reports whether r holds no cells.
func (r Rect) Empty() bool { return r.Cols <= 0 || r.Rows <= 0 }

// Contains reports whether p lies in r.
func (r Rect) Contains(p Point) bool {
	return p.X >= r.X && p.Y >= r.Y && p.X < r.X+r.Cols && p.Y < r.Y+r.Rows
}

// Intersect returns the part of r inside o; the result is empty when they do not overlap.
func (r Rect) Intersect(o Rect) Rect {
	x0, y0 := max(r.X, o.X), max(r.Y, o.Y)
	x1, y1 := min(r.X+r.Cols, o.X+o.Cols), min(r.Y+r.Rows, o.Y+o.Rows)
	if x1 <= x0 || y1 <= y0 {
		return Rect{X: x0, Y: y0}
	}
	return Rect{X: x0, Y: y0, Cols: x1 - x0, Rows: y1 - y0}
}

// Cursor is where a cursor is and how it looks.
type Cursor struct {
	// X and Y are the cursor's cell; they mean something only when Placed is set.
	X, Y int
	// Placed reports that X and Y hold the cursor's position. A placed cursor that is not visible still parks the
	// terminal's cursor there, which keeps the right rows when the terminal is resized.
	Placed bool
	// Visible shows the cursor; it implies Placed.
	Visible bool
	// Shape is the cursor's shape; empty keeps the terminal's own.
	Shape api.CursorStyle
	// Blinking asks for a blinking cursor; it matters only with a Shape.
	Blinking bool
}

// Source is anything a layer shows: a size, cells, and a cursor. Canvas is the one every source can be copied into.
type Source interface {
	// Size returns the source's size in cells.
	Size() (cols, rows int)
	// Cells copies the cells of r, which lies within the source's size, into dst row by row; dst holds at least
	// r.Cols*r.Rows cells.
	Cells(r Rect, dst []Cell) error
	// Cursor returns the source's cursor in its own cells.
	Cursor() Cursor
}

// maxGraphemeBytes bounds the text of one cell.
const maxGraphemeBytes = 64

// printable reports whether r may be written to a terminal: no C0, DEL, or C1 control, no bidirectional formatting
// character, no surrogate or invalid code point.
func printable(r rune) bool {
	switch {
	case r < 0x20, r >= 0x7f && r <= 0x9f:
		return false
	case r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return false
	}
	return utf8.ValidRune(r)
}

// variationSelector reports whether r selects a glyph variant; it changes the width some terminals give the
// character before it, so painted text leaves it out.
func variationSelector(r rune) bool {
	return r >= 0xfe00 && r <= 0xfe0f || r >= 0xe0100 && r <= 0xe01ef
}

// zeroWidth reports whether r takes no cell of its own: combining and enclosing marks, format characters, and the
// medial vowels and final consonants of Hangul syllables built from jamo.
func zeroWidth(r rune) bool {
	if r < 0x300 {
		// No mark lies below U+0300; the soft hyphen, a format character, shows as a hyphen in terminals.
		return false
	}
	if r >= 0x1160 && r <= 0x11ff || r >= 0xd7b0 && r <= 0xd7ff {
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf)
}

// joinsPrevious reports whether a terminal that clusters graphemes would join r to the character before it, even
// across a cursor move: zero-width code points, spacing marks, and emoji modifiers.
func joinsPrevious(r rune) bool {
	return zeroWidth(r) || r >= 0x1f3fb && r <= 0x1f3ff || r >= 0x300 && unicode.Is(unicode.Mc, r)
}

// joinsNext reports whether a terminal would join r to the character after it: a zero-width joiner or a prepended
// concatenation mark.
func joinsNext(r rune) bool {
	switch {
	case r == 0x200d, r >= 0x0600 && r <= 0x0605, r == 0x06dd, r == 0x070f, r == 0x0890, r == 0x0891, r == 0x08e2,
		r == 0x0d4e, r == 0x110bd, r == 0x110cd:
		return true
	}
	return false
}

// RuneWidth returns the cells r takes in painted text: 0 for marks and format characters, 2 for East Asian wide and
// fullwidth characters (emoji among them), and 1 otherwise. Controls count as the replacement character, 1.
func RuneWidth(r rune) int {
	switch {
	case r >= 0x20 && r < 0x7f:
		return 1
	case !printable(r):
		return 1
	case zeroWidth(r):
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

// TextWidth returns the cells Canvas.Text gives s when nothing cuts it.
func TextWidth(s string) int {
	n := 0
	var prev rune
	for _, r := range s {
		r = paintRune(r, prev)
		if r < 0 {
			continue
		}
		n += RuneWidth(r)
		prev = r
	}
	return n
}

// paintRune returns the code point painted text shows for r after prev (0 at the start): r itself, U+FFFD for code
// points that may not be written or would join their neighbor, or -1 for a code point that takes no cell (a mark,
// which joins the previous cell when there is one, or a format character, which is left out).
func paintRune(r, prev rune) rune {
	switch {
	case r >= 0x20 && r < 0x7f:
		return r
	case !printable(r):
		return utf8.RuneError
	case variationSelector(r):
		return -1
	case zeroWidth(r):
		return -1
	case joinsPrevious(r), joinsNext(r):
		return utf8.RuneError
	case r >= 0x1f1e6 && r <= 0x1f1ff && prev >= 0x1f1e6 && prev <= 0x1f1ff:
		// A second regional indicator would make a flag of the two cells.
		return utf8.RuneError
	}
	return r
}

// combining reports whether a zero-width r attaches to the cell before it in painted text.
func combining(r rune) bool {
	return !variationSelector(r) && unicode.In(r, unicode.Mn, unicode.Me)
}

// rightToLeft reports whether r belongs to a block of right-to-left scripts, or is the right-to-left mark.
func rightToLeft(r rune) bool {
	return r >= 0x0590 && r <= 0x08ff || r == 0x200f || r >= 0xfb1d && r <= 0xfdff || r >= 0xfe70 && r <= 0xfeff ||
		r >= 0x10800 && r <= 0x10fff || r >= 0x1e800 && r <= 0x1efff
}

// firstRune returns the first code point of s, or a space for empty s.
func firstRune(s string) rune {
	if s == "" {
		return ' '
	}
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

// cleanGrapheme returns s as a cell's text: valid UTF-8, with U+FFFD for bytes that are not, without code points
// that may not be written, cut to maxGraphemeBytes; empty when nothing is left. A single space is a blank.
func cleanGrapheme(s string) string {
	switch {
	case s == " ":
		return ""
	case len(s) == 1 && s[0] > 0x20 && s[0] < 0x7f:
		return s
	}
	ok := len(s) <= maxGraphemeBytes
	for _, r := range s {
		if r == utf8.RuneError || !printable(r) {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	b := make([]byte, 0, min(len(s), maxGraphemeBytes))
	for _, r := range s {
		if r != utf8.RuneError && !printable(r) {
			continue
		}
		if len(b)+utf8.RuneLen(r) > maxGraphemeBytes {
			break
		}
		b = utf8.AppendRune(b, r)
	}
	return string(b)
}
