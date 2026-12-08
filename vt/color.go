package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// These use Ghostty's own color rules: the color strings its configuration
// accepts, its built-in 256-color palette, and its X11 color name table.

func (t *Terminal) parseColor(op string, s string, f func(m *engine.Module, p, n, out int32) int32) (RGB, error) {
	var c RGB
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.AllocString(s)
		if err != nil {
			return err
		}
		out, err := t.in.Alloc(szColorRgb)
		if err != nil {
			return err
		}
		if err := check(op, f(m, p, int32(len(s)), out)); err != nil {
			return err
		}
		c = readRGB(t.in, out)
		return nil
	})
	return c, err
}

// ParseColor parses a color value: an X11 color name, a hex color of 3, 6,
// 9, or 12 digits (the # is optional for 3 and 6), or rgb:R/G/B or
// rgbi:R/G/B.
func (t *Terminal) ParseColor(s string) (RGB, error) {
	return t.parseColor("ghostty_color_parse", s, func(m *engine.Module, p, n, out int32) int32 {
		return m.Xghostty_color_parse(p, n, out)
	})
}

// ParseX11Color resolves an X11 color name, ignoring case and surrounding
// blanks.
func (t *Terminal) ParseX11Color(name string) (RGB, error) {
	return t.parseColor("ghostty_color_parse_x11", name, func(m *engine.Module, p, n, out int32) int32 {
		return m.Xghostty_color_parse_x11(p, n, out)
	})
}

// ParsePaletteEntry parses a palette entry of the form N=COLOR.
func (t *Terminal) ParsePaletteEntry(s string) (index uint8, c RGB, err error) {
	err = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.AllocString(s)
		if err != nil {
			return err
		}
		out, err := t.in.Alloc(8)
		if err != nil {
			return err
		}
		if err := check("ghostty_color_parse_palette_entry", m.Xghostty_color_parse_palette_entry(p, int32(len(s)), out, out+4)); err != nil {
			return err
		}
		index, c = t.in.U8(out), readRGB(t.in, out+4)
		return nil
	})
	return index, c, err
}

func (t *Terminal) readPalette(p int32) [256]RGB {
	var pal [256]RGB
	for i := range pal {
		pal[i] = readRGB(t.in, p+int32(i)*szColorRgb)
	}
	return pal
}

// BuiltinPalette returns Ghostty's built-in 256-color palette: its 16 base
// colors, the 6x6x6 color cube, and the grayscale ramp.
func (t *Terminal) BuiltinPalette() [256]RGB {
	var pal [256]RGB
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(256 * szColorRgb)
		if err != nil {
			return err
		}
		m.Xghostty_color_palette_default(p)
		pal = t.readPalette(p)
		return nil
	})
	return pal
}

// GeneratePalette derives a 256-color palette from base (nil means the
// built-in palette) for the given background and foreground. Indices 0 to 15
// and those listed in keep are taken from base; the color cube and grayscale
// ramp are interpolated. For light themes, harmonious keeps the ramp running
// from background to foreground.
func (t *Terminal) GeneratePalette(base *[256]RGB, keep []uint8, bg, fg RGB, harmonious bool) ([256]RGB, error) {
	var pal [256]RGB
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(256*szColorRgb + szColorPaletteMask + 2*szColorRgb)
		if err != nil {
			return err
		}
		mask, bgp := p+256*szColorRgb, p+256*szColorRgb+szColorPaletteMask
		fgp := bgp + szColorRgb
		var basep int32
		if base != nil {
			for i, c := range base {
				putRGB(t.in, p+int32(i)*szColorRgb, c)
			}
			basep = p
		}
		for _, i := range keep {
			w := mask + offColorPaletteMaskBits + int32(i>>6)*8
			t.in.PutU64(w, t.in.U64(w)|1<<(i&63))
		}
		putRGB(t.in, bgp, bg)
		putRGB(t.in, fgp, fg)
		m.Xghostty_color_palette_generate(basep, mask, bgp, fgp, boolInt(harmonious), p)
		pal = t.readPalette(p)
		return nil
	})
	return pal, err
}

func (t *Terminal) colorMetric(f func(m *engine.Module, a, b int32) float64, a, b RGB) float64 {
	var v float64
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(2 * szColorRgb)
		if err != nil {
			return err
		}
		putRGB(t.in, p, a)
		putRGB(t.in, p+szColorRgb, b)
		v = f(m, p, p+szColorRgb)
		return nil
	})
	return v
}

// Luminance returns the W3C relative luminance of c, from 0 (black) to 1
// (white).
func (t *Terminal) Luminance(c RGB) float64 {
	return t.colorMetric(func(m *engine.Module, a, _ int32) float64 { return m.Xghostty_color_luminance(a) }, c, RGB{})
}

// PerceivedLuminance returns the perceived luminance of c, from 0 to 1;
// Ghostty treats a background above 0.5 as light.
func (t *Terminal) PerceivedLuminance(c RGB) float64 {
	return t.colorMetric(func(m *engine.Module, a, _ int32) float64 { return m.Xghostty_color_perceived_luminance(a) }, c, RGB{})
}

// Contrast returns the WCAG contrast ratio of a and b, from 1 to 21.
func (t *Terminal) Contrast(a, b RGB) float64 {
	return t.colorMetric(func(m *engine.Module, a, b int32) float64 { return m.Xghostty_color_contrast(a, b) }, a, b)
}

// X11Color is one entry of the X11 color name table.
type X11Color struct {
	Name string
	RGB  RGB
}

// X11Colors returns the X11 color name table in rgb.txt order, aliases
// included.
func (t *Terminal) X11Colors() []X11Color {
	var out []X11Color
	_ = t.in.Do(func(m *engine.Module) error {
		n := m.Xghostty_color_x11_name_count()
		p := m.Xghostty_color_x11_names()
		out = make([]X11Color, 0, n)
		for i := range n {
			e := p + i*szColorX11Entry
			name := int32(t.in.U32(e + offColorX11EntryName))
			if name == 0 {
				break
			}
			out = append(out, X11Color{Name: t.in.CString(name), RGB: readRGB(t.in, e+offColorX11EntryColor)})
		}
		return nil
	})
	return out
}
