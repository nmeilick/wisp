package render

import (
	"fmt"
	"image/color"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// Theme holds the colors a render resolves cell colors with.
type Theme struct {
	Fg, Bg color.RGBA
	// Cursor is the cursor's color; a zero alpha means the foreground.
	Cursor color.RGBA
	// Palette holds the 256 palette colors.
	Palette [256]color.RGBA
}

func rgb(v uint32) color.RGBA {
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 255}
}

// DefaultTheme returns the default colors: foreground #dcd7ba and background #1f1f28, with the engine's standard
// palette.
func DefaultTheme() Theme {
	t := Theme{Fg: rgb(0xdcd7ba), Bg: rgb(0x1f1f28)}
	named := [16]uint32{
		0x1D1F21, 0xCC6666, 0xB5BD68, 0xF0C674, 0x81A2BE, 0xB294BB, 0x8ABEB7, 0xC5C8C6,
		0x666666, 0xD54E53, 0xB9CA4A, 0xE7C547, 0x7AA6DA, 0xC397D8, 0x70C0B1, 0xEAEAEA,
	}
	for i, v := range named {
		t.Palette[i] = rgb(v)
	}
	level := func(v int) uint8 {
		if v == 0 {
			return 0
		}
		return uint8(v*40 + 55)
	}
	i := 16
	for r := range 6 {
		for g := range 6 {
			for b := range 6 {
				t.Palette[i] = color.RGBA{R: level(r), G: level(g), B: level(b), A: 255}
				i++
			}
		}
	}
	for ; i < 256; i++ {
		v := uint8((i-232)*10 + 8)
		t.Palette[i] = color.RGBA{R: v, G: v, B: v, A: 255}
	}
	return t
}

// ThemeNames returns the names ParseTheme knows.
func ThemeNames() []string {
	return []string{"default", "dark", "kanagawa", "light", "xterm", "solarized-dark", "solarized-light", "gruvbox", "nord",
		"dracula"}
}

// ParseTheme returns a named theme (see ThemeNames; case does not matter) or, for "#rrggbb,#rrggbb", the default theme
// with that foreground and background. "default", "dark", and "kanagawa" are the same theme.
func ParseTheme(name string) (Theme, error) {
	t := DefaultTheme()
	switch strings.ToLower(name) {
	case "default", "dark", "kanagawa":
	case "light":
		t.Fg, t.Bg = rgb(0x1f1f28), rgb(0xf5f5f0)
		// Darker yellow, cyan, and white for legibility on a light background.
		t.Palette[3], t.Palette[6], t.Palette[7] = rgb(0x9a6700), rgb(0x006f7a), rgb(0x4b4b55)
	case "xterm":
		t.Fg, t.Bg = rgb(0xffffff), rgb(0x000000)
	case "solarized-dark":
		t.Fg, t.Bg = rgb(0x839496), rgb(0x002b36)
	case "solarized-light":
		t.Fg, t.Bg = rgb(0x657b83), rgb(0xfdf6e3)
	case "gruvbox":
		t.Fg, t.Bg = rgb(0xebdbb2), rgb(0x282828)
	case "nord":
		t.Fg, t.Bg = rgb(0xd8dee9), rgb(0x2e3440)
	case "dracula":
		t.Fg, t.Bg = rgb(0xf8f8f2), rgb(0x282a36)
	default:
		fg, bg, ok := strings.Cut(name, ",")
		f, err1 := api.ParseColor(strings.TrimSpace(fg))
		b, err2 := api.ParseColor(strings.TrimSpace(bg))
		if !ok || err1 != nil || err2 != nil {
			return Theme{}, fmt.Errorf("unknown theme %q (choose %s, or #rrggbb,#rrggbb)", name,
				strings.Join(ThemeNames(), ", "))
		}
		t.Fg, t.Bg = toRGBA(f), toRGBA(b)
	}
	return t, nil
}

// toRGBA returns an RGB color as color.RGBA; other colors give a zero color.
func toRGBA(c api.Color) color.RGBA {
	r, g, b, ok := c.RGB()
	if !ok {
		return color.RGBA{}
	}
	return color.RGBA{R: r, G: g, B: b, A: 255}
}

// gridTheme returns the default theme with a grid's colors applied.
func gridTheme(c api.GridColors) Theme {
	t := DefaultTheme()
	t.Fg = t.resolve(c.Fg, t.Fg)
	t.Bg = t.resolve(c.Bg, t.Bg)
	if !c.Cursor.IsZero() {
		t.Cursor = t.resolve(c.Cursor, t.Fg)
	}
	for _, e := range c.Palette {
		if e.Index >= 0 && e.Index < 256 {
			t.Palette[e.Index] = t.resolve(e.Color, t.Palette[e.Index])
		}
	}
	return t
}

// resolve returns the RGB value of c, or fallback for the default color.
func (t *Theme) resolve(c api.Color, fallback color.RGBA) color.RGBA {
	if i, ok := c.Palette(); ok {
		return t.Palette[i]
	}
	if r, g, b, ok := c.RGB(); ok {
		return color.RGBA{R: r, G: g, B: b, A: 255}
	}
	return fallback
}
