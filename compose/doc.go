// Package compose stacks layers of terminal cells into one screen: the compositor behind drawn views (panes, bars,
// menus, and boxes that wisp draws around and over sessions) and behind PNG images of them.
//
// A Canvas is a grid of cells with a cursor and painting primitives: text with styles, wrapping, and an ellipsis where
// it is cut, fills, background tints, and borders. Anything that reports a size, cells, and a cursor is a Source: a
// Canvas painted by the host, a session's screen converted with FromScreen, or a frozen copy of an earlier frame made
// with Clone.
//
// A Compositor holds Layers, each a Source shown in a rectangle of the screen at a z-order, possibly scrolled, faded
// as a backdrop, or tinted. Compose paints them bottom to top into a frame: layers are opaque unless given a Transparency,
// clipped to the screen, and a wide character cut at a layer's edge, or split by a layer above it, becomes a blank. The
// frame shows the cursor of the focused layer while no layer above covers it. HitTest and Pointer find the layer and
// cell under the mouse.
//
// A frame becomes an api.Grid for package render with Canvas.Grid, or bytes for a real terminal with Screen.Draw, which
// remembers what the terminal shows and writes only what changed, inside synchronized output (mode 2026). Screen
// writes box drawing, block elements, and a few other characters the width tables call ambiguous as one cell each,
// without a cursor move between them; a terminal set to draw ambiguous characters wide shifts the rest of such a row
// until the next full redraw, unless Caps.AmbiguousWide asks for ASCII look-alikes of them.
//
// Caps says what the terminal can show. DetectCaps starts from the environment on the safe side, CapsQuery asks the
// terminal, and ScanReply, ParseReply, and Caps.Learn turn its answers into upgrades without ever waiting for them.
// Screen brings every style it writes down to its Caps in one place: 24-bit color to the 256-color palette, to the 16
// ANSI colors, or to attributes only, and styled underlines, underline colors, and links away where they are missing.
// A Theme names the roles of what a view draws (bar, key, panel, pill_warn, and so on) and gives each a style for the
// terminal's tier, with panel colors mixed from the terminal's real background; drawing code names roles, never colors.
//
// Nothing here is safe for concurrent use; a view composes and draws from one goroutine.
package compose
