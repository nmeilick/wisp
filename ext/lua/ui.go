package lua

// UI is the drawn view an extension draws into: the terminal window showing a group, with bands at its edges, layers
// over the sessions, and box frames. The drawn attach implements it.
//
// The runtime calls UI methods only on its own goroutine, while a callback runs; they must not block on the
// Runtime. The UI in turn asks the runtime to paint through [Runtime.Draw] and [Runtime.DrawBoxFrame], and delivers
// input through [Runtime.Key], [Runtime.Click], and [Runtime.LayerClosed]; those calls may come from any goroutine.
//
// Bands and layers are identified by IDs the runtime chooses. Methods return an error to refuse, for example while a
// box holds the keys; the extension sees it as nil, "refused", message.
type UI interface {
	// Window returns the size of the whole terminal window.
	Window() (cols, rows int)
	// Area returns the part of the window left for sessions after the bands, 1-based.
	Area() Rect
	// Width returns the display width of text in cells, grapheme-aware.
	Width(text string) int
	// Icon returns the symbol called name in the glyphs the person's terminal shows (a Nerd Font icon, a Unicode
	// symbol, or ASCII), one cell wide; empty for a name the view does not know.
	Icon(name string) string

	// Place shows a member in a rectangle of the area; Unplace hides it again.
	Place(member string, p Placement) error
	Unplace(member string) error
	// Focus moves the keyboard to a member (layer 0) or to a layer, through the view's focus gate.
	Focus(member string, layer int) error
	// Focused reports what has the keyboard: kind "member" with the member, "layer" with the layer, "box", or "".
	Focused() (kind, member string, layer int)
	// PassKey sends a key to the focused member, never to a box.
	PassKey(key string) error

	// OpenBand reserves rows or columns at an edge of the window for band id.
	OpenBand(id int, b BandSpec) error
	// OpenLayer opens layer id above the sessions and below boxes; MoveLayer repositions it.
	OpenLayer(id int, l LayerSpec) error
	MoveLayer(id int, l LayerSpec) error
	// Close closes band or layer id.
	Close(id int) error
	// CustomBoxFrames tells the view whether the extension draws box frames itself.
	CustomBoxFrames(on bool)
	// Redraw asks the view to repaint what the extension draws; it coalesces. The runtime calls it after every
	// callback but a draw function's own run, so the view never needs to drop one.
	Redraw()
}

// Canvas is the drawing surface of one band, layer, or box frame during one Draw call. Rows and columns count from 1;
// drawing outside the canvas is clipped.
type Canvas interface {
	// Size returns the canvas size in cells.
	Size() (cols, rows int)
	// Width returns the display width of text in cells.
	Width(text string) int
	// Text writes text at row and col in tone and returns the column after it. A nonzero span makes the text
	// clickable: a click on it is reported through Runtime.Click with the span.
	Text(row, col int, text, tone string, span int) int
	// Fill fills a rectangle with ch in tone.
	Fill(row, col, rows, cols int, tone string, ch rune)
	// Box draws a frame along the edges of a rectangle in tone, leaving its inside alone. Kind is "rounded" (the
	// default), "heavy", or "dashed"; the view draws it in ASCII where the person's terminal wants that.
	Box(row, col, rows, cols int, tone, kind string)
}

// Tones are words joined with "+", such as "ok+bold". Attributes: plain, dim, bold, underline, and inverse. Roles,
// which the view's theme colors for the person's terminal: ok, error, attention, accent, surface, surface_alt,
// border, muted, selection, bar, key, panel, panel_edge, pill_ok, pill_warn, pill_err, and glow. Words apply from
// left to right; those that set a background (panel, selection, bar, key, pills, glow, surface_alt) also set the
// text color that reads on it, so write a foreground word after them: "panel+accent". Box frames also use
// state and state_bold. The runtime passes tones through; the view ignores words it does not know, so scripts never
// name colors.

// Rect is a rectangle of the window, 1-based.
type Rect struct {
	Col, Row, Cols, Rows int
}

// Extent is a coordinate or size: N cells, or N percent of the area when Percent is set.
type Extent struct {
	N       int
	Percent bool
}

// Placement is where wisp.place shows a member. Zero extents mean the whole area.
type Placement struct {
	Col, Row, Cols, Rows Extent
	// Resize is "auto" (the member's terminal follows the rectangle) or "keep".
	Resize string
	// LastRows, when positive, shows only the member's last rows, at most LastRows of them ending with the last row
	// that holds text or the cursor, at the top of the rectangle; such a member keeps its size, takes no clicks, and
	// cannot be focused.
	LastRows int
	// Frame draws a frame around the member inside the rectangle, in the accent while the member has the keyboard;
	// the member's terminal takes the inside.
	Frame bool
}

// BandSpec is a band at an edge of the window.
type BandSpec struct {
	// Edge is "top", "bottom", "left", or "right".
	Edge string
	// Size is the band's rows (top, bottom) or columns (left, right).
	Size int
}

// LayerSpec is a layer over the sessions.
type LayerSpec struct {
	Z     int
	Modal bool
	// Anchor places the layer: "center", "top", "bottom", "left", "right", or the corners such as "top-left";
	// empty uses Col and Row.
	Anchor               string
	Col, Row, Cols, Rows Extent
}

// BoxInfo describes a box whose frame an extension draws. AsideKeys names every key that sets the box aside now,
// as people read them (such as "Esc" and "Ctrl-q"): the detach key while the box is open, and Esc too while the box
// has the keys, unless the view passes Esc on. Hint and ShortHint name them all.
type BoxInfo struct {
	Title, Grab, State, Phase string
	Behind, Hint, ShortHint   string
	Count                     string
	AsideKeys                 []string
	Cols, Rows                int
}
