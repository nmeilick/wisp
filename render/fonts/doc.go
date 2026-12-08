// Package fonts loads the fonts of package render and rasterizes glyphs in pure Go.
//
// A Library turns Settings into a Chain, which picks every cell's glyph from drawn glyphs (box drawing, blocks,
// braille, Powerline, sextants), color emoji, the requested faces, and GNU Unifont, in that order (see Chain).
//
// The built-in fonts are embedded and read on first use. Every build has GNU Unifont and the color emoji atlas made from
// Noto Color Emoji: the small font pack, which adds about 9 MB to a binary. Build tags add TrueType fonts:
// wisp_fonts_medium adds JetBrains Mono (about 0.5 MB more), and wisp_fonts_full adds JetBrains Mono, JuliaMono, Symbols
// Nerd Font Mono, and Noto Sans Mono CJK SC (about 22 MB more). Font files given by absolute path (TrueType, OpenType,
// OpenType bitmap, BDF, PCF, .hex, and PSF) work in every build when the Library allows files. TrueType outlines are
// rasterized without hinting, with anti-aliasing.
//
// The embedded data comes from render/internal/fontgen, whose documentation lists the sources, their versions, and
// the command that makes it; the licences are in assets/licenses.
package fonts
