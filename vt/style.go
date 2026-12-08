package vt

import "github.com/nmeilick/wisp/vt/internal/abi"

// RGB is a 24-bit color.
type RGB struct{ R, G, B uint8 }

// ColorKind says what a Color holds.
type ColorKind uint8

// Color kinds.
const (
	ColorNone    ColorKind = styleColorTagNone    // unset: use the terminal's default
	ColorPalette ColorKind = styleColorTagPalette // an index into the 256-color palette
	ColorRGB     ColorKind = styleColorTagRGB     // a direct color
)

// Color is a color a style chooses: unset, a palette index, or RGB.
type Color struct {
	Kind  ColorKind
	Index uint8 // palette index when Kind is ColorPalette
	RGB   RGB   // when Kind is ColorRGB
}

// Style is how a cell looks.
type Style struct {
	FG, BG, UnderlineColor Color
	Flags                  StyleFlags
}

const (
	underlineShift = 8
	underlineMask  = 0x7 << underlineShift
)

// Has reports whether all attributes in f are set.
func (s Style) Has(f StyleFlags) bool { return s.Flags&f == f }

// Underline returns the underline style; UnderlineNone means no underline.
func (s Style) Underline() Underline { return Underline((s.Flags & underlineMask) >> underlineShift) }

// IsDefault reports whether the style sets nothing.
func (s Style) IsDefault() bool { return s == Style{} }

func readRGB(in *abi.Instance, p int32) RGB {
	return RGB{in.U8(p + offColorRgbR), in.U8(p + offColorRgbG), in.U8(p + offColorRgbB)}
}

func putRGB(in *abi.Instance, p int32, c RGB) {
	in.PutU8(p+offColorRgbR, c.R)
	in.PutU8(p+offColorRgbG, c.G)
	in.PutU8(p+offColorRgbB, c.B)
}

func readStyleColor(in *abi.Instance, p int32) Color {
	c := Color{Kind: ColorKind(in.U8(p + offStyleColorTag))}
	switch c.Kind {
	case ColorPalette:
		c.Index = in.U8(p + offStyleColorValue + offStyleColorValuePalette)
	case ColorRGB:
		c.RGB = readRGB(in, p+offStyleColorValue+offStyleColorValueRGB)
	}
	return c
}

func readStyle(in *abi.Instance, p int32) Style {
	return Style{
		FG:             readStyleColor(in, p+offStyleFgColor),
		BG:             readStyleColor(in, p+offStyleBgColor),
		UnderlineColor: readStyleColor(in, p+offStyleUnderlineColor),
		Flags:          StyleFlags(in.U16(p + offStyleFlags)),
	}
}
