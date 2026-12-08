package fonts

import (
	"errors"
	"fmt"
	"strings"
)

// Bitmap fonts of fixed sizes ("strikes"): BDF, PCF, and OpenType bitmap fonts (EBLC/EBDT and CBLC/CBDT). A render
// takes the strike nearest its font size, as long as that is within maxSizeRatio of it, and draws its glyphs as they
// are, on the baseline of their box.

// maxSizeRatio is how far a strike's size may be from the font size: at most this factor either way.
const maxSizeRatio = 4

// Limits of strike fonts, which come from files.
const (
	maxStrikeGlyph  = 512 // the largest glyph side
	maxStrikeGlyphs = 1 << 20
	maxStrikes      = 256
)

// errFarSize reports a strike font with no strike near the font size.
var errFarSize = errors.New("no strike near the font size")

// strike is one size of a strike font, in pixels.
type strike struct {
	ppem            int
	ascent, descent int // descent is positive below the baseline
	maxAdvance      int
}

// strikePixels is how a strike glyph stores its pixels.
type strikePixels uint8

const (
	pixMono  strikePixels = iota // 1 bit per pixel, most significant bit first, rows stride bytes apart
	pixGray                      // 1 byte of coverage per pixel
	pixColor                     // 4 bytes of premultiplied RGBA per pixel
)

// strikeGlyph is a glyph of one strike.
type strikeGlyph struct {
	width, height int
	left, top     int // from the pen position on the baseline to the bitmap's top left corner; top is up
	advance       int
	pix           strikePixels
	stride        int
	data          []byte
}

// at returns the coverage of pixel (x, y) of a mono or gray glyph.
func (g *strikeGlyph) at(x, y int) byte {
	if g.pix == pixMono {
		if g.data[y*g.stride+x/8]&(0x80>>(x%8)) != 0 {
			return 255
		}
		return 0
	}
	return g.data[y*g.stride+x]
}

// strikeSource provides the cmap and glyphs of a strike font.
type strikeSource interface {
	// index returns the glyph of cp, or false.
	index(cp rune) (uint32, bool)
	// glyph returns glyph gid of strike s, or nil when it has none or it is broken.
	glyph(s int, gid uint32) *strikeGlyph
}

// strikeFont is a parsed strike font.
type strikeFont struct {
	strikes []strike
	src     strikeSource
	bytes   int64 // what it holds in memory
}

// pick returns the strike nearest px pixels among those within maxSizeRatio of it.
func (f *strikeFont) pick(px int) (int, error) {
	best := -1
	for i, s := range f.strikes {
		if s.ppem*maxSizeRatio < px || s.ppem > px*maxSizeRatio {
			continue
		}
		if best < 0 || abs(s.ppem-px) < abs(f.strikes[best].ppem-px) {
			best = i
		}
	}
	if best < 0 {
		return 0, errFarSize
	}
	return best, nil
}

// sizeRange returns the smallest and largest strike size.
func (f *strikeFont) sizeRange() (int, int) {
	lo, hi := 1<<30, 0
	for _, s := range f.strikes {
		lo, hi = min(lo, s.ppem), max(hi, s.ppem)
	}
	return lo, hi
}

// metrics returns the cell of strike s: the widest advance wide and ascent plus descent high.
func (f *strikeFont) metrics(s int) (ttMetrics, error) {
	st := f.strikes[s]
	ascent, descent := int64(st.ascent)*64, int64(st.descent)*64
	if ascent+descent <= 0 {
		ascent, descent = int64(st.ppem)*64, 0
	}
	return cellMetrics(ascent, descent, int64(st.maxAdvance)*64, st.ppem)
}

// cellMetrics checks and returns the cell of a face of ppem pixels with the given ascent, descent, and advance (26.6).
func cellMetrics(ascent, descent, advance int64, ppem int) (ttMetrics, error) {
	width := floorDiv64(advance+63, 64)
	height := floorDiv64(ascent+descent+63, 64)
	// Corrupt metrics must not make giant or empty cells.
	if width < 1 || height < 1 || width > int64(min(2*ppem, maxCell)) || height > int64(min(3*ppem, maxCell)) || ascent < 0 {
		return ttMetrics{}, errBadSize
	}
	return ttMetrics{
		width:  int(width),
		height: int(height),
		// Any slack splits evenly above and below.
		baseline: int(floorDiv64(ascent*2+height*64-(ascent+descent)+64, 128)),
		ascent:   ascent,
		descent:  descent,
	}, nil
}

// render returns glyph gid of strike s in box: centred as a whole when its advance is narrower than the box, made bold
// by widening its strokes, and clipped to the box.
func (f *strikeFont) render(s int, gid uint32, bold bool, box ttBox) *Glyph {
	g := f.src.glyph(s, gid)
	if g == nil {
		return nil
	}
	if g.width == 0 || g.height == 0 {
		return &Glyph{Format: Alpha}
	}
	origin := max(0, floorDiv(box.width-g.advance, 2))
	gx, gy := origin+g.left, box.baseline-g.top
	extra := 0
	if bold {
		extra = max(1, f.strikes[s].ppem/24)
	}
	w, h := g.width+extra, g.height
	if box.centre {
		gx = (box.width - w) / 2
	}
	if g.pix == pixColor {
		return clipRGBA(g, gx, gy, box.width, box.height)
	}
	pix := make([]byte, w*h)
	for y := range h {
		for x := range g.width {
			pix[y*w+x] = g.at(x, y)
		}
	}
	if extra > 0 {
		embolden(pix, w, h, extra)
	}
	return clipAlpha(pix, w, h, gx, gy, box.width, box.height)
}

// clipRGBA returns the part of a color glyph placed at (x, y) that falls inside a bw x bh box.
func clipRGBA(g *strikeGlyph, x, y, bw, bh int) *Glyph {
	x0, y0 := max(0, x), max(0, y)
	x1, y1 := min(bw, x+g.width), min(bh, y+g.height)
	if x1 <= x0 || y1 <= y0 {
		return &Glyph{Format: RGBA}
	}
	cw, ch := x1-x0, y1-y0
	data := make([]byte, cw*ch*4)
	for r := range ch {
		copy(data[r*cw*4:(r+1)*cw*4], g.data[(y0-y+r)*g.stride+(x0-x)*4:])
	}
	return &Glyph{Format: RGBA, X: x0, Y: y0, Width: cw, Height: ch, Stride: cw * 4, Data: data}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// farSizeError explains errFarSize for a font.
func farSizeError(name string, f *strikeFont, size int) error {
	lo, hi := f.sizeRange()
	return fmt.Errorf("%s: its bitmap sizes, %d to %d pixels, are all far from the font size %d; give a size within %d "+
		"times one of them", name, lo, hi, size, maxSizeRatio)
}

// unicodeCharset reports whether an X font's charset registry and encoding are Unicode or a subset of it.
func unicodeCharset(registry, encoding string) bool {
	switch {
	case strings.EqualFold(registry, "ISO10646"):
		return true
	case strings.EqualFold(registry, "ISO8859") && encoding == "1":
		return true
	}
	return false
}
