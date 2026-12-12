package ext

import "github.com/nmeilick/wisp/ext/anim"

// View is one extension's part of a drawn terminal. Choose positive IDs for up to 64 open bands and layers.
// IDs are private to the extension and may be reused after Close. Only Redraw may be called outside a callback.
type View interface {
	UI

	// Animate plays a clip on an open band or layer. A new clip replaces the previous one.
	// An empty clip cancels it, as does closing the surface. Each sample invalidates that surface.
	Animate(id int, clip anim.Clip) error
	// SetOpacity dissolves a layer from invisible (0) to opaque (1). Overshoot is clamped.
	// This is visual only. Close the layer to release its keyboard focus.
	SetOpacity(id int, opacity float64) error
}

// UI describes the layout and drawing operations shared by native and scripted extensions.
type UI interface {
	// Window returns the size of the whole terminal window.
	Window() (cols, rows int)
	// Area returns the part of the window left for sessions after the bands, 1-based.
	// Before the first layout it covers the window.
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

	// OpenBand reserves rows or columns at an edge of the window for band id.
	OpenBand(id int, b BandSpec) error
	// OpenLayer opens layer id above the sessions and below boxes; MoveLayer repositions it.
	OpenLayer(id int, l LayerSpec) error
	MoveLayer(id int, l LayerSpec) error
	// Close closes band or layer id.
	Close(id int) error
	// Redraw requests an update and repaint. Concurrent requests coalesce.
	Redraw()
}

// Canvas is the drawing surface of one band, layer, or box frame during one Draw call. Rows and columns count from 1;
// drawing outside the canvas is clipped. Native extensions may include "#rrggbb" for a foreground
// and "bg:#rrggbb" for a background among a tone's words, for example "bold+#68e2c3".
type Canvas interface {
	// Size returns the canvas size in cells.
	Size() (cols, rows int)
	// Width returns the display width of text in cells.
	Width(text string) int
	// Text writes text at row and col in tone and returns the column after it. A positive span makes the text
	// clickable: a click on it is reported through Click with the span.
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
// state and state_bold. The view ignores words it does not know.

// Rect is a rectangle of the window, 1-based.
type Rect struct {
	Col, Row, Cols, Rows int
}

// Extent is a coordinate or size in cells (0 to 10000) or a percentage of the area (0 to 100).
type Extent struct {
	N       int
	Percent bool
}

// Placement is where Place shows a member. Zero extents mean the whole area.
type Placement struct {
	Col, Row, Cols, Rows Extent
	// Resize is empty or "auto" (the member's terminal follows the rectangle) or "keep".
	Resize string
	// LastRows, when 1 to 1000, shows only the member's last rows, at most LastRows of them ending with the last row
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
	// Size is 1 to 1000, in rows (top, bottom) or columns (left, right).
	Size int
}

// LayerSpec describes an overlay. A modal layer takes the keyboard when it opens.
// Z orders layers and is clamped to 0 through 999. MoveLayer keeps the original Z and Modal settings.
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
