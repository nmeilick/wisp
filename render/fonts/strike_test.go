package fonts

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The test fonts in testdata were made for these tests (CC0, see testdata/LICENSE): tiny8.bdf and tiny16.bdf by hand,
// tiny16.pcf.gz with "bdftopcf -o tiny16.pcf tiny16.bdf && gzip -9n tiny16.pcf", and tiny.otb, a bit-aligned EBLC/EBDT
// font with both sizes as strikes, with "fonttosfnt -o tiny.otb tiny8.bdf tiny16.bdf".

var tinyA16 = []string{
	"........", "...##...", "..####..", ".##..##.", ".##..##.", "##....##", "##....##", "########",
	"##....##", "##....##", "##....##", "##....##", "........", "........", "........", "........",
}

// strikeChain returns the chain of one test font at size px.
func strikeChain(t *testing.T, file string, px int) *Chain {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewLibrary(Config{AllowFiles: true}).Chain(Settings{Fonts: []string{path}, Size: px})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mask draws the glyph of cp into its cell, '#' for covered pixels.
func mask(t *testing.T, c *Chain, cp rune) []string {
	t.Helper()
	w, h := c.Cell()
	gs := c.Glyphs([]rune{cp}, 1, Style{})
	if len(gs) != 1 || gs[0].Format != Alpha {
		t.Fatalf("%q: %d glyphs", cp, len(gs))
	}
	g := gs[0]
	rows := make([]string, h)
	for y := range h {
		var b strings.Builder
		for x := range w {
			gx, gy := x-g.X, y-g.Y
			if gx >= 0 && gy >= 0 && gx < g.Width && gy < g.Height && g.Data[gy*g.Stride+gx] > 127 {
				b.WriteByte('#')
			} else {
				b.WriteByte('.')
			}
		}
		rows[y] = b.String()
	}
	return rows
}

func checkStrike(t *testing.T, c *Chain, w, h int, want []string) {
	t.Helper()
	if cw, ch := c.Cell(); cw != w || ch != h {
		t.Fatalf("cell %dx%d, want %dx%d", cw, ch, w, h)
	}
	if got := mask(t, c, 'A'); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("A:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestBDF(t *testing.T) {
	checkStrike(t, strikeChain(t, "tiny16.bdf", 14), 8, 16, tinyA16)
	if _, err := (&strikeFont{strikes: []strike{{ppem: 100}}}).pick(14); err != errFarSize {
		t.Errorf("a strike 7 times the font size was taken: %v", err)
	}
}

func TestPCF(t *testing.T) {
	checkStrike(t, strikeChain(t, "tiny16.pcf.gz", 14), 8, 16, tinyA16)
}

func TestOTB(t *testing.T) {
	checkStrike(t, strikeChain(t, "tiny.otb", 14), 8, 16, tinyA16)
	// The 8-pixel strike, whose line metrics fonttosfnt copied from the 16-pixel one.
	a8 := append(make([]string, 0, 16), "....", "....", "....", "....", "....", "....", ".##.", "#..#", "#..#", "####",
		"#..#", "#..#", "....", "....", "....", "....")
	checkStrike(t, strikeChain(t, "tiny.otb", 8), 4, 16, a8)
}

// Regression tests for hostile files; each used to panic or to pass the decode budget.

func TestBDFBitmapThenBBX(t *testing.T) {
	src := "STARTFONT 2.1\nFONTBOUNDINGBOX 8 8 0 0\nSTARTPROPERTIES 3\nPIXEL_SIZE 8\nCHARSET_REGISTRY \"ISO10646\"\n" +
		"CHARSET_ENCODING \"1\"\nENDPROPERTIES\nSTARTCHAR A\nENCODING 65\nDWIDTH 8 0\nBBX 1 1 0 0\nBITMAP\n80\n" +
		"BBX 300 300 0 0\nENDCHAR\nENDFONT\n"
	if _, err := parseBDF([]byte(src)); err == nil {
		t.Error("a BBX after the bitmap was accepted")
	}
}

// TestBDFEmptyGlyphsCount charges glyphs without pixels against the decode budget, which a million of them would
// otherwise bypass.
func TestBDFEmptyGlyphsCount(t *testing.T) {
	var b strings.Builder
	b.WriteString("STARTFONT 2.1\nFONTBOUNDINGBOX 8 8 0 0\nSTARTPROPERTIES 2\nCHARSET_REGISTRY \"ISO10646\"\n" +
		"CHARSET_ENCODING \"1\"\nENDPROPERTIES\n")
	for i := range 1000 {
		b.WriteString("STARTCHAR a\nENCODING " + strconv.Itoa(i) + "\nBBX 0 0 0 0\nBITMAP\nENDCHAR\n")
	}
	sf, err := parseBDF([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if sf.bytes < 1000*glyphCost {
		t.Errorf("1000 empty glyphs hold %d bytes, want at least %d", sf.bytes, 1000*glyphCost)
	}
}

func TestOTBColorStrikeWithGreyGlyphs(t *testing.T) {
	data, err := colorStrikeOTB()
	if err != nil {
		t.Fatal(err)
	}
	sf, err := parseOTB(data)
	if err != nil {
		t.Fatal(err)
	}
	gid, _ := sf.src.index('A')
	if g := sf.render(0, gid, false, ttBox{width: 16, height: 16, baseline: 12}); g != nil {
		t.Errorf("a grey glyph of a color strike was drawn: %+v", g)
	}
	if g := decodeSbit([]byte{1, 1, 0, 0, 1, 0xff, 0xff, 0xff, 0xff}, 1, 32, otbMetrics{}, false); g != nil {
		t.Error("decodeSbit took a grey image at depth 32")
	}
}

// colorStrikeOTB returns tiny.otb turned into a color font (CBLC/CBDT, bit depth 32) whose strikes still hold grey
// glyphs, made 1x1 so that their data is long enough to reach the pixel decoding.
func colorStrikeOTB() ([]byte, error) {
	data, err := os.ReadFile("testdata/tiny.otb")
	if err != nil {
		return nil, err
	}
	data = bytes.Replace(bytes.Replace(data, []byte("EBLC"), []byte("CBLC"), 1), []byte("EBDT"), []byte("CBDT"), 1)
	r := &sfntReader{b: data}
	loc, _, _ := r.table("CBLC")
	dat, _, _ := r.table("CBDT")
	for i := range r.u32(loc + 4) {
		rec := loc + 8 + 48*i
		data[rec+46] = 32
		array := loc + r.u32(rec)
		for j := range r.u32(rec + 8) {
			e := array + 8*j
			sub := array + r.u32(e+4)
			base := dat + r.u32(sub+4)
			for k := range r.u16(e+2) - r.u16(e) + 1 {
				if a, b := r.u16(sub+8+2*k), r.u16(sub+8+2*(k+1)); b-a >= 9 {
					data[base+a], data[base+a+1] = 1, 1
				}
			}
		}
	}
	return data, nil
}

func TestHugeHeaderValues(t *testing.T) {
	r := &sfntReader{b: []byte{0xff, 0xff, 0xff, 0xff}}
	if v := r.u32(0); v != 0 || !r.bad {
		t.Errorf("sfnt u32 of 0xffffffff = %d, bad %v", v, r.bad)
	}
	p := &pcfTable{b: []byte{0xff, 0xff, 0xff, 0xff}, order: binary.LittleEndian}
	if v := p.u32(0); v != 0 || !p.bad {
		t.Errorf("PCF u32 of 0xffffffff = %d, bad %v", v, p.bad)
	}
}
