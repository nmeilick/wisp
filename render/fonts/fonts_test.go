package fonts

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/image/font/gofont/gomono"
)

func TestEmojiLookup(t *testing.T) {
	a, err := openEmojiAtlas(emojiBlob)
	if err != nil {
		t.Fatal(err)
	}
	get := func(presentation bool, cps ...rune) int {
		g, ok := a.lookup(cps, presentation)
		if !ok {
			return -1
		}
		return int(g)
	}
	thumbs, toned := get(true, 0x1F44D), get(true, 0x1F44D, 0x1F3FD)
	if thumbs < 0 || toned < 0 || thumbs == toned {
		t.Errorf("thumbs %d, with a skin tone %d", thumbs, toned)
	}
	family := get(true, 0x1F468, 0x200D, 0x1F469, 0x200D, 0x1F467)
	if family < 0 || family == get(true, 0x1F468) {
		t.Errorf("family %d", family)
	}
	// A sequence that is no key falls back to its longest matching prefix.
	if g := get(true, 0x1F468, 0x200D, 0x1F469, 0x200D, 0x1F467, 0x200D, 0x1F680); g != family {
		t.Errorf("longest prefix %d, want %d", g, family)
	}
	// A toned sequence without a toned form uses the plain one, before a shorter prefix with the tone.
	kids := get(true, 0x1F9D1, 0x200D, 0x1F9D1, 0x200D, 0x1F9D2)
	if g := get(true, 0x1F9D1, 0x1F3FB, 0x200D, 0x1F9D1, 0x200D, 0x1F9D2); g != kids {
		t.Errorf("toned family %d, want %d", g, kids)
	}
	rainbow := get(true, 0x1F3F3, 0xFE0F, 0x200D, 0x1F308)
	if g := get(true, 0x1F3F3, 0x200D, 0x1F308); g != rainbow || rainbow < 0 {
		t.Errorf("rainbow flag without FE0F %d, want %d", g, rainbow)
	}
	// Text presentation by default: only with FE0F, or when asked anyway.
	if get(true, 0x2764) >= 0 || get(true, 0x2764, 0xFE0F) < 0 || get(false, 0x2764) < 0 || get(false, 'A') >= 0 {
		t.Error("presentation of U+2764 or A is wrong")
	}
	px, err := a.pixels(uint16(thumbs))
	if err != nil || len(px) != a.size*a.size*4 || !slices.ContainsFunc(px, func(b byte) bool { return b != 0 }) {
		t.Errorf("pixels: %d bytes, %v", len(px), err)
	}
}

func TestCluster(t *testing.T) {
	m := newMarkTables(marksBlob)
	var buf [maxRest]rune
	check := func(composes bool, cps []rune, base rune, marks ...rune) {
		t.Helper()
		b, rest := m.cluster(cps, &buf, composes)
		if b != base || !slices.Equal(rest, marks) {
			t.Errorf("cluster(%U, %v) = %U %U, want %U %U", cps, composes, b, rest, base, marks)
		}
	}
	check(true, []rune{'e', 0x0301}, 0xE9)
	// The dot below composes first.
	check(true, []rune{'a', 0x0302, 0x0323}, 0x1EAD)
	check(true, []rune{'x', 0x0301, 0x0323, 0xFE0F}, 'x', 0x0323, 0x0301)
	// A mark that does not compose blocks later ones of its class; so does a starter.
	check(true, []rune{'e', 0x0310, 0x0301}, 'e', 0x0310, 0x0301)
	check(true, []rune{'e', 0x034F, 0x0316, 0x0301}, 'e', 0x0316, 0x0301)
	// Hangul jamo compose to a syllable.
	check(true, []rune{0x1112, 0x1161, 0x11AB}, 0xD55C)
	// Excluded composites stay apart.
	check(true, []rune{0x0915, 0x093C}, 0x0915, 0x093C)
	check(false, []rune{'a', 0x0302, 0x0323}, 'a', 0x0323, 0x0302)
}

func TestUnifont(t *testing.T) {
	f, err := decodeUnifont(unifontBlob)
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := f.glyph('A'); !ok || g.stride != 1 {
		t.Errorf("A: %v %+v", ok, g)
	}
	if g, ok := f.glyph(0x754C); !ok || g.width != 16 {
		t.Errorf("U+754C: %v %+v", ok, g)
	}
	for _, cp := range []rune{0xFFFD, 0x1FB00} {
		if _, ok := f.glyph(cp); !ok {
			t.Errorf("U+%04X is missing", cp)
		}
	}
	if _, ok := f.glyph(0x20000); ok {
		t.Error("U+20000 is present")
	}
}

func TestChainFallback(t *testing.T) {
	lib := NewLibrary(Config{})
	c, err := lib.Chain(Settings{Fonts: []string{"unifont"}})
	if err != nil {
		t.Fatal(err)
	}
	if w, h := c.Cell(); w != 8 || h != 16 {
		t.Errorf("cell %dx%d", w, h)
	}
	for _, cps := range [][]rune{{'A'}, {0x2500}, {0x1F642}, {0x10FFFD}} {
		span := 1
		if cps[0] == 0x1F642 {
			span = 2
		}
		if gs := c.Glyphs(cps, span, Style{}); len(gs) != 1 {
			t.Errorf("%U: %d glyphs", cps, len(gs))
		}
	}
	// A wide emoji is a color glyph; Unifont's U+FFFD stands in for what nothing has.
	if g := c.Glyphs([]rune{0x1F642}, 2, Style{})[0]; g.Format != RGBA || g.Width != 16 {
		t.Errorf("emoji glyph %+v", g)
	}
	if got := c.Faces(); !slices.Equal(got, []string{"drawn", "unifont", "emoji"}) {
		t.Errorf("faces %q", got)
	}
}

func TestFontFiles(t *testing.T) {
	dir := t.TempDir()
	// A PSF2 font of three 5x2 glyphs; glyph 0 maps A.
	psf := []byte{0x72, 0xb5, 0x4a, 0x86}
	for _, v := range []uint32{0, 32, 1, 3, 2, 2, 5} {
		psf = binary.LittleEndian.AppendUint32(psf, v)
	}
	psf = append(psf, 0xf8, 0x88, 0x50, 0x20, 0x08, 0x10)
	psf = append(psf, "A\xff\xc3\xa9B\xff\xff"...)
	psfPath := filepath.Join(dir, "tiny.psf")
	ttf := gomono.TTF
	ttfPath := filepath.Join(dir, "mono.ttf")
	for path, data := range map[string][]byte{psfPath: psf, ttfPath: ttf} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := NewLibrary(Config{}).Chain(Settings{Fonts: []string{psfPath}}); err == nil ||
		!strings.Contains(err.Error(), "not allowed") {
		t.Errorf("files refused: %v", err)
	}
	lib := NewLibrary(Config{AllowFiles: true})
	if _, err := lib.Chain(Settings{Fonts: []string{"tiny.psf"}}); err == nil {
		t.Error("a relative path was accepted")
	}
	c, err := lib.Chain(Settings{Fonts: []string{psfPath}})
	if err != nil {
		t.Fatal(err)
	}
	if w, h := c.Cell(); w != 5 || h != 2 {
		t.Errorf("PSF cell %dx%d", w, h)
	}
	c, err = lib.Chain(Settings{Fonts: []string{ttfPath, "unifont"}, Size: 14})
	if err != nil {
		t.Fatal(err)
	}
	if w, h := c.Cell(); w != 9 || h != 17 {
		t.Errorf("TrueType cell %dx%d", w, h)
	}
	gs := c.Glyphs([]rune{'A'}, 1, Style{Bold: true, Italic: true})
	if len(gs) != 1 || gs[0].Format != Alpha || len(gs[0].Data) == 0 || slices.Max(gs[0].Data) < 200 {
		t.Errorf("TrueType A: %+v", gs)
	}
	if got := c.Faces(); !slices.Equal(got, []string{ttfPath}) {
		t.Errorf("faces %q", got)
	}
}

// TestBuiltins opens every built-in font of this build's font pack (run with -tags wisp_fonts_medium or wisp_fonts_full
// to cover the larger packs).
func TestBuiltins(t *testing.T) {
	lib := NewLibrary(Config{})
	for _, name := range Builtins() {
		c, err := lib.Chain(Settings{Fonts: []string{name}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		cp := map[string]rune{"nerd": 0xE0A0, "cjk": 0x754C}[name]
		if cp == 0 {
			cp = 'A'
		}
		if gs := c.Glyphs([]rune{cp}, 2, Style{Bold: true}); len(gs) != 1 || !slices.Equal(c.Faces(), []string{name}) {
			t.Errorf("%s: %d glyphs from %q", name, len(gs), c.Faces())
		}
	}
}
