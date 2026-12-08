package vt

import (
	"math"
	"testing"
)

func TestColorParsing(t *testing.T) {
	term := newTerm(t, Options{})
	orange := RGB{255, 128, 0}
	for _, s := range []string{"#ff8000", "rgb:ff/80/00"} {
		if c, err := term.ParseColor(s); err != nil || c != orange {
			t.Errorf("ParseColor(%q) = %v %v", s, c, err)
		}
	}
	if c, err := term.ParseX11Color(" Red "); err != nil || c != (RGB{255, 0, 0}) {
		t.Errorf("ParseX11Color = %v %v", c, err)
	}
	if _, err := term.ParseColor("not a color"); err == nil {
		t.Error("garbage parsed")
	}
	if i, c, err := term.ParsePaletteEntry("17=#010203"); err != nil || i != 17 || c != (RGB{1, 2, 3}) {
		t.Errorf("ParsePaletteEntry = %d %v %v", i, c, err)
	}
}

func TestColorPaletteAndMetrics(t *testing.T) {
	term := newTerm(t, Options{})
	pal := term.BuiltinPalette()
	if pal[16] != (RGB{0, 0, 0}) || pal[231] != (RGB{255, 255, 255}) {
		t.Fatalf("cube corners %v %v", pal[16], pal[231])
	}
	gen, err := term.GeneratePalette(&pal, nil, RGB{0, 0, 0}, RGB{255, 255, 255}, false)
	if err != nil || gen[1] != pal[1] {
		t.Fatalf("generated base color changed: %v %v", gen[1], err)
	}
	if c := term.Contrast(RGB{}, RGB{255, 255, 255}); math.Abs(c-21) > 1e-9 {
		t.Fatalf("contrast %v", c)
	}
	if l := term.Luminance(RGB{255, 255, 255}); math.Abs(l-1) > 1e-9 {
		t.Fatalf("luminance %v", l)
	}
	if names := term.X11Colors(); len(names) < 500 {
		t.Fatalf("%d X11 colors", len(names))
	}
}
