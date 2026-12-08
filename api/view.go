package api

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
)

// Format is how a screen view is rendered.
type Format string

// View formats.
const (
	FormatPlain Format = "plain" // text only, one line per row (the default)
	FormatVT    Format = "vt"    // text with the escape sequences that reproduce colors and attributes
	FormatHTML  Format = "html"  // an HTML fragment with inline styles
	FormatGrid  Format = "grid"  // a structured cell grid (Screen.Grid), no Text
)

// ViewSpec says which part of a terminal to render and how. Its zero value is the visible screen as plain text.
type ViewSpec struct {
	Format Format `json:"format,omitzero"`
	// Scrollback includes the history above the visible screen.
	Scrollback bool `json:"scrollback,omitzero"`
	// Unwrap joins soft-wrapped rows into one line.
	Unwrap bool `json:"unwrap,omitzero"`
	// Tail keeps only the last N lines that contain text (blank lines at the bottom do not count).
	Tail int `json:"tail,omitzero"`
	// Region renders only this rectangle of the visible screen.
	Region *Region `json:"region,omitzero"`
	// Since renders only the lines that changed after this session seq; Screen.LineRows says where each line is.
	Since uint64 `json:"since,omitzero"`
	// AfterInput renders only the lines that changed after the input.
	AfterInput InputRef `json:"after_input,omitzero"`
	// MaxBytes caps the answer; the end of the screen is kept and Screen.Cut is set. Zero means
	// Limits.MaxScreenBytes, and larger values are lowered to it.
	MaxBytes int64 `json:"max_bytes,omitzero"`
}

// Validate checks the view.
func (v ViewSpec) Validate(l Limits) error {
	switch v.Format {
	case "", FormatPlain, FormatVT, FormatHTML, FormatGrid:
	default:
		return Invalid("format", "unknown format %q", v.Format)
	}
	if v.Tail < 0 {
		return Invalid("tail", "must not be negative")
	}
	if v.MaxBytes < 0 {
		return Invalid("max_bytes", "must not be negative")
	}
	if v.Since != 0 && !v.AfterInput.IsZero() {
		return Invalid("after_input", "give since or after_input, not both")
	}
	if r := v.Region; r != nil {
		if r.Row < 1 || r.Col < 1 || r.Rows < 1 || r.Cols < 1 {
			return Invalid("region", "row, col, rows, and cols count from 1")
		}
		if r.Row > l.MaxRows || r.Rows > l.MaxRows-r.Row+1 || r.Col > l.MaxCols || r.Cols > l.MaxCols-r.Col+1 {
			return Invalid("region", "reaches past the largest terminal")
		}
		switch {
		case v.Scrollback:
			return Invalid("region", "region cannot be combined with scrollback")
		case v.Unwrap:
			return Invalid("region", "region cannot be combined with unwrap")
		case v.Tail != 0:
			return Invalid("region", "region cannot be combined with tail")
		case v.Since != 0 || !v.AfterInput.IsZero():
			return Invalid("region", "region cannot be combined with since or after_input")
		}
	}
	return nil
}

// Region is a rectangle of the visible screen. Rows and columns count from 1.
type Region struct {
	Row  int `json:"row"`
	Col  int `json:"col"`
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

// CursorStyle is the cursor's shape.
type CursorStyle string

// Cursor styles.
const (
	CursorBlock     CursorStyle = "block"
	CursorBar       CursorStyle = "bar"
	CursorUnderline CursorStyle = "underline"
)

// Cursor is where the cursor is and how it looks. Row and Col count from 1 on the visible screen.
type Cursor struct {
	Row      int         `json:"row"`
	Col      int         `json:"col"`
	Visible  bool        `json:"visible"`
	Style    CursorStyle `json:"style"`
	Blinking bool        `json:"blinking"`
}

// Screen is a rendered view of a terminal. Every member is read atomically with the text: size, cursor, modes, and
// Seq describe exactly the state that was rendered.
type Screen struct {
	Format Format `json:"format"`
	// Text is the rendering for formats plain, vt, and html: lines separated by "\n".
	Text string `json:"text,omitzero"`
	// Grid is the rendering for format grid.
	Grid *Grid `json:"grid,omitzero"`
	// Cols and Rows are the terminal size at the moment of rendering.
	Cols int `json:"cols"`
	Rows int `json:"rows"`
	// Cursor is the cursor at the moment of rendering.
	Cursor Cursor `json:"cursor"`
	// AltScreen reports whether the alternate screen was showing.
	AltScreen bool `json:"alt_screen"`
	// HiddenInput reports a terminal reading without echo; nil when the platform cannot tell.
	HiddenInput *bool `json:"hidden_input,omitzero"`
	// Seq is the session's seq the rendering reflects; pass it as Since to see only later changes.
	Seq uint64 `json:"seq"`
	// LineRows holds the row of each line in Text: 1 for the top visible row, 0 and below for history. Every view in
	// formats plain, vt, and html fills it (Grid has Line.Row instead). Text leaves out the blank rows at the bottom
	// of the screen, and Tail, Region, MaxBytes, and Since start it at some row, so with LineRows a host finds the
	// top visible row and the cursor's line, for example after a clear.
	LineRows []int64 `json:"line_rows,omitzero"`
	// Cut reports that older lines were left out to fit MaxBytes.
	Cut bool `json:"cut,omitzero"`
	// HistoryDropped reports that the history lost older lines (scrollback limit or an erase) before rendering.
	HistoryDropped bool `json:"history_dropped,omitzero"`
}

// Grid is a screen as cells: the one structured format for clients that draw terminals themselves, render images, or
// inspect colors and attributes.
type Grid struct {
	// Styles is the style table; Styles[0] is always the default style, and runs refer to styles by index.
	Styles []Style `json:"styles"`
	// Lines are the rendered rows, top to bottom. Rows that are entirely blank in the default style may be left out;
	// Line.Row says where each line belongs.
	Lines []GridLine `json:"lines"`
	// Colors are the terminal's default and palette colors.
	Colors GridColors `json:"colors"`
	// Reverse reports reverse video for the whole screen (DECSCNM).
	Reverse bool `json:"reverse,omitzero"`
}

// GridLine is one row of a grid.
type GridLine struct {
	// Row is the row: 1 for the top visible row, 0 and below for history.
	Row int64 `json:"row"`
	// Wrapped reports that the row continues on the next one (a soft wrap).
	Wrapped bool `json:"wrapped,omitzero"`
	// Runs hold the row's content in column order. Columns no run covers are blank in the default style.
	Runs []GridRun `json:"runs"`
}

// GridRun is a stretch of cells on one row that share a style.
//
// When Cells is zero, every code point of Text fills exactly one cell, starting at Col. Otherwise Text is a single
// grapheme that fills Cells cells: 2 for a wide character, 1 for a grapheme made of several code points. This keeps
// plain text compact and leaves clients no width or grapheme guessing.
type GridRun struct {
	Col   int    `json:"col"` // first column, counting from 1
	Text  string `json:"text"`
	Cells int    `json:"cells,omitzero"`
	Style int    `json:"style,omitzero"` // index into Grid.Styles
}

// Underline is an underline shape.
type Underline string

// Underline shapes; the zero value is none.
const (
	UnderlineSingle Underline = "single"
	UnderlineDouble Underline = "double"
	UnderlineCurly  Underline = "curly"
	UnderlineDotted Underline = "dotted"
	UnderlineDashed Underline = "dashed"
)

// Style is a cell style. The zero value is the default style.
type Style struct {
	Fg             Color     `json:"fg,omitzero"`
	Bg             Color     `json:"bg,omitzero"`
	UnderlineColor Color     `json:"underline_color,omitzero"`
	Underline      Underline `json:"underline,omitzero"`
	Bold           bool      `json:"bold,omitzero"`
	Faint          bool      `json:"faint,omitzero"`
	Italic         bool      `json:"italic,omitzero"`
	Blink          bool      `json:"blink,omitzero"`
	Inverse        bool      `json:"inverse,omitzero"`
	Invisible      bool      `json:"invisible,omitzero"`
	Strikethrough  bool      `json:"strikethrough,omitzero"`
	Overline       bool      `json:"overline,omitzero"`
	// Link is the hyperlink target (OSC 8).
	Link string `json:"link,omitzero"`
}

// GridColors are a terminal's colors. Palette lists only entries the program changed from the standard palette.
type GridColors struct {
	Fg      Color          `json:"fg,omitzero"`
	Bg      Color          `json:"bg,omitzero"`
	Cursor  Color          `json:"cursor,omitzero"`
	Palette []PaletteEntry `json:"palette,omitzero"`
}

// PaletteEntry is one changed palette color.
type PaletteEntry struct {
	Index int   `json:"index"`
	Color Color `json:"color,omitzero"`
}

// Color is a terminal color: the default color (the zero value, omitted on the wire), one of the 256 palette entries
// (a JSON integer), or an RGB value (a JSON string "#rrggbb").
type Color struct {
	kind  uint8 // 0 default, 1 palette, 2 rgb
	value uint32
}

// PaletteColor returns palette entry i (0 to 255).
func PaletteColor(i uint8) Color { return Color{kind: 1, value: uint32(i)} }

// RGB returns an RGB color.
func RGB(r, g, b uint8) Color {
	return Color{kind: 2, value: uint32(r)<<16 | uint32(g)<<8 | uint32(b)}
}

// IsZero reports whether c is the default color.
func (c Color) IsZero() bool { return c.kind == 0 }

// Palette returns the palette index and true for a palette color.
func (c Color) Palette() (uint8, bool) { return uint8(c.value), c.kind == 1 }

// RGB returns the components and true for an RGB color.
func (c Color) RGB() (r, g, b uint8, ok bool) {
	return uint8(c.value >> 16), uint8(c.value >> 8), uint8(c.value), c.kind == 2
}

// String returns "default", the palette index, or "#rrggbb".
func (c Color) String() string {
	switch c.kind {
	case 1:
		return strconv.Itoa(int(c.value))
	case 2:
		return fmt.Sprintf("#%06x", c.value)
	default:
		return "default"
	}
}

// MarshalJSONTo writes an integer for a palette color, "#rrggbb" for RGB, and null for the default, which omitzero
// normally leaves out.
func (c Color) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch c.kind {
	case 1:
		return enc.WriteToken(jsontext.Uint(uint64(c.value)))
	case 2:
		return enc.WriteToken(jsontext.String(c.String()))
	default:
		return enc.WriteToken(jsontext.Null)
	}
}

// UnmarshalJSONFrom reads a palette index, "#rrggbb", or null.
func (c *Color) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case 'n':
		*c = Color{}
		return nil
	case '0':
		if n, err := strconv.ParseUint(tok.String(), 10, 8); err == nil {
			*c = PaletteColor(uint8(n))
			return nil
		}
	case '"':
		if col, err := ParseColor(tok.String()); err == nil {
			*c = col
			return nil
		}
	}
	return errors.New(`expected a palette index 0 to 255 or "#rrggbb"`)
}

// ParseColor parses "#rrggbb" (case-insensitive).
func ParseColor(s string) (Color, error) {
	if len(s) != 7 || s[0] != '#' {
		return Color{}, fmt.Errorf("%q is not #rrggbb", s)
	}
	n, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return Color{}, fmt.Errorf("%q is not #rrggbb", s)
	}
	return Color{kind: 2, value: uint32(n)}, nil
}
