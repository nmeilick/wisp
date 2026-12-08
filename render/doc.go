// Package render draws terminal screens as images: an api.Grid becomes an RGBA image or a PNG, with the fonts of
// package render/fonts.
//
// Every cell is drawn in its colors (the grid's palette changes, bold as bright for the first eight palette colors,
// inverse, faint as the midpoint of foreground and background, reverse video for the whole screen), with its glyphs,
// underline (single, double, curly, dotted, dashed, in the underline color), strikethrough, and overline. Blinking
// text is drawn as static text, invisible text not at all. Wide characters span two cells; combining marks are
// composed with their base or drawn over it. A cursor (block, bar, or underline) is drawn when asked for.
//
// Renders share a fonts.Library, which is safe for concurrent use, so several renders may run at once.
package render
