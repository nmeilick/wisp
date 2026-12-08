package fonts

import (
	"errors"
	"fmt"
	"image"
	"image/draw"
	"math"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// TrueType and OpenType faces read with golang.org/x/image/font/sfnt and rasterized without hinting to 8-bit coverage
// with golang.org/x/image/vector. Glyphs are placed on the baseline of their box. Callers serialize access to a face.

// maxCell is the largest cell side a face may make, in pixels.
const maxCell = 256

// obliqueShear slants synthetic italics by about 12 degrees, as FreeType's FT_GlyphSlot_Oblique does.
const obliqueShear = float64(0x0366A) / 0x10000

// ttMetrics is what a face's metrics give at one size, in whole pixels.
type ttMetrics struct {
	width, height int
	baseline      int   // from the top of the cell
	ascent        int64 // 26.6
	descent       int64 // 26.6, positive below the baseline
}

// ttFace is one face of a font file.
type ttFace struct {
	font *sfnt.Font
	buf  sfnt.Buffer
	size int
	m    ttMetrics
	rast vector.Rasterizer
}

func openTTFace(data []byte, index int) (*ttFace, error) {
	if index > 0 {
		c, err := sfnt.ParseCollection(data)
		if err != nil {
			return nil, err
		}
		if index >= c.NumFonts() {
			return nil, fmt.Errorf("the file has no face %d", index)
		}
		f, err := c.Font(index)
		if err != nil {
			return nil, err
		}
		return &ttFace{font: f}, nil
	}
	f, err := sfnt.Parse(data)
	if err != nil {
		c, cerr := sfnt.ParseCollection(data)
		if cerr != nil {
			return nil, err
		}
		if f, err = c.Font(0); err != nil {
			return nil, err
		}
	}
	return &ttFace{font: f}, nil
}

// index returns the glyph index of cp, or 0 when the face lacks it.
func (f *ttFace) index(cp rune) sfnt.GlyphIndex {
	i, err := f.font.GlyphIndex(&f.buf, cp)
	if err != nil {
		return 0
	}
	return i
}

var errBadSize = errors.New("unusable size")

// setSize sizes the face to px pixels and computes its metrics. A cell is the advance of 'M' (else of '0', a space, or
// .notdef) wide and ascent plus descent high.
func (f *ttFace) setSize(px int) error {
	if f.size == px {
		return nil
	}
	f.size = 0
	ppem := fixed.I(px)
	fm, err := f.font.Metrics(&f.buf, ppem, font.HintingNone)
	if err != nil {
		return errBadSize
	}
	ascent, descent := int64(fm.Ascent), int64(fm.Descent)
	var advance int64
	for _, r := range []rune{'M', '0', ' ', -1} {
		// -1 stands for the .notdef glyph, whose advance symbol fonts make the widest.
		i := sfnt.GlyphIndex(0)
		if r >= 0 {
			if i = f.index(r); i == 0 {
				continue
			}
		}
		if a, err := f.font.GlyphAdvance(&f.buf, i, ppem, font.HintingNone); err == nil && a > 0 {
			advance = int64(a)
			break
		}
	}
	m, err := cellMetrics(ascent, descent, advance, px)
	if err != nil {
		return err
	}
	f.m = m
	f.size = px
	return nil
}

// ttBox is where a glyph goes: a box of one or more cells, with the baseline baseline pixels from its top. centre
// centres the ink across the box, for a combining mark drawn over its base: fonts place marks by their own metrics,
// often over the glyph before.
type ttBox struct {
	width, height, baseline, size int
	centre                        bool
}

// point is an outline point in 26.6 pixels, y down.
type point struct{ x, y float64 }

type outlineSeg struct {
	op  sfnt.SegmentOp
	pts [3]point
}

// render returns the glyph gi in box, made bold or slanted when asked. A glyph narrower than its box, as in a wide
// cell, is centred. One wider than its box by more than a quarter, or taller by more than an eighth, is scaled down to
// fit and centred; one that sticks out of its box but fits is moved in; what still overflows is clipped.
func (f *ttFace) render(gi sfnt.GlyphIndex, bold, italic bool, box ttBox) (*Glyph, bool) {
	if f.setSize(box.size) != nil {
		return nil, false
	}
	ppem := fixed.I(box.size)
	adv, err := f.font.GlyphAdvance(&f.buf, gi, ppem, font.HintingNone)
	if err != nil {
		return nil, false
	}
	segs, err := f.font.LoadGlyph(&f.buf, gi, ppem, nil)
	if err != nil {
		return nil, false
	}
	outline := make([]outlineSeg, len(segs))
	for i, s := range segs {
		outline[i].op = s.Op
		for k, a := range s.Args {
			outline[i].pts[k] = point{float64(a.X), float64(a.Y)}
		}
	}
	each := func(fn func(p *point)) {
		for i := range outline {
			for k := range nargs(outline[i].op) {
				fn(&outline[i].pts[k])
			}
		}
	}
	if italic {
		// Slant about the middle of the em box rather than the baseline, so the glyph stays in its cell.
		mid := float64(f.m.ascent-f.m.descent) / 2
		each(func(p *point) { p.x -= float64(obliqueShear * (p.y + mid)) })
	}
	bounds := func() (x0, y0, x1, y1 float64) {
		x0, y0, x1, y1 = math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		each(func(p *point) {
			x0, y0, x1, y1 = math.Min(x0, p.x), math.Min(y0, p.y), math.Max(x1, p.x), math.Max(y1, p.y)
		})
		return
	}
	xMin, yMinD, xMax, yMaxD := bounds()
	inkW, inkH := xMax-xMin, yMaxD-yMinD
	if len(outline) == 0 || inkW <= 0 || inkH <= 0 {
		return &Glyph{Format: Alpha}, true
	}
	bw, bh := float64(box.width*64), float64(box.height*64)
	base := float64(box.baseline * 64)
	origin := math.Floor(math.Max(0, math.Floor((bw-float64(adv))/2))/64) * 64
	var dx, dy float64 // dy moves down
	if inkW > bw+math.Max(64, math.Floor(bw/4)) || inkH > bh+math.Max(64, math.Floor(bh/8)) {
		scale := math.Min(bw/inkW, bh/inkH)
		each(func(p *point) { p.x, p.y = float64(p.x*scale), float64(p.y*scale) })
		xMin, yMinD, xMax, yMaxD = bounds()
		dx = math.Floor((math.Floor((bw-(xMax-xMin))/2)-xMin-origin)/64) * 64
		dy = -math.Floor((base-math.Floor((bh-(yMaxD-yMinD))/2)+yMinD)/64) * 64
	} else {
		dx = nudge(origin+xMin, origin+xMax, bw)
		dy = nudge(base+yMinD, base+yMaxD, bh)
	}
	ox, oy := origin+dx, base+dy
	// The pixels the ink covers, in box coordinates.
	px0 := int(math.Floor((ox + xMin) / 64))
	py0 := int(math.Floor((oy + yMinD) / 64))
	px1 := int(math.Ceil((ox + xMax) / 64))
	py1 := int(math.Ceil((oy + yMaxD) / 64))
	w, h := px1-px0, py1-py0
	if w <= 0 || h <= 0 || w > 4*maxCell || h > 4*maxCell {
		return &Glyph{Format: Alpha}, true
	}
	f.rast.Reset(w, h)
	f.rast.DrawOp = draw.Src
	tx, ty := ox-float64(px0*64), oy-float64(py0*64)
	at := func(p point) (float32, float32) { return float32((p.x + tx) / 64), float32((p.y + ty) / 64) }
	open := false
	for _, s := range outline {
		switch s.op {
		case sfnt.SegmentOpMoveTo:
			if open {
				f.rast.ClosePath()
			}
			x, y := at(s.pts[0])
			f.rast.MoveTo(x, y)
			open = true
		case sfnt.SegmentOpLineTo:
			x, y := at(s.pts[0])
			f.rast.LineTo(x, y)
		case sfnt.SegmentOpQuadTo:
			bx, by := at(s.pts[0])
			cx, cy := at(s.pts[1])
			f.rast.QuadTo(bx, by, cx, cy)
		case sfnt.SegmentOpCubeTo:
			bx, by := at(s.pts[0])
			cx, cy := at(s.pts[1])
			dx, dy := at(s.pts[2])
			f.rast.CubeTo(bx, by, cx, cy, dx, dy)
		}
	}
	if open {
		f.rast.ClosePath()
	}
	mask := image.NewAlpha(image.Rect(0, 0, w, h))
	f.rast.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	if bold {
		embolden(mask.Pix, w, h, max(1, box.size/16))
	}
	gx := px0
	if box.centre {
		gx = (box.width - w) / 2
	}
	return clipAlpha(mask.Pix, w, h, gx, py0, box.width, box.height), true
}

func nargs(op sfnt.SegmentOp) int {
	switch op {
	case sfnt.SegmentOpQuadTo:
		return 2
	case sfnt.SegmentOpCubeTo:
		return 3
	}
	return 1
}

// nudge returns how far to move ink spanning [lo, hi] into [0, size], in whole pixels (all 26.6): zero when it is
// within half a pixel of fitting, or cannot fit.
func nudge(lo, hi, size float64) float64 {
	if hi-lo > size {
		return 0
	}
	var d float64
	switch {
	case lo < -32:
		d = -lo
	case hi > size+32:
		d = size - hi
	default:
		return 0
	}
	return math.Floor((d+32)/64) * 64
}

// embolden thickens coverage to the right by n pixels, as a synthetic bold.
func embolden(pix []byte, w, h, n int) {
	for y := range h {
		row := pix[y*w : (y+1)*w]
		for x := w - 1; x >= 0; x-- {
			v := row[x]
			for k := 1; k <= n && x-k >= 0; k++ {
				v = max(v, row[x-k])
			}
			row[x] = v
		}
	}
}

// clipAlpha returns the part of a w x h coverage bitmap placed at (x, y) that falls inside a bw x bh box.
func clipAlpha(pix []byte, w, h, x, y, bw, bh int) *Glyph {
	x0, y0 := max(0, x), max(0, y)
	x1, y1 := min(bw, x+w), min(bh, y+h)
	if x1 <= x0 || y1 <= y0 {
		return &Glyph{Format: Alpha}
	}
	cw, ch := x1-x0, y1-y0
	data := make([]byte, cw*ch)
	for r := range ch {
		copy(data[r*cw:(r+1)*cw], pix[(y0-y+r)*w+(x0-x):])
	}
	return &Glyph{Format: Alpha, X: x0, Y: y0, Width: cw, Height: ch, Stride: cw, Data: data}
}

func floorDiv64(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// ttStyle indexes the faces of a family: regular, bold, italic, bold italic.
type ttStyle int

func styleOf(bold, italic bool) ttStyle {
	s := ttStyle(0)
	if bold {
		s |= 1
	}
	if italic {
		s |= 2
	}
	return s
}

// ttFamily is a regular face and, for the built-in fonts, real bold and italic faces, each opened on first need.
// Styles a family lacks are synthesized from the regular face.
type ttFamily struct {
	faces  [4]*ttFace
	blobs  [4][]byte // built-in faces not opened yet
	stored bool      // the blobs are font files to read in place, not deflated
	bytes  int64     // what the opened faces hold
}

// openBuiltinFamily opens a built-in family of faces in ttStyle order, nil for the styles it lacks; the regular one is
// opened now.
func openBuiltinFamily(blobs [4][]byte, stored bool) (*ttFamily, error) {
	fam := &ttFamily{blobs: blobs, stored: stored}
	if fam.styled(0) == nil {
		return nil, errors.New("corrupt built-in font")
	}
	return fam, nil
}

func (fam *ttFamily) regular() *ttFace { return fam.faces[0] }

func (fam *ttFamily) styled(s ttStyle) *ttFace {
	if fam.faces[s] == nil && fam.blobs[s] != nil {
		data := fam.blobs[s]
		fam.blobs[s] = nil
		if !fam.stored {
			var err error
			if data, err = inflate(data); err != nil {
				return nil
			}
			fam.bytes += int64(len(data))
		}
		face, err := openTTFace(data, 0)
		if err != nil {
			return nil
		}
		fam.faces[s] = face
	}
	return fam.faces[s]
}

// render returns the glyph of cp, which the regular face has, in style s: from the family's face of that style, else
// made bold or oblique.
func (fam *ttFamily) render(cp rune, s ttStyle, box ttBox) (*Glyph, bool) {
	if s != 0 {
		if face := fam.styled(s); face != nil {
			if i := face.index(cp); i != 0 {
				return face.render(i, false, false, box)
			}
		}
	}
	face := fam.regular()
	i := face.index(cp)
	if i == 0 {
		return nil, false
	}
	return face.render(i, s&1 != 0, s&2 != 0, box)
}
